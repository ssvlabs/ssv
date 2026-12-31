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

func TestCommitteeRunner_Issue3303_DutyProgress(t *testing.T) {
	t.Run("eight of nine validators submitted tracks partial progress", func(t *testing.T) {
		vals := []int{1, 2, 3, 4, 5, 6, 7, 8, 9}
		env := newCommitteeRunnerEnv(t, vals, &committeeDutyGuardStub{}, &doppelgangerStub{})
		duty := ssvtestingutils.TestingCommitteeDuty(vals, nil, spec.DataVersionElectra)

		concluded, err := env.startAndDecideCommitteeDuty(t, duty)
		require.NoError(t, err)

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
		require.Empty(t, concluded, "partial progress must not conclude early")
		for _, v := range vals[:8] {
			require.True(t, env.runner.HasSubmitted(spectypes.BNRoleAttester, phase0.ValidatorIndex(v)))
		}
		require.False(t, env.runner.HasSubmitted(spectypes.BNRoleAttester, 9))

		submitted, expected, missing, truncated := env.runner.dutyProgress.snapshot()
		require.Equal(t, uint64(8), submitted)
		require.Equal(t, uint64(9), expected)
		require.Equal(t, []missingValidator{{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 9, OwnValidator: true}}, missing)
		require.False(t, truncated)
	})

	t.Run("some submitted and multiple missing tracks partial progress", func(t *testing.T) {
		vals := []int{1, 2, 3, 4, 5}
		env := newCommitteeRunnerEnv(t, vals, &committeeDutyGuardStub{}, &doppelgangerStub{})
		duty := ssvtestingutils.TestingCommitteeDuty(vals, nil, spec.DataVersionElectra)

		concluded, err := env.startAndDecideCommitteeDuty(t, duty)
		require.NoError(t, err)

		for id := spectypes.OperatorID(1); id <= 2; id++ {
			msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
			require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg))
		}
		msg3 := excludeValidatorsFromPostConsensusMsg(
			ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 3),
			3, 4, 5,
		)
		require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg3))

		require.False(t, env.runner.State.Succeeded)
		require.Empty(t, concluded)
		submitted, expected, missing, truncated := env.runner.dutyProgress.snapshot()
		require.Equal(t, uint64(2), submitted)
		require.Equal(t, uint64(5), expected)
		require.Equal(t, []missingValidator{
			{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 3, OwnValidator: true},
			{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 4, OwnValidator: true},
			{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 5, OwnValidator: true},
		}, missing)
		require.False(t, truncated)
	})

	t.Run("all expected validator duties submitted concludes succeeded", func(t *testing.T) {
		vals := []int{1, 2, 3, 4, 5, 6, 7, 8, 9}
		env := newCommitteeRunnerEnv(t, vals, &committeeDutyGuardStub{}, &doppelgangerStub{})
		duty := ssvtestingutils.TestingCommitteeDuty(vals, nil, spec.DataVersionElectra)

		concluded, err := env.startAndDecideCommitteeDuty(t, duty)
		require.NoError(t, err)

		for id := spectypes.OperatorID(1); id <= 3; id++ {
			msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
			require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg))
		}

		require.True(t, env.runner.State.Succeeded)
		requireConcluded(t, concluded, dutyOutcomeSucceeded)
		submitted, expected, missing, truncated := env.runner.dutyProgress.snapshot()
		require.Equal(t, uint64(9), submitted)
		require.Equal(t, uint64(9), expected)
		require.Empty(t, missing)
		require.False(t, truncated)
	})

	t.Run("final submission completes duty as succeeded", func(t *testing.T) {
		vals := []int{1, 2, 3, 4, 5, 6, 7, 8, 9}
		env := newCommitteeRunnerEnv(t, vals, &committeeDutyGuardStub{}, &doppelgangerStub{})
		duty := ssvtestingutils.TestingCommitteeDuty(vals, nil, spec.DataVersionElectra)

		concluded, err := env.startAndDecideCommitteeDuty(t, duty)
		require.NoError(t, err)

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
		require.Empty(t, concluded)

		// Operator 4 completes validator 9.
		msg4 := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 4)
		require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg4))
		require.True(t, env.runner.State.Succeeded)
		requireConcluded(t, concluded, dutyOutcomeSucceeded)

		submitted, expected, missing, truncated := env.runner.dutyProgress.snapshot()
		require.Equal(t, uint64(9), submitted)
		require.Equal(t, uint64(9), expected)
		require.Empty(t, missing)
		require.False(t, truncated)
	})

	t.Run("respects DutyGuard filtering and deduplicates RecordSubmission", func(t *testing.T) {
		vals := []int{1, 2, 3}
		guard := &committeeDutyGuardStub{}
		env := newCommitteeRunnerEnv(t, vals, guard, &doppelgangerStub{})
		duty := ssvtestingutils.TestingCommitteeDuty(vals, nil, spec.DataVersionElectra)

		_, err := env.startAndDecideCommitteeDuty(t, duty)
		require.NoError(t, err)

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

		submitted, expected, missing, truncated := env.runner.dutyProgress.snapshot()
		require.Equal(t, uint64(1), submitted)
		require.Equal(t, uint64(2), expected)
		require.Equal(t, []missingValidator{{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 2, OwnValidator: true}}, missing)
		require.False(t, truncated)
	})

	t.Run("invalidating previously submitted duty keeps counts consistent across ProcessPostConsensus", func(t *testing.T) {
		vals := []int{1, 2, 3, 4}
		guard := &committeeDutyGuardStub{}
		env := newCommitteeRunnerEnv(t, vals, guard, &doppelgangerStub{})
		duty := ssvtestingutils.TestingCommitteeDuty(vals, nil, spec.DataVersionElectra)

		concluded, err := env.startAndDecideCommitteeDuty(t, duty)
		require.NoError(t, err)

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
		require.Empty(t, concluded)

		// Expected set is {2, 3, 4} (len 3); submitted within expected is {2, 3} (len 2).
		submitted, expected, missing, truncated := env.runner.dutyProgress.snapshot()
		require.Equal(t, uint64(2), submitted)
		require.Equal(t, uint64(3), expected)
		require.Equal(t, []missingValidator{{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 4, OwnValidator: true}}, missing)
		require.False(t, truncated)
	})

	t.Run("invalidating all duties on second pass clears expected set", func(t *testing.T) {
		vals := []int{1, 2}
		guard := &committeeDutyGuardStub{}
		env := newCommitteeRunnerEnv(t, vals, guard, &doppelgangerStub{})
		duty := ssvtestingutils.TestingCommitteeDuty(vals, nil, spec.DataVersionElectra)

		concluded, err := env.startAndDecideCommitteeDuty(t, duty)
		require.NoError(t, err)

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

		submitted, expected, missing, truncated := env.runner.dutyProgress.snapshot()
		require.Equal(t, uint64(1), submitted)
		require.Equal(t, uint64(2), expected)
		require.Equal(t, []missingValidator{{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 2, OwnValidator: true}}, missing)
		require.False(t, truncated)

		// Second pass: DutyGuard invalidates both duties, returning ErrNoValidDutiesToExecute.
		invalidateDutiesInGuard(guard, duty)
		msg4 := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 4)
		err = env.runner.ProcessPostConsensus(context.Background(), env.logger, msg4)
		require.ErrorIs(t, err, ErrNoValidDutiesToExecute)
		requireConcluded(t, concluded, dutyOutcomeNotRequired)

		// Expected set must not include stale invalidated duties; noteDutyProgress is not called on ErrNoValidDutiesToExecute,
		// while the duty itself concludes not_required.
		require.True(t, env.runner.State.Succeeded)
	})

	t.Run("recoverable reconstruction error still updates progress snapshot", func(t *testing.T) {
		vals := []int{1, 2}
		env := newCommitteeRunnerEnv(t, vals, &committeeDutyGuardStub{}, &doppelgangerStub{})
		duty := ssvtestingutils.TestingCommitteeDuty(vals, nil, spec.DataVersionElectra)

		concluded, err := env.startAndDecideCommitteeDuty(t, duty)
		require.NoError(t, err)

		// Signers 1 and 2 send valid partial sigs for both validators.
		for id := spectypes.OperatorID(1); id <= 2; id++ {
			msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
			require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg))
		}

		// Signer 3 sends a valid partial sig for validator 1 and a corrupt partial sig for validator 2.
		// Validator 1 submits; validator 2 hits a recoverable reconstruct failure.
		msg3 := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 3)
		for _, m := range msg3.Messages {
			if m.ValidatorIndex == 2 {
				m.PartialSignature = bytes.Repeat([]byte{0xEE}, len(m.PartialSignature))
			}
		}
		err = env.runner.ProcessPostConsensus(context.Background(), env.logger, msg3)
		require.Error(t, err)
		require.True(t, isRecoverableReconstructError(err))
		require.Empty(t, concluded, "recoverable reconstruct failure must not conclude the duty")
		require.False(t, env.runner.State.Succeeded)

		// Snapshot must still be updated to (1, 2) even though errs.err() returned a recoverable error.
		submitted, expected, missing, truncated := env.runner.dutyProgress.snapshot()
		require.Equal(t, uint64(1), submitted)
		require.Equal(t, uint64(2), expected)
		require.Equal(t, []missingValidator{{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 2, OwnValidator: true}}, missing)
		require.False(t, truncated)
	})

	t.Run("missing validators include both attester and sync committee sorted deterministically", func(t *testing.T) {
		vals := []int{1, 2, 3, 4}
		env := newCommitteeRunnerEnv(t, vals, &committeeDutyGuardStub{}, &doppelgangerStub{})
		duty := ssvtestingutils.TestingCommitteeDuty([]int{1, 2}, []int{3, 4}, spec.DataVersionElectra)

		_, err := env.startAndDecideCommitteeDuty(t, duty)
		require.NoError(t, err)

		for id := spectypes.OperatorID(1); id <= 2; id++ {
			msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
			require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg))
		}
		// Submit attester 1 and sync committee 3; leave attester 2 and sync committee 4 missing.
		msg3 := excludeValidatorsFromPostConsensusMsg(
			ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 3),
			2, 4,
		)
		require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg3))

		submitted, expected, missing, truncated := env.runner.dutyProgress.snapshot()
		require.Equal(t, uint64(2), submitted)
		require.Equal(t, uint64(4), expected)
		require.False(t, truncated)
		require.Equal(t, []missingValidator{
			{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 2, OwnValidator: true},
			{Role: spectypes.BNRoleSyncCommittee.String(), ValidatorIndex: 4, OwnValidator: true},
		}, missing)
	})

	t.Run("missing validators list is deterministically sorted and capped at 20", func(t *testing.T) {
		attestationMap := make(map[phase0.ValidatorIndex][32]byte, 25)
		for i := 1; i <= 25; i++ {
			attestationMap[phase0.ValidatorIndex(i)] = [32]byte{byte(i)}
		}
		syncCommitteeMap := map[phase0.ValidatorIndex][32]byte{
			100: {0xAA},
		}

		r := &CommitteeRunner{
			submittedDuties: map[spectypes.BeaconRole]map[phase0.ValidatorIndex]struct{}{
				spectypes.BNRoleAttester: {
					1: {},
					2: {},
				},
			},
		}

		submitted, expected, missing, truncated := r.submissionProgress(attestationMap, syncCommitteeMap)
		require.Equal(t, uint64(2), submitted)
		require.Equal(t, uint64(26), expected)
		require.True(t, truncated)
		require.Len(t, missing, maxLoggedMissingValidators)
		for i := range missing {
			require.Equal(t, spectypes.BNRoleAttester.String(), missing[i].Role)
			require.Equal(t, phase0.ValidatorIndex(i+3), missing[i].ValidatorIndex)
		}
	})

	t.Run("attester and sync committee partial submission classifies partial with 16 of 17", func(t *testing.T) {
		vals := []int{1, 2, 3, 4, 5, 6, 7, 8, 9}
		env := newCommitteeRunnerEnv(t, vals, &committeeDutyGuardStub{}, &doppelgangerStub{})
		duty := ssvtestingutils.TestingCommitteeDuty(vals[:8], vals, spec.DataVersionElectra)

		concluded, err := env.startAndDecideCommitteeDuty(t, duty)
		require.NoError(t, err)

		for id := spectypes.OperatorID(1); id <= 2; id++ {
			msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
			require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg))
		}
		// Operator 3 omits validator 9: 8 attester and 8 sync-committee duties submit, leaving sync-committee 9 pending.
		msg3 := excludeValidatorsFromPostConsensusMsg(
			ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 3),
			9,
		)
		require.NoError(t, env.runner.ProcessPostConsensus(context.Background(), env.logger, msg3))

		require.False(t, env.runner.State.Succeeded)
		require.Empty(t, concluded, "partial progress must not conclude early")
		for _, v := range vals[:8] {
			require.True(t, env.runner.HasSubmitted(spectypes.BNRoleAttester, phase0.ValidatorIndex(v)))
			require.True(t, env.runner.HasSubmitted(spectypes.BNRoleSyncCommittee, phase0.ValidatorIndex(v)))
		}
		require.False(t, env.runner.HasSubmitted(spectypes.BNRoleSyncCommittee, 9))

		submitted, expected, missing, truncated := env.runner.dutyProgress.snapshot()
		require.Equal(t, uint64(16), submitted)
		require.Equal(t, uint64(17), expected)
		require.Equal(t, []missingValidator{{Role: spectypes.BNRoleSyncCommittee.String(), ValidatorIndex: 9, OwnValidator: true}}, missing)
		require.False(t, truncated)

		outcome := classifyDeadlineOutcome(concluded, env.runner.dutyFailureNoted, env.runner.dutyProgress, dutyOutcomeStuck)
		require.Equal(t, dutyOutcomePartial, outcome.outcome)
		require.Equal(t, uint64(16), outcome.submitted)
		require.Equal(t, uint64(17), outcome.expected)
		require.Equal(t, uint64(1), outcome.expected-outcome.submitted)
		require.Equal(t, []missingValidator{{Role: spectypes.BNRoleSyncCommittee.String(), ValidatorIndex: 9, OwnValidator: true}}, outcome.missingValidators)
		require.False(t, outcome.missingValidatorsTruncated)
	})

	t.Run("missing validators distinguish owned and non-owned validators", func(t *testing.T) {
		r := &CommitteeRunner{
			BaseRunner: &BaseRunner{
				Share: map[phase0.ValidatorIndex]*spectypes.Share{
					1: {ValidatorIndex: 1},
					2: {ValidatorIndex: 2},
				},
			},
			submittedDuties: map[spectypes.BeaconRole]map[phase0.ValidatorIndex]struct{}{
				spectypes.BNRoleAttester: {1: {}},
			},
		}
		attestationMap := map[phase0.ValidatorIndex][32]byte{
			1: {0x01}, // submitted, owned
			2: {0x02}, // missing, owned
			3: {0x03}, // missing, non-owned
		}
		syncCommitteeMap := map[phase0.ValidatorIndex][32]byte{
			4: {0x04}, // missing, non-owned
		}

		submitted, expected, missing, truncated := r.submissionProgress(attestationMap, syncCommitteeMap)
		require.Equal(t, uint64(1), submitted)
		require.Equal(t, uint64(4), expected)
		require.False(t, truncated)
		require.Equal(t, []missingValidator{
			{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 2, OwnValidator: true},
			{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 3, OwnValidator: false},
			{Role: spectypes.BNRoleSyncCommittee.String(), ValidatorIndex: 4, OwnValidator: false},
		}, missing)
	})
}

type blockingSyncSubmitBeacon struct {
	*protocoltesting.BeaconNodeWrapped
	started chan struct{}
	unblock chan struct{}
}

func (b *blockingSyncSubmitBeacon) SubmitSyncMessages(ctx context.Context, msgs []*altair.SyncCommitteeMessage) error {
	close(b.started)
	select {
	case <-b.unblock:
	case <-ctx.Done():
		return ctx.Err()
	}
	return b.BeaconNodeWrapped.SubmitSyncMessages(ctx, msgs)
}

func TestCommitteeRunner_Issue3303_ProgressPublishedWhileSyncSubmitBlocked(t *testing.T) {
	base := protocoltesting.NewTestingBeaconNodeWrapped().(*protocoltesting.BeaconNodeWrapped)
	beaconStub := &blockingSyncSubmitBeacon{
		BeaconNodeWrapped: base,
		started:           make(chan struct{}),
		unblock:           make(chan struct{}),
	}

	vals := []int{1, 2, 3, 4}
	env := newCommitteeRunnerEnvWithBeacon(t, vals, beaconStub)
	duty := ssvtestingutils.TestingCommitteeDuty([]int{1, 2}, []int{3, 4}, spec.DataVersionElectra)

	concluded, err := env.startAndDecideCommitteeDuty(t, duty)
	require.NoError(t, err)

	for id := spectypes.OperatorID(1); id <= 2; id++ {
		msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
		require.NoError(t, env.runner.ProcessPostConsensus(t.Context(), env.logger, msg))
	}

	processDone := make(chan error, 1)
	go func() {
		msg3 := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 3)
		processDone <- env.runner.ProcessPostConsensus(t.Context(), env.logger, msg3)
	}()

	select {
	case <-beaconStub.started:
	case <-t.Context().Done():
		t.Fatalf("sync submission did not start: %v", t.Context().Err())
	}

	// Attestations have succeeded and been recorded while SubmitSyncMessages is still blocked.
	require.Empty(t, concluded, "duty must not conclude while sync submission is in progress")
	submitted, expected, missing, truncated := env.runner.dutyProgress.snapshot()
	require.Equal(t, uint64(2), submitted)
	require.Equal(t, uint64(4), expected)
	require.Equal(t, []missingValidator{
		{Role: spectypes.BNRoleSyncCommittee.String(), ValidatorIndex: 3, OwnValidator: true},
		{Role: spectypes.BNRoleSyncCommittee.String(), ValidatorIndex: 4, OwnValidator: true},
	}, missing)
	require.False(t, truncated)

	close(beaconStub.unblock)
	select {
	case err := <-processDone:
		require.NoError(t, err)
	case <-t.Context().Done():
		t.Fatalf("ProcessPostConsensus did not finish: %v", t.Context().Err())
	}

	require.True(t, env.runner.State.Succeeded)
	requireConcluded(t, concluded, dutyOutcomeSucceeded)
}

func TestCommitteeRunner_Issue3303_LateSyncSubmitAfterPartialDeadlineStaysPartial(t *testing.T) {
	base := protocoltesting.NewTestingBeaconNodeWrapped().(*protocoltesting.BeaconNodeWrapped)
	beaconStub := &blockingSyncSubmitBeacon{
		BeaconNodeWrapped: base,
		started:           make(chan struct{}),
		unblock:           make(chan struct{}),
	}

	vals := []int{1, 2, 3, 4}
	env := newCommitteeRunnerEnvWithBeacon(t, vals, beaconStub)
	duty := ssvtestingutils.TestingCommitteeDuty([]int{1, 2}, []int{3, 4}, spec.DataVersionElectra)

	concluded, err := env.startAndDecideCommitteeDuty(t, duty)
	require.NoError(t, err)

	for id := spectypes.OperatorID(1); id <= 2; id++ {
		msg := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, id)
		require.NoError(t, env.runner.ProcessPostConsensus(t.Context(), env.logger, msg))
	}

	processDone := make(chan error, 1)
	go func() {
		msg3 := ssvtestingutils.PostConsensusCommitteeMsgForDuty(duty, env.keySetMap, 3)
		processDone <- env.runner.ProcessPostConsensus(t.Context(), env.logger, msg3)
	}()

	select {
	case <-beaconStub.started:
	case <-t.Context().Done():
		t.Fatalf("sync submission did not start: %v", t.Context().Err())
	}

	// Deadline fires while SubmitSyncMessages is still blocked, classifying the duty as partial.
	outcome := classifyDeadlineOutcome(concluded, env.runner.dutyFailureNoted, env.runner.dutyProgress, dutyOutcomeStuck)
	require.Equal(t, dutyOutcomePartial, outcome.outcome)
	require.Equal(t, uint64(2), outcome.submitted)
	require.Equal(t, uint64(4), outcome.expected)
	require.False(t, env.runner.State.Succeeded)

	// Unblock SubmitSyncMessages after partial deadline classification; ProcessPostConsensus finishes
	// without error, but the duty must remain partial and State.Succeeded must stay false.
	close(beaconStub.unblock)
	select {
	case err := <-processDone:
		require.NoError(t, err)
	case <-t.Context().Done():
		t.Fatalf("ProcessPostConsensus did not finish: %v", t.Context().Err())
	}

	require.False(t, env.runner.State.Succeeded, "duty concluded as partial must not later become succeeded")
	require.Empty(t, concluded, "late markDutySucceeded must not emit a succeeded conclusion")
}
