package networkconfig

import (
	"testing"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/stretchr/testify/require"
)

func TestNewGasLimitSchedule(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		schedule, err := NewGasLimitSchedule(nil)
		require.NoError(t, err)
		require.Nil(t, schedule)

		schedule, err = NewGasLimitSchedule([]GasLimitScheduleEntry{})
		require.NoError(t, err)
		require.Nil(t, schedule)
	})

	t.Run("sorted by epoch without touching the input", func(t *testing.T) {
		input := []GasLimitScheduleEntry{{Epoch: 20, GasLimit: 300}, {Epoch: 10, GasLimit: 200}, {Epoch: 15, GasLimit: 250}}
		schedule, err := NewGasLimitSchedule(input)
		require.NoError(t, err)
		require.Equal(t, []GasLimitScheduleEntry{{10, 200}, {15, 250}, {20, 300}}, schedule)
		require.Equal(t, phase0.Epoch(20), input[0].Epoch)
	})

	t.Run("duplicate epoch", func(t *testing.T) {
		_, err := NewGasLimitSchedule([]GasLimitScheduleEntry{{Epoch: 10, GasLimit: 200}, {Epoch: 5, GasLimit: 1}, {Epoch: 10, GasLimit: 300}})
		require.ErrorContains(t, err, "duplicate epoch 10")
	})

	t.Run("zero gas limit", func(t *testing.T) {
		_, err := NewGasLimitSchedule([]GasLimitScheduleEntry{{Epoch: 10, GasLimit: 0}})
		require.ErrorContains(t, err, "zero gas limit")
	})
}

func TestBeacon_ScheduledGasLimit(t *testing.T) {
	t.Run("no schedule", func(t *testing.T) {
		b := &Beacon{}
		for _, epoch := range []phase0.Epoch{0, 143616, FarFutureEpoch} {
			_, ok := b.ScheduledGasLimit(epoch)
			require.False(t, ok, "epoch %d", epoch)
		}
	})

	b := &Beacon{GasLimitSchedule: []GasLimitScheduleEntry{{Epoch: 100, GasLimit: 60_000_000}, {Epoch: 200, GasLimit: 200_000_000}}}
	tests := map[string]struct {
		epoch    phase0.Epoch
		gasLimit uint64
		ok       bool
	}{
		"genesis":                  {epoch: 0},
		"just before first entry":  {epoch: 99},
		"exactly at first entry":   {epoch: 100, gasLimit: 60_000_000, ok: true},
		"between entries":          {epoch: 150, gasLimit: 60_000_000, ok: true},
		"just before second entry": {epoch: 199, gasLimit: 60_000_000, ok: true},
		"exactly at second entry":  {epoch: 200, gasLimit: 200_000_000, ok: true},
		"after last entry":         {epoch: 1_000_000, gasLimit: 200_000_000, ok: true},
		"far future":               {epoch: FarFutureEpoch, gasLimit: 200_000_000, ok: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			gasLimit, ok := b.ScheduledGasLimit(tt.epoch)
			require.Equal(t, tt.ok, ok)
			require.Equal(t, tt.gasLimit, gasLimit)
		})
	}

	t.Run("entry at genesis", func(t *testing.T) {
		gasLimit, ok := (&Beacon{GasLimitSchedule: []GasLimitScheduleEntry{{Epoch: 0, GasLimit: 1}}}).ScheduledGasLimit(0)
		require.True(t, ok)
		require.Equal(t, uint64(1), gasLimit)
	})
}

func TestBeacon_EffectiveGasLimitSchedule(t *testing.T) {
	b := &Beacon{GasLimitSchedule: []GasLimitScheduleEntry{{Epoch: 100, GasLimit: 60}, {Epoch: 200, GasLimit: 200}}}

	before := b.EffectiveGasLimitSchedule(50)
	require.Equal(t, EffectiveGasLimitSchedule{Upcoming: b.GasLimitSchedule}, before)
	require.False(t, before.IsEmpty())
	require.Equal(t, "current: none, from epoch 100: 60, from epoch 200: 200", before.String())

	at := b.EffectiveGasLimitSchedule(100)
	require.Equal(t, EffectiveGasLimitSchedule{Current: 60, Upcoming: []GasLimitScheduleEntry{{Epoch: 200, GasLimit: 200}}}, at)
	require.Equal(t, "current: 60, from epoch 200: 200", at.String())

	after := b.EffectiveGasLimitSchedule(300)
	require.Equal(t, EffectiveGasLimitSchedule{Current: 200}, after)

	require.True(t, (&Beacon{}).EffectiveGasLimitSchedule(5).IsEmpty())
	require.Equal(t, "current: none", (&Beacon{}).EffectiveGasLimitSchedule(5).String())

	// Only what can still change a value counts: a superseded entry, or when the current value took effect, doesn't.
	other := &Beacon{GasLimitSchedule: []GasLimitScheduleEntry{{Epoch: 1, GasLimit: 5}, {Epoch: 150, GasLimit: 200}}}
	require.True(t, b.EffectiveGasLimitSchedule(250).Equal(other.EffectiveGasLimitSchedule(250)))
	require.False(t, b.EffectiveGasLimitSchedule(180).Equal(other.EffectiveGasLimitSchedule(180)), "current values differ")
	sameNow := &Beacon{GasLimitSchedule: []GasLimitScheduleEntry{{Epoch: 100, GasLimit: 60}, {Epoch: 201, GasLimit: 200}}}
	require.False(t, b.EffectiveGasLimitSchedule(120).Equal(sameNow.EffectiveGasLimitSchedule(120)), "upcoming entries differ")
	require.True(t, (&Beacon{}).EffectiveGasLimitSchedule(5).Equal((&Beacon{GasLimitSchedule: []GasLimitScheduleEntry{}}).EffectiveGasLimitSchedule(5)), "nil and empty are the same: no schedule")
}

// An upcoming entry that repeats the value before it changes no gas limit, so it doesn't make schedules differ.
func TestEffectiveGasLimitSchedule_EqualNormalizes(t *testing.T) {
	plain := EffectiveGasLimitSchedule{Current: 60}
	repeating := EffectiveGasLimitSchedule{Current: 60, Upcoming: []GasLimitScheduleEntry{{Epoch: 105, GasLimit: 60}}}
	require.True(t, plain.Equal(repeating))
	require.True(t, repeating.Equal(plain))

	stepped := EffectiveGasLimitSchedule{Current: 60, Upcoming: []GasLimitScheduleEntry{{Epoch: 110, GasLimit: 100}}}
	steppedRepeating := EffectiveGasLimitSchedule{Current: 60, Upcoming: []GasLimitScheduleEntry{
		{Epoch: 105, GasLimit: 60}, {Epoch: 110, GasLimit: 100}, {Epoch: 120, GasLimit: 100},
	}}
	require.True(t, stepped.Equal(steppedRepeating))
	require.False(t, plain.Equal(stepped))

	// From a config: the repeating entry is left out, so logs and dedup keys are canonical too.
	b := &Beacon{GasLimitSchedule: []GasLimitScheduleEntry{{Epoch: 100, GasLimit: 60}, {Epoch: 105, GasLimit: 60}, {Epoch: 110, GasLimit: 100}}}
	require.Equal(t, stepped, b.EffectiveGasLimitSchedule(102))
	require.Equal(t, "current: 60, from epoch 110: 100", b.EffectiveGasLimitSchedule(102).String())
}

func TestBeacon_ExtendsGasLimitSchedule(t *testing.T) {
	schedule := func(entries ...GasLimitScheduleEntry) *Beacon { return &Beacon{GasLimitSchedule: entries} }
	e0 := GasLimitScheduleEntry{Epoch: 100, GasLimit: 36}
	e1 := GasLimitScheduleEntry{Epoch: 110, GasLimit: 60}
	e2 := GasLimitScheduleEntry{Epoch: 120, GasLimit: 60}
	base, more := schedule(e0, e1), schedule(e0, e1, e2)

	require.True(t, more.ExtendsGasLimitSchedule(base))
	require.True(t, base.ExtendsGasLimitSchedule(schedule()))
	require.True(t, schedule(e0, e1).ExtendsGasLimitSchedule(schedule(e0)), "whether or not the added entry took effect yet")
	require.True(t, more.ExtendsGasLimitSchedule(schedule(e0, e2)),
		"an added entry that the next one repeats: containment is on the schedules as served, not normalized")
	for name, extends := range map[string]bool{
		"less":            base.ExtendsGasLimitSchedule(more),
		"the same":        base.ExtendsGasLimitSchedule(base),
		"none vs none":    schedule().ExtendsGasLimitSchedule(schedule()),
		"an entry moved":  schedule(e0, GasLimitScheduleEntry{Epoch: 111, GasLimit: 60}, e2).ExtendsGasLimitSchedule(base),
		"a value changed": schedule(GasLimitScheduleEntry{Epoch: 100, GasLimit: 40}, e1, e2).ExtendsGasLimitSchedule(base),
	} {
		require.False(t, extends, name)
	}
}

// A gas-limit schedule difference never fails AssertSame: it is reported separately (EffectiveGasLimitSchedule).
func TestBeacon_AssertSameIgnoresGasLimitSchedule(t *testing.T) {
	ours := *TestNetwork.Beacon
	theirs := *TestNetwork.Beacon
	theirs.GasLimitSchedule = []GasLimitScheduleEntry{{Epoch: 1, GasLimit: 200_000_000}}
	require.NoError(t, ours.AssertSame(&theirs))
	require.False(t, ours.EffectiveGasLimitSchedule(0).Equal(theirs.EffectiveGasLimitSchedule(0)))
}
