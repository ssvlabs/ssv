package validator

import (
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/networkconfig"
	operatordatastore "github.com/ssvlabs/ssv/operator/datastore"
	"github.com/ssvlabs/ssv/operator/storage"
	"github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/ssvsigner/keys"
)

func TestWarnGasLimitDiffersFromSchedule(t *testing.T) {
	now := networkconfig.TestNetwork.EstimatedCurrentEpoch()
	withSchedule := func(entries ...networkconfig.GasLimitScheduleEntry) *networkconfig.Network {
		return withGasLimitSchedule(networkconfig.TestNetwork, entries...)
	}
	past := networkconfig.GasLimitScheduleEntry{Epoch: now - 10, GasLimit: 60_000_000}
	upcoming := networkconfig.GasLimitScheduleEntry{Epoch: now + 10, GasLimit: 100_000_000}
	superseded := networkconfig.GasLimitScheduleEntry{Epoch: now - 20, GasLimit: 30_000_000}
	fromUpcoming := "from epoch " + itoa(uint64(upcoming.Epoch)) + ": 100000000"

	tests := map[string]struct {
		cfg        *networkconfig.Network
		configured uint64
		differing  []string
		exceeded   []string
	}{
		"not configured":                   {cfg: withSchedule(past), configured: 0},
		"no schedule":                      {cfg: withSchedule(), configured: 300_000_000},
		"no network config":                {configured: 300_000_000},
		"equal to the only value":          {cfg: withSchedule(past), configured: 60_000_000},
		"a superseded entry doesn't count": {cfg: withSchedule(superseded, past), configured: 60_000_000},
		"equal to the current value, below an upcoming one": {
			cfg: withSchedule(past, upcoming), configured: 60_000_000,
			differing: []string{fromUpcoming},
		},
		// The pre-schedule default, set explicitly: operators who leave the gas limit unset sign the scheduled value.
		"below the current value": {
			cfg: withSchedule(past), configured: 36_000_000,
			differing: []string{"current: 60000000"},
		},
		"before the first entry, differs from it": {
			cfg: withSchedule(upcoming), configured: 36_000_000,
			differing: []string{fromUpcoming},
		},
		"above the current value": {
			cfg: withSchedule(past, upcoming), configured: 80_000_000,
			differing: []string{"current: 60000000", fromUpcoming},
			exceeded:  []string{"current: 60000000"},
		},
		"above an upcoming value only": {
			cfg: withSchedule(networkconfig.GasLimitScheduleEntry{Epoch: past.Epoch, GasLimit: 200_000_000}, upcoming), configured: 150_000_000,
			differing: []string{"current: 200000000", fromUpcoming},
			exceeded:  []string{fromUpcoming},
		},
		"above both": {
			cfg: withSchedule(past, upcoming), configured: 300_000_000,
			differing: []string{"current: 60000000", fromUpcoming},
			exceeded:  []string{"current: 60000000", fromUpcoming},
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			warnGasLimitDiffersFromSchedule(zap.New(core), tt.cfg, tt.configured)
			if tt.differing == nil {
				require.Zero(t, logs.Len())
				return
			}
			require.Equal(t, 1, logs.Len())
			entry := logs.All()[0]
			require.Equal(t, zapcore.WarnLevel, entry.Level)
			require.Contains(t, entry.Message, "has to configure the same value")
			require.EqualValues(t, tt.configured, entry.ContextMap()["configured_gas_limit"])
			require.Equal(t, toAny(tt.differing), entry.ContextMap()["differing_schedule_entries"])
			if tt.exceeded == nil {
				require.Contains(t, entry.Message, "differs from the network's scheduled gas limit")
				require.NotContains(t, entry.ContextMap(), "exceeded_schedule_entries")
				return
			}
			require.Contains(t, entry.Message, "exceeds the network's scheduled gas limit")
			require.Equal(t, toAny(tt.exceeded), entry.ContextMap()["exceeded_schedule_entries"])
		})
	}
}

// ExperimentalGasLimit is warned about only when the node starts past the Gloas fork, where it no longer applies. The
// warning includes the schedule's current value, if any.
func TestWarnPreGloasGasLimitIgnored(t *testing.T) {
	now := networkconfig.TestNetwork.EstimatedCurrentEpoch()
	scheduleEntry := networkconfig.GasLimitScheduleEntry{Epoch: now - 10, GasLimit: 200_000_000}
	tests := map[string]struct {
		cfg        *networkconfig.Network
		configured uint64
		warn       bool
		scheduled  uint64 // 0: no scheduled_gas_limit field
	}{
		"not configured, past Gloas":   {cfg: networkconfig.TestNetworkWithGloas(now - 10)},
		"no network config":            {configured: 60_000_000},
		"no Gloas fork":                {cfg: networkconfig.TestNetwork, configured: 60_000_000},
		"Gloas unscheduled":            {cfg: networkconfig.TestNetworkWithGloas(networkconfig.FarFutureEpoch), configured: 60_000_000},
		"Gloas scheduled, not reached": {cfg: networkconfig.TestNetworkWithGloas(now + 10), configured: 60_000_000},
		"past Gloas":                   {cfg: networkconfig.TestNetworkWithGloas(now - 10), configured: 60_000_000, warn: true},
		"at the Gloas epoch":           {cfg: networkconfig.TestNetworkWithGloas(now), configured: 60_000_000, warn: true},
		"past Gloas, with a schedule": {
			cfg:        withGasLimitSchedule(networkconfig.TestNetworkWithGloas(now-10), scheduleEntry),
			configured: 60_000_000,
			warn:       true,
			scheduled:  scheduleEntry.GasLimit,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			warnPreGloasGasLimitIgnored(zap.New(core), tt.cfg, tt.configured)
			if !tt.warn {
				require.Zero(t, logs.Len())
				return
			}
			require.Equal(t, 1, logs.Len())
			entry := logs.All()[0]
			require.Equal(t, zapcore.WarnLevel, entry.Level)
			require.Contains(t, entry.Message, "has no effect from the Gloas fork on")
			require.Contains(t, entry.Message, "ExperimentalGasLimitEPBS")
			require.EqualValues(t, tt.configured, entry.ContextMap()["configured_gas_limit"])
			if tt.scheduled == 0 {
				require.NotContains(t, entry.ContextMap(), "scheduled_gas_limit")
				return
			}
			require.EqualValues(t, tt.scheduled, entry.ContextMap()["scheduled_gas_limit"])
		})
	}
}

// NewController checks each setting once, with the node's logger: ExperimentalGasLimitEPBS against the schedule, and
// ExperimentalGasLimit only past the Gloas fork.
func TestNewController_GasLimitWarnings(t *testing.T) {
	const (
		exceedsSchedule = "exceeds the network's scheduled gas limit"
		noEffect        = "has no effect from the Gloas fork on"
	)
	withSchedule := func(network *networkconfig.Network) *networkconfig.Network {
		return withGasLimitSchedule(network, networkconfig.GasLimitScheduleEntry{Epoch: 0, GasLimit: 60_000_000})
	}
	tests := map[string]struct {
		cfg                       *networkconfig.Network
		gasLimit, gasLimitEPBS    uint64
		wantExceeds, wantNoEffect bool
	}{
		"post-Gloas setting above the schedule": {
			cfg: withSchedule(networkconfig.TestNetwork), gasLimitEPBS: 300_000_000, wantExceeds: true,
		},
		"pre-Gloas setting isn't compared with the schedule": {
			cfg: withSchedule(networkconfig.TestNetwork), gasLimit: 300_000_000,
		},
		"pre-Gloas setting past the Gloas fork": {
			cfg: withSchedule(networkconfig.TestNetworkWithGloas(0)), gasLimit: 300_000_000, wantNoEffect: true,
		},
		"both settings past the Gloas fork": {
			cfg:          withSchedule(networkconfig.TestNetworkWithGloas(0)),
			gasLimit:     300_000_000,
			gasLimitEPBS: 300_000_000,
			wantExceeds:  true,
			wantNoEffect: true,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			operatorDataStore := operatordatastore.New(buildOperatorData(1, "67Ce5c69260bd819B4e0AD13f4b873074D479811"))
			operatorSigner, err := keys.GeneratePrivateKey()
			require.NoError(t, err)
			_, logger, _, network, _, bc := setupCommonTestComponents(t, operatorSigner)
			db, err := getBaseStorage(logger)
			require.NoError(t, err)
			registryStorage, err := storage.NewNodeStorage(networkconfig.TestNetwork.Beacon, logger, db)
			require.NoError(t, err)

			core, logs := observer.New(zapcore.WarnLevel)
			control := NewController(zap.New(core), ControllerOptions{
				NetworkConfig:     tt.cfg,
				Beacon:            bc,
				FullNode:          true,
				Network:           network,
				OperatorDataStore: operatorDataStore,
				OperatorSigner:    types.NewSsvOperatorSigner(operatorSigner, operatorDataStore.GetOperatorID),
				RegistryStorage:   registryStorage,
				Context:           t.Context(),
				GasLimit:          tt.gasLimit,
				GasLimitEPBS:      tt.gasLimitEPBS,
			})
			defer control.Stop()
			require.Equal(t, tt.wantExceeds, logs.FilterMessageSnippet(exceedsSchedule).Len() == 1, "schedule warning")
			require.Equal(t, tt.wantNoEffect, logs.FilterMessageSnippet(noEffect).Len() == 1, "no-effect warning")
		})
	}
}

// withGasLimitSchedule returns a copy of network with the given gas-limit schedule.
func withGasLimitSchedule(network *networkconfig.Network, entries ...networkconfig.GasLimitScheduleEntry) *networkconfig.Network {
	ssvCfg := *network.SSV
	ssvCfg.GasLimitSchedule = entries
	return &networkconfig.Network{SSV: &ssvCfg, Beacon: network.Beacon}
}

func itoa(v uint64) string { return strconv.FormatUint(v, 10) }

// toAny is how a zap.Strings field reads back from an observed log's ContextMap.
func toAny(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}
