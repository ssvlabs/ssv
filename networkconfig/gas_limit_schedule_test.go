package networkconfig

import (
	"encoding/json"
	"testing"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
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

func TestSSV_ScheduledGasLimit(t *testing.T) {
	t.Run("no schedule", func(t *testing.T) {
		b := &SSV{}
		for _, epoch := range []phase0.Epoch{0, 143616, FarFutureEpoch} {
			_, ok := b.ScheduledGasLimit(epoch)
			require.False(t, ok, "epoch %d", epoch)
		}
	})

	b := &SSV{GasLimitSchedule: []GasLimitScheduleEntry{{Epoch: 100, GasLimit: 60_000_000}, {Epoch: 200, GasLimit: 200_000_000}}}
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
		gasLimit, ok := (&SSV{GasLimitSchedule: []GasLimitScheduleEntry{{Epoch: 0, GasLimit: 1}}}).ScheduledGasLimit(0)
		require.True(t, ok)
		require.Equal(t, uint64(1), gasLimit)
	})

	t.Run("a later entry applies even if lower", func(t *testing.T) {
		lowered := &SSV{GasLimitSchedule: []GasLimitScheduleEntry{{Epoch: 100, GasLimit: 200_000_000}, {Epoch: 200, GasLimit: 60_000_000}}}
		gasLimit, ok := lowered.ScheduledGasLimit(200)
		require.True(t, ok)
		require.Equal(t, uint64(60_000_000), gasLimit)
	})
}

// The schedule is read from the SSV network config, including a custom network's YAML, and validated there.
func TestSSVConfig_GasLimitSchedule(t *testing.T) {
	t.Run("YAML, unsorted, comes back sorted", func(t *testing.T) {
		var cfg SSV
		require.NoError(t, yaml.Unmarshal([]byte(`
DomainType: "0x01020304"
DiscoveryProtocolID: "0x05060708090a"
GasLimitSchedule:
  - Epoch: 200
    GasLimit: 200000000
  - Epoch: 100
    GasLimit: 60000000
`), &cfg))
		require.Equal(t, []GasLimitScheduleEntry{{100, 60_000_000}, {200, 200_000_000}}, cfg.GasLimitSchedule)

		out, err := yaml.Marshal(&cfg)
		require.NoError(t, err)
		var back SSV
		require.NoError(t, yaml.Unmarshal(out, &back))
		require.Equal(t, cfg.GasLimitSchedule, back.GasLimitSchedule)
	})

	t.Run("JSON round trip", func(t *testing.T) {
		out, err := json.Marshal(HoodiSSV)
		require.NoError(t, err)
		var back SSV
		require.NoError(t, json.Unmarshal(out, &back))
		require.Equal(t, HoodiSSV.GasLimitSchedule, back.GasLimitSchedule)
	})

	t.Run("absent: no schedule", func(t *testing.T) {
		var cfg SSV
		require.NoError(t, yaml.Unmarshal([]byte("DomainType: \"0x01020304\"\nDiscoveryProtocolID: \"0x05060708090a\"\n"), &cfg))
		require.Nil(t, cfg.GasLimitSchedule)
		_, ok := cfg.ScheduledGasLimit(FarFutureEpoch)
		require.False(t, ok)
	})

	for name, schedule := range map[string]string{
		"duplicate epoch": "[{Epoch: 1, GasLimit: 2}, {Epoch: 1, GasLimit: 3}]",
		"zero gas limit":  "[{Epoch: 1, GasLimit: 0}]",
	} {
		t.Run("rejects "+name, func(t *testing.T) {
			var cfg SSV
			err := yaml.Unmarshal([]byte("DomainType: \"0x01020304\"\nDiscoveryProtocolID: \"0x05060708090a\"\nGasLimitSchedule: "+schedule+"\n"), &cfg)
			require.ErrorContains(t, err, "invalid gas limit schedule")
		})
	}
}

// The shipped schedules are valid and match the upstream network configs (eth-clients/{hoodi,sepolia,mainnet}).
func TestShippedGasLimitSchedules(t *testing.T) {
	for _, cfg := range supportedSSVConfigs {
		schedule, err := NewGasLimitSchedule(cfg.GasLimitSchedule)
		require.NoError(t, err, cfg.Name)
		require.Equal(t, schedule, cfg.GasLimitSchedule, "%s: sorted", cfg.Name)
	}
	hoodi := []GasLimitScheduleEntry{{Epoch: 143616, GasLimit: 200_000_000}}
	require.Equal(t, hoodi, HoodiSSV.GasLimitSchedule)
	require.Equal(t, hoodi, HoodiStageSSV.GasLimitSchedule)
	require.Equal(t, []GasLimitScheduleEntry{{Epoch: 353024, GasLimit: 200_000_000}}, SepoliaSSV.GasLimitSchedule)
	require.Equal(t, []GasLimitScheduleEntry{{Epoch: 505600, GasLimit: 200_000_000}}, MainnetSSV.GasLimitSchedule)
}
