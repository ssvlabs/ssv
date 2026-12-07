package networkconfig

import (
	"math"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/stretchr/testify/require"
)

// TestForkAtEpoch verifies that ForkAtEpoch returns the correct version and fork data based on fork epochs.
func TestForkAtEpoch(t *testing.T) {
	config := &Beacon{
		Forks: map[spec.DataVersion]phase0.Fork{
			spec.DataVersionPhase0: {
				Epoch:           phase0.Epoch(0),
				PreviousVersion: phase0.Version{0},
				CurrentVersion:  phase0.Version{0},
			},
			spec.DataVersionAltair: {
				Epoch:           phase0.Epoch(10),
				PreviousVersion: phase0.Version{0},
				CurrentVersion:  phase0.Version{1},
			},
			spec.DataVersionBellatrix: {
				Epoch:           phase0.Epoch(20),
				PreviousVersion: phase0.Version{1},
				CurrentVersion:  phase0.Version{2},
			},
			spec.DataVersionCapella: {
				Epoch:           phase0.Epoch(30),
				PreviousVersion: phase0.Version{2},
				CurrentVersion:  phase0.Version{3},
			},
			spec.DataVersionDeneb: {
				Epoch:           phase0.Epoch(40),
				PreviousVersion: phase0.Version{3},
				CurrentVersion:  phase0.Version{4},
			},
			spec.DataVersionElectra: {
				Epoch:           phase0.Epoch(50),
				PreviousVersion: phase0.Version{4},
				CurrentVersion:  phase0.Version{5},
			},
			spec.DataVersionFulu: {
				Epoch:           phase0.Epoch(60),
				PreviousVersion: phase0.Version{5},
				CurrentVersion:  phase0.Version{6},
			},
		},
	}

	tests := []struct {
		epoch   phase0.Epoch
		version spec.DataVersion
		fork    phase0.Fork
	}{
		{epoch: 0, version: spec.DataVersionPhase0, fork: phase0.Fork{
			PreviousVersion: phase0.Version{0},
			CurrentVersion:  phase0.Version{0},
			Epoch:           0,
		}},
		{epoch: 9, version: spec.DataVersionPhase0, fork: phase0.Fork{
			PreviousVersion: phase0.Version{0},
			CurrentVersion:  phase0.Version{0},
			Epoch:           0,
		}},
		{epoch: 10, version: spec.DataVersionAltair, fork: phase0.Fork{
			Epoch:           phase0.Epoch(10),
			PreviousVersion: phase0.Version{0},
			CurrentVersion:  phase0.Version{1},
		}},
		{epoch: 15, version: spec.DataVersionAltair, fork: phase0.Fork{
			Epoch:           phase0.Epoch(10),
			PreviousVersion: phase0.Version{0},
			CurrentVersion:  phase0.Version{1},
		}},
		{epoch: 20, version: spec.DataVersionBellatrix, fork: phase0.Fork{
			Epoch:           phase0.Epoch(20),
			PreviousVersion: phase0.Version{1},
			CurrentVersion:  phase0.Version{2},
		}},
		{epoch: 25, version: spec.DataVersionBellatrix, fork: phase0.Fork{
			Epoch:           phase0.Epoch(20),
			PreviousVersion: phase0.Version{1},
			CurrentVersion:  phase0.Version{2},
		}},
		{epoch: 30, version: spec.DataVersionCapella, fork: phase0.Fork{
			Epoch:           phase0.Epoch(30),
			PreviousVersion: phase0.Version{2},
			CurrentVersion:  phase0.Version{3},
		}},
		{epoch: 35, version: spec.DataVersionCapella, fork: phase0.Fork{
			Epoch:           phase0.Epoch(30),
			PreviousVersion: phase0.Version{2},
			CurrentVersion:  phase0.Version{3},
		}},
		{epoch: 40, version: spec.DataVersionDeneb, fork: phase0.Fork{
			Epoch:           phase0.Epoch(40),
			PreviousVersion: phase0.Version{3},
			CurrentVersion:  phase0.Version{4},
		}},
		{epoch: 45, version: spec.DataVersionDeneb, fork: phase0.Fork{
			Epoch:           phase0.Epoch(40),
			PreviousVersion: phase0.Version{3},
			CurrentVersion:  phase0.Version{4},
		}},
		{epoch: 50, version: spec.DataVersionElectra, fork: phase0.Fork{
			Epoch:           phase0.Epoch(50),
			PreviousVersion: phase0.Version{4},
			CurrentVersion:  phase0.Version{5},
		}},
		{epoch: 55, version: spec.DataVersionElectra, fork: phase0.Fork{
			Epoch:           phase0.Epoch(50),
			PreviousVersion: phase0.Version{4},
			CurrentVersion:  phase0.Version{5},
		}},
		{epoch: 60, version: spec.DataVersionFulu, fork: phase0.Fork{
			Epoch:           phase0.Epoch(60),
			PreviousVersion: phase0.Version{5},
			CurrentVersion:  phase0.Version{6},
		}},
		{epoch: 65, version: spec.DataVersionFulu, fork: phase0.Fork{
			Epoch:           phase0.Epoch(60),
			PreviousVersion: phase0.Version{5},
			CurrentVersion:  phase0.Version{6},
		}},
	}

	for _, tc := range tests {
		version, fork := config.ForkAtEpoch(tc.epoch)
		require.Equal(t, tc.version, version, "Wrong version")
		require.NotNil(t, tc.fork, fork, "Nil fork")
		require.Equal(t, tc.fork, *fork, "Wrong fork")
	}
}

// TestForkAtEpochGloas verifies that a scheduled Gloas fork is returned from its epoch on, while an
// unscheduled (far-future) or absent Gloas entry keeps Fulu as the latest fork.
func TestForkAtEpochGloas(t *testing.T) {
	fuluFork := phase0.Fork{Epoch: 60, PreviousVersion: phase0.Version{5}, CurrentVersion: phase0.Version{6}}
	gloasFork := phase0.Fork{Epoch: 70, PreviousVersion: phase0.Version{6}, CurrentVersion: phase0.Version{7}}
	newConfig := func(gloas *phase0.Fork) *Beacon {
		forks := map[spec.DataVersion]phase0.Fork{
			spec.DataVersionPhase0:    {Epoch: 0},
			spec.DataVersionAltair:    {Epoch: 10, CurrentVersion: phase0.Version{1}},
			spec.DataVersionBellatrix: {Epoch: 20, PreviousVersion: phase0.Version{1}, CurrentVersion: phase0.Version{2}},
			spec.DataVersionCapella:   {Epoch: 30, PreviousVersion: phase0.Version{2}, CurrentVersion: phase0.Version{3}},
			spec.DataVersionDeneb:     {Epoch: 40, PreviousVersion: phase0.Version{3}, CurrentVersion: phase0.Version{4}},
			spec.DataVersionElectra:   {Epoch: 50, PreviousVersion: phase0.Version{4}, CurrentVersion: phase0.Version{5}},
			spec.DataVersionFulu:      fuluFork,
		}
		if gloas != nil {
			forks[DataVersionGloas] = *gloas
		}
		return &Beacon{Forks: forks}
	}

	t.Run("scheduled", func(t *testing.T) {
		config := newConfig(&gloasFork)

		version, fork := config.ForkAtEpoch(69)
		require.Equal(t, spec.DataVersionFulu, version)
		require.Equal(t, fuluFork, *fork)

		version, fork = config.ForkAtEpoch(70)
		require.Equal(t, DataVersionGloas, version)
		require.Equal(t, gloasFork, *fork)

		version, fork = config.ForkAtEpoch(1_000_000)
		require.Equal(t, DataVersionGloas, version)
		require.Equal(t, gloasFork, *fork)
	})

	t.Run("far future", func(t *testing.T) {
		farFuture := gloasFork
		farFuture.Epoch = math.MaxUint64
		config := newConfig(&farFuture)

		version, fork := config.ForkAtEpoch(1_000_000)
		require.Equal(t, spec.DataVersionFulu, version)
		require.Equal(t, fuluFork, *fork)
	})

	t.Run("absent", func(t *testing.T) {
		config := newConfig(nil)

		version, fork := config.ForkAtEpoch(1_000_000)
		require.Equal(t, spec.DataVersionFulu, version)
		require.Equal(t, fuluFork, *fork)
	})
}

func TestSyncCommitteePeriodHelpers(t *testing.T) {
	config := &Beacon{
		SlotsPerEpoch:                32,
		EpochsPerSyncCommitteePeriod: 8, // 8 * 32 = 256 slots per period
	}

	tests := []struct {
		name               string
		period             uint64
		firstEpoch         phase0.Epoch
		lastActionableSlot phase0.Slot
		firstNextSlot      phase0.Slot
	}{
		{
			name:               "first period",
			period:             0,
			firstEpoch:         0,
			firstNextSlot:      256,
			lastActionableSlot: 254,
		},
		{
			name:               "second period",
			period:             1,
			firstEpoch:         8,
			firstNextSlot:      512,
			lastActionableSlot: 510,
		},
		{
			name:               "third period",
			period:             2,
			firstEpoch:         16,
			firstNextSlot:      768,
			lastActionableSlot: 766,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.firstEpoch, config.FirstEpochOfSyncPeriod(tc.period))
			require.Equal(t, tc.firstNextSlot, config.FirstSlotAtEpoch(config.FirstEpochOfSyncPeriod(tc.period+1)))
			require.Equal(t, tc.lastActionableSlot, config.LastActionableSlotOfSyncPeriod(tc.period))
			require.Equal(t, tc.firstNextSlot-2, config.LastActionableSlotOfSyncPeriod(tc.period))

			// On duty: the period's committee through its last actionable slot, the next one after it.
			require.Equal(t, tc.period, config.SyncCommitteeDutyPeriodAtSlot(tc.lastActionableSlot))
			require.Equal(t, tc.period+1, config.SyncCommitteeDutyPeriodAtSlot(tc.lastActionableSlot+1))
			require.Equal(t, tc.period+1, config.SyncCommitteeDutyPeriodAtSlot(tc.firstNextSlot))
		})
	}

	// Period 0's committee is on duty from genesis.
	require.Equal(t, uint64(0), config.SyncCommitteeDutyPeriodAtSlot(0))
}

// EstimatedEpochAtTime counts the whole epochs since genesis: an epoch begins at its first slot's start and lasts
// to the last nanosecond before the next epoch's. A time before genesis has no epoch and panics.
func TestEstimatedEpochAtTime(t *testing.T) {
	config := &Beacon{SlotDuration: 12 * time.Second, SlotsPerEpoch: 32, GenesisTime: time.Unix(1606824023, 0)}
	const epochDuration = 32 * 12 * time.Second

	for _, tc := range []struct {
		sinceGenesis time.Duration
		want         phase0.Epoch
	}{
		{sinceGenesis: 0, want: 0},
		{sinceGenesis: 12 * time.Second, want: 0},
		{sinceGenesis: epochDuration - time.Nanosecond, want: 0},
		{sinceGenesis: epochDuration, want: 1},
		{sinceGenesis: 1000*epochDuration + 31*12*time.Second, want: 1000},
		{sinceGenesis: 1001*epochDuration - time.Nanosecond, want: 1000},
		{sinceGenesis: 1001 * epochDuration, want: 1001},
	} {
		require.Equal(t, tc.want, config.EstimatedEpochAtTime(config.GenesisTime.Add(tc.sinceGenesis)), "%v after genesis", tc.sinceGenesis)
	}

	require.Panics(t, func() { config.EstimatedEpochAtTime(config.GenesisTime.Add(-time.Nanosecond)) })
}

// SlotStartTime panics, rather than wrap around, on a slot whose offset from genesis overflows time.Duration:
// at 12s slots, slot 2^62 would wrap to exactly the genesis time.
func TestSlotStartTime_Range(t *testing.T) {
	config := &Beacon{SlotDuration: 12 * time.Second, GenesisTime: time.Unix(1606824023, 0)}
	lastSlot := phase0.Slot(math.MaxInt64 / int64(config.SlotDuration))

	require.Equal(t, config.GenesisTime.Add(time.Duration(lastSlot)*config.SlotDuration), config.SlotStartTime(lastSlot))

	for _, slot := range []phase0.Slot{lastSlot + 1, 1 << 62, math.MaxInt64, 1 << 63, math.MaxUint64} {
		require.Panics(t, func() { config.SlotStartTime(slot) }, "slot %d", slot)
	}
}

// EpochDuration panics, rather than wrap around, where an epoch's length overflows time.Duration.
func TestEpochDuration_Range(t *testing.T) {
	maxSlotsPerEpoch := uint64(math.MaxInt64 / int64(12*time.Second))
	config := &Beacon{SlotDuration: 12 * time.Second, SlotsPerEpoch: maxSlotsPerEpoch}

	require.Equal(t, time.Duration(maxSlotsPerEpoch)*config.SlotDuration, config.EpochDuration())

	for _, slotsPerEpoch := range []uint64{maxSlotsPerEpoch + 1, math.MaxInt64, 1 << 63, math.MaxUint64} {
		config.SlotsPerEpoch = slotsPerEpoch
		require.Panics(t, func() { config.EpochDuration() }, "%d slots per epoch", slotsPerEpoch)
	}
}
