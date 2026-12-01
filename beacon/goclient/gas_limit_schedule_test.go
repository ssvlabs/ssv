package goclient

import (
	"encoding/json"
	"errors"
	"fmt"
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
// and a malformed one is ignored with an error log, once, rather than failing startup.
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
			malformed := logs.FilterMessageSnippet("malformed GAS_LIMIT_SCHEDULE")
			if !tt.warned {
				require.Zero(t, malformed.Len())
				return
			}
			require.Equal(t, 1, malformed.Len())
			entry := malformed.All()[0]
			require.Equal(t, zapcore.ErrorLevel, entry.Level, "dropping the schedule changes the value the operator signs")
			require.Contains(t, entry.Message, "this client's schedule is ignored")
			require.Contains(t, entry.Message, "the cluster may miss quorum on proposer preferences")
			require.NotContains(t, entry.Message, "36000000", "the default gas limit isn't restated here")

			// The 5-minute recheck re-reads every client's config: the same error isn't logged again.
			for range 3 {
				cfg, err := client.fetchBeaconConfig(t.Context(), client.clients[0])
				require.NoError(t, err)
				require.Nil(t, cfg.GasLimitSchedule)
			}
			require.Equal(t, 1, malformed.Len())
		})
	}
}

// A malformed schedule is logged once per client and distinct error, and logged again after it was fixed and broke
// again.
func TestReportMalformedGasLimitSchedule(t *testing.T) {
	gc, logs := newLagTestClient(networkconfig.TestNetwork.Beacon)
	errorsLogged := func() int { return logs.FilterMessageSnippet("malformed GAS_LIMIT_SCHEDULE").Len() }
	bn := clientAt("http://bn:5052")
	duplicate := errors.New("duplicate epoch 10")

	gc.reportMalformedGasLimitSchedule(bn, nil)
	require.Zero(t, errorsLogged())

	gc.reportMalformedGasLimitSchedule(bn, duplicate)
	gc.reportMalformedGasLimitSchedule(bn, errors.New("duplicate epoch 10"))
	require.Equal(t, 1, errorsLogged(), "the same error text is logged once")

	gc.reportMalformedGasLimitSchedule(clientAt("http://bn:5052"), duplicate)
	require.Equal(t, 2, errorsLogged(), "another client is logged on its own")

	gc.reportMalformedGasLimitSchedule(bn, errors.New("zero gas limit at epoch 10"))
	require.Equal(t, 3, errorsLogged(), "a different error is logged")

	gc.reportMalformedGasLimitSchedule(bn, nil)
	gc.reportMalformedGasLimitSchedule(bn, duplicate)
	require.Equal(t, 4, errorsLogged(), "fixed, then broken again: logged again")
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
		require.Contains(t, alarms.All()[0].Message, "the client the node took its schedule from (gas_limit_schedule_source",
			"the schedule may come from a client other than the config source")
		require.NotContains(t, alarms.All()[0].Message, "config source")
	})

	t.Run("checkForkSchedule", func(t *testing.T) {
		gc, logs := newLagTestClient(withSchedule())

		gc.checkForkSchedule(clientAt("http://same:5052"), withSchedule(), true)
		require.Zero(t, logs.Len())

		gc.checkForkSchedule(clientAt("http://upgraded:5052"), withSchedule(scheduled), true)
		require.Equal(t, 1, logs.FilterMessageSnippet("GAS_LIMIT_SCHEDULE differs from the node's").Len())
		require.Zero(t, logs.FilterMessageSnippet("no longer matches the node's").Len(), "not a config mismatch")
	})

	t.Run("only what can still change a signed value, once per client and difference", func(t *testing.T) {
		now := networkconfig.TestNetwork.EstimatedCurrentEpoch()
		current := networkconfig.GasLimitScheduleEntry{Epoch: now - 5, GasLimit: 60_000_000}
		upcoming := networkconfig.GasLimitScheduleEntry{Epoch: now + 5, GasLimit: 100_000_000}
		gc, logs := newLagTestClient(withSchedule(current, upcoming))
		alarms := func() int { return logs.FilterMessageSnippet("GAS_LIMIT_SCHEDULE differs from the node's").Len() }
		client := clientAt("http://bn:5052")

		superseded := networkconfig.GasLimitScheduleEntry{Epoch: now - 10, GasLimit: 30_000_000}
		gc.checkForkSchedule(client, withSchedule(superseded, current, upcoming), true)
		gc.checkForkSchedule(client, withSchedule(networkconfig.GasLimitScheduleEntry{Epoch: now - 1, GasLimit: 60_000_000}, upcoming), true)
		require.Zero(t, alarms(), "a superseded entry, or when the current value took effect, can't change a signed value")

		lacking := withSchedule(current)
		gc.checkForkSchedule(client, lacking, true)
		require.Equal(t, 1, alarms())
		fields := logs.FilterMessageSnippet("GAS_LIMIT_SCHEDULE differs from the node's").All()[0].ContextMap()
		require.Equal(t, fmt.Sprintf("current: 60000000, from epoch %d: 100000000", upcoming.Epoch), fields["node_gas_limit_schedule"])
		require.Equal(t, "current: 60000000", fields["client_gas_limit_schedule"])
		require.Equal(t, "http://first:5052", fields["gas_limit_schedule_source"])

		for range 3 {
			gc.checkForkSchedule(client, lacking, true) // the 5-minute recheck
		}
		_, err := gc.applyBeaconConfig(t.Context(), client, lacking) // a reconnection
		require.NoError(t, err)
		require.Equal(t, 1, alarms(), "the same difference is logged once")

		gc.checkForkSchedule(clientAt("http://bn:5052"), lacking, true)
		require.Equal(t, 2, alarms(), "another client at the same (masked) address is logged on its own")

		gc.checkForkSchedule(client, withSchedule(), true)
		require.Equal(t, 3, alarms(), "a different difference is logged")

		gc.checkForkSchedule(client, withSchedule(current, upcoming), true)
		gc.checkForkSchedule(client, withSchedule(), true)
		require.Equal(t, 4, alarms(), "back in line, then differing again: logged again")
	})
}

// At startup the gas-limit schedule doesn't depend on which client reports first: among the clients that share the
// chosen config, a schedule beats none (a client gains it by being upgraded), and of two different schedules the one
// taken is kept, with an error naming both clients.
func TestChooseBeaconConfig_GasLimitSchedule(t *testing.T) {
	withSchedule := func(entries ...networkconfig.GasLimitScheduleEntry) *networkconfig.Beacon {
		b := *networkconfig.TestNetwork.Beacon
		b.GasLimitSchedule = entries
		return &b
	}
	now := networkconfig.TestNetwork.EstimatedCurrentEpoch()
	scheduleA := []networkconfig.GasLimitScheduleEntry{{Epoch: now + 10, GasLimit: 200_000_000}}
	scheduleB := []networkconfig.GasLimitScheduleEntry{{Epoch: now + 10, GasLimit: 300_000_000}}

	// chooseInOrder configures a client http://bn<i>:5052 per config, in order, and has them report in reportOrder
	// (indexes into configured).
	chooseInOrder := func(t *testing.T, configured []*networkconfig.Beacon, reportOrder ...int) (*GoClient, *observer.ObservedLogs) {
		t.Helper()
		gc, logs := newChoiceTestClient(len(configured))
		for i := range configured {
			gc.clients[i] = clientAt(fmt.Sprintf("http://bn%d:5052", i))
		}
		for _, i := range reportOrder {
			require.True(t, gc.offerBeaconConfig(gc.clients[i], configured[i]))
		}
		require.NoError(t, gc.chooseBeaconConfig(t.Context(), time.Minute, time.Minute))
		return gc, logs
	}
	// choose has the clients report in the configured order.
	choose := func(t *testing.T, reported ...*networkconfig.Beacon) (*GoClient, *observer.ObservedLogs) {
		t.Helper()
		order := make([]int, len(reported))
		for i := range order {
			order[i] = i
		}
		return chooseInOrder(t, reported, order...)
	}

	t.Run("the client without a schedule reports first", func(t *testing.T) {
		none, scheduled := withSchedule(), withSchedule(scheduleA...)
		gc, logs := choose(t, none, scheduled)

		got := gc.getBeaconConfig()
		require.Equal(t, scheduleA, got.GasLimitSchedule, "the schedule is taken from the other client")
		require.NotSame(t, none, got, "a copy: the reported config is shared with its client's activation hook")
		require.Nil(t, none.GasLimitSchedule, "the reported config is left as it was")
		require.NoError(t, got.AssertSame(none), "otherwise the chosen config")
		require.Equal(t, "http://bn0:5052", gc.beaconConfigSource)
		require.Equal(t, "http://bn1:5052", gc.gasLimitScheduleSource)
		require.Zero(t, logs.FilterLevelExact(zapcore.ErrorLevel).Len())

		// The client without the schedule is the one flagged when checked against the node's config.
		_, err := gc.applyBeaconConfig(t.Context(), clientAt("http://bn0:5052"), none)
		require.NoError(t, err)
		require.Equal(t, 1, logs.FilterMessageSnippet("GAS_LIMIT_SCHEDULE differs from the node's").Len())
	})

	t.Run("the client with a schedule reports first", func(t *testing.T) {
		scheduled := withSchedule(scheduleA...)
		gc, logs := choose(t, scheduled, withSchedule())

		require.Same(t, scheduled, gc.getBeaconConfig())
		require.Equal(t, "http://bn0:5052", gc.gasLimitScheduleSource)
		require.Zero(t, logs.FilterLevelExact(zapcore.ErrorLevel).Len())
	})

	t.Run("a client on another config doesn't lend its schedule", func(t *testing.T) {
		other := withSchedule(scheduleA...)
		other.Name = "devnet"
		gc, _ := choose(t, withSchedule(), other)

		require.Nil(t, gc.getBeaconConfig().GasLimitSchedule)
		require.Equal(t, "none", gc.gasLimitScheduleSource, "no client the node's config came from served a schedule")
	})

	t.Run("no client serves a schedule: no source, logged as none", func(t *testing.T) {
		gc, logs := choose(t, withSchedule(), withSchedule())
		require.Nil(t, gc.getBeaconConfig().GasLimitSchedule)
		require.Equal(t, "none", gc.gasLimitScheduleSource)
		initialized := logs.FilterMessageSnippet("beacon config has been initialized").All()
		require.Len(t, initialized, 1)
		require.Equal(t, "none", initialized[0].ContextMap()["gas_limit_schedule_source"])

		gc.checkForkSchedule(clientAt("http://bn2:5052"), withSchedule(scheduleA...), true)
		mismatches := logs.FilterMessageSnippet("GAS_LIMIT_SCHEDULE differs from the node's").All()
		require.Len(t, mismatches, 1)
		require.Equal(t, "none", mismatches[0].ContextMap()["gas_limit_schedule_source"])
	})

	t.Run("a schedule that extends another wins, whichever reports first", func(t *testing.T) {
		base := []networkconfig.GasLimitScheduleEntry{{Epoch: now + 10, GasLimit: 60_000_000}}
		extended := []networkconfig.GasLimitScheduleEntry{{Epoch: now + 10, GasLimit: 60_000_000}, {Epoch: now + 20, GasLimit: 100_000_000}}
		for _, configured := range [][]*networkconfig.Beacon{
			{withSchedule(base...), withSchedule(extended...)},
			{withSchedule(extended...), withSchedule(base...)},
		} {
			extendedAt := "http://bn1:5052"
			if len(configured[0].GasLimitSchedule) == 2 {
				extendedAt = "http://bn0:5052"
			}
			for _, reportOrder := range [][]int{{0, 1}, {1, 0}} {
				gc, logs := chooseInOrder(t, configured, reportOrder...)
				require.Equal(t, extended, gc.getBeaconConfig().GasLimitSchedule, "report order %v", reportOrder)
				require.Equal(t, extendedAt, gc.gasLimitScheduleSource)
				require.Zero(t, logs.FilterMessageSnippet("conflicting GAS_LIMIT_SCHEDULEs").Len(), "not a conflict: one client lags")
			}
		}
	})

	t.Run("a schedule that extends another wins after the added entry took effect", func(t *testing.T) {
		stale := []networkconfig.GasLimitScheduleEntry{{Epoch: now - 20, GasLimit: 36_000_000}}
		upgraded := []networkconfig.GasLimitScheduleEntry{{Epoch: now - 20, GasLimit: 36_000_000}, {Epoch: now - 10, GasLimit: 60_000_000}}
		for _, reportOrder := range [][]int{{0, 1}, {1, 0}} {
			gc, logs := chooseInOrder(t, []*networkconfig.Beacon{withSchedule(stale...), withSchedule(upgraded...)}, reportOrder...)
			require.Equal(t, upgraded, gc.getBeaconConfig().GasLimitSchedule, "report order %v", reportOrder)
			require.Equal(t, "http://bn1:5052", gc.gasLimitScheduleSource)
			require.Zero(t, logs.FilterMessageSnippet("conflicting GAS_LIMIT_SCHEDULEs").Len(), "not a conflict: one client lags")
		}
	})

	t.Run("a schedule that extends another with an entry the next one repeats wins", func(t *testing.T) {
		shorter := []networkconfig.GasLimitScheduleEntry{{Epoch: now - 20, GasLimit: 36_000_000}, {Epoch: now + 20, GasLimit: 60_000_000}}
		longer := []networkconfig.GasLimitScheduleEntry{
			{Epoch: now - 20, GasLimit: 36_000_000}, {Epoch: now + 10, GasLimit: 60_000_000}, {Epoch: now + 20, GasLimit: 60_000_000},
		}
		gc, logs := choose(t, withSchedule(shorter...), withSchedule(longer...))
		require.Equal(t, longer, gc.getBeaconConfig().GasLimitSchedule)
		require.Equal(t, "http://bn1:5052", gc.gasLimitScheduleSource)
		require.Zero(t, logs.FilterMessageSnippet("conflicting GAS_LIMIT_SCHEDULEs").Len(), "not a conflict: one client lags")
	})

	t.Run("conflicting schedules: the first in the configured client order wins, whichever reports first", func(t *testing.T) {
		configured := []*networkconfig.Beacon{withSchedule(), withSchedule(scheduleA...), withSchedule(scheduleB...)}
		for _, reportOrder := range [][]int{{0, 2, 1}, {0, 1, 2}, {2, 1, 0}} {
			gc, logs := chooseInOrder(t, configured, reportOrder...)
			require.Equal(t, scheduleA, gc.getBeaconConfig().GasLimitSchedule, "report order %v", reportOrder)
			require.Equal(t, "http://bn1:5052", gc.gasLimitScheduleSource)
			alarms := logs.FilterMessageSnippet("conflicting GAS_LIMIT_SCHEDULEs")
			require.Equal(t, 1, alarms.Len())
			require.Equal(t, zapcore.ErrorLevel, alarms.All()[0].Level)
			require.Equal(t, "http://bn2:5052", alarms.All()[0].ContextMap()["address"])
		}
	})

	t.Run("a startup conflict isn't logged again when the client is checked against the node's config", func(t *testing.T) {
		configured := []*networkconfig.Beacon{withSchedule(scheduleA...), withSchedule(scheduleB...)}
		gc, logs := choose(t, configured...)
		require.Equal(t, 1, logs.FilterMessageSnippet("conflicting GAS_LIMIT_SCHEDULEs").Len())

		// The activation hook of each client, released by the choice.
		for i, cfg := range configured {
			_, err := gc.applyBeaconConfig(t.Context(), gc.clients[i], cfg)
			require.NoError(t, err)
		}
		gc.checkForkSchedule(gc.clients[1], configured[1], true) // the 5-minute recheck
		require.Zero(t, logs.FilterMessageSnippet("GAS_LIMIT_SCHEDULE differs from the node's").Len())
		require.Equal(t, 1, logs.FilterLevelExact(zapcore.ErrorLevel).Len())
	})

	t.Run("two different schedules: the chosen client's is kept, with an error naming both", func(t *testing.T) {
		for _, tc := range []struct {
			reported []*networkconfig.Beacon
			want     []networkconfig.GasLimitScheduleEntry
			source   string
			other    string
		}{
			{reported: []*networkconfig.Beacon{withSchedule(scheduleA...), withSchedule(scheduleB...)}, want: scheduleA, source: "http://bn0:5052", other: "http://bn1:5052"},
			{reported: []*networkconfig.Beacon{withSchedule(), withSchedule(scheduleB...), withSchedule(scheduleA...)}, want: scheduleB, source: "http://bn1:5052", other: "http://bn2:5052"},
		} {
			gc, logs := choose(t, tc.reported...)

			require.Equal(t, tc.want, gc.getBeaconConfig().GasLimitSchedule)
			require.Equal(t, tc.source, gc.gasLimitScheduleSource)
			alarms := logs.FilterMessageSnippet("conflicting GAS_LIMIT_SCHEDULEs")
			require.Equal(t, 1, alarms.Len())
			require.Equal(t, zapcore.ErrorLevel, alarms.All()[0].Level)
			fields := alarms.All()[0].ContextMap()
			require.Equal(t, tc.source, fields["gas_limit_schedule_source"])
			require.Equal(t, tc.other, fields["address"])
		}
	})

	t.Run("schedules differing only in a superseded entry don't conflict", func(t *testing.T) {
		current := networkconfig.GasLimitScheduleEntry{Epoch: now - 5, GasLimit: 60_000_000}
		gc, logs := choose(t,
			withSchedule(networkconfig.GasLimitScheduleEntry{Epoch: now - 10, GasLimit: 50_000_000}, current),
			withSchedule(current),
		)
		require.Len(t, gc.getBeaconConfig().GasLimitSchedule, 2)
		require.Zero(t, logs.FilterLevelExact(zapcore.ErrorLevel).Len())
	})
}

// On a node that doesn't use the schedule (an exporter), its problems are logged at debug level, with a note, and with
// a configured gas limit, which overrides the schedule but is still checked against it, as warnings with a note,
// rather than as errors.
func TestGasLimitScheduleProblems_Unused(t *testing.T) {
	withSchedule := func(entries ...networkconfig.GasLimitScheduleEntry) *networkconfig.Beacon {
		b := *networkconfig.TestNetwork.Beacon
		b.GasLimitSchedule = entries
		return &b
	}
	now := networkconfig.TestNetwork.EstimatedCurrentEpoch()
	scheduleA := []networkconfig.GasLimitScheduleEntry{{Epoch: now + 10, GasLimit: 200_000_000}}
	scheduleB := []networkconfig.GasLimitScheduleEntry{{Epoch: now + 10, GasLimit: 300_000_000}}

	for _, tc := range []struct {
		name               string
		unused, configured bool
		level              zapcore.Level
		note               string
	}{
		{name: "used", level: zapcore.ErrorLevel},
		{name: "exporter", unused: true, level: zapcore.DebugLevel, note: gasLimitScheduleUnusedNote},
		{name: "configured gas limit", configured: true, level: zapcore.WarnLevel, note: gasLimitScheduleConfiguredNote},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			gc := &GoClient{
				log:                        zap.New(core),
				clients:                    []Client{clientAt("http://bn0:5052"), clientAt("http://bn1:5052")},
				beaconConfigInit:           make(chan struct{}),
				beaconConfigCandidateAdded: make(chan struct{}, 1),
				gasLimitScheduleUnused:     tc.unused,
				gasLimitConfigured:         tc.configured,
			}
			require.True(t, gc.offerBeaconConfig(gc.clients[0], withSchedule(scheduleA...)))
			require.True(t, gc.offerBeaconConfig(gc.clients[1], withSchedule(scheduleB...)))
			require.NoError(t, gc.chooseBeaconConfig(t.Context(), time.Minute, time.Minute))
			gc.checkForkSchedule(clientAt("http://none:5052"), withSchedule(), true)
			gc.reportMalformedGasLimitSchedule(gc.clients[0], errors.New("duplicate epoch 10"))

			for _, snippet := range []string{"conflicting GAS_LIMIT_SCHEDULEs", "GAS_LIMIT_SCHEDULE differs from the node's", "malformed GAS_LIMIT_SCHEDULE"} {
				found := logs.FilterMessageSnippet(snippet).All()
				require.Len(t, found, 1, snippet)
				require.Equal(t, tc.level, found[0].Level, snippet)
				if tc.note == "" {
					require.NotContains(t, found[0].ContextMap(), "note")
					continue
				}
				require.Equal(t, tc.note, found[0].ContextMap()["note"])
			}
		})
	}
}
