package goclient

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/beacon/goclient/mocks"
	"github.com/ssvlabs/ssv/networkconfig"
)

func TestParseGasLimitSchedule(t *testing.T) {
	type entries = []networkconfig.GasLimitScheduleEntry
	entry := func(epoch, gasLimit any) map[string]any { return map[string]any{"EPOCH": epoch, "GAS_LIMIT": gasLimit} }

	tests := map[string]struct {
		spec    map[string]any
		want    entries
		wantErr string
	}{
		"absent": {spec: map[string]any{}},
		"null":   {spec: map[string]any{gasLimitScheduleKey: nil}},
		"empty":  {spec: map[string]any{gasLimitScheduleKey: []any{}}},
		"single, as go-eth2-client parses decimal strings": {
			spec: map[string]any{gasLimitScheduleKey: []any{entry(uint64(143616), uint64(200_000_000))}},
			want: entries{{Epoch: 143616, GasLimit: 200_000_000}},
		},
		"multiple unsorted, mixed value encodings": {
			spec: map[string]any{gasLimitScheduleKey: []any{
				entry("300", float64(300_000_000)),
				entry(uint64(0), uint64(60_000_000)),
				map[string]any{"epoch": float64(100), "gas_limit": "100000000"},
			}},
			want: entries{{Epoch: 0, GasLimit: 60_000_000}, {Epoch: 100, GasLimit: 100_000_000}, {Epoch: 300, GasLimit: 300_000_000}},
		},
		"duplicate epoch": {
			spec:    map[string]any{gasLimitScheduleKey: []any{entry(uint64(10), uint64(1)), entry("10", uint64(2))}},
			wantErr: "duplicate epoch 10",
		},
		"zero gas limit":   {spec: map[string]any{gasLimitScheduleKey: []any{entry(uint64(10), uint64(0))}}, wantErr: "zero gas limit"},
		"not a list":       {spec: map[string]any{gasLimitScheduleKey: "200000000"}, wantErr: "is not a list"},
		"entry not object": {spec: map[string]any{gasLimitScheduleKey: []any{uint64(1)}}, wantErr: "entry 0 of type uint64 is not an object"},
		"missing gas limit": {
			spec:    map[string]any{gasLimitScheduleKey: []any{map[string]any{"EPOCH": uint64(1)}}},
			wantErr: "missing GAS_LIMIT",
		},
		"key given twice": {
			spec:    map[string]any{gasLimitScheduleKey: []any{map[string]any{"EPOCH": uint64(1), "epoch": uint64(2), "GAS_LIMIT": uint64(1)}}},
			wantErr: "EPOCH given more than once",
		},
		"hex value (go-eth2-client turns it into bytes)": {
			spec:    map[string]any{gasLimitScheduleKey: []any{entry([]byte{0x01}, uint64(1))}},
			wantErr: "EPOCH of type []uint8",
		},
		"negative number":    {spec: map[string]any{gasLimitScheduleKey: []any{entry(float64(-1), uint64(1))}}, wantErr: "not an exact unsigned integer"},
		"fractional number":  {spec: map[string]any{gasLimitScheduleKey: []any{entry(uint64(1), 1.5)}}, wantErr: "not an exact unsigned integer"},
		"inexact big number": {spec: map[string]any{gasLimitScheduleKey: []any{entry(uint64(1), float64(1<<60))}}, wantErr: "not an exact unsigned integer"},
		"non-decimal string": {spec: map[string]any{gasLimitScheduleKey: []any{entry("ten", uint64(1))}}, wantErr: "not a decimal unsigned integer"},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			got, err := parseGasLimitSchedule(tt.spec)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				require.Nil(t, got)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.want, got)
		})
	}
}

// newGasLimitScheduleBeaconNode is a mock beacon node whose spec serves GAS_LIMIT_SCHEDULE as the given JSON value,
// or leaves it out for a nil one.
func newGasLimitScheduleBeaconNode(t *testing.T, schedule json.RawMessage) string {
	srv := mocks.NewServerWithHandler(func(r *http.Request, resp mocks.Response) (mocks.Response, error) {
		if r.URL.Path != specPath || schedule == nil {
			return resp, nil
		}
		var spec struct {
			Data map[string]json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(resp.Body, &spec); err != nil {
			return resp, err
		}
		spec.Data[gasLimitScheduleKey] = schedule
		body, err := json.Marshal(spec)
		if err != nil {
			return resp, err
		}
		resp.Body = body
		return resp, nil
	})
	t.Cleanup(srv.Close)
	return srv.URL
}

// Through go-eth2-client's real spec parsing: the list of objects the beacon API serves reaches the node's config,
// and a malformed one is ignored with a warning rather than failing startup.
func TestFetchBeaconConfig_GasLimitSchedule(t *testing.T) {
	tests := map[string]struct {
		schedule json.RawMessage
		want     []networkconfig.GasLimitScheduleEntry
		warned   bool
	}{
		"absent": {},
		"empty":  {schedule: json.RawMessage(`[]`)},
		"decimal strings, as the beacon API serves them": {
			schedule: json.RawMessage(`[{"EPOCH":"143616","GAS_LIMIT":"200000000"}]`),
			want:     []networkconfig.GasLimitScheduleEntry{{Epoch: 143616, GasLimit: 200_000_000}},
		},
		"numbers, unsorted": {
			schedule: json.RawMessage(`[{"EPOCH":200,"GAS_LIMIT":300000000},{"EPOCH":100,"GAS_LIMIT":200000000}]`),
			want:     []networkconfig.GasLimitScheduleEntry{{Epoch: 100, GasLimit: 200_000_000}, {Epoch: 200, GasLimit: 300_000_000}},
		},
		"duplicate epoch": {
			schedule: json.RawMessage(`[{"EPOCH":"100","GAS_LIMIT":"1"},{"EPOCH":"100","GAS_LIMIT":"2"}]`),
			warned:   true,
		},
		"malformed": {schedule: json.RawMessage(`{"EPOCH":"100"}`), warned: true},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			core, logs := observer.New(zapcore.WarnLevel)
			client, err := New(t.Context(), zap.New(core), Options{
				BeaconNodeAddr: newGasLimitScheduleBeaconNode(t, tt.schedule),
				CommonTimeout:  400 * time.Millisecond,
				LongTimeout:    500 * time.Millisecond,
			})
			require.NoError(t, err, "a gas-limit schedule never fails startup")
			require.Equal(t, tt.want, client.BeaconConfig().GasLimitSchedule)
			warnings := logs.FilterMessageSnippet("malformed GAS_LIMIT_SCHEDULE").Len()
			if tt.warned {
				require.Equal(t, 1, warnings)
			} else {
				require.Zero(t, warnings)
			}
		})
	}
}

// A client whose gas-limit schedule differs from the node's is on the same chain, so it is served from as usual,
// but the difference is an error: operators that disagree on the schedule sign different proposer preferences.
func TestGasLimitScheduleMismatch(t *testing.T) {
	withSchedule := func(entries ...networkconfig.GasLimitScheduleEntry) *networkconfig.Beacon {
		b := *networkconfig.TestNetwork.Beacon
		b.GasLimitSchedule = entries
		return &b
	}
	scheduled := networkconfig.GasLimitScheduleEntry{Epoch: 100, GasLimit: 200_000_000}

	t.Run("applyBeaconConfig", func(t *testing.T) {
		ours := withSchedule(scheduled)
		gc, logs := newLagTestClient(ours)

		got, err := gc.applyBeaconConfig(t.Context(), clientAt("http://same:5052"), withSchedule(scheduled))
		require.NoError(t, err)
		require.Same(t, ours, got)
		require.Zero(t, logs.Len())

		got, err = gc.applyBeaconConfig(t.Context(), clientAt("http://none:5052"), withSchedule())
		require.NoError(t, err, "not a beacon config misalign")
		require.Same(t, ours, got, "the node keeps its schedule")
		alarms := logs.FilterMessageSnippet("GAS_LIMIT_SCHEDULE differs from the node's")
		require.Equal(t, 1, alarms.Len())
		require.Equal(t, zapcore.ErrorLevel, alarms.All()[0].Level)
		require.Equal(t, "http://none:5052", alarms.All()[0].ContextMap()["address"])
	})

	t.Run("checkForkSchedule", func(t *testing.T) {
		gc, logs := newLagTestClient(withSchedule())

		gc.checkForkSchedule("http://same:5052", withSchedule(), true)
		require.Zero(t, logs.Len())

		gc.checkForkSchedule("http://upgraded:5052", withSchedule(scheduled), true)
		require.Equal(t, 1, logs.FilterMessageSnippet("GAS_LIMIT_SCHEDULE differs from the node's").Len())
		require.Zero(t, logs.FilterMessageSnippet("no longer matches the node's").Len(), "not a config mismatch")
	})
}
