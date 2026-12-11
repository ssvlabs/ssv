package validation

// consensus_validation.go contains methods for validating consensus messages

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/libp2p/go-libp2p/core/peer"

	specqbft "github.com/ssvlabs/ssv-spec/qbft"
	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/protocol/v2/message"
	"github.com/ssvlabs/ssv/protocol/v2/qbft"
	"github.com/ssvlabs/ssv/protocol/v2/qbft/roundtimer"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
)

func (mv *messageValidator) validateConsensusMessage(
	ctx context.Context,
	signedSSVMessage *spectypes.SignedSSVMessage,
	committeeInfo CommitteeInfo,
	topic string,
	receivedFrom peer.ID,
	receivedAt time.Time,
) (*specqbft.Message, error) {
	ssvMessage := signedSSVMessage.SSVMessage

	if len(ssvMessage.Data) > maxEncodedConsensusMsgSize {
		e := ErrSSVDataTooBig
		e.got = len(ssvMessage.Data)
		e.want = maxEncodedConsensusMsgSize
		return nil, e
	}

	consensusMessage, err := specqbft.DecodeMessage(ssvMessage.Data)
	if err != nil {
		e := ErrUndecodableMessageData
		e.innerErr = err
		return nil, e
	}

	if err := mv.validateTopicAtSlot(committeeInfo, topic, phase0.Slot(consensusMessage.Height)); err != nil {
		return consensusMessage, err
	}
	if err := mv.validateDomainAtSlot(ssvMessage.GetID(), phase0.Slot(consensusMessage.Height)); err != nil {
		return consensusMessage, err
	}

	if err := mv.validateConsensusMessageSemantics(signedSSVMessage, consensusMessage, committeeInfo.committee); err != nil {
		return consensusMessage, err
	}

	// The stateless checks above (size, decode, topic, domain, semantics) run without the per-message
	// validation mutex, so a message that fails them creates no lock entry.
	if err := ctx.Err(); err != nil {
		return consensusMessage, err
	}
	validationMu := mv.getValidationLock(ssvMessage.GetID())
	validationMu.Lock()
	defer validationMu.Unlock()

	state, cached := mv.peekValidatorState(ssvMessage.GetID(), committeeInfo)

	if err := mv.validateQBFTLogic(signedSSVMessage, consensusMessage, committeeInfo, receivedFrom, receivedAt, state); err != nil {
		return consensusMessage, err
	}

	if err := mv.validateQBFTMessageByDutyLogic(signedSSVMessage, consensusMessage, committeeInfo, receivedAt, state); err != nil {
		return consensusMessage, err
	}

	if err := ctx.Err(); err != nil {
		return consensusMessage, err
	}

	for i := range signedSSVMessage.Signatures {
		operatorID := signedSSVMessage.OperatorIDs[i]
		signature := signedSSVMessage.Signatures[i]

		if err := ctx.Err(); err != nil {
			return consensusMessage, err
		}

		if err := mv.signatureVerifier.VerifySignature(operatorID, ssvMessage, signature); err != nil {
			e := ErrSignatureVerification
			e.innerErr = fmt.Errorf("verify opid: %v signature: %w", operatorID, err)
			return consensusMessage, e
		}
	}

	if !cached {
		mv.storeValidatorState(ssvMessage.GetID(), state)
	}
	if err := mv.updateConsensusState(signedSSVMessage, consensusMessage, committeeInfo, receivedFrom, state); err != nil {
		return consensusMessage, err
	}

	return consensusMessage, nil
}

func (mv *messageValidator) validateConsensusMessageSemantics(
	signedSSVMessage *spectypes.SignedSSVMessage,
	consensusMessage *specqbft.Message,
	committee []spectypes.OperatorID,
) error {
	signers := signedSSVMessage.OperatorIDs
	quorumSize, _ := ssvtypes.ComputeQuorumAndPartialQuorum(uint64(len(committee)))
	msgType := consensusMessage.MsgType
	role := signedSSVMessage.SSVMessage.GetID().GetRoleType()
	slot := phase0.Slot(consensusMessage.Height)

	// Rule: If role is invalid
	if !mv.validRoleAtSlot(role, slot) {
		e := ErrInvalidRole
		e.got = fmt.Sprintf("%v (%d) @ slot %v", ssvtypes.RunnerRoleToString(role), role, slot)
		return e
	}

	// Rule: Duty role has consensus (true except for ValidatorRegistration, VoluntaryExit, PTC
	// attestation, and proposer preferences). Checked before the full data rules, so such a message's
	// full data is never hashed.
	if role == ssvtypes.RoleValidatorRegistration || role == spectypes.RoleVoluntaryExit ||
		role == spectypes.RolePTCAttester || role == spectypes.RoleProposerPreferences {
		e := ErrUnexpectedConsensusMessage
		e.got = ssvtypes.RunnerRoleToString(role)
		return e
	}

	if len(signers) > 1 {
		// Rule: Decided msg with different type than Commit
		if msgType != specqbft.CommitMsgType {
			e := ErrNonDecidedWithMultipleSigners
			e.got = len(signers)
			return e
		}

		// Rule: Number of signers must be >= quorum size
		if uint64(len(signers)) < quorumSize {
			e := ErrDecidedNotEnoughSigners
			e.want = quorumSize
			e.got = len(signers)
			return e
		}
	}

	if len(signedSSVMessage.FullData) != 0 {
		// Rule: Prepare or commit messages must not have full data
		if msgType == specqbft.PrepareMsgType || (msgType == specqbft.CommitMsgType && len(signers) == 1) {
			return ErrPrepareOrCommitWithFullData
		}

		// Rule: Full data must not exceed its role's largest value at any fork (maxFullDataSizeFor). Checked before
		// its SHA-256, and ignored rather than rejected while honest nodes still relay such messages: older nodes,
		// and other implementations until the limits are a network rule (ssv-spec#683). The legacy aggregator's limit
		// is tighter than its Gloas value check, so a node without this rule validates, relays and can decide a value
		// over it. Flip to reject once ssv-spec's validation rules have the limits and every implementation (Anchor
		// included) enforces them. For an oversized message this makes every later reject, the leader, duplicate and
		// signature ones included, an ignore, which gains a sender nothing: one without a key can have any message
		// ignored anyway (e.g. with a wrong domain).
		if maxSize := maxFullDataSizeFor(role); len(signedSSVMessage.FullData) > maxSize {
			e := ErrFullDataTooBig
			e.got = len(signedSSVMessage.FullData)
			e.want = maxSize
			return e
		}

		hashedFullData, err := specqbft.HashDataRoot(signedSSVMessage.FullData)
		if err != nil {
			e := ErrFullDataHash
			e.innerErr = err
			return e
		}

		// Rule: Full data hash must match root
		if hashedFullData != consensusMessage.Root {
			return ErrInvalidHash
		}
	}

	// Rule: Consensus message type must be valid
	if !mv.validConsensusMsgType(msgType) {
		return ErrUnknownQBFTMessageType
	}

	// Rule: Round must not be zero
	if consensusMessage.Round == specqbft.NoRound {
		e := ErrZeroRound
		e.got = specqbft.NoRound
		return e
	}

	// Rule: reject consensus rounds above the role's cap (defined in roundtimer.MaxRound, shared with the
	// instance cutoff so the two cannot drift).
	maxRound, err := mv.maxRound(role)
	if err != nil {
		return fmt.Errorf("failed to get max round: %w", err)
	}

	if consensusMessage.Round > maxRound {
		e := ErrRoundTooHigh
		e.got = fmt.Sprintf("%v (%v role)", consensusMessage.Round, message.RunnerRoleToString(role))
		e.want = fmt.Sprintf("%v (%v role)", maxRound, message.RunnerRoleToString(role))
		return e
	}

	// Rule: consensus message must have the same identifier as the ssv message's identifier
	if !bytes.Equal(consensusMessage.Identifier, signedSSVMessage.SSVMessage.MsgID[:]) {
		e := ErrMismatchedIdentifier
		e.want = hex.EncodeToString(signedSSVMessage.SSVMessage.MsgID[:])
		e.got = hex.EncodeToString(consensusMessage.Identifier)
		return e
	}

	justificationWithFullData, err := mv.validateJustifications(consensusMessage)
	if err != nil {
		return err
	}

	// Rule: commit must not carry a data round (a commit that does can't be aggregated)
	if msgType == specqbft.CommitMsgType && consensusMessage.DataRound != specqbft.NoRound {
		e := ErrUnexpectedDataRound
		e.got = consensusMessage.DataRound
		return e
	}

	// Rule: A round change that reports no prepared round must not have full data.
	// An unprepared round change proposes nothing, so nothing reads its full data, and nodes do not
	// attach any. This runs after every rejecting semantic rule above, so they all still apply to
	// this shape (including H(FullData) == Root) unless its full data is over its role's limit,
	// which ErrFullDataTooBig ignores ahead of them. It runs before signature verification and the
	// duplicate and different-proposal-data checks, so those rejects become ignores for this shape.
	// It is ignored rather than rejected until all nodes enforce this rule, since older nodes still
	// relay such messages. Flip to reject once all nodes enforce this rule.
	if msgType == specqbft.RoundChangeMsgType && consensusMessage.DataRound == specqbft.NoRound &&
		len(signedSSVMessage.FullData) != 0 {
		return ErrUnpreparedRoundChangeWithFullData
	}

	// Rule: A justification must not have full data. Nodes embed justifications without it, and ssv-spec#673
	// refuses to decode one that has it. Placed and ignored like the rule above, since older nodes, which decode
	// such a justification, still relay it. Flip to reject once all nodes enforce this rule.
	if justificationWithFullData {
		return ErrJustificationWithFullData
	}

	// Rule: A proposal, a prepared round change, and a decided message must have full data.
	// Signatures don't cover FullData, and the QBFT instance drops a copy without it
	// (H(FullData) != Root), so such a copy is not recorded in the signer's state. Nodes always attach
	// full data. Placed and ignored like the rule above, so the leader, duplicate and signature
	// rejects become ignores for these shapes. Flip to reject once all nodes enforce it.
	needsFullData := msgType == specqbft.ProposalMsgType ||
		(msgType == specqbft.RoundChangeMsgType && consensusMessage.DataRound != specqbft.NoRound) ||
		(msgType == specqbft.CommitMsgType && len(signers) > 1)
	if needsFullData && len(signedSSVMessage.FullData) == 0 {
		return ErrMissingFullData
	}

	return nil
}

func (mv *messageValidator) validateQBFTLogic(
	signedSSVMessage *spectypes.SignedSSVMessage,
	consensusMessage *specqbft.Message,
	committeeInfo CommitteeInfo,
	receivedFrom peer.ID,
	receivedAt time.Time,
	state *ValidatorState,
) error {
	if consensusMessage.MsgType == specqbft.ProposalMsgType {
		// Rule: Signer must be the leader
		leader := qbft.Proposer(consensusMessage.Height, consensusMessage.Round, committeeInfo.committee, mv.netCfg)
		if signedSSVMessage.OperatorIDs[0] != leader {
			e := ErrSignerNotLeader
			e.got = signedSSVMessage.OperatorIDs[0]
			e.want = leader
			return e
		}
	}

	msgSlot := phase0.Slot(consensusMessage.Height)
	for _, signer := range signedSSVMessage.OperatorIDs {
		signerState := state.peekOperatorState(committeeInfo.signerIndex(signer)).GetSignerStateForSlot(msgSlot)
		if signerState == nil {
			continue
		}

		if len(signedSSVMessage.OperatorIDs) == 1 {
			// Rule: Ignore if peer already advanced to a later round. Only for non-decided messages
			if consensusMessage.Round < signerState.Round {
				// Signers aren't allowed to decrease their round.
				// If they've sent a future message due to clock error,
				// they'd have to wait for the next slot/round to be accepted.
				e := ErrRoundAlreadyAdvanced
				e.want = signerState.Round
				e.got = consensusMessage.Round
				return e
			}

			if consensusMessage.Round == signerState.Round {
				// Rule: Ignore proposals with different data in the same round
				if len(signedSSVMessage.FullData) != 0 {
					if hashed := signerState.peekPeer(receivedFrom).HashedProposalData; hashed != nil && *hashed != consensusMessage.Root {
						// Check if the same peer is sending us a "logical duplicate" message, reject message to punish.
						e := ErrDifferentProposalData
						e.reject = true
						e.want = hexutil.Bytes(hashed[:]).String()
						e.got = hexutil.Bytes(consensusMessage.Root[:]).String()
						return e
					}
					if signerState.World.HashedProposalData != nil && *signerState.World.HashedProposalData != consensusMessage.Root {
						// Check if a different peer is sending us a "logical duplicate" message, ignore message since this
						// is expected occasionally.
						e := ErrDifferentProposalData
						e.want = hexutil.Bytes((*signerState.World.HashedProposalData)[:]).String()
						e.got = hexutil.Bytes(consensusMessage.Root[:]).String()
						return e
					}
				}

				// Rule: Expect at most 1 proposal, 1 prepare, 1 commit, and 1 round-change per round
				if err := validateConsensusMessageLimit(signedSSVMessage, consensusMessage, receivedFrom, signerState); err != nil {
					return err
				}
			}
		} else if len(signedSSVMessage.OperatorIDs) > 1 {
			// Rule: Decided msg (signified by `len(signedSSVMessage.OperatorIDs) > 1`) can't have the same number
			// of signers (or less) as previously sent before for the same duty

			// For simplicity (because we are gonna get rid of decided messages soon anyway), we just check
			// the world state here to see if we want to accept or ignore this message.
			if len(signedSSVMessage.OperatorIDs) <= signerState.World.SeenDecidedMsgSignersCount {
				e := ErrDecidedMessageWithTooFewSigners
				return e
			}
		}
	}

	return nil
}

func (mv *messageValidator) validateQBFTMessageByDutyLogic(
	signedSSVMessage *spectypes.SignedSSVMessage,
	consensusMessage *specqbft.Message,
	committeeInfo CommitteeInfo,
	receivedAt time.Time,
	state *ValidatorState,
) error {
	role := signedSSVMessage.SSVMessage.GetID().GetRoleType()

	// The signatures are verified after these checks, so read each signer's state without allocating it:
	// updateConsensusState allocates once the message is verified.

	// Rule: Height must not be "old". I.e., signer must not have already advanced to a later slot.
	if !mv.committeeRole(role) { // Rule only for validator runners
		for _, signer := range signedSSVMessage.OperatorIDs {
			operatorState := state.peekOperatorState(committeeInfo.signerIndex(signer))
			if maxSlot := operatorState.MaxSlot(); maxSlot > phase0.Slot(consensusMessage.Height) {
				e := ErrSlotAlreadyAdvanced
				e.got = consensusMessage.Height
				e.want = maxSlot
				return e
			}
		}
	}

	msgSlot := phase0.Slot(consensusMessage.Height)
	randaoMsg := false
	if err := mv.validateBeaconDuty(signedSSVMessage.SSVMessage.GetID().GetRoleType(), msgSlot, committeeInfo.validatorIndices, randaoMsg); err != nil {
		return err
	}

	// Rule: current slot(height) must be between duty's starting slot and:
	// - duty's starting slot + 34 (committee, aggregator, and aggregator committee)
	// - duty's starting slot + 3 (proposer and sync committee contribution)
	if err := mv.validateSlotTime(msgSlot, role, receivedAt); err != nil {
		return err
	}

	if len(signedSSVMessage.OperatorIDs) == 1 {
		// Rule: Round must be between `estimated round msg received at` - allowedRoundsInPast and
		// `estimated round msg received at` + allowedRoundsInFuture. Only for non-decided messages.
		// Keep this after slot-time and slot-advance validation so late/old-slot messages preserve
		// their original errors and the height it converts to a time is already bounded.
		if err := mv.roundBelongsToAllowedSpread(signedSSVMessage, consensusMessage, receivedAt); err != nil {
			return err
		}
	}

	for _, signer := range signedSSVMessage.OperatorIDs {
		operatorState := state.peekOperatorState(committeeInfo.signerIndex(signer))
		if err := mv.validateDutyCount(signedSSVMessage.SSVMessage.GetID(), msgSlot, committeeInfo.validatorIndices, operatorState); err != nil {
			return err
		}
	}

	return nil
}

func (mv *messageValidator) updateConsensusState(
	signedSSVMessage *spectypes.SignedSSVMessage,
	consensusMessage *specqbft.Message,
	committeeInfo CommitteeInfo,
	receivedFrom peer.ID,
	consensusState *ValidatorState,
) error {
	msgSlot := phase0.Slot(consensusMessage.Height)
	msgEpoch := mv.netCfg.EstimatedEpochAtSlot(msgSlot)

	for _, signer := range signedSSVMessage.OperatorIDs {
		operatorState := consensusState.OperatorState(committeeInfo.signerIndex(signer))
		signerState := operatorState.GetSignerStateForSlot(msgSlot)
		if signerState == nil {
			signerState = newSignerState(phase0.Slot(consensusMessage.Height), consensusMessage.Round)
			operatorState.SetSignerStateForSlot(msgSlot, msgEpoch, signerState)
		} else {
			if consensusMessage.Round > signerState.Round {
				signerState.Reset(phase0.Slot(consensusMessage.Height), consensusMessage.Round)
			}
		}

		if err := mv.processSignerState(signedSSVMessage, consensusMessage, receivedFrom, signerState); err != nil {
			return err
		}
	}

	return nil
}

func (mv *messageValidator) processSignerState(
	signedSSVMessage *spectypes.SignedSSVMessage,
	consensusMessage *specqbft.Message,
	receivedFrom peer.ID,
	signerState *SignerStateForSlotRound,
) error {
	if len(signedSSVMessage.FullData) != 0 && consensusMessage.MsgType == specqbft.ProposalMsgType {
		rootCopy := consensusMessage.Root // optimization: allows GC to collect consensusMessage
		signerState.Peer(receivedFrom).HashedProposalData = &rootCopy
		signerState.World.HashedProposalData = &rootCopy
	}

	signerCount := len(signedSSVMessage.OperatorIDs)
	if signerCount > 1 { // checks if this is a "decided" message
		signerState.Peer(receivedFrom).SeenDecidedMsgSignersCount = signerCount
		signerState.World.SeenDecidedMsgSignersCount = signerCount
	}

	err := signerState.Peer(receivedFrom).SeenMsgTypes.RecordConsensusMessage(signedSSVMessage, consensusMessage)
	if err != nil {
		return err
	}
	err = signerState.World.SeenMsgTypes.RecordConsensusMessage(signedSSVMessage, consensusMessage)
	if err != nil {
		return err
	}

	return nil
}

// validateJustifications applies the rejecting rules on a message's justifications and reports whether one carries
// full data, which validateConsensusMessageSemantics ignores only once every rejecting semantic rule has passed.
func (mv *messageValidator) validateJustifications(message *specqbft.Message) (withFullData bool, err error) {
	// Rule: Can only exist for Proposal messages
	if len(message.PrepareJustification) != 0 && message.MsgType != specqbft.ProposalMsgType {
		e := ErrUnexpectedPrepareJustifications
		e.got = message.MsgType
		return false, e
	}

	// Rule: Can only exist for Proposal or Round-Change messages
	if len(message.RoundChangeJustification) != 0 && message.MsgType != specqbft.ProposalMsgType && message.MsgType != specqbft.RoundChangeMsgType {
		e := ErrUnexpectedRoundChangeJustifications
		e.got = message.MsgType
		return false, e
	}

	pjWithFullData, err := decodeJustifications(message.PrepareJustification, ErrMalformedPrepareJustifications)
	if err != nil {
		return false, err
	}
	rcjWithFullData, err := decodeJustifications(message.RoundChangeJustification, ErrMalformedRoundChangeJustifications)
	if err != nil {
		return false, err
	}
	return pjWithFullData || rcjWithFullData, nil
}

// decodeJustifications returns malformed if a justification doesn't decode, and reports whether one carries full
// data. It decodes them all, where the spec's decoding stops at the first with full data, so a malformed one after
// it still rejects.
func decodeJustifications(justifications [][]byte, malformed Error) (withFullData bool, err error) {
	for _, data := range justifications {
		justification := &spectypes.SignedSSVMessage{}
		if err := justification.UnmarshalSSZ(data); err != nil {
			malformed.innerErr = err
			return false, malformed
		}
		withFullData = withFullData || len(justification.FullData) != 0
	}
	return withFullData, nil
}

func (mv *messageValidator) maxRound(role spectypes.RunnerRole) (specqbft.Round, error) {
	maxRound, ok := roundtimer.MaxRound(role)
	if !ok {
		return 0, fmt.Errorf("unknown role")
	}
	return maxRound, nil
}

// maxFullDataSizeFor returns the largest FullData a role's consensus message may carry: the role's largest value at
// any fork (see the consensus-value constants).
func maxFullDataSizeFor(role spectypes.RunnerRole) int {
	switch role {
	case spectypes.RoleCommittee:
		return maxCommitteeValueSize
	case spectypes.RoleProposer:
		return maxProposerValueSize
	case spectypes.RoleAggregatorCommittee:
		return maxAggregatorCommitteeValueSize
	case ssvtypes.RoleAggregator:
		return maxAggregatorValueSize
	case ssvtypes.RoleSyncCommitteeContribution:
		return maxSyncCommitteeContributionValueSize
	default:
		// Roles without consensus are rejected before this check (ErrUnexpectedConsensusMessage).
		return maxFullDataSize
	}
}

func (mv *messageValidator) estimatedRoundAt(role spectypes.RunnerRole, slot phase0.Slot, timeIntoSlot time.Duration) (specqbft.Round, error) {
	return roundtimer.EstimatedRoundAt(role, mv.netCfg.IntervalDuration(slot), timeIntoSlot)
}

func (mv *messageValidator) validConsensusMsgType(msgType specqbft.MessageType) bool {
	switch msgType {
	case specqbft.ProposalMsgType, specqbft.PrepareMsgType, specqbft.CommitMsgType, specqbft.RoundChangeMsgType:
		return true
	default:
		return false
	}
}

// validateConsensusMessageLimit checks if the provided consensus message exceeds the set limits.
// Returns an error if the message type exceeds its respective count limit.
func validateConsensusMessageLimit(
	signedSSVMessage *spectypes.SignedSSVMessage,
	msg *specqbft.Message,
	receivedFrom peer.ID,
	signerState *SignerStateForSlotRound,
) error {
	peerState := signerState.peekPeer(receivedFrom)
	switch msg.MsgType {
	case specqbft.ProposalMsgType:
		if peerState.SeenMsgTypes.reachedProposalLimit() {
			// Check if the same peer is sending us a "logical duplicate" message, reject message to punish.
			e := ErrDuplicatedMessage
			e.reject = true
			e.got = fmt.Sprintf("proposal, having %v", peerState.SeenMsgTypes.String())
			return e
		}
		if signerState.World.SeenMsgTypes.reachedProposalLimit() {
			// Check if a different peer is sending us a "logical duplicate" message, ignore message since this
			// is expected occasionally.
			e := ErrDuplicatedMessage
			e.got = fmt.Sprintf("proposal, having %v", signerState.World.SeenMsgTypes.String())
			return e
		}
	case specqbft.PrepareMsgType:
		if peerState.SeenMsgTypes.reachedPrepareLimit() {
			// Check if the same peer is sending us a "logical duplicate" message, reject message to punish.
			e := ErrDuplicatedMessage
			e.reject = true
			e.got = fmt.Sprintf("prepare, having %v", peerState.SeenMsgTypes.String())
			return e
		}
		if signerState.World.SeenMsgTypes.reachedPrepareLimit() {
			// Check if a different peer is sending us a "logical duplicate" message, ignore message since this
			// is expected occasionally.
			e := ErrDuplicatedMessage
			e.got = fmt.Sprintf("prepare, having %v", signerState.World.SeenMsgTypes.String())
			return e
		}
	case specqbft.CommitMsgType:
		if len(signedSSVMessage.OperatorIDs) == 1 {
			if peerState.SeenMsgTypes.reachedCommitLimit() {
				// Check if the same peer is sending us a "logical duplicate" message, reject message to punish.
				e := ErrDuplicatedMessage
				e.reject = true
				e.got = fmt.Sprintf("commit, having %v", peerState.SeenMsgTypes.String())
				return e
			}
			if signerState.World.SeenMsgTypes.reachedCommitLimit() {
				// Check if a different peer is sending us a "logical duplicate" message, ignore message since this
				// is expected occasionally.
				e := ErrDuplicatedMessage
				e.got = fmt.Sprintf("commit, having %v", signerState.World.SeenMsgTypes.String())
				return e
			}
		}
	case specqbft.RoundChangeMsgType:
		if peerState.SeenMsgTypes.reachedRoundChangeLimit() {
			// Check if the same peer is sending us a "logical duplicate" message, reject message to punish.
			e := ErrDuplicatedMessage
			e.reject = true
			e.got = fmt.Sprintf("round change, having %v", peerState.SeenMsgTypes.String())
			return e
		}
		if signerState.World.SeenMsgTypes.reachedRoundChangeLimit() {
			// Check if a different peer is sending us a "logical duplicate" message, ignore message since this
			// is expected occasionally.
			e := ErrDuplicatedMessage
			e.got = fmt.Sprintf("round change, having %v", signerState.World.SeenMsgTypes.String())
			return e
		}
	default:
		return fmt.Errorf("unexpected signed message type: %v", msg.MsgType)
	}

	return nil
}

func (mv *messageValidator) roundBelongsToAllowedSpread(
	signedSSVMessage *spectypes.SignedSSVMessage,
	consensusMessage *specqbft.Message,
	receivedAt time.Time,
) error {
	role := signedSSVMessage.SSVMessage.GetID().GetRoleType()

	// The round-relative role (the proposer) times its rounds from the QBFT instance start rather than
	// from slot start (see roundtimer.RoundRelativeRole), and we have no visibility into the instance
	// state here - so we can't check whether the message round belongs to the allowed spread.
	if roundtimer.RoundRelativeRole(role) {
		return nil
	}

	slotStartTime := mv.netCfg.SlotStartTime(phase0.Slot(consensusMessage.Height))
	timeIntoSlot := receivedAt.Sub(slotStartTime)

	estimatedRoundMsgReceivedAt, err := mv.estimatedRoundAt(role, phase0.Slot(consensusMessage.Height), timeIntoSlot)
	if err != nil {
		return err
	}

	lowestAllowedRound := specqbft.FirstRound
	if estimatedRoundMsgReceivedAt > allowedRoundsInPast {
		lowestAllowedRound = estimatedRoundMsgReceivedAt - allowedRoundsInPast
	}
	// No overflow bug here: estimatedRoundMsgReceivedAt comes from elapsed slot time,
	// so adding allowedRoundsInFuture cannot get close to uint64 overflow.
	highestAllowedRound := estimatedRoundMsgReceivedAt + allowedRoundsInFuture

	if consensusMessage.Round < lowestAllowedRound || consensusMessage.Round > highestAllowedRound {
		e := ErrEstimatedRoundNotInAllowedSpread
		e.got = fmt.Sprintf("%v (%v role)", consensusMessage.Round, message.RunnerRoleToString(role))
		e.want = fmt.Sprintf("between %v and %v (%v role) / %v passed", lowestAllowedRound, highestAllowedRound, message.RunnerRoleToString(role), timeIntoSlot)
		return e
	}

	return nil
}
