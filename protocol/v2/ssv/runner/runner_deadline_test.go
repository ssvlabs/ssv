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

	t.Run("committee: partial submissions at deadline report partial with counts", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()
		b.RunnerRoleType = spectypes.RoleCommittee

		b.watchDutyOutcome(context.Background(), zap.New(core))
		missing := []missingValidator{{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 9}}
		b.noteDutyProgress(8, 9, missing, false)

		require.Eventually(t, func() bool {
			return logs.FilterMessageSnippet(partialSnippet).Len() == 1
		}, time.Second, 5*time.Millisecond, "expected exactly one partial completion warning")
		require.Zero(t, logs.FilterMessageSnippet(deadlineSnippet).Len(), "partial completion must not also warn stuck")

		entry := logs.FilterMessageSnippet(partialSnippet).All()[0].ContextMap()
		require.Equal(t, uint64(8), entry["submitted_duties"])
		require.Equal(t, uint64(9), entry["expected_duties"])
		require.Equal(t, uint64(1), entry["missing_duties"])
		require.Equal(t, missing, entry["missing_validators"])
		require.Equal(t, false, entry["missing_validators_truncated"])
	})

	t.Run("committee: zero submissions at deadline still report stuck", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()
		b.RunnerRoleType = spectypes.RoleCommittee

		b.watchDutyOutcome(context.Background(), zap.New(core))
		b.noteDutyProgress(0, 9, nil, false)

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
		b.noteDutyProgress(8, 9, []missingValidator{{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 9}}, false)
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
		b.noteDutyProgress(0, 9, nil, false)
		b.noteDutyFailure(errors.New("consensus failed"))

		require.Eventually(t, func() bool {
			return logs.FilterMessageSnippet(failedSnippet).Len() == 1
		}, time.Second, 5*time.Millisecond, "noted failure must take precedence over stuck")
		require.Equal(t, "consensus failed", logs.FilterMessageSnippet(failedSnippet).All()[0].ContextMap()["error"])
		require.Zero(t, logs.FilterMessageSnippet(partialSnippet).Len())
		require.Zero(t, logs.FilterMessageSnippet(deadlineSnippet).Len())
	})

	t.Run("previous duty watcher does not read progress from subsequent duty", func(t *testing.T) {
		core, logs := observer.New(zapcore.WarnLevel)
		b := newRunner()
		b.RunnerRoleType = spectypes.RoleCommittee

		// Duty 1 starts with 0 submissions and is never concluded.
		b.watchDutyOutcome(context.Background(), zap.New(core))
		b.noteDutyProgress(0, 9, []missingValidator{{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 99}}, false)

		// Duty 2 starts immediately and records partial progress (1 of 2).
		b.watchDutyOutcome(context.Background(), zap.New(core))
		duty2Missing := []missingValidator{{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 2}}
		b.noteDutyProgress(1, 2, duty2Missing, false)

		// Duty 1's watcher must report stuck (0 submitted), and Duty 2's watcher must report partial (1 of 2) with its own missing list.
		require.Eventually(t, func() bool {
			return logs.FilterMessageSnippet(deadlineSnippet).Len() == 1 &&
				logs.FilterMessageSnippet(partialSnippet).Len() == 1
		}, time.Second, 5*time.Millisecond, "expected duty 1 stuck and duty 2 partial")
		entry := logs.FilterMessageSnippet(partialSnippet).All()[0].ContextMap()
		require.Equal(t, uint64(1), entry["submitted_duties"])
		require.Equal(t, uint64(2), entry["expected_duties"])
		require.Equal(t, uint64(1), entry["missing_duties"])
		require.Equal(t, duty2Missing, entry["missing_validators"])
		require.Equal(t, false, entry["missing_validators_truncated"])
	})
}

// TestBaseRunner_noteDutyProgress verifies that noteDutyProgress is a no-op before a watcher starts
// and overwrites the snapshot cleanly.
func TestBaseRunner_noteDutyProgress(t *testing.T) {
	(&BaseRunner{}).noteDutyProgress(1, 2, nil, false) // nil dutyProgress: must not panic

	b := &BaseRunner{dutyProgress: &dutyProgress{}}
	missing := []missingValidator{{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 2}}
	b.noteDutyProgress(1, 3, missing, true)
	submitted, expected, gotMissing, truncated := b.dutyProgress.snapshot()
	require.Equal(t, uint64(1), submitted)
	require.Equal(t, uint64(3), expected)
	require.Equal(t, missing, gotMissing)
	require.True(t, truncated)

	b.noteDutyProgress(2, 2, nil, false)
	submitted, expected, gotMissing, truncated = b.dutyProgress.snapshot()
	require.Equal(t, uint64(2), submitted)
	require.Equal(t, uint64(2), expected)
	require.Empty(t, gotMissing)
	require.False(t, truncated)
}

// TestClassifyDeadlineOutcome verifies deadline outcome precedence and classification
// deterministically without real-time slot timers.
func TestClassifyDeadlineOutcome(t *testing.T) {
	t.Run("concluded outcome wins over noted failure and partial progress", func(t *testing.T) {
		concluded := make(chan dutyConclusion, 1)
		noted := make(chan error, 1)
		progress := &dutyProgress{}
		progress.store(8, 9, []missingValidator{{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 9}}, false)
		noted <- errors.New("partial sig failed")
		concluded <- dutyConclusion{outcome: dutyOutcomeSucceeded}

		got := classifyDeadlineOutcome(concluded, noted, progress, dutyOutcomeStuck)
		require.Equal(t, dutyOutcomeSucceeded, got.outcome)
	})

	t.Run("noted failure takes precedence over partial progress", func(t *testing.T) {
		concluded := make(chan dutyConclusion, 1)
		noted := make(chan error, 1)
		progress := &dutyProgress{}
		progress.store(8, 9, []missingValidator{{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 9}}, false)
		boom := errors.New("signing failed")
		noted <- boom

		got := classifyDeadlineOutcome(concluded, noted, progress, dutyOutcomeStuck)
		require.Equal(t, dutyOutcomeFailed, got.outcome)
		require.ErrorIs(t, got.reason, boom)
	})

	t.Run("noted failure takes precedence over zero submissions", func(t *testing.T) {
		concluded := make(chan dutyConclusion, 1)
		noted := make(chan error, 1)
		progress := &dutyProgress{}
		progress.store(0, 9, nil, false)
		boom := errors.New("consensus failed")
		noted <- boom

		got := classifyDeadlineOutcome(concluded, noted, progress, dutyOutcomeStuck)
		require.Equal(t, dutyOutcomeFailed, got.outcome)
		require.ErrorIs(t, got.reason, boom)
	})

	t.Run("partial progress returns partial with counts and diagnostics", func(t *testing.T) {
		concluded := make(chan dutyConclusion, 1)
		noted := make(chan error, 1)

		progress := &dutyProgress{}
		missing := []missingValidator{{Role: spectypes.BNRoleAttester.String(), ValidatorIndex: 9}}
		progress.store(8, 9, missing, false)
		got := classifyDeadlineOutcome(concluded, noted, progress, dutyOutcomeStuck)
		require.Equal(t, dutyOutcomePartial, got.outcome)
		require.Equal(t, uint64(8), got.submitted)
		require.Equal(t, uint64(9), got.expected)
		require.Equal(t, missing, got.missingValidators)
		require.False(t, got.missingValidatorsTruncated)

		progress.store(2, 5, missing, true)
		got = classifyDeadlineOutcome(concluded, noted, progress, dutyOutcomeStuck)
		require.Equal(t, dutyOutcomePartial, got.outcome)
		require.Equal(t, uint64(2), got.submitted)
		require.Equal(t, uint64(5), got.expected)
		require.True(t, got.missingValidatorsTruncated)
	})

	t.Run("zero submissions returns default deadline outcome", func(t *testing.T) {
		concluded := make(chan dutyConclusion, 1)
		noted := make(chan error, 1)
		progress := &dutyProgress{}
		progress.store(0, 9, nil, false)

		got := classifyDeadlineOutcome(concluded, noted, progress, dutyOutcomeStuck)
		require.Equal(t, dutyOutcomeStuck, got.outcome)
	})

	t.Run("all submitted without conclusion falls back to deadline outcome", func(t *testing.T) {
		concluded := make(chan dutyConclusion, 1)
		noted := make(chan error, 1)
		progress := &dutyProgress{}
		progress.store(9, 9, nil, false)

		got := classifyDeadlineOutcome(concluded, noted, progress, dutyOutcomeStuck)
		require.Equal(t, dutyOutcomeStuck, got.outcome)
	})

	t.Run("PTC preserves no_quorum and nil progress preserves stuck", func(t *testing.T) {
		concluded := make(chan dutyConclusion, 1)
		noted := make(chan error, 1)

		require.Equal(t, dutyOutcomeNoQuorum, classifyDeadlineOutcome(concluded, noted, &dutyProgress{}, dutyOutcomeNoQuorum).outcome)
		require.Equal(t, dutyOutcomeStuck, classifyDeadlineOutcome(concluded, noted, nil, dutyOutcomeStuck).outcome)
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
