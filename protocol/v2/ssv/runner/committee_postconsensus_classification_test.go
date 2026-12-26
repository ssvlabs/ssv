package runner

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	protocoltesting "github.com/ssvlabs/ssv/protocol/v2/testing"
	"github.com/ssvlabs/ssv/protocol/v2/types/ssvtestingutils"
)

// faultyAttestationSubmitBeacon wraps the testing beacon node and forces attestation submission to
// fail, so we can exercise the terminal post-quorum "submit failed" path in
// CommitteeRunner.ProcessPostConsensus. All other beacon behavior is inherited unchanged via the
// embedded *BeaconNodeWrapped (method promotion).
type faultyAttestationSubmitBeacon struct {
	*protocoltesting.BeaconNodeWrapped
	submitErr error
}

func (b *faultyAttestationSubmitBeacon) SubmitAttestations(_ context.Context, _ []*spec.VersionedAttestation) error {
	return b.submitErr
}

// TestCommitteeRunnerProcessPostConsensus_MarksFailedOnSubmitError asserts that a beacon submit
// failure (a terminal post-quorum error) concludes the duty as failed — not left to surface as a
// false "stuck". This is the terminal branch of the terminal/recoverable split (batchErrs).
func TestCommitteeRunnerProcessPostConsensus_MarksFailedOnSubmitError(t *testing.T) {
	base := protocoltesting.NewTestingBeaconNodeWrapped().(*protocoltesting.BeaconNodeWrapped)
	submitErr := errors.New("beacon rejected attestations")
	faulty := &faultyAttestationSubmitBeacon{BeaconNodeWrapped: base, submitErr: submitErr}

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

func excludeValidatorsFromPostConsensusMsg(msg *spectypes.PartialSignatureMessages, excluded ...phase0.ValidatorIndex) *spectypes.PartialSignatureMessages {
	excludedSet := make(map[phase0.ValidatorIndex]struct{}, len(excluded))
	for _, idx := range excluded {
		excludedSet[idx] = struct{}{}
	}
	filtered := make([]*spectypes.PartialSignatureMessage, 0, len(msg.Messages))
	for _, m := range msg.Messages {
		if _, skip := excludedSet[m.ValidatorIndex]; !skip {
			filtered = append(filtered, m)
		}
	}
	return &spectypes.PartialSignatureMessages{
		Type:     msg.Type,
		Slot:     msg.Slot,
		Messages: filtered,
	}
}

func waitWatcherDone(t *testing.T, ctx context.Context, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatalf("watcher did not exit: %v", ctx.Err())
	}
}

func newObservedCommitteeEnv(t *testing.T, validatorIndices []int, guard CommitteeDutyGuard) (*committeeRunnerEnv, *observer.ObservedLogs, func()) {
	t.Helper()
	env := newCommitteeRunnerEnv(t, validatorIndices, guard, &doppelgangerStub{})
	core, logs := observer.New(zapcore.WarnLevel)
	env.logger = zap.New(core)

	deadlineCh := make(chan time.Time)
	env.runner.dutyOutcomeTimerF = func(time.Time) <-chan time.Time {
		return deadlineCh
	}
	var closeOnce sync.Once
	triggerDeadline := func() {
		closeOnce.Do(func() {
			close(deadlineCh)
		})
		waitWatcherDone(t, t.Context(), env.runner.dutyOutcomeDone)
	}

	return env, logs, triggerDeadline
}

func startAndDecideObservedCommitteeDuty(t *testing.T, ctx context.Context, env *committeeRunnerEnv, duty *spectypes.CommitteeDuty) {
	t.Helper()
	require.NoError(t, env.runner.StartNewDuty(ctx, env.logger, duty, env.sampleKey.Threshold))
	for _, msg := range ssvtestingutils.CommitteeInputForDuty(duty, duty.Slot, env.keySetMap, false) {
		require.NoError(t, env.runner.ProcessConsensus(ctx, env.logger, msg))
	}
}

func TestCommitteeRunner_Issue3303_PartialOutcomeAtDeadline(t *testing.T) {
	const partialSnippet = "committee duty partially completed before slot end"
	const stuckSnippet = "did not complete before slot end"

	t.Run("eight of nine validators submitted reports partial", func(t *testing.T) {
		vals := []int{1, 2, 3, 4, 5, 6, 7, 8, 9}
		env, logs, triggerDeadline := newObservedCommitteeEnv(t, vals, &committeeDutyGuardStub{})
		duty := ssvtestingutils.TestingCommitteeDuty(vals, nil, spec.DataVersionElectra)

		startAndDecideObservedCommitteeDuty(t, t.Context(), env, duty)

		for id := spectypes.OperatorID(1); id <= 2; id++ {
			msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
			require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg))
		}
		// Operator 3 omits validator 9, so validators 1..8 reach quorum and submit while 9 stays pending.
		msg3 := excludeValidatorsFromPostConsensusMsg(
			ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 3),
			9,
		)
		require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg3))

		require.False(t, env.runner.State.Succeeded)
		for _, v := range vals[:8] {
			require.True(t, env.runner.HasSubmitted(spectypes.BNRoleAttester, phase0.ValidatorIndex(v)))
		}
		require.False(t, env.runner.HasSubmitted(spectypes.BNRoleAttester, 9))

		triggerDeadline()

		require.Equal(t, 1, logs.FilterMessageSnippet(partialSnippet).Len(), "expected partial completion warning at deadline")
		require.Zero(t, logs.FilterMessageSnippet(stuckSnippet).Len(), "partial committee must not report stuck")
		require.False(t, env.runner.State.Succeeded, "partial duty must not set State.Succeeded")

		entry := logs.FilterMessageSnippet(partialSnippet).All()[0].ContextMap()
		require.Equal(t, uint64(8), entry["submitted_duties"])
		require.Equal(t, uint64(9), entry["expected_duties"])
		require.Equal(t, uint64(1), entry["missing_duties"])
	})

	t.Run("some submitted and multiple missing reports partial", func(t *testing.T) {
		vals := []int{1, 2, 3, 4, 5}
		env, logs, triggerDeadline := newObservedCommitteeEnv(t, vals, &committeeDutyGuardStub{})
		duty := ssvtestingutils.TestingCommitteeDuty(vals, nil, spec.DataVersionElectra)

		startAndDecideObservedCommitteeDuty(t, t.Context(), env, duty)

		for id := spectypes.OperatorID(1); id <= 2; id++ {
			msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
			require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg))
		}
		msg3 := excludeValidatorsFromPostConsensusMsg(
			ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 3),
			3, 4, 5,
		)
		require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg3))

		triggerDeadline()

		require.Equal(t, 1, logs.FilterMessageSnippet(partialSnippet).Len())
		entry := logs.FilterMessageSnippet(partialSnippet).All()[0].ContextMap()
		require.Equal(t, uint64(2), entry["submitted_duties"])
		require.Equal(t, uint64(5), entry["expected_duties"])
		require.Equal(t, uint64(3), entry["missing_duties"])
	})

	t.Run("all expected validator duties submitted concludes succeeded", func(t *testing.T) {
		vals := []int{1, 2, 3, 4, 5, 6, 7, 8, 9}
		env, logs, triggerDeadline := newObservedCommitteeEnv(t, vals, &committeeDutyGuardStub{})
		duty := ssvtestingutils.TestingCommitteeDuty(vals, nil, spec.DataVersionElectra)

		startAndDecideObservedCommitteeDuty(t, t.Context(), env, duty)

		for id := spectypes.OperatorID(1); id <= 3; id++ {
			msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
			require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg))
		}

		require.True(t, env.runner.State.Succeeded)
		waitWatcherDone(t, t.Context(), env.runner.dutyOutcomeDone)
		triggerDeadline()
		require.Zero(t, logs.Len(), "succeeded duty must not warn partial or stuck")
	})

	t.Run("zero submissions at deadline reports stuck", func(t *testing.T) {
		vals := []int{1, 2, 3}
		env, logs, triggerDeadline := newObservedCommitteeEnv(t, vals, &committeeDutyGuardStub{})
		duty := ssvtestingutils.TestingCommitteeDuty(vals, nil, spec.DataVersionElectra)

		startAndDecideObservedCommitteeDuty(t, t.Context(), env, duty)

		triggerDeadline()

		require.Equal(t, 1, logs.FilterMessageSnippet(stuckSnippet).Len(), "zero submissions must remain stuck")
		require.Zero(t, logs.FilterMessageSnippet(partialSnippet).Len())
	})

	t.Run("final submission immediately before deadline concludes succeeded not partial", func(t *testing.T) {
		vals := []int{1, 2, 3, 4, 5, 6, 7, 8, 9}
		env, logs, triggerDeadline := newObservedCommitteeEnv(t, vals, &committeeDutyGuardStub{})
		duty := ssvtestingutils.TestingCommitteeDuty(vals, nil, spec.DataVersionElectra)

		startAndDecideObservedCommitteeDuty(t, t.Context(), env, duty)

		for id := spectypes.OperatorID(1); id <= 2; id++ {
			msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
			require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg))
		}
		msg3 := excludeValidatorsFromPostConsensusMsg(
			ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 3),
			9,
		)
		require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg3))
		require.False(t, env.runner.State.Succeeded)

		// Operator 4 completes validator 9 before the deadline.
		msg4 := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 4)
		require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg4))
		require.True(t, env.runner.State.Succeeded)

		waitWatcherDone(t, t.Context(), env.runner.dutyOutcomeDone)
		triggerDeadline()
		require.Zero(t, logs.Len(), "completed recovery before deadline must conclude succeeded, not partial")
	})

	t.Run("context cancellation after partial progress produces no outcome", func(t *testing.T) {
		vals := []int{1, 2, 3, 4, 5, 6, 7, 8, 9}
		env, logs, triggerDeadline := newObservedCommitteeEnv(t, vals, &committeeDutyGuardStub{})
		duty := ssvtestingutils.TestingCommitteeDuty(vals, nil, spec.DataVersionElectra)

		ctx, cancel := context.WithCancel(context.Background())
		startAndDecideObservedCommitteeDuty(t, ctx, env, duty)

		for id := spectypes.OperatorID(1); id <= 2; id++ {
			msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
			require.NoError(t, env.runner.ProcessPostConsensus(ctx, env.logger, msg))
		}
		msg3 := excludeValidatorsFromPostConsensusMsg(
			ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 3),
			9,
		)
		require.NoError(t, env.runner.ProcessPostConsensus(ctx, env.logger, msg3))

		cancel()
		waitCtx, cancelWait := context.WithTimeout(t.Context(), time.Second)
		defer cancelWait()
		waitWatcherDone(t, waitCtx, env.runner.dutyOutcomeDone)
		triggerDeadline()
		require.Zero(t, logs.Len(), "canceled duty must not log partial or stuck")
	})

	t.Run("respects DutyGuard filtering and deduplicates RecordSubmission", func(t *testing.T) {
		vals := []int{1, 2, 3}
		guard := &committeeDutyGuardStub{}
		env, logs, triggerDeadline := newObservedCommitteeEnv(t, vals, guard)
		duty := ssvtestingutils.TestingCommitteeDuty(vals, nil, spec.DataVersionElectra)

		startAndDecideObservedCommitteeDuty(t, t.Context(), env, duty)

		// Invalidate validator 3 after consensus so expected duties drop from 3 to 2.
		guard.validErrs = map[string]error{
			guard.validKey(duty.ValidatorDuties[2].Type, spectypes.ValidatorPK(duty.ValidatorDuties[2].PubKey), duty.ValidatorDuties[2].DutySlot()): errors.New("invalidated"),
		}

		for id := spectypes.OperatorID(1); id <= 2; id++ {
			msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
			require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg))
		}
		msg3 := excludeValidatorsFromPostConsensusMsg(
			ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 3),
			2, 3,
		)
		require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg3))

		// Duplicate RecordSubmission for validator 1 must not increment submitted count again.
		env.runner.RecordSubmission(spectypes.BNRoleAttester, 1)

		triggerDeadline()

		require.Equal(t, 1, logs.FilterMessageSnippet(partialSnippet).Len())
		entry := logs.FilterMessageSnippet(partialSnippet).All()[0].ContextMap()
		require.Equal(t, uint64(1), entry["submitted_duties"])
		require.Equal(t, uint64(2), entry["expected_duties"])
		require.Equal(t, uint64(1), entry["missing_duties"])
	})

	t.Run("invalidating previously submitted duty keeps counts consistent across ProcessPostConsensus", func(t *testing.T) {
		vals := []int{1, 2, 3, 4}
		guard := &committeeDutyGuardStub{}
		env, logs, triggerDeadline := newObservedCommitteeEnv(t, vals, guard)
		duty := ssvtestingutils.TestingCommitteeDuty(vals, nil, spec.DataVersionElectra)

		startAndDecideObservedCommitteeDuty(t, t.Context(), env, duty)

		// First ProcessPostConsensus quorum submits validators 1 and 2 (3 and 4 remain pending).
		for id := spectypes.OperatorID(1); id <= 2; id++ {
			msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
			require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg))
		}
		msg3 := excludeValidatorsFromPostConsensusMsg(
			ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 3),
			3, 4,
		)
		require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg3))
		require.True(t, env.runner.HasSubmitted(spectypes.BNRoleAttester, 1))
		require.True(t, env.runner.HasSubmitted(spectypes.BNRoleAttester, 2))

		// Invalidate previously submitted validator 1 before validator 3 reaches quorum.
		guard.validErrs = map[string]error{
			guard.validKey(duty.ValidatorDuties[0].Type, spectypes.ValidatorPK(duty.ValidatorDuties[0].PubKey), duty.ValidatorDuties[0].DutySlot()): errors.New("invalidated"),
		}

		// Operator 4 completes validator 3; validator 4 remains unsubmitted.
		msg4 := excludeValidatorsFromPostConsensusMsg(
			ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 4),
			4,
		)
		require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg4))
		// Operator 3 also sends validator 3 so 3 reaches quorum (ops 1, 2, 3/4).
		msg3Val3 := excludeValidatorsFromPostConsensusMsg(
			ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 3),
			1, 2, 4,
		)
		require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg3Val3))
		require.True(t, env.runner.HasSubmitted(spectypes.BNRoleAttester, 3))
		require.False(t, env.runner.HasSubmitted(spectypes.BNRoleAttester, 4))
		require.False(t, env.runner.State.Succeeded)

		// Expected set is {2, 3, 4} (len 3); submitted within expected is {2, 3} (len 2).
		triggerDeadline()

		require.Equal(t, 1, logs.FilterMessageSnippet(partialSnippet).Len(), "expected partial completion warning, not stuck")
		require.Zero(t, logs.FilterMessageSnippet(stuckSnippet).Len())
		entry := logs.FilterMessageSnippet(partialSnippet).All()[0].ContextMap()
		require.Equal(t, uint64(2), entry["submitted_duties"])
		require.Equal(t, uint64(3), entry["expected_duties"])
		require.Equal(t, uint64(1), entry["missing_duties"])
	})

	t.Run("invalidating all duties on second pass clears expected set", func(t *testing.T) {
		vals := []int{1, 2}
		guard := &committeeDutyGuardStub{}
		env, logs, triggerDeadline := newObservedCommitteeEnv(t, vals, guard)
		duty := ssvtestingutils.TestingCommitteeDuty(vals, nil, spec.DataVersionElectra)

		startAndDecideObservedCommitteeDuty(t, t.Context(), env, duty)

		// First pass: validator 1 submits, validator 2 stays pending; expected = {1, 2}.
		for id := spectypes.OperatorID(1); id <= 2; id++ {
			msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
			require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg))
		}
		msg3 := excludeValidatorsFromPostConsensusMsg(
			ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 3),
			2,
		)
		require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg3))

		submitted, expected := env.runner.dutyProgress.counts()
		require.Equal(t, uint64(1), submitted)
		require.Equal(t, uint64(2), expected)

		// Second pass: DutyGuard invalidates both duties, returning ErrNoValidDutiesToExecute.
		invalidateDutiesInGuard(guard, duty)
		msg4 := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 4)
		err := env.runner.ProcessPostConsensus(context.Background(), env.logger, msg4)
		require.ErrorIs(t, err, ErrNoValidDutiesToExecute)

		// Expected set must be cleared to 0 and stale submitted identity 1 must not be counted.
		submitted, expected = env.runner.dutyProgress.counts()
		require.Zero(t, submitted)
		require.Zero(t, expected)

		waitWatcherDone(t, t.Context(), env.runner.dutyOutcomeDone)
		triggerDeadline()
		require.Zero(t, logs.FilterMessageSnippet(partialSnippet).Len(), "not_required duty must not warn partial")
		require.Zero(t, logs.FilterMessageSnippet(stuckSnippet).Len(), "not_required duty must not warn stuck")
	})
}
