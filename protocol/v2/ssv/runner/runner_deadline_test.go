package runner

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/networkconfig"
)

// TestBaseRunner_watchDutyOutcome covers the per-duty outcome watcher: it reports every duty's
// terminal outcome exactly once, warning for the outcomes worth an operator's attention (a terminal
// failure, or a duty that was silently abandoned and missed the slot deadline) and staying quiet for
// a duty that concluded successfully.
func TestBaseRunner_watchDutyOutcome(t *testing.T) {
	const deadlineSnippet = "did not complete before slot end"
	const partialSnippet = "committee duty partially completed before slot end"
	const noQuorumSnippet = "did not reach signature quorum in time"
	const failedSnippet = "duty failed"

	// Genesis is set to now so the watcher starts at the beginning of slot 0 and its deadline
	// (end of the current slot) is a full slot away. A fresh *Beacon is used (Network embeds
	// *Beacon by pointer) so the shared global config isn't mutated.
	newRunner := func() *BaseRunner {
		return &BaseRunner{
			NetworkConfig: &networkconfig.Network{
				Beacon: &networkconfig.Beacon{
					GenesisTime:  time.Now(),
					SlotDuration: 50 * time.Millisecond,
				},
			},
		}
	}

	t.Run("warns stuck when the duty does not conclude before slot end", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()

		b.watchDutyOutcome(context.Background(), zap.New(core))

		require.Eventually(t, func() bool {
			return logs.FilterMessageSnippet(deadlineSnippet).Len() == 1
		}, time.Second, 5*time.Millisecond, "expected exactly one deadline warning")
	})

	t.Run("proposer preferences: stuck horizon extends to the proposal slot start", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()
		b.RunnerRoleType = spectypes.RoleProposerPreferences
		// duty.Slot is a future proposal slot (slot 4 → its start is 4 slots away); the §5 duty keeps
		// converging until then, so the current slot's end must not report it stuck.
		b.State = &State{CurrentDuty: &spectypes.ValidatorDuty{Slot: 4}}

		b.watchDutyOutcome(context.Background(), zap.New(core))

		time.Sleep(120 * time.Millisecond) // two slots past the emission slot's end
		require.Zero(t, logs.FilterMessageSnippet(deadlineSnippet).Len(), "§5 must not report stuck before its proposal slot")

		require.Eventually(t, func() bool {
			return logs.FilterMessageSnippet(deadlineSnippet).Len() == 1
		}, time.Second, 5*time.Millisecond, "expected the stuck warning at the proposal slot's start")
	})

	t.Run("PTC: an unconcluded duty is reported as a quorum miss, not a generic stall", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()
		b.RunnerRoleType = spectypes.RolePTCAttester

		b.watchDutyOutcome(context.Background(), zap.New(core))

		// §3 has no consensus phase and marks every other terminal path, so reaching the deadline
		// unmarked can only mean the honest-convergence quorum never formed.
		require.Eventually(t, func() bool {
			return logs.FilterMessageSnippet(noQuorumSnippet).Len() == 1
		}, time.Second, 5*time.Millisecond, "expected the quorum-miss warning")
		require.Zero(t, logs.FilterMessageSnippet(deadlineSnippet).Len(), "PTC must not fall back to the generic stuck warning")
	})

	t.Run("PTC: a concluded duty is reported on its own terms", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()
		b.RunnerRoleType = spectypes.RolePTCAttester

		// The deadline reclassification must not leak into duties that did conclude — an abstention
		// (markDutyNotRequired) stays silent rather than being counted as a convergence failure.
		b.watchDutyOutcome(context.Background(), zap.New(core))
		b.dutyConcluded <- dutyConclusion{outcome: dutyOutcomeNotRequired}

		time.Sleep(100 * time.Millisecond) // well past the slot end
		require.Zero(t, logs.Len(), "an abstaining PTC duty must not warn")
	})

	t.Run("warns when the duty fails before slot end", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()

		b.watchDutyOutcome(context.Background(), zap.New(core))
		b.dutyConcluded <- dutyConclusion{outcome: dutyOutcomeFailed, reason: errors.New("boom")}

		require.Eventually(t, func() bool {
			return logs.FilterMessageSnippet(failedSnippet).Len() == 1
		}, time.Second, 5*time.Millisecond, "expected a failure warning")
		require.Zero(t, logs.FilterMessageSnippet(deadlineSnippet).Len(), "a reported duty must not also warn about a deadline")
	})

	t.Run("reports a noted failure at the deadline instead of stuck", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()

		b.watchDutyOutcome(context.Background(), zap.New(core))
		b.noteDutyFailure(errors.New("own partial not signed"))

		require.Eventually(t, func() bool {
			return logs.FilterMessageSnippet(failedSnippet).Len() == 1
		}, time.Second, 5*time.Millisecond, "expected the noted failure at the deadline")
		require.Equal(t, "own partial not signed", logs.FilterMessageSnippet(failedSnippet).All()[0].ContextMap()["error"])
		require.Zero(t, logs.FilterMessageSnippet(deadlineSnippet).Len(), "a noted failure replaces the stuck warning")
	})

	t.Run("a conclusion overrides a noted failure", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()

		b.watchDutyOutcome(context.Background(), zap.New(core))
		b.noteDutyFailure(errors.New("own partial not signed"))
		b.dutyConcluded <- dutyConclusion{outcome: dutyOutcomeSucceeded} // the other operators completed the duty

		time.Sleep(100 * time.Millisecond) // well past the slot end
		require.Zero(t, logs.Len(), "a duty the other operators completed must not warn")
	})

	t.Run("stays silent when the duty succeeds before slot end", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()

		b.watchDutyOutcome(context.Background(), zap.New(core))
		b.dutyConcluded <- dutyConclusion{outcome: dutyOutcomeSucceeded}

		time.Sleep(100 * time.Millisecond) // well past the slot end
		require.Zero(t, logs.Len(), "must not warn for a successfully concluded duty")
	})

	t.Run("stays silent when the context is canceled", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()

		ctx, cancel := context.WithCancel(context.Background())
		b.watchDutyOutcome(ctx, zap.New(core))
		cancel()

		time.Sleep(100 * time.Millisecond)
		require.Zero(t, logs.Len(), "must not warn on shutdown")
	})

	t.Run("does not report a duty aborted by cancellation", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()

		// A duty aborted by shutdown returns context.Canceled; markDutyFailed drops it (a cancellation
		// is not a failure), so no conclusion is produced and ctx.Done() unblocks the watcher silently.
		ctx, cancel := context.WithCancel(context.Background())
		b.watchDutyOutcome(ctx, zap.New(core))
		cancel()
		b.markDutyFailed(context.Canceled)

		time.Sleep(100 * time.Millisecond)
		require.Zero(t, logs.Len(), "a duty aborted by cancellation must not be reported")
	})

	attesterMap := func(count int) map[phase0.ValidatorIndex][32]byte {
		m := make(map[phase0.ValidatorIndex][32]byte, count)
		for i := 1; i <= count; i++ {
			m[phase0.ValidatorIndex(i)] = [32]byte{byte(i)}
		}
		return m
	}

	t.Run("committee: partial submissions at deadline report partial with counts", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()
		b.RunnerRoleType = spectypes.RoleCommittee

		b.watchDutyOutcome(context.Background(), zap.New(core))
		b.dutyProgress.setExpected(attesterMap(9), nil)
		for i := 1; i <= 8; i++ {
			b.dutyProgress.recordSubmission(spectypes.BNRoleAttester, phase0.ValidatorIndex(i))
		}

		require.Eventually(t, func() bool {
			return logs.FilterMessageSnippet(partialSnippet).Len() == 1
		}, time.Second, 5*time.Millisecond, "expected exactly one partial completion warning")
		require.Zero(t, logs.FilterMessageSnippet(deadlineSnippet).Len(), "partial completion must not also warn stuck")

		entry := logs.FilterMessageSnippet(partialSnippet).All()[0].ContextMap()
		require.Equal(t, uint64(8), entry["submitted_duties"])
		require.Equal(t, uint64(9), entry["expected_duties"])
		require.Equal(t, uint64(1), entry["missing_duties"])
	})

	t.Run("committee: zero submissions at deadline still report stuck", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()
		b.RunnerRoleType = spectypes.RoleCommittee

		b.watchDutyOutcome(context.Background(), zap.New(core))
		b.dutyProgress.setExpected(attesterMap(9), nil)

		require.Eventually(t, func() bool {
			return logs.FilterMessageSnippet(deadlineSnippet).Len() == 1
		}, time.Second, 5*time.Millisecond, "zero submissions must fall back to stuck")
		require.Zero(t, logs.FilterMessageSnippet(partialSnippet).Len())
	})

	t.Run("committee: 8 of 9 submitted with noted failure reports failed with original error", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()
		b.RunnerRoleType = spectypes.RoleCommittee

		b.watchDutyOutcome(context.Background(), zap.New(core))
		b.dutyProgress.setExpected(attesterMap(9), nil)
		for i := 1; i <= 8; i++ {
			b.dutyProgress.recordSubmission(spectypes.BNRoleAttester, phase0.ValidatorIndex(i))
		}
		b.noteDutyFailure(errors.New("partial signature signing failed"))

		require.Eventually(t, func() bool {
			return logs.FilterMessageSnippet(failedSnippet).Len() == 1
		}, time.Second, 5*time.Millisecond, "noted failure must take precedence over partial")
		require.Equal(t, "partial signature signing failed", logs.FilterMessageSnippet(failedSnippet).All()[0].ContextMap()["error"])
		require.Zero(t, logs.FilterMessageSnippet(partialSnippet).Len(), "noted failure must not also report partial")
		require.Zero(t, logs.FilterMessageSnippet(deadlineSnippet).Len(), "noted failure must not also report stuck")
	})

	t.Run("committee: 0 of 9 submitted with noted failure reports failed", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()
		b.RunnerRoleType = spectypes.RoleCommittee

		b.watchDutyOutcome(context.Background(), zap.New(core))
		b.dutyProgress.setExpected(attesterMap(9), nil)
		b.noteDutyFailure(errors.New("consensus failed"))

		require.Eventually(t, func() bool {
			return logs.FilterMessageSnippet(failedSnippet).Len() == 1
		}, time.Second, 5*time.Millisecond, "noted failure must take precedence over stuck")
		require.Equal(t, "consensus failed", logs.FilterMessageSnippet(failedSnippet).All()[0].ContextMap()["error"])
		require.Zero(t, logs.FilterMessageSnippet(partialSnippet).Len())
		require.Zero(t, logs.FilterMessageSnippet(deadlineSnippet).Len())
	})

	t.Run("committee: concluding succeeded before deadline prevents partial", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()
		b.RunnerRoleType = spectypes.RoleCommittee

		b.watchDutyOutcome(context.Background(), zap.New(core))
		b.dutyProgress.setExpected(attesterMap(9), nil)
		for i := 1; i <= 9; i++ {
			b.dutyProgress.recordSubmission(spectypes.BNRoleAttester, phase0.ValidatorIndex(i))
		}
		b.dutyConcluded <- dutyConclusion{outcome: dutyOutcomeSucceeded}

		select {
		case <-b.dutyOutcomeDone:
		case <-t.Context().Done():
			t.Fatalf("watcher did not exit: %v", t.Context().Err())
		}
		require.Zero(t, logs.Len(), "a concluded duty must not warn partial or stuck")
	})

	t.Run("committee: invalidating a previously submitted duty excludes it from submitted count", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()
		b.RunnerRoleType = spectypes.RoleCommittee

		b.watchDutyOutcome(context.Background(), zap.New(core))
		b.dutyProgress.setExpected(attesterMap(4), nil)
		b.dutyProgress.recordSubmission(spectypes.BNRoleAttester, 1)
		b.dutyProgress.recordSubmission(spectypes.BNRoleAttester, 2)

		// Invalidate validator 1 (already submitted), then submit validator 3; validator 4 remains pending.
		expected := attesterMap(4)
		delete(expected, 1)
		b.dutyProgress.setExpected(expected, nil)
		b.dutyProgress.recordSubmission(spectypes.BNRoleAttester, 3)

		// Repeated submission of validator 2 must not inflate the count.
		b.dutyProgress.recordSubmission(spectypes.BNRoleAttester, 2)

		require.Eventually(t, func() bool {
			return logs.FilterMessageSnippet(partialSnippet).Len() == 1
		}, time.Second, 5*time.Millisecond, "expected partial completion warning")
		entry := logs.FilterMessageSnippet(partialSnippet).All()[0].ContextMap()
		require.Equal(t, uint64(2), entry["submitted_duties"])
		require.Equal(t, uint64(3), entry["expected_duties"])
		require.Equal(t, uint64(1), entry["missing_duties"])
	})

	t.Run("previous duty watcher does not read progress from subsequent duty", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()
		b.RunnerRoleType = spectypes.RoleCommittee

		// Duty 1 starts with 0 submissions and is never concluded.
		b.watchDutyOutcome(context.Background(), zap.New(core))
		b.dutyProgress.setExpected(attesterMap(9), nil)

		// Duty 2 starts immediately and records partial progress (1 of 2).
		b.watchDutyOutcome(context.Background(), zap.New(core))
		b.dutyProgress.setExpected(attesterMap(2), nil)
		b.dutyProgress.recordSubmission(spectypes.BNRoleAttester, 1)

		// Duty 1's watcher must report stuck (0 submitted), and Duty 2's watcher must report partial (1 of 2).
		require.Eventually(t, func() bool {
			return logs.FilterMessageSnippet(deadlineSnippet).Len() == 1 &&
				logs.FilterMessageSnippet(partialSnippet).Len() == 1
		}, time.Second, 5*time.Millisecond, "expected duty 1 stuck and duty 2 partial")
		entry := logs.FilterMessageSnippet(partialSnippet).All()[0].ContextMap()
		require.Equal(t, uint64(1), entry["submitted_duties"])
		require.Equal(t, uint64(2), entry["expected_duties"])
		require.Equal(t, uint64(1), entry["missing_duties"])
	})
}

// noteDutyFailure keeps the first failure it is given, drops a cancellation, and is a no-op before the watcher
// starts.
func TestBaseRunner_noteDutyFailure(t *testing.T) {
	(&BaseRunner{}).noteDutyFailure(errors.New("before the watcher")) // nil channel: must not block

	b := &BaseRunner{dutyFailureNoted: make(chan error, 1)}
	b.noteDutyFailure(context.Canceled)
	b.noteDutyFailure(errors.New("first"))
	b.noteDutyFailure(errors.New("second"))
	require.EqualError(t, <-b.dutyFailureNoted, "first")
	require.Empty(t, b.dutyFailureNoted)
}

// TestBaseRunner_markDutyOutcomes pins what each marker records: succeeded/not_required are full
// completions (State.Succeeded set) reported under distinct outcomes, failed leaves State.Succeeded
// false and carries its reason, and a second conclusion is a no-op.
func TestBaseRunner_markDutyOutcomes(t *testing.T) {
	newRunner := func() *BaseRunner {
		return &BaseRunner{
			State:         &State{},
			dutyConcluded: make(chan dutyConclusion, 1),
		}
	}

	t.Run("markDutySucceeded reports succeeded and sets State.Succeeded", func(t *testing.T) {
		b := newRunner()
		ch := b.dutyConcluded

		b.markDutySucceeded()

		require.True(t, b.State.Succeeded, "duty should be marked succeeded")
		require.Nil(t, b.dutyConcluded, "channel reference should be cleared (idempotency)")
		require.Equal(t, dutyOutcomeSucceeded, (<-ch).outcome)
	})

	t.Run("markDutyNotRequired reports not_required and sets State.Succeeded", func(t *testing.T) {
		b := newRunner()
		ch := b.dutyConcluded

		b.markDutyNotRequired()

		require.True(t, b.State.Succeeded, "a not-required duty is still a correct completion")
		require.Equal(t, dutyOutcomeNotRequired, (<-ch).outcome)
	})

	t.Run("markDutyFailed reports failed with reason and does not set State.Succeeded", func(t *testing.T) {
		b := newRunner()
		ch := b.dutyConcluded
		boom := errors.New("boom")

		b.markDutyFailed(boom)

		require.False(t, b.State.Succeeded, "a failed duty must not be marked succeeded")
		c := <-ch
		require.Equal(t, dutyOutcomeFailed, c.outcome)
		require.Equal(t, boom, c.reason)
	})

	t.Run("markDutyFailed drops a context.Canceled reason (a cancellation is not a failure)", func(t *testing.T) {
		b := newRunner()

		b.markDutyFailed(context.Canceled)
		b.markDutyFailed(fmt.Errorf("submit: %w", context.Canceled)) // wrapped still matches

		require.NotNil(t, b.dutyConcluded, "no conclusion should have been produced")
		require.Empty(t, b.dutyConcluded, "a cancellation must not be recorded as a failure")
	})

	t.Run("a second conclusion is a no-op", func(t *testing.T) {
		b := newRunner()
		b.markDutyFailed(errors.New("first"))
		require.NotPanics(t, func() { b.markDutyFailed(errors.New("second")) }, "second conclusion must not send again")
	})
}

// The outcome deadline is the end of the current wall-clock slot, except for a proposer-preferences duty (its
// proposal slot's start) and a PTC duty (its own slot's end plus the gossip clock allowance, well before the
// next slot's end).
func TestBaseRunner_dutyOutcomeDeadline(t *testing.T) {
	const slotDuration = 12 * time.Second
	genesis := time.Now().Add(-(10*slotDuration + 9*time.Second)) // 9s into slot 10, past the PTC cutoff
	slotStart := func(slot phase0.Slot) time.Time { return genesis.Add(time.Duration(slot) * slotDuration) }
	deadline := func(role spectypes.RunnerRole, dutySlot phase0.Slot) time.Time {
		b := &BaseRunner{
			RunnerRoleType: role,
			NetworkConfig:  &networkconfig.Network{Beacon: &networkconfig.Beacon{GenesisTime: genesis, SlotDuration: slotDuration}},
			State:          &State{CurrentDuty: &spectypes.ValidatorDuty{Slot: dutySlot}},
		}
		return b.dutyOutcomeDeadline()
	}

	require.WithinDuration(t, slotStart(11), deadline(spectypes.RoleProposer, 10), 0)
	require.WithinDuration(t, slotStart(40), deadline(spectypes.RoleProposerPreferences, 40), 0)
	require.WithinDuration(t, slotStart(11).Add(maxGossipClockDisparity), deadline(spectypes.RolePTCAttester, 10), 0)
}
