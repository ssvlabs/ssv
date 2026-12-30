package ssv

import (
	"bytes"
	"errors"
	"fmt"
	"math"

	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	"github.com/attestantio/go-eth2-client/spec/phase0"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/ssvsigner/ekm"

	"github.com/ssvlabs/ssv/networkconfig"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

type ValueChecker interface {
	CheckValue(value []byte) error
}

type voteChecker struct {
	signer          ekm.BeaconSigner
	slot            phase0.Slot
	sharePublicKeys []phase0.BLSPubKey
	expectedVote    *ssvtypes.PreGloasBeaconVote
}

func NewVoteChecker(
	signer ekm.BeaconSigner,
	slot phase0.Slot,
	sharePublicKeys []phase0.BLSPubKey,
	expectedVote *ssvtypes.PreGloasBeaconVote,
) ValueChecker {
	return &voteChecker{
		signer:          signer,
		slot:            slot,
		sharePublicKeys: sharePublicKeys,
		expectedVote:    expectedVote,
	}
}

func (v *voteChecker) CheckValue(value []byte) error {
	bv := ssvtypes.PreGloasBeaconVote{}
	if err := bv.Decode(value); err != nil {
		return spectypes.WrapError(spectypes.DecodeBeaconVoteErrorCode, fmt.Errorf("failed decoding beacon vote: %w", err))
	}

	if err := bv.Validate(); err != nil {
		return err
	}

	if err := checkVoteEpochs(bv.Source, bv.Target, v.expectedVote.Source, v.expectedVote.Target); err != nil {
		return err
	}

	attestationData := &phase0.AttestationData{
		Slot: v.slot,
		// Consensus data is unaware of CommitteeIndex
		// We use -1 to not run into issues with the duplicate value slashing check:
		// (data_1 != data_2 and data_1.target.epoch == data_2.target.epoch)
		Index:           math.MaxUint64,
		BeaconBlockRoot: bv.BlockRoot,
		Source:          bv.Source,
		Target:          bv.Target,
	}

	for _, sharePublicKey := range v.sharePublicKeys {
		if err := v.signer.IsAttestationSlashable(sharePublicKey, attestationData); err != nil {
			return err
		}
	}

	return nil
}

// checkVoteEpochs is the majority-fork protection (sips/majority_fork_protection.md): the vote's source and target
// must be of the expected epochs. Only the epochs are compared. The vote checkers run it where ssv-spec's
// BeaconVoteValueCheckF does, so a vote that fails several checks reports the spec's error.
func checkVoteEpochs(source, target, expectedSource, expectedTarget *phase0.Checkpoint) error {
	if source.Epoch != expectedSource.Epoch {
		return spectypes.NewError(spectypes.CheckpointMismatch,
			fmt.Sprintf("unexpected source epoch %v, expected %v", source.Epoch, expectedSource.Epoch))
	}
	if target.Epoch != expectedTarget.Epoch {
		return spectypes.NewError(spectypes.CheckpointMismatch,
			fmt.Sprintf("unexpected target epoch %v, expected %v", target.Epoch, expectedTarget.Epoch))
	}
	return nil
}

type gloasVoteChecker struct {
	signer          ekm.BeaconSigner
	slot            phase0.Slot
	sharePublicKeys []phase0.BLSPubKey
	expectedVote    *gloas.GloasBeaconVote
	// sameSlotBlockRoot is the block this operator's beacon node named for the duty slot, fixed when the
	// instance started; nil when no block for the slot had been seen. See CheckValue.
	sameSlotBlockRoot *phase0.Root
}

// NewGloasVoteChecker validates the committee runner's consensus value on Gloas-and-later slots
// (SIP #94 §2). It mirrors NewVoteChecker — slashing protection plus epoch-only majority-fork
// protection — and adds the Gloas rules on AttestationDataIndex, the BN-supplied payload-status index:
// it must be 0 or 1, and not 1 for the block the operator's own view knows to be this slot's
// (sameSlotBlockRoot; nil without such a view). Otherwise the index is trusted from the QBFT leader,
// exactly as the runner already trusts the leader's block root.
func NewGloasVoteChecker(
	signer ekm.BeaconSigner,
	slot phase0.Slot,
	sharePublicKeys []phase0.BLSPubKey,
	expectedVote *gloas.GloasBeaconVote,
	sameSlotBlockRoot *phase0.Root,
) ValueChecker {
	return &gloasVoteChecker{
		signer:            signer,
		slot:              slot,
		sharePublicKeys:   sharePublicKeys,
		expectedVote:      expectedVote,
		sameSlotBlockRoot: sameSlotBlockRoot,
	}
}

func (v *gloasVoteChecker) CheckValue(value []byte) error {
	bv := gloas.GloasBeaconVote{}
	if err := bv.Decode(value); err != nil {
		return spectypes.WrapError(spectypes.DecodeBeaconVoteErrorCode, fmt.Errorf("failed decoding gloas beacon vote: %w", err))
	}

	if err := bv.Validate(); err != nil {
		return err
	}

	if err := checkVoteEpochs(bv.Source, bv.Target, v.expectedVote.Source, v.expectedVote.Target); err != nil {
		return err
	}

	// A same-slot block cannot have its payload present at attestation time: an honest beacon node never
	// yields index 1 for it, and the network rejects such an attestation outright. When this operator's own
	// view names the value's block root as this slot's block, reject the value so the round changes instead
	// of the cluster signing an attestation the network drops. The view is fixed at instance start — QBFT
	// re-runs this check on re-proposals and the decided value — and without one the check is skipped
	// (SIP #94 §2, issue #3035).
	if bv.AttestationDataIndex == 1 && v.sameSlotBlockRoot != nil && bv.BlockRoot == *v.sameSlotBlockRoot {
		return spectypes.NewError(spectypes.BeaconVoteSameSlotIndexErrorCode, "gloas attestation data index 1 for a same-slot block")
	}

	attestationData := &phase0.AttestationData{
		Slot: v.slot,
		// The decided payload-status index — the same value constructAttestationData will sign — so the
		// slashing pre-check sees exactly the signed data. (SSV slashing protection is epoch-only, so the
		// index doesn't change today's outcome, but keeping the two in sync is correct and future-proof.)
		Index:           bv.AttestationDataIndex,
		BeaconBlockRoot: bv.BlockRoot,
		Source:          bv.Source,
		Target:          bv.Target,
	}

	for _, sharePublicKey := range v.sharePublicKeys {
		if err := v.signer.IsAttestationSlashable(sharePublicKey, attestationData); err != nil {
			return err
		}
	}

	return nil
}

type aggregatorCommitteeChecker struct {
	beaconConfig    *networkconfig.Beacon
	runningDutySlot func() phase0.Slot
}

// NewAggregatorCommitteeChecker validates the aggregator committee's consensus value. runningDutySlot reports the
// slot of the duty the runner is running, whose fork the value's Version must name. The pin is skipped when
// runningDutySlot is nil (isolated value checks) or reports 0 (no duty started yet).
func NewAggregatorCommitteeChecker(beaconConfig *networkconfig.Beacon, runningDutySlot func() phase0.Slot) ValueChecker {
	return &aggregatorCommitteeChecker{
		beaconConfig:    beaconConfig,
		runningDutySlot: runningDutySlot,
	}
}

func (v *aggregatorCommitteeChecker) CheckValue(value []byte) error {
	cd := &spectypes.AggregatorCommitteeConsensusData{}
	if err := cd.Decode(value); err != nil {
		return spectypes.WrapError(
			spectypes.AggCommConsensusDataDecodeErrorCode,
			fmt.Errorf("failed decoding aggregator committee consensus data: %w", err),
		)
	}

	// The leader stamps Version, and the fork it names picks how the attestations decode and which roots the
	// aggregators sign. Gloas and Electra attestations encode alike but merkleize differently, so a value naming
	// another fork than the slot's would pass validation and have the cluster sign aggregates the beacon node
	// rejects. Honest leaders stamp the slot's fork.
	if v.runningDutySlot != nil {
		if slot := v.runningDutySlot(); slot != 0 {
			if want, _ := v.beaconConfig.ForkAtEpoch(v.beaconConfig.EstimatedEpochAtSlot(slot)); cd.Version != want {
				return spectypes.NewError(spectypes.QBFTValueInvalidErrorCode, "value version does not match slot fork")
			}
		}
	}

	if err := ssvtypes.ValidateAggregatorCommitteeConsensusData(cd); err != nil {
		return fmt.Errorf("invalid value: %w", err)
	}

	// spec Validate() checks that the committee/subnet index sets line up, but does not forbid a
	// validator index repeating in Aggregators or Contributors. Post-consensus emits one partial
	// signature per entry (GetAggregateAndProofs / GetSyncCommitteeContributions are one-per-entry),
	// so a duplicated entry means multiple partial signatures for the same validator index. Message
	// validation caps that at 5 per index and rejects the whole message beyond it — so a Byzantine
	// proposer could otherwise make every honest operator broadcast a message its peers reject,
	// draining their gossip score network-wide. Reject the duplicate here so honest operators never
	// sign it; an honest proposer's value is always duplicate-free (the runner dedups on build).
	if err := validateNoDuplicateAggregatorCommittee(cd); err != nil {
		return err
	}

	return nil
}

// validateNoDuplicateAggregatorCommittee rejects consensus data that assigns the same validator
// index to the same committee/subnet index more than once within a set. Aggregators and Contributors
// are deduped independently: an aggregator's CommitteeIndex (attestation committee) and a
// contributor's CommitteeIndex (sync subnet) are different namespaces, so the same (validator,
// index) pair legitimately appearing once in each set is not a duplicate.
func validateNoDuplicateAggregatorCommittee(cd *spectypes.AggregatorCommitteeConsensusData) error {
	type assignment struct {
		validatorIndex phase0.ValidatorIndex
		committeeIndex uint64
	}

	dedup := func(kind string, count int, at func(int) (phase0.ValidatorIndex, uint64)) error {
		seen := make(map[assignment]struct{}, count)
		for i := 0; i < count; i++ {
			validatorIndex, committeeIndex := at(i)
			key := assignment{validatorIndex: validatorIndex, committeeIndex: committeeIndex}
			if _, ok := seen[key]; ok {
				return fmt.Errorf("duplicate %s for validator index %d, committee index %d", kind, validatorIndex, committeeIndex)
			}
			seen[key] = struct{}{}
		}
		return nil
	}

	if err := dedup("aggregator", len(cd.Aggregators), func(i int) (phase0.ValidatorIndex, uint64) {
		return cd.Aggregators[i].ValidatorIndex, cd.Aggregators[i].CommitteeIndex
	}); err != nil {
		return err
	}
	return dedup("contributor", len(cd.Contributors), func(i int) (phase0.ValidatorIndex, uint64) {
		return cd.Contributors[i].ValidatorIndex, cd.Contributors[i].CommitteeIndex
	})
}

// CutoffFeeRecipientProvider gives one validator's fee recipient as it stood at a cutoff, a Unix timestamp:
// FeeRecipientAddressUpdated events in later execution blocks don't count (SIP #94 §5). The proposer preferences
// sign it, and the proposer value check requires external bids to pay it. GetFeeRecipientAt fails with
// registrystorage.ErrFeeRecipientEventsNotCovered until the contract events are processed past the cutoff, and
// with registrystorage.ErrFeeRecipientUnknown for a cutoff before a rebuilt history's first change.
type CutoffFeeRecipientProvider interface {
	GetFeeRecipientAt(cutoff uint64) (bellatrix.ExecutionAddress, error)
}

// ErrBidFeeRecipient marks the proposer value check's rejection of an external Gloas bid over its fee recipient: the
// bid doesn't pay the one the slot's proposer preferences carry, or that one can't be read (see checkBidFeeRecipient).
var ErrBidFeeRecipient = errors.New("gloas bid fee recipient check failed")

type proposerChecker struct {
	signer          ekm.BeaconSigner
	beaconConfig    *networkconfig.Beacon
	validatorPK     spectypes.ValidatorPK
	validatorIndex  phase0.ValidatorIndex
	sharePublicKey  phase0.BLSPubKey
	runningDutySlot func() phase0.Slot
	feeRecipients   CutoffFeeRecipientProvider
}

// NewProposerChecker validates the proposer's consensus value. runningDutySlot reports the slot of the duty
// the runner is running, so a value for any other slot is rejected before consensus can commit it (SIP #94
// §4). The runner re-runs this check on the decided value, its only guard on that value's slot, so its
// checker must get a runningDutySlot. The slot check is skipped when runningDutySlot is nil (isolated value
// checks, with no runner behind them) or reports 0 (no duty started yet). feeRecipients supplies the fee
// recipient a Gloas external bid must pay (see checkBidFeeRecipient); nil rejects every external bid.
func NewProposerChecker(
	signer ekm.BeaconSigner,
	beaconConfig *networkconfig.Beacon,
	validatorPK spectypes.ValidatorPK,
	validatorIndex phase0.ValidatorIndex,
	sharePublicKey phase0.BLSPubKey,
	runningDutySlot func() phase0.Slot,
	feeRecipients CutoffFeeRecipientProvider,
) ValueChecker {
	return &proposerChecker{
		signer:          signer,
		beaconConfig:    beaconConfig,
		validatorPK:     validatorPK,
		validatorIndex:  validatorIndex,
		sharePublicKey:  sharePublicKey,
		runningDutySlot: runningDutySlot,
		feeRecipients:   feeRecipients,
	}
}

func (v *proposerChecker) CheckValue(value []byte) error {
	cd, gloasProposal, err := checkValidatorConsensusData(value, v.beaconConfig, spectypes.BNRoleProposer, v.validatorPK, v.validatorIndex, v.runningDutySlot)
	if err != nil {
		return err
	}

	var slot phase0.Slot
	if gloasProposal != nil {
		if err := v.checkBidFeeRecipient(gloasProposal); err != nil {
			return err
		}
		// Gloas blocks have no spectypes block version; checkValidatorConsensusData already decoded the
		// node-side value and verified block.Slot == duty slot, so reuse it rather than decode again.
		slot = gloasProposal.Block.Slot
	} else {
		blockData, _, bdErr := ssvtypes.PreGloasBlockData(cd)
		if bdErr != nil {
			return fmt.Errorf("could not get block data: %w", bdErr)
		}
		slot, bdErr = blockData.Slot()
		if bdErr != nil {
			return fmt.Errorf("failed to get slot from block data: %w", bdErr)
		}
	}
	return v.signer.IsBeaconBlockSlashable(v.sharePublicKey, slot)
}

// checkBidFeeRecipient requires an external bid to pay the fee recipient the slot's proposer preferences carry
// (SIP #94 §4): the builder pays bid.value to bid.fee_recipient, which builders take from the preferences. Like the
// preferences, it reads the owner's fee recipient as of the proposal epoch's cutoff, so every operator expects the
// same address and a change after the cutoff doesn't turn away bids made for the slot. With no provider, or a failed
// lookup, the bid is rejected. A self-build bid pays nothing (its value must be 0), so it isn't checked. Every
// rejection wraps ErrBidFeeRecipient.
func (v *proposerChecker) checkBidFeeRecipient(proposal *gloas.GloasProposalData) error {
	if proposal.SelfBuild() {
		return nil
	}
	if v.feeRecipients == nil {
		return fmt.Errorf("%w: no fee recipient provider", ErrBidFeeRecipient)
	}
	cutoff := v.beaconConfig.ProposerPreferencesFeeRecipientCutoff(v.beaconConfig.EstimatedEpochAtSlot(proposal.Block.Slot))
	want, err := v.feeRecipients.GetFeeRecipientAt(cutoff)
	if err != nil {
		return fmt.Errorf("%w: could not get the fee recipient as of the cutoff: %w", ErrBidFeeRecipient, err)
	}
	if got := proposal.Block.Body.SignedExecutionPayloadBid.Message.FeeRecipient; got != want {
		// TODO(#3086): use ProposerBidFeeRecipientMismatchErrorCode once the pinned ssv-spec has it (ssv-spec#633).
		return fmt.Errorf("%w: %w", ErrBidFeeRecipient, spectypes.NewError(spectypes.QBFTValueInvalidErrorCode,
			fmt.Sprintf("bid pays %s, not the proposer preferences' %s", got, want)))
	}
	return nil
}

type aggregatorChecker struct {
	beaconConfig    *networkconfig.Beacon
	validatorPK     spectypes.ValidatorPK
	validatorIndex  phase0.ValidatorIndex
	runningDutySlot func() phase0.Slot
}

// NewAggregatorChecker validates the legacy (per-validator) aggregator's consensus value. runningDutySlot reports the
// slot of the duty the runner is running, which the value's duty must be for. The pin is skipped when runningDutySlot
// is nil (isolated value checks) or reports 0 (no duty started yet).
func NewAggregatorChecker(
	beaconConfig *networkconfig.Beacon,
	validatorPK spectypes.ValidatorPK,
	validatorIndex phase0.ValidatorIndex,
	runningDutySlot func() phase0.Slot,
) ValueChecker {
	return &aggregatorChecker{
		beaconConfig:    beaconConfig,
		validatorPK:     validatorPK,
		validatorIndex:  validatorIndex,
		runningDutySlot: runningDutySlot,
	}
}

func (v *aggregatorChecker) CheckValue(value []byte) error {
	cd, _, err := checkValidatorConsensusData(value, v.beaconConfig, spectypes.BNRoleAggregator, v.validatorPK, v.validatorIndex, v.runningDutySlot)
	if err != nil {
		return err
	}

	// Version picks the container the aggregate-and-proof decodes as, and so the root the operators sign. The chain
	// accepts only the container of the slot's fork (the Gloas one at Gloas slots, SIP #94 §2), so under any other the
	// aggregate is lost. Versions that share it, such as Electra at Fulu slots, decode alike and pass. An honest leader
	// takes Version from its beacon node, which names the slot's fork.
	slotFork, _ := v.beaconConfig.ForkAtEpoch(v.beaconConfig.EstimatedEpochAtSlot(cd.Duty.Slot))
	if ssvtypes.AggregateAndProofFork(cd.Version) != ssvtypes.AggregateAndProofFork(slotFork) {
		return spectypes.NewError(spectypes.QBFTValueInvalidErrorCode, "value version does not match slot fork")
	}

	// The aggregate-and-proof must be the duty's: its aggregator must be the duty's validator (SIP #94 §2), whose key
	// signs it, and its attestation must be of the duty's slot, which the selection proof is for. The beacon node
	// rejects any other, so the value fails consensus instead of losing the aggregate; an honest leader's is always the
	// duty's. The selection proof and the aggregate's signature remain the leader's word.
	// TODO(#3086): use AggregatorIndexMismatchErrorCode and AggregatorAggregateSlotMismatchErrorCode once the pinned
	// ssv-spec has them (ssv-spec#633).
	aggregatorIndex, data, err := ssvtypes.GetAggregatorIndexAndData(cd)
	if err != nil {
		return err
	}
	if aggregatorIndex != cd.Duty.ValidatorIndex {
		return spectypes.NewError(spectypes.QBFTValueInvalidErrorCode, "aggregator index does not match duty validator index")
	}
	if data.Slot != cd.Duty.Slot {
		return spectypes.NewError(spectypes.QBFTValueInvalidErrorCode, "aggregate slot does not match duty slot")
	}
	return nil
}

type syncCommitteeContributionChecker struct {
	beaconConfig    *networkconfig.Beacon
	validatorPK     spectypes.ValidatorPK
	validatorIndex  phase0.ValidatorIndex
	runningDutySlot func() phase0.Slot
}

// NewSyncCommitteeContributionChecker validates the legacy (per-validator) sync committee contribution runner's
// consensus value. runningDutySlot reports the slot of the duty the runner is running, which the value's duty must be
// for. The pin is skipped when runningDutySlot is nil (isolated value checks) or reports 0 (no duty started yet).
func NewSyncCommitteeContributionChecker(
	beaconConfig *networkconfig.Beacon,
	validatorPK spectypes.ValidatorPK,
	validatorIndex phase0.ValidatorIndex,
	runningDutySlot func() phase0.Slot,
) ValueChecker {
	return &syncCommitteeContributionChecker{
		beaconConfig:    beaconConfig,
		validatorPK:     validatorPK,
		validatorIndex:  validatorIndex,
		runningDutySlot: runningDutySlot,
	}
}

func (v *syncCommitteeContributionChecker) CheckValue(value []byte) error {
	cd, _, err := checkValidatorConsensusData(value, v.beaconConfig, spectypes.BNRoleSyncCommitteeContribution, v.validatorPK, v.validatorIndex, v.runningDutySlot)
	if err != nil {
		return err
	}

	// The contributions must be ones the operators can sign and submit: at least one, each of the duty's slot, which
	// its selection proof is for, and none twice. The network drops a contribution of another slot, and the
	// post-consensus round rejects every operator's message for a value with none or with a repeated one, so the value
	// fails consensus instead of losing the duty; an honest leader's value breaks none of the three. Entries are
	// compared whole, so two of one subcommittee that differ are not a repeat. The selection proofs and the block
	// roots remain the leader's word.
	// TODO(#3086): use SyncCommitteeContributionsEmptyErrorCode, SyncCommitteeContributionSlotMismatchErrorCode and
	// SyncCommitteeContributionRepeatedErrorCode once the pinned ssv-spec has them (ssv-spec#633).
	contributions, err := ssvtypes.GetSyncCommitteeContributions(cd)
	if err != nil {
		return err
	}
	if len(contributions) == 0 {
		return spectypes.NewError(spectypes.QBFTValueInvalidErrorCode, "no contributions")
	}
	seen := make(map[[32]byte]struct{}, len(contributions))
	for _, contribution := range contributions {
		if contribution.Contribution.Slot != cd.Duty.Slot {
			return spectypes.NewError(spectypes.QBFTValueInvalidErrorCode, "contribution slot does not match duty slot")
		}
		root, hashErr := contribution.HashTreeRoot()
		if hashErr != nil {
			return fmt.Errorf("could not hash contribution: %w", hashErr)
		}
		if _, repeated := seen[root]; repeated {
			return spectypes.NewError(spectypes.QBFTValueInvalidErrorCode, "contribution is repeated")
		}
		seen[root] = struct{}{}
	}
	return nil
}

// checkValidatorConsensusData decodes and validates a ProposerConsensusData value. On the Gloas
// proposer path it also decodes the node-side block and returns it (nil otherwise) so callers reuse it
// instead of decoding the ~MB block a second time. A non-nil runningDutySlot ties the value to the running
// duty's slot.
func checkValidatorConsensusData(
	value []byte,
	beaconConfig *networkconfig.Beacon,
	expectedType spectypes.BeaconRole,
	validatorPK spectypes.ValidatorPK,
	validatorIndex phase0.ValidatorIndex,
	runningDutySlot func() phase0.Slot,
) (*spectypes.ProposerConsensusData, *gloas.GloasProposalData, error) {
	cd := &spectypes.ProposerConsensusData{}
	if err := cd.Decode(value); err != nil {
		err = fmt.Errorf("failed decoding consensus data: %w", err)
		// ssv-spec has an error code for it on the proposer only.
		if expectedType == spectypes.BNRoleProposer {
			err = spectypes.WrapError(spectypes.ProposerConsensusDataDecodeErrorCode, err)
		}
		return nil, nil, err
	}

	// QBFT decides whatever the round leader proposes, so a value for another slot would let the instance finish on
	// it, and the operators would sign for a duty they aren't running. Checked first, as ssv-spec's ProposerValueCheckF
	// does (SIP #94 §4); the pinned ssv-spec has an error code for it on the proposer only.
	// TODO(#3086): use AggregatorDutySlotMismatchErrorCode and SyncCommitteeContributionDutySlotMismatchErrorCode once
	// the pinned ssv-spec has them (ssv-spec#633).
	if runningDutySlot != nil {
		if want := runningDutySlot(); want != 0 && cd.Duty.Slot != want {
			code := spectypes.QBFTValueInvalidErrorCode
			if expectedType == spectypes.BNRoleProposer {
				code = spectypes.ProposerDutySlotMismatchErrorCode
			}
			return cd, nil, spectypes.NewError(code, "consensus data duty slot does not match running duty slot")
		}
	}

	var gloasProposal *gloas.GloasProposalData
	if cd.Duty.Type == spectypes.BNRoleProposer && beaconConfig.IsGloasAtSlot(cd.Duty.Slot) {
		// The leader-stamped Version must equal the slot's fork (SIP #94 §4). ssv-spec's ProposerValueCheckF
		// accepts only a Gloas Version, whereas we pick the fork from the slot; without this pin a value on a
		// Gloas slot carrying another Version would be accepted here (slot-based) but rejected there
		// (version-based), splitting the value check across a mixed cluster. Honest proposers always stamp
		// Version == the slot's fork. (The reverse, a Gloas Version on a pre-Gloas slot, takes the else
		// branch and is rejected by PreGloasBlockData's unknown-version error.)
		if cd.Version != networkconfig.DataVersionGloas {
			return cd, nil, spectypes.NewError(spectypes.QBFTValueInvalidErrorCode, "value version does not match slot fork")
		}
		// Gloas values are opaque to ValidateConsensusData's pre-Gloas decoding; decode the §4 wrapper here.
		proposal, err := gloas.DecodeGloasProposalData(cd.DataSSZ)
		if err != nil {
			return cd, nil, spectypes.WrapError(spectypes.QBFTValueInvalidErrorCode, fmt.Errorf("failed decoding gloas proposal data: %w", err))
		}
		// Decoding doesn't bound the block's lists, and the beacon chain rejects a block over any of their limits
		// (SIP #94 §4), so such a value fails consensus instead of losing the slot.
		if err := proposal.ValidateListLimits(); err != nil {
			return cd, nil, spectypes.WrapError(spectypes.QBFTValueInvalidErrorCode, fmt.Errorf("gloas block lists: %w", err))
		}
		gloasProposal = proposal
	} else if err := ssvtypes.ValidateConsensusData(cd); err != nil {
		return cd, nil, spectypes.NewError(spectypes.QBFTValueInvalidErrorCode, "invalid value")
	}

	// The duty is checked in the order of ssv-spec's dutyValueCheck, and the Gloas block and bid after it as in
	// ProposerValueCheckF, so a value that fails several checks reports the spec's error.
	if beaconConfig.EstimatedEpochAtSlot(cd.Duty.Slot) > beaconConfig.EstimatedCurrentEpoch()+1 {
		return cd, nil, spectypes.NewError(spectypes.DutyEpochTooFarFutureErrorCode, "duty epoch is into far future")
	}

	if expectedType != cd.Duty.Type {
		return cd, nil, spectypes.NewError(spectypes.WrongBeaconRoleTypeErrorCode, "wrong beacon role type")
	}

	if !bytes.Equal(validatorPK[:], cd.Duty.PubKey[:]) {
		return cd, nil, spectypes.NewError(spectypes.WrongValidatorPubkeyErrorCode, "wrong validator pk")
	}

	if validatorIndex != cd.Duty.ValidatorIndex {
		return cd, nil, spectypes.NewError(spectypes.WrongValidatorIndexErrorCode, "wrong validator index")
	}

	if gloasProposal != nil {
		// Pin the block's own slot to the duty slot: the block is signed under block.Slot and slashing
		// protection keys on it, so a leader that decoupled the two could harvest a signature for another
		// slot — an equivocation the slashing DB would miss. Also bounds block.Slot to the far-future check.
		if gloasProposal.Block.Slot != cd.Duty.Slot {
			return cd, nil, spectypes.NewError(spectypes.ProposerBlockSlotMismatchErrorCode, "gloas block slot does not match duty slot")
		}
		// Pin the block's proposer to the duty's validator, whose key every operator signs the block root with: a
		// leader stamping another index would have the cluster sign a block the beacon node rejects, losing the
		// slot, so the value fails consensus instead (SIP #94 §4).
		if gloasProposal.Block.ProposerIndex != cd.Duty.ValidatorIndex {
			return cd, nil, spectypes.NewError(spectypes.ProposerBlockProposerIndexMismatchErrorCode, "gloas block proposer index does not match duty validator index")
		}
		// The bid must be this block's, for its slot and on its parent: the beacon chain rejects any other
		// (process_execution_payload_bid), so the value fails consensus instead of losing the slot.
		bid := gloasProposal.Block.Body.SignedExecutionPayloadBid.Message
		if bid.Slot != gloasProposal.Block.Slot {
			return cd, nil, spectypes.NewError(spectypes.ProposerBidSlotMismatchErrorCode, "gloas bid slot does not match block slot")
		}
		if bid.ParentBlockRoot != gloasProposal.Block.ParentRoot {
			return cd, nil, spectypes.NewError(spectypes.ProposerBidParentRootMismatchErrorCode, "gloas bid parent block root does not match block parent root")
		}
		// payload_root MUST be zero iff the bid is not self-build (SIP #94 §4): a self-build value carries
		// the §6 payload_root every operator derives the envelope to sign from, an external bid carries
		// none. An honest leader never trips it.
		if gloasProposal.SelfBuild() == (gloasProposal.PayloadRoot == phase0.Root{}) {
			return cd, nil, spectypes.NewError(spectypes.QBFTValueInvalidErrorCode, "gloas payload_root presence does not match self-build bid")
		}
	}

	return cd, gloasProposal, nil
}
