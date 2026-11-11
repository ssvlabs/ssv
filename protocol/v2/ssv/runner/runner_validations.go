package runner

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"sort"
	"sync"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	specqbft "github.com/ssvlabs/ssv-spec/qbft"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/observability/log/fields"
	"github.com/ssvlabs/ssv/protocol/v2/ssv"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

func (b *BaseRunner) ValidatePreConsensusMsg(
	ctx context.Context,
	runner Runner,
	psigMsgs *spectypes.PartialSignatureMessages,
) error {
	// A message for a duty this runner has not started, or has already finished, is not retried: while
	// no duty runs, the duty queue pops only duty-start events, so such a message waits in the queue
	// and is processed once the duty starts — or, if it was for the finished duty, is dropped by the
	// slot check once the next one starts. The sentinels stay identifiable (withCode) for callers and
	// tests; no runner attaches a retry to them.
	if !b.hasDutyAssigned() {
		return withCode(spectypes.NoRunningDutyErrorCode, ErrNoDutyAssigned)
	}
	if b.hasDutySucceeded() {
		return withCode(spectypes.NoRunningDutyErrorCode, ErrRunningDutySucceeded)
	}

	// Validate the pre-consensus message differently depending on a message type.
	validateMsg := func() error {
		if err := b.validatePartialSigMsg(psigMsgs, b.State.CurrentDuty.DutySlot()); err != nil {
			return err
		}

		roots, domain, err := runner.expectedPreConsensusRootsAndDomain()
		if err != nil {
			return fmt.Errorf("compute pre-consensus roots and domain: %w", err)
		}

		return b.verifyExpectedRoot(ctx, runner, psigMsgs, roots, domain)
	}

	if runner.GetRole() == spectypes.RoleAggregatorCommittee {
		validateMsg = func() error {
			return b.validatePartialSigMsg(psigMsgs, b.State.CurrentDuty.DutySlot())
		}
	}

	return validateMsg()
}

// Verify each signature in container removing the invalid ones
func (b *BaseRunner) FallBackAndVerifyEachSignature(container *ssv.PartialSigContainer, root [32]byte,
	committee []*spectypes.ShareMember, validatorIndex phase0.ValidatorIndex) {
	signatures := container.GetSignatures(validatorIndex, root)

	for operatorID, signature := range signatures {
		if err := b.verifyBeaconPartialSignature(operatorID, signature, root, committee); err != nil {
			container.Remove(validatorIndex, operatorID, root)
		}
	}
}

// reconstructQuorumSig reconstructs share's validator signature over root from container's quorum. The
// reconstruction combines every share of the root, so on failure each share is verified and the bad ones
// dropped. If that leaves the root below quorum, the failure is recoverable (recoverableReconstructError): a
// later share brings it back. If the root is still at quorum, the reconstruction is retried on the remaining
// shares, as no later share would cross its quorum again. With no bad share to drop, more shares can't fix
// it, and the failure is terminal.
func (b *BaseRunner) reconstructQuorumSig(container *ssv.PartialSigContainer, root [32]byte, share *spectypes.Share, phase string) (phase0.BLSSignature, error) {
	for {
		sig, err := b.State.ReconstructBeaconSig(container, root, share.ValidatorPubKey[:], share.ValidatorIndex)
		if err == nil {
			var specSig phase0.BLSSignature
			copy(specSig[:], sig)
			return specSig, nil
		}
		err = fmt.Errorf("got %s quorum but it has invalid signatures: %w", phase, err)

		shares := len(container.GetSignatures(share.ValidatorIndex, root))
		b.FallBackAndVerifyEachSignature(container, root, share.Committee, share.ValidatorIndex)
		if hasQuorum, _ := container.HasQuorum(share.ValidatorIndex, root); !hasQuorum {
			return phase0.BLSSignature{}, recoverableReconstructError{err}
		}
		if len(container.GetSignatures(share.ValidatorIndex, root)) == shares {
			return phase0.BLSSignature{}, err
		}
	}
}

// reconstructedSig is a validator's signature, reconstructed from a quorum of its partial signatures.
type reconstructedSig struct {
	validatorIndex phase0.ValidatorIndex
	signature      phase0.BLSSignature
}

// reconstructPostConsensusSigs reconstructs the validators' signatures over root, a goroutine per validator, and
// returns the signatures and the reconstruction failures once every goroutine has returned. It leaves out the
// validators without a post-consensus quorum for root and those submitted reports as already submitted.
// rootsAhead are the roots the caller is yet to pass as root.
func (b *BaseRunner) reconstructPostConsensusSigs(
	logger *zap.Logger,
	span trace.Span,
	root [32]byte,
	rootsAhead [][32]byte,
	validators []phase0.ValidatorIndex,
	submitted func(phase0.ValidatorIndex) bool,
) ([]reconstructedSig, []error) {
	var (
		wg   sync.WaitGroup
		mu   sync.Mutex // guards sigs and errs
		sigs []reconstructedSig
		errs []error
	)
	for _, validatorIndex := range validators {
		// Re-check the quorum: the drops after a failed reconstruction (below) may have taken this root+validator
		// pair below quorum since basePostConsensusMsgProcessing reported it.
		gotQuorum, quorumSigners := b.State.PostConsensusContainer.HasQuorum(validatorIndex, root)
		if !gotQuorum || submitted(validatorIndex) {
			continue
		}

		wg.Go(func() {
			share := b.Share[validatorIndex]
			// Operators' views of a committee's validators may diverge (a ValidatorAdded event not seen yet, or
			// one that failed to process), so the share can be missing.
			if share == nil {
				return
			}
			pubKey := share.ValidatorPubKey

			vLogger := logger.With(
				zap.Uint64("validator_index", uint64(validatorIndex)),
				zap.String("pubkey", hex.EncodeToString(pubKey[:])),
				fields.BlockRoot(root),
				zap.Uint64s("quorum_signers", quorumSigners),
			)

			// On failure the root's partial signatures have been verified and the invalid ones dropped; the
			// error is recoverable only if that left the root below quorum (see reconstructQuorumSig).
			sig, err := b.reconstructQuorumSig(b.State.PostConsensusContainer, root, share, "post-consensus")
			if err != nil {
				// Verify the validator's partial signatures for the roots still ahead too, dropping a bad
				// signer's shares before they cost a failed reconstruction each. No pair is verified by two
				// goroutines at once: the work is split by validator, and the roots are taken in turn.
				for _, root := range rootsAhead {
					b.FallBackAndVerifyEachSignature(b.State.PostConsensusContainer, root, share.Committee, validatorIndex)
				}
				const eventMsg = "got post-consensus quorum but it has invalid signatures"
				span.AddEvent(eventMsg)
				vLogger.Error(eventMsg, zap.Bool("recoverable", isRecoverableReconstructError(err)), zap.Error(err))

				mu.Lock()
				errs = append(errs, err)
				mu.Unlock()
				return
			}

			vLogger.Debug("🧩 reconstructed partial signature")

			mu.Lock()
			sigs = append(sigs, reconstructedSig{validatorIndex: validatorIndex, signature: sig})
			mu.Unlock()
		})
	}
	wg.Wait()

	logger.Debug("🧩 reconstructed partial signatures for root", fields.BlockRoot(root))
	return sigs, errs
}

func (b *BaseRunner) ValidatePostConsensusMsg(ctx context.Context, runner Runner, psigMsgs *spectypes.PartialSignatureMessages) error {
	// Not retried; see ValidatePreConsensusMsg.
	if !b.hasDutyAssigned() {
		return withCode(spectypes.NoRunningDutyErrorCode, ErrNoDutyAssigned)
	}
	if b.hasDutySucceeded() {
		// A finished Gloas proposer keeps accepting post-consensus packets while the decided value's §6
		// envelope root is still expected (SIP #94 §4) — see ProposerRunner.awaitingEnvelope.
		if p, ok := runner.(*ProposerRunner); !ok || !p.awaitingEnvelope() {
			return withCode(spectypes.NoRunningDutyErrorCode, ErrRunningDutySucceeded)
		}
	}

	// slotIsRelevant ensures the post-consensus message is even remotely relevant (eg. we might have already
	// moved on to another duty that's targeting the next slot but received a post-consensus message relevant
	// for the duty from the previous slot), this is a relaxed check that helps to filter out inappropriate
	// messages as soon as possible (so we can drop non-retryable messages ASAP), the exact slot validation
	// occurs below.
	slotIsRelevant := func(slot phase0.Slot) error {
		minSlot := b.State.CurrentDuty.DutySlot() - 1
		maxSlot := b.State.CurrentDuty.DutySlot()
		if psigMsgs.Slot < minSlot {
			// This message is targeting a slot that's already too far in the past to matter.
			return spectypes.WrapError(spectypes.PartialSigMessageInvalidSlotErrorCode, fmt.Errorf(
				"invalid partial sig slot: %d, want at least: %d",
				psigMsgs.Slot,
				minSlot,
			))
		}
		if psigMsgs.Slot > maxSlot {
			return NewRetryableError(withCode(spectypes.PartialSigMessageFutureSlotErrorCode, fmt.Errorf(
				"%w: message slot: %d, want at most: %d",
				ErrFuturePartialSigMsg,
				psigMsgs.Slot,
				maxSlot,
			)))
		}
		return nil
	}
	if err := slotIsRelevant(psigMsgs.Slot); err != nil {
		return err
	}

	if !b.HasStartedQBFTInstance() {
		return NewRetryableError(withCode(spectypes.NoRunningConsensusInstanceErrorCode, ErrInstanceNotFound))
	}

	// TODO https://github.com/ssvlabs/ssv-spec/issues/142 need to fix with this issue solution instead.
	decided, decidedValueBytes := b.State.RunningInstance.IsDecided()
	if !decided || len(b.State.DecidedValue) == 0 {
		return NewRetryableError(withCode(spectypes.NoDecidedValueErrorCode, ErrNoDecidedValue))
	}

	// Validate the post-consensus message differently depending on a message type.
	validateMsg := func() error {
		// Partials are validated against the running duty's slot rather than the decided value's own
		// Duty.Slot, so the check never trusts the value's contents (SIP #94 §4). The runner's
		// expectedPostConsensusRootsAndDomains decodes the value, rejecting a malformed one.
		if err := b.validatePartialSigMsg(psigMsgs, b.State.CurrentDuty.DutySlot()); err != nil {
			return err
		}

		if err := b.validateValidatorIndexInPartialSigMsg(psigMsgs); err != nil {
			return err
		}

		expected, err := runner.expectedPostConsensusRootsAndDomains(ctx)
		if err != nil {
			return err
		}

		return b.verifyExpectedPostConsensusRoots(ctx, runner, psigMsgs, expected)
	}
	if runner.GetRole() == spectypes.RoleCommittee {
		validateMsg = func() error {
			// Use b.State.CurrentDuty.DutySlot() since CurrentDuty never changes for CommitteeRunner
			// by design, hence there is no need to store slot number on decidedValue for CommitteeRunner.
			expectedSlot := b.State.CurrentDuty.DutySlot()

			// Parse-check the decided value against the slot's fork: a GloasBeaconVote (120B) on Gloas,
			// a PreGloasBeaconVote (112B) before. The two reject on length, so a wrong-fork value fails here.
			decidedValue := spectypes.Encoder(&ssvtypes.PreGloasBeaconVote{})
			if b.NetworkConfig.IsGloasAtSlot(expectedSlot) {
				decidedValue = &gloas.GloasBeaconVote{}
			}
			if err := decidedValue.Decode(decidedValueBytes); err != nil {
				return fmt.Errorf("failed to parse decided beacon vote: %w", err)
			}

			return b.validatePartialSigMsg(psigMsgs, expectedSlot)
		}
	}
	if runner.GetRole() == spectypes.RoleAggregatorCommittee {
		validateMsg = func() error {
			decidedValue := &spectypes.AggregatorCommitteeConsensusData{}
			if err := decidedValue.Decode(decidedValueBytes); err != nil {
				return fmt.Errorf("failed to parse decided value to AggregatorCommitteeConsensusData: %w", err)
			}

			// Use b.State.CurrentDuty.DutySlot() since CurrentDuty never changes for AggregatorCommitteeRunner
			// by design, hence there is no need to store slot number on decidedValue for AggregatorCommitteeRunner.
			expectedSlot := b.State.CurrentDuty.DutySlot()
			return b.validatePartialSigMsg(psigMsgs, expectedSlot)
		}
	}

	return validateMsg()
}

func (b *BaseRunner) validateDecidedConsensusData(valueCheckFn specqbft.ProposedValueCheckF, val spectypes.Encoder) error {
	byts, err := val.Encode()
	if err != nil {
		return fmt.Errorf("could not encode decided value: %w", err)
	}
	if err := valueCheckFn(byts); err != nil {
		return fmt.Errorf("decided value is invalid: %w", err)
	}

	return nil
}

func (b *BaseRunner) verifyExpectedRoot(
	ctx context.Context,
	runner Runner,
	psigMsgs *spectypes.PartialSignatureMessages,
	expectedRootObjs []spectypes.HashRoot,
	domain phase0.DomainType,
) error {
	if len(expectedRootObjs) != len(psigMsgs.Messages) {
		return spectypes.NewError(spectypes.WrongRootsCountErrorCode, "wrong expected roots count")
	}

	// convert expected roots to map and mark unique roots when verified
	sortedExpectedRoots, err := func(expectedRootObjs []spectypes.HashRoot) ([][32]byte, error) {
		epoch := b.NetworkConfig.EstimatedEpochAtSlot(b.State.CurrentDuty.DutySlot())
		d, err := runner.GetBeaconNode().DomainData(ctx, epoch, domain)
		if err != nil {
			return nil, fmt.Errorf("could not get pre consensus root domain: %w", err)
		}

		ret := make([][32]byte, 0, len(expectedRootObjs))
		for _, rootI := range expectedRootObjs {
			r, err := spectypes.ComputeETHSigningRoot(rootI, d)
			if err != nil {
				return nil, fmt.Errorf("could not compute ETH signing root: %w", err)
			}
			ret = append(ret, r)
		}

		sort.Slice(ret, func(i, j int) bool {
			return string(ret[i][:]) < string(ret[j][:])
		})
		return ret, nil
	}(expectedRootObjs)
	if err != nil {
		return err
	}

	sortedRoots := func(msgs spectypes.PartialSignatureMessages) [][32]byte {
		ret := make([][32]byte, 0, len(msgs.Messages))
		for _, msg := range msgs.Messages {
			ret = append(ret, msg.SigningRoot)
		}

		sort.Slice(ret, func(i, j int) bool {
			return string(ret[i][:]) < string(ret[j][:])
		})
		return ret
	}(*psigMsgs)

	// verify roots
	for i, r := range sortedRoots {
		if !bytes.Equal(sortedExpectedRoots[i][:], r[:]) {
			return spectypes.NewError(spectypes.WrongSigningRootErrorCode, "wrong signing root")
		}
	}
	return nil
}

// verifyExpectedPostConsensusRoots checks a post-consensus packet against the runner's expected roots, each
// under its own domain: every entry matches one of the expected signing roots, no expected root is matched
// twice, and every required root is present. An optional root — the Gloas proposer's §6 envelope root — may
// be missing, so the entry count may fall below the expected count; the upper bound is also §7's ≤2 rule
// for that packet.
func (b *BaseRunner) verifyExpectedPostConsensusRoots(
	ctx context.Context,
	runner Runner,
	psigMsgs *spectypes.PartialSignatureMessages,
	expected []PostConsensusRoot,
) error {
	if len(psigMsgs.Messages) > len(expected) {
		return spectypes.NewError(spectypes.WrongRootsCountErrorCode, "wrong expected roots count")
	}

	signingRoots, err := b.resolvePostConsensusSigningRoots(ctx, runner, expected)
	if err != nil {
		return err
	}

	// Match each entry to an expected root, covering each root at most once: an unexpected root, or a second
	// entry for a root already covered, rejects the packet.
	covered := make(map[[32]byte]struct{}, len(signingRoots))
	for _, msg := range psigMsgs.Messages {
		matched := false
		for _, sr := range signingRoots {
			if sr.SigningRoot != msg.SigningRoot {
				continue
			}
			if _, dup := covered[sr.SigningRoot]; dup {
				return spectypes.NewError(spectypes.WrongRootsCountErrorCode, "duplicate expected signing root")
			}
			covered[sr.SigningRoot] = struct{}{}
			matched = true
			break
		}
		if !matched {
			return spectypes.NewError(spectypes.WrongSigningRootErrorCode, "unexpected signing root")
		}
	}
	for _, sr := range signingRoots {
		if _, ok := covered[sr.SigningRoot]; !sr.Optional && !ok {
			return spectypes.NewError(spectypes.WrongRootsCountErrorCode, "missing required signing root")
		}
	}
	return nil
}

// expectedSigningRoot is an expected post-consensus root resolved to the signing root a packet entry
// carries for it.
type expectedSigningRoot struct {
	PostConsensusRoot
	SigningRoot [32]byte
}

// resolvePostConsensusSigningRoots computes each expected root's signing root under its own domain at the
// current duty's epoch.
func (b *BaseRunner) resolvePostConsensusSigningRoots(ctx context.Context, runner Runner, expected []PostConsensusRoot) ([]expectedSigningRoot, error) {
	epoch := b.NetworkConfig.EstimatedEpochAtSlot(b.State.CurrentDuty.DutySlot())
	resolved := make([]expectedSigningRoot, 0, len(expected))
	for _, e := range expected {
		domain, err := runner.GetBeaconNode().DomainData(ctx, epoch, e.Domain)
		if err != nil {
			return nil, fmt.Errorf("could not get post consensus root domain: %w", err)
		}
		signingRoot, err := spectypes.ComputeETHSigningRoot(e.Root, domain)
		if err != nil {
			return nil, fmt.Errorf("could not compute ETH signing root: %w", err)
		}
		resolved = append(resolved, expectedSigningRoot{PostConsensusRoot: e, SigningRoot: signingRoot})
	}
	return resolved, nil
}
