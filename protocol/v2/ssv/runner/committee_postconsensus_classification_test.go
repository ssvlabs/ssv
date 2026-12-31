package runner

import (
	"bytes"
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/altair"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	protocoltesting "github.com/ssvlabs/ssv/protocol/v2/testing"
	"github.com/ssvlabs/ssv/protocol/v2/types/ssvtestingutils"
)

// faultySubmitBeacon wraps the testing beacon node, failing the submits that have an error set here.
type faultySubmitBeacon struct {
	*protocoltesting.BeaconNodeWrapped
	attestationsErr error
	syncMessagesErr error
}

func (b *faultySubmitBeacon) SubmitAttestations(ctx context.Context, attestations []*spec.VersionedAttestation) error {
	if b.attestationsErr != nil {
		return b.attestationsErr
	}
	return b.BeaconNodeWrapped.SubmitAttestations(ctx, attestations)
}

func (b *faultySubmitBeacon) SubmitSyncMessages(ctx context.Context, msgs []*altair.SyncCommitteeMessage) error {
	if b.syncMessagesErr != nil {
		return b.syncMessagesErr
	}
	return b.BeaconNodeWrapped.SubmitSyncMessages(ctx, msgs)
}

// TestCommitteeRunnerProcessPostConsensus_MarksFailedOnSubmitError asserts that a beacon submit
// failure (a terminal post-quorum error) concludes the duty as failed — not left to surface as a
// false "stuck". This is the terminal branch of the terminal/recoverable split (batchErrs).
func TestCommitteeRunnerProcessPostConsensus_MarksFailedOnSubmitError(t *testing.T) {
	base := protocoltesting.NewTestingBeaconNodeWrapped().(*protocoltesting.BeaconNodeWrapped)
	submitErr := errors.New("beacon rejected attestations")
	faulty := &faultySubmitBeacon{BeaconNodeWrapped: base, attestationsErr: submitErr}

	env := newCommitteeRunnerEnvWithBeacon(t, []int{1}, faulty)
	duty := ssvtestingutils.TestingCommitteeDuty([]int{1}, nil, spec.DataVersionElectra)

	concluded, err := env.startAndDecideCommitteeDuty(t, duty)
	require.NoError(t, err)

	var postConsensusErr error
	for id := spectypes.OperatorID(1); id <= 3; id++ {
		msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
		if err := env.runner.ProcessPostConsensus(context.Background(), env.logger, msg); err != nil {
			postConsensusErr = err
		}
	}

	require.ErrorIs(t, postConsensusErr, submitErr, "submit failure should surface from ProcessPostConsensus")

	select {
	case c := <-concluded:
		require.Equal(t, dutyOutcomeFailed, c.outcome, "a terminal submit failure must be classified failed")
		require.ErrorIs(t, c.reason, submitErr)
	default:
		t.Fatal("expected a failed duty conclusion, got none")
	}
	require.False(t, env.runner.State.Succeeded, "a failed duty must not be marked succeeded")
}

// TestCommitteeRunnerProcessPostConsensus_SubmitFailureKeepsOtherPart is the regression test for #3210: when the
// attestations or the sync-committee messages fail to submit, the other part is still submitted, and the duty
// concludes failed with the error of each failed part.
func TestCommitteeRunnerProcessPostConsensus_SubmitFailureKeepsOtherPart(t *testing.T) {
	attestationsErr := errors.New("beacon rejected attestations")
	syncMessagesErr := errors.New("beacon rejected sync committee messages")

	for name, tc := range map[string]struct {
		attestationsErr, syncMessagesErr error
		wantBroadcasts                   int
	}{
		"attestations fail":            {attestationsErr: attestationsErr, wantBroadcasts: 2},
		"sync committee messages fail": {syncMessagesErr: syncMessagesErr, wantBroadcasts: 1},
		"both fail":                    {attestationsErr: attestationsErr, syncMessagesErr: syncMessagesErr},
	} {
		t.Run(name, func(t *testing.T) {
			base := protocoltesting.NewTestingBeaconNodeWrapped().(*protocoltesting.BeaconNodeWrapped)
			env := newCommitteeRunnerEnvWithBeacon(t, []int{1, 2}, &faultySubmitBeacon{
				BeaconNodeWrapped: base,
				attestationsErr:   tc.attestationsErr,
				syncMessagesErr:   tc.syncMessagesErr,
			})
			// Validator 1 has both duties, validator 2 only the sync-committee one.
			duty := ssvtestingutils.TestingCommitteeDuty([]int{1}, []int{1, 2}, spec.DataVersionElectra)

			concluded, err := env.startAndDecideCommitteeDuty(t, duty)
			require.NoError(t, err)

			var postConsensusErr error
			for id := spectypes.OperatorID(1); id <= 3; id++ {
				msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
				if err := env.runner.ProcessPostConsensus(context.Background(), env.logger, msg); err != nil {
					postConsensusErr = err
				}
			}

			require.Len(t, base.GetBroadcastedRoots(), tc.wantBroadcasts)
			require.Equal(t, tc.attestationsErr == nil, env.runner.HasSubmitted(spectypes.BNRoleAttester, 1))
			require.Equal(t, tc.syncMessagesErr == nil, env.runner.HasSubmitted(spectypes.BNRoleSyncCommittee, 1))
			require.Equal(t, tc.syncMessagesErr == nil, env.runner.HasSubmitted(spectypes.BNRoleSyncCommittee, 2))

			var conclusion dutyConclusion
			select {
			case conclusion = <-concluded:
			default:
				t.Fatal("expected a failed duty conclusion, got none")
			}
			require.Equal(t, dutyOutcomeFailed, conclusion.outcome, "a terminal submit failure must be classified failed")
			for _, wantErr := range []error{tc.attestationsErr, tc.syncMessagesErr} {
				if wantErr != nil {
					require.ErrorIs(t, postConsensusErr, wantErr)
					require.ErrorIs(t, conclusion.reason, wantErr)
				}
			}
			require.False(t, env.runner.State.Succeeded, "a failed duty must not be marked succeeded")
		})
	}
}

// TestCommitteeRunnerProcessPostConsensus_SubmitFailureWinsOverRecoverable asserts that a failed submit concludes
// the duty failed even when another root's reconstruct failure is recoverable, which alone would leave the duty
// open. That root is still submitted once it is back at quorum.
func TestCommitteeRunnerProcessPostConsensus_SubmitFailureWinsOverRecoverable(t *testing.T) {
	base := protocoltesting.NewTestingBeaconNodeWrapped().(*protocoltesting.BeaconNodeWrapped)
	submitErr := errors.New("beacon rejected attestations")
	env := newCommitteeRunnerEnvWithBeacon(t, []int{1, 2}, &faultySubmitBeacon{BeaconNodeWrapped: base, attestationsErr: submitErr})
	duty := ssvtestingutils.TestingCommitteeDuty([]int{1}, []int{2}, spec.DataVersionElectra)

	concluded, err := env.startAndDecideCommitteeDuty(t, duty)
	require.NoError(t, err)

	for id := spectypes.OperatorID(1); id <= 2; id++ {
		msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
		require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg))
	}

	// Signer 3 brings both roots to quorum, but with a bad share for validator 2's sync-committee message.
	msg3 := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 3)
	for _, m := range msg3.Messages {
		if m.ValidatorIndex == 2 {
			m.PartialSignature = bytes.Repeat([]byte{0xEE}, len(m.PartialSignature))
		}
	}
	err = env.runner.ProcessPostConsensus(context.Background(), env.logger, msg3)
	require.ErrorIs(t, err, submitErr)
	require.False(t, isRecoverableReconstructError(err))
	requireConcluded(t, concluded, dutyOutcomeFailed)
	require.Empty(t, base.GetBroadcastedRoots())

	// Signer 4's share brings the sync-committee message back to quorum.
	msg4 := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 4)
	require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg4))
	require.True(t, env.runner.HasSubmitted(spectypes.BNRoleSyncCommittee, 2))
	require.Len(t, base.GetBroadcastedRoots(), 1)
}

// TestCommitteeRunnerProcessPostConsensus_RecoverableInvalidSigsThenSucceeds is the regression test
// for the mis-classification fix: a quorum that contains one non-deserializable partial signature
// must NOT conclude the duty failed (the offending sig is dropped by the fallback, so the root can
// re-cross quorum), and a subsequent valid partial signature that re-crosses quorum must let the duty
// conclude succeeded. This pins both the recoverable classification and the defer exclusion in a
// single flow.
func TestCommitteeRunnerProcessPostConsensus_RecoverableInvalidSigsThenSucceeds(t *testing.T) {
	env := newCommitteeRunnerEnv(t, []int{1}, &committeeDutyGuardStub{}, &doppelgangerStub{})
	duty := ssvtestingutils.TestingCommitteeDuty([]int{1}, nil, spec.DataVersionElectra)

	concluded, err := env.startAndDecideCommitteeDuty(t, duty)
	require.NoError(t, err)

	// Signers 1 and 2 send valid post-consensus partial sigs; signer 3 sends a non-deserializable one.
	// Post-consensus validation only checks message structure (not the beacon sig), so all three enter
	// the container and cross quorum optimistically — then ReconstructBeaconSig fails on the garbage
	// sig, FallBackAndVerifyEachSignature drops only signer 3, and the root falls back below quorum.
	msg1 := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 1)
	require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg1))

	msg2 := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 2)
	require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg2))

	badMsg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 3)
	for _, m := range badMsg.Messages {
		m.PartialSignature = bytes.Repeat([]byte{0xEE}, len(m.PartialSignature))
	}
	recoverableErr := env.runner.ProcessPostConsensus(context.Background(), env.logger, badMsg)
	require.Error(t, recoverableErr, "a quorum with invalid signatures should surface an error")

	// The recoverable case must NOT conclude the duty: nothing has been sent on the conclusion channel.
	require.Empty(t, concluded, "a recoverable invalid-sigs error must NOT conclude the duty failed")
	require.False(t, env.runner.State.Succeeded)
	require.Empty(t, env.beacon.GetBroadcastedRoots(), "nothing should have been submitted yet")

	// A subsequent valid partial signature from signer 4 re-crosses quorum with three good sigs
	// (1, 2, 4) → reconstruction succeeds → the duty submits and concludes succeeded.
	msg4 := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 4)
	require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg4))

	require.True(t, env.runner.State.Succeeded, "a valid quorum after recovery must conclude succeeded")
	require.Len(t, env.beacon.GetBroadcastedRoots(), 1)

	select {
	case c := <-concluded:
		require.Equal(t, dutyOutcomeSucceeded, c.outcome, "recovery must conclude the duty succeeded, not failed")
	default:
		t.Fatal("expected a succeeded duty conclusion after recovery, got none")
	}
}

// A reconstruction that fails with no bad share to drop can't be fixed by more shares, so it concludes the duty
// failed with the reason, rather than leaving it to surface as stuck at the slot's end.
func TestCommitteeRunnerProcessPostConsensus_MarksFailedWhenNoShareToDrop(t *testing.T) {
	env := newCommitteeRunnerEnv(t, []int{1}, &committeeDutyGuardStub{}, &doppelgangerStub{})
	duty := ssvtestingutils.TestingCommitteeDuty([]int{1}, nil, spec.DataVersionElectra)

	concluded, err := env.startAndDecideCommitteeDuty(t, duty)
	require.NoError(t, err)
	env.runner.Share[1] = withUnrelatedValidatorKey(env.runner.Share[1])

	var postConsensusErr error
	for id := spectypes.OperatorID(1); id <= 3; id++ {
		msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
		if err := env.runner.ProcessPostConsensus(context.Background(), env.logger, msg); err != nil {
			postConsensusErr = err
		}
	}

	require.ErrorContains(t, postConsensusErr, "invalid signatures")
	require.False(t, isRecoverableReconstructError(postConsensusErr))
	requireConcluded(t, concluded, dutyOutcomeFailed)
	require.Empty(t, env.beacon.GetBroadcastedRoots())
}

// Validators that share a root can reach its quorum at different times. Once the later one gets there, the
// earlier one, already submitted, must not be reconstructed and submitted again.
func TestCommitteeRunnerProcessPostConsensus_SkipsSubmittedValidators(t *testing.T) {
	doppelganger := &doppelgangerStub{}
	env := newCommitteeRunnerEnv(t, []int{1, 2}, &committeeDutyGuardStub{}, doppelganger)
	duty := ssvtestingutils.TestingCommitteeDuty([]int{1, 2}, nil, spec.DataVersionElectra)

	_, err := env.startAndDecideCommitteeDuty(t, duty)
	require.NoError(t, err)

	// Signer 3's partial signature for validator 2 is corrupted: validator 1 is submitted, while validator 2
	// drops back below quorum.
	for id := spectypes.OperatorID(1); id <= 3; id++ {
		msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
		if id == 3 {
			for _, m := range msg.Messages {
				if m.ValidatorIndex == 2 {
					m.PartialSignature = bytes.Repeat([]byte{0xEE}, len(m.PartialSignature))
				}
			}
		}
		err = env.runner.ProcessPostConsensus(context.Background(), env.logger, msg)
	}
	require.True(t, isRecoverableReconstructError(err))
	require.Equal(t, []phase0.ValidatorIndex{1}, doppelganger.reports)

	// Signer 4 brings validator 2 back to quorum.
	msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 4)
	require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg))
	require.Equal(t, []phase0.ValidatorIndex{1, 2}, doppelganger.reports)
	require.Len(t, env.beacon.GetBroadcastedRoots(), 2)
	require.True(t, env.runner.State.Succeeded)
}

// A failed reconstruction also verifies the validator's partial signatures for the roots still ahead, so a bad
// signer costs one failed reconstruction rather than one per root.
func TestCommitteeRunnerProcessPostConsensus_VerifiesRootsAheadOnFailure(t *testing.T) {
	env := newCommitteeRunnerEnv(t, []int{1}, &committeeDutyGuardStub{}, &doppelgangerStub{})
	// Validator 1 has an attester and a sync committee duty, hence two roots.
	duty := ssvtestingutils.TestingCommitteeDuty([]int{1}, []int{1}, spec.DataVersionElectra)

	_, err := env.startAndDecideCommitteeDuty(t, duty)
	require.NoError(t, err)

	core, logs := observer.New(zapcore.ErrorLevel)
	for id := spectypes.OperatorID(1); id <= 3; id++ {
		msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
		if id == 3 {
			for _, m := range msg.Messages {
				m.PartialSignature = bytes.Repeat([]byte{0xEE}, len(m.PartialSignature))
			}
		}
		err = env.runner.ProcessPostConsensus(context.Background(), zap.New(core), msg)
	}

	require.True(t, isRecoverableReconstructError(err))
	require.Len(t, logs.FilterMessage("got post-consensus quorum but it has invalid signatures").All(), 1)
}

// invalidateDutiesInGuard marks every validator duty of the committee duty invalid in the guard
// stub, so expectedPostConsensusRootsAndBeaconObjects (and the ProcessConsensus signing loop) skips
// them all.
func invalidateDutiesInGuard(guard *committeeDutyGuardStub, duty *spectypes.CommitteeDuty) {
	guard.validErrs = make(map[string]error)
	for _, vd := range duty.ValidatorDuties {
		key := guard.validKey(vd.Type, spectypes.ValidatorPK(vd.PubKey), vd.DutySlot())
		guard.validErrs[key] = errors.New("duty no longer valid")
	}
}

// TestCommitteeRunnerProcessPostConsensus_MarksNotRequiredOnNoBeaconObjects is the regression test
// for #2903: a post-consensus quorum where this operator ends up with no beacon objects to submit
// (e.g. divergent validator sets across the committee's operators — modeled here by invalidating
// the duties in the guard after consensus) is a benign terminal. It must conclude not_required —
// not failed (the previous behavior, surfacing as a spurious "⚠️ duty failed") and not a silent
// stall — while still surfacing the sentinel for the queue's terminal-drop handling.
func TestCommitteeRunnerProcessPostConsensus_MarksNotRequiredOnNoBeaconObjects(t *testing.T) {
	guard := &committeeDutyGuardStub{}
	env := newCommitteeRunnerEnv(t, []int{1}, guard, &doppelgangerStub{})
	duty := ssvtestingutils.TestingCommitteeDuty([]int{1}, nil, spec.DataVersionElectra)

	concluded, err := env.startAndDecideCommitteeDuty(t, duty)
	require.NoError(t, err)

	invalidateDutiesInGuard(guard, duty)

	var postConsensusErr error
	for id := spectypes.OperatorID(1); id <= 3; id++ {
		msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
		if err := env.runner.ProcessPostConsensus(context.Background(), env.logger, msg); err != nil {
			postConsensusErr = err
		}
	}

	require.ErrorIs(t, postConsensusErr, ErrNoValidDutiesToExecute, "the benign sentinel must surface to the queue")

	select {
	case c := <-concluded:
		require.Equal(t, dutyOutcomeNotRequired, c.outcome, "no beacon objects to submit must conclude not_required, not failed")
		require.NoError(t, c.reason)
	default:
		t.Fatal("expected a not_required duty conclusion, got none")
	}
	require.True(t, env.runner.State.Succeeded, "not_required is a correct completion")
	require.Empty(t, env.beacon.GetBroadcastedRoots(), "nothing should have been submitted")
}

// faultyDomainDataBeacon wraps the testing beacon node with a switchable DomainData failure, so a
// test can let consensus-phase signing succeed and then fail every post-consensus beacon-object
// construction. All other behavior is inherited via the embedded *BeaconNodeWrapped.
type faultyDomainDataBeacon struct {
	*protocoltesting.BeaconNodeWrapped
	domainErr error
	fail      atomic.Bool
}

func (b *faultyDomainDataBeacon) DomainData(ctx context.Context, epoch phase0.Epoch, domain phase0.DomainType) (phase0.Domain, error) {
	if b.fail.Load() {
		return phase0.Domain{}, b.domainErr
	}
	return b.BeaconNodeWrapped.DomainData(ctx, epoch, domain)
}

// TestCommitteeRunnerProcessPostConsensus_MarksFailedOnAllConstructionFailures guards the boundary of
// the not_required classification: an empty beacon-objects map caused by every per-validator
// construction failing (modeled by DomainData failing after consensus) is a MISSED submission, not a
// benign no-op — expectedPostConsensusRootsAndBeaconObjects must surface the error so the duty
// concludes failed instead of not_required.
func TestCommitteeRunnerProcessPostConsensus_MarksFailedOnAllConstructionFailures(t *testing.T) {
	base := protocoltesting.NewTestingBeaconNodeWrapped().(*protocoltesting.BeaconNodeWrapped)
	domainErr := errors.New("domain data unavailable")
	faulty := &faultyDomainDataBeacon{BeaconNodeWrapped: base, domainErr: domainErr}

	env := newCommitteeRunnerEnvWithBeacon(t, []int{1}, faulty)
	duty := ssvtestingutils.TestingCommitteeDuty([]int{1}, nil, spec.DataVersionElectra)

	concluded, err := env.startAndDecideCommitteeDuty(t, duty)
	require.NoError(t, err)

	// Consensus-phase signing has already fetched domain data successfully; from here on every
	// post-consensus object construction fails, emptying the beacon-objects map for a duty this
	// operator WAS supposed to submit.
	faulty.fail.Store(true)

	var postConsensusErr error
	for id := spectypes.OperatorID(1); id <= 3; id++ {
		msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
		if err := env.runner.ProcessPostConsensus(context.Background(), env.logger, msg); err != nil {
			postConsensusErr = err
		}
	}

	require.ErrorIs(t, postConsensusErr, domainErr, "the construction failure must surface, not be swallowed into an empty map")
	require.NotErrorIs(t, postConsensusErr, ErrNoValidDutiesToExecute, "an all-construction-failure empty map must not be classified as the benign sentinel")

	select {
	case c := <-concluded:
		require.Equal(t, dutyOutcomeFailed, c.outcome, "a missed submission must conclude failed, not not_required")
		require.ErrorIs(t, c.reason, domainErr)
	default:
		t.Fatal("expected a failed duty conclusion, got none")
	}
	require.False(t, env.runner.State.Succeeded, "a missed submission must not be marked succeeded")
}

// An error after the instance decides — here this operator's attestation can't be signed — leaves the duty open
// with the failure noted. The other operators' partials still reach quorum on the decided value, so this operator
// submits the attestation and the duty succeeds.
func TestCommitteeRunnerProcessConsensus_NotesFailureAfterDecision(t *testing.T) {
	base := protocoltesting.NewTestingBeaconNodeWrapped().(*protocoltesting.BeaconNodeWrapped)
	env := newCommitteeRunnerEnvWithBeacon(t, []int{1}, base)
	env.runner.signer = failingDomainSigner{BeaconSigner: env.runner.signer, domain: spectypes.DomainAttester}
	duty := ssvtestingutils.TestingCommitteeDuty([]int{1}, nil, spec.DataVersionElectra)

	concluded, err := env.startAndDecideCommitteeDuty(t, duty)
	require.ErrorContains(t, err, "signing failed")
	requireNotedFailure(t, env.runner.BaseRunner, concluded, "signing failed")

	for id := spectypes.OperatorID(2); id <= 4; id++ {
		msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
		require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg))
	}
	requireConcluded(t, concluded, dutyOutcomeSucceeded)
	require.Len(t, base.GetBroadcastedRoots(), 1, "the attestation is submitted")
}

// TestCommitteeRunnerProcessConsensus_MarksNotRequiredOnNoValidDuties covers the consensus-phase
// sibling of the #2903 sentinel: a committee that decides while this operator has zero valid duties
// to sign (all invalidated in the guard before consensus) previously concluded via no marker at
// all, surfacing as a false "stuck". It must conclude not_required and surface the sentinel.
func TestCommitteeRunnerProcessConsensus_MarksNotRequiredOnNoValidDuties(t *testing.T) {
	guard := &committeeDutyGuardStub{}
	env := newCommitteeRunnerEnv(t, []int{1}, guard, &doppelgangerStub{})
	duty := ssvtestingutils.TestingCommitteeDuty([]int{1}, nil, spec.DataVersionElectra)

	ctx := t.Context()
	require.NoError(t, env.runner.StartNewDuty(ctx, env.logger, duty, env.sampleKey.Threshold))
	concluded := observeDutyConclusion(env.runner.BaseRunner)

	invalidateDutiesInGuard(guard, duty)

	var consensusErr error
	for _, msg := range ssvtestingutils.CommitteeInputForDuty(duty, duty.Slot, env.keySetMap, false) {
		if err := env.runner.ProcessConsensus(ctx, env.logger, msg); err != nil {
			consensusErr = err
		}
	}

	require.ErrorIs(t, consensusErr, ErrNoValidDutiesToExecute, "the benign sentinel must surface to the queue")

	select {
	case c := <-concluded:
		require.Equal(t, dutyOutcomeNotRequired, c.outcome, "deciding with zero valid duties must conclude not_required")
		require.NoError(t, c.reason)
	default:
		t.Fatal("expected a not_required duty conclusion, got none")
	}
	require.True(t, env.runner.State.Succeeded, "not_required is a correct completion")
}

// TestCommitteeRunnerProcessConsensus_DoneContextDoesNotConcludeNotRequired guards the consensus-phase
// zero-duties branch against a done context, which also reaches it with zero counts (the workers bail out
// before counting). An abandoned duty must not be recorded as a not_required completion: a cancellation
// (shutdown) leaves no outcome at all, and an expired duty deadline is noted as the failure for the watcher
// to report.
func TestCommitteeRunnerProcessConsensus_DoneContextDoesNotConcludeNotRequired(t *testing.T) {
	// decideUnder starts a duty and feeds it the messages that decide it under ctx, returning the runner, the
	// conclusion channel and the last error ProcessConsensus returned.
	decideUnder := func(t *testing.T, ctx context.Context) (*BaseRunner, chan dutyConclusion, error) {
		t.Helper()
		env := newCommitteeRunnerEnv(t, []int{1}, &committeeDutyGuardStub{}, &doppelgangerStub{})
		duty := ssvtestingutils.TestingCommitteeDuty([]int{1}, nil, spec.DataVersionElectra)
		require.NoError(t, env.runner.StartNewDuty(t.Context(), env.logger, duty, env.sampleKey.Threshold))
		concluded := observeDutyConclusion(env.runner.BaseRunner)

		var consensusErr error
		for _, msg := range ssvtestingutils.CommitteeInputForDuty(duty, duty.Slot, env.keySetMap, false) {
			if err := env.runner.ProcessConsensus(ctx, env.logger, msg); err != nil {
				consensusErr = err
			}
		}
		require.False(t, env.runner.State.Succeeded, "an abandoned duty is not a completion")
		return env.runner.BaseRunner, concluded, consensusErr
	}

	t.Run("canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		b, concluded, err := decideUnder(t, ctx)
		require.ErrorIs(t, err, context.Canceled, "shutdown must surface the cancellation, not the benign sentinel")
		require.Empty(t, concluded, "an abandoned duty must not conclude any outcome")
		require.Empty(t, b.dutyFailureNoted, "nor note a failure")
	})

	t.Run("deadline exceeded", func(t *testing.T) {
		ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer cancel()

		b, concluded, err := decideUnder(t, ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		requireNotedFailure(t, b, concluded, context.DeadlineExceeded.Error())
	})
}

// doneContextCases are contexts already done when the quorum-reaching post-consensus message arrives. A
// cancellation (shutdown) must leave the duty unconcluded, as markDutyFailed drops context.Canceled; a passed
// deadline concludes it failed.
func doneContextCases(t *testing.T) []struct {
	name        string
	ctx         context.Context
	wantErr     error
	wantOutcome dutyOutcome // empty: the duty stays unconcluded
} {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now())
	t.Cleanup(cancelExpired)

	return []struct {
		name        string
		ctx         context.Context
		wantErr     error
		wantOutcome dutyOutcome
	}{
		{name: "canceled", ctx: canceled, wantErr: context.Canceled},
		{name: "deadline exceeded", ctx: expired, wantErr: context.DeadlineExceeded, wantOutcome: dutyOutcomeFailed},
	}
}

// A done context stops ProcessPostConsensus once a root's signatures are reconstructed, before anything is
// submitted.
func TestCommitteeRunnerProcessPostConsensus_DoneContext(t *testing.T) {
	for _, tt := range doneContextCases(t) {
		t.Run(tt.name, func(t *testing.T) {
			env := newCommitteeRunnerEnv(t, []int{1}, &committeeDutyGuardStub{}, &doppelgangerStub{})
			duty := ssvtestingutils.TestingCommitteeDuty([]int{1}, nil, spec.DataVersionElectra)

			concluded, err := env.startAndDecideCommitteeDuty(t, duty)
			require.NoError(t, err)
			for id := spectypes.OperatorID(1); id <= 2; id++ {
				msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
				require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg))
			}

			msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 3)
			err = env.runner.ProcessPostConsensus(tt.ctx, env.logger, msg)

			require.ErrorIs(t, err, tt.wantErr)
			require.Empty(t, env.beacon.GetBroadcastedRoots(), "nothing may be submitted once the context is done")
			require.False(t, env.runner.State.Succeeded)
			if tt.wantOutcome == "" {
				require.Empty(t, concluded, "a canceled duty must not be concluded")
			} else {
				requireConcluded(t, concluded, tt.wantOutcome)
			}
		})
	}
}
