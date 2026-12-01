package goclient

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/api"
	eth2clienthttp "github.com/attestantio/go-eth2-client/http"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/beacon/goclient/mocks"
	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/utils/hashmap"
)

// gloasScheduledAt is the test network's beacon config with Gloas scheduled at the epoch, or left out of
// the schedule for FarFutureEpoch.
func gloasScheduledAt(epoch phase0.Epoch) *networkconfig.Beacon {
	b := *networkconfig.TestNetwork.Beacon
	b.Forks = maps.Clone(b.Forks)
	delete(b.Forks, networkconfig.DataVersionGloas)
	if epoch != networkconfig.FarFutureEpoch {
		b.Forks[networkconfig.DataVersionGloas] = phase0.Fork{Epoch: epoch, CurrentVersion: phase0.Version{0x80}}
	}
	return &b
}

// newLagTestClient is a client that took its config from "first" and observes logs from Warn up; a Fatal log
// panics instead of exiting.
func newLagTestClient(node *networkconfig.Beacon) (*GoClient, *observer.ObservedLogs) {
	core, logs := observer.New(zapcore.WarnLevel)
	logger := zap.New(core, zap.WithFatalHook(zapcore.WriteThenPanic))
	return &GoClient{log: logger, beaconConfig: node, beaconConfigSource: "http://first:5052", beaconConfigInit: make(chan struct{})}, logs
}

// addressedClient is a Client known by its address alone, the only method the beacon-config paths call on it.
type addressedClient struct {
	Client
	address string
}

func (c *addressedClient) Address() string { return c.address }

// clientAt is a new client at the address: two calls with one address are still two clients.
func clientAt(address string) Client { return &addressedClient{address: address} }

// A client whose fork schedule differs from the node's only about a fork ahead of the chain is not a client
// on another network: the node keeps its own schedule, keeps serving from the client, and says which side
// has to move — the client, to be upgraded (a warning), or the node, which cannot adopt a fork while running
// and has to be restarted to adopt it (an error, and a stop close to the fork). A disagreement about a fork
// already active still fails.
func TestApplyBeaconConfig_ForkScheduleLag(t *testing.T) {
	now := networkconfig.TestNetwork.EstimatedCurrentEpoch()

	t.Run("the client lags: warn to upgrade the client", func(t *testing.T) {
		ours := gloasScheduledAt(now + 100)
		gc, logs := newLagTestClient(ours)

		got, err := gc.applyBeaconConfig(t.Context(), clientAt("http://lagging:5052"), gloasScheduledAt(networkconfig.FarFutureEpoch))
		require.NoError(t, err)
		require.Same(t, ours, got, "the node keeps the schedule it started with")
		require.Zero(t, logs.FilterLevelExact(zapcore.ErrorLevel).Len())
		warnings := logs.FilterMessageSnippet("upgrade the client before that fork")
		require.Equal(t, 1, warnings.Len())
		fields := warnings.All()[0].ContextMap()
		require.Equal(t, "http://lagging:5052", fields["address"])
		require.Equal(t, "http://first:5052", fields["node_config_source"])
		require.Equal(t, "not scheduled", fields["client"])
	})

	t.Run("the node lags: error to restart the node", func(t *testing.T) {
		ours := gloasScheduledAt(networkconfig.FarFutureEpoch)
		gc, logs := newLagTestClient(ours)

		got, err := gc.applyBeaconConfig(t.Context(), clientAt("http://upgraded:5052"), gloasScheduledAt(now+100))
		require.NoError(t, err, "the node keeps serving from the client")
		require.Same(t, ours, got)
		require.Zero(t, logs.FilterLevelExact(zapcore.WarnLevel).Len())
		alarms := logs.FilterMessageSnippet("restart the node before that fork")
		require.Equal(t, 1, alarms.Len())
		require.Equal(t, zapcore.ErrorLevel, alarms.All()[0].Level)
		require.NotContains(t, alarms.All()[0].Message, "config source", "a restart takes the newest schedule, whichever client reports first")
		fields := alarms.All()[0].ContextMap()
		require.Equal(t, "http://upgraded:5052", fields["address"])
		require.Equal(t, "http://first:5052", fields["node_config_source"])
		require.Equal(t, "not scheduled", fields["node_config"])
		require.Contains(t, fields["client"], "scheduled at epoch")
	})

	// Crossing the fork on the old schedule would fail every duty, so close to it the node stops, to be
	// restarted onto the new schedule before the pre-fork windows open.
	t.Run("the node lags close to the fork: stop", func(t *testing.T) {
		gc, logs := newLagTestClient(gloasScheduledAt(networkconfig.FarFutureEpoch))

		require.Panics(t, func() {
			_, _ = gc.applyBeaconConfig(t.Context(), clientAt("http://upgraded:5052"), gloasScheduledAt(now+forkScheduleLagStopEpochs))
		})
		stops := logs.FilterLevelExact(zapcore.FatalLevel)
		require.Equal(t, 1, stops.Len())
		require.Contains(t, stops.All()[0].Message, "stopping, as the fork is too close")

		// The next recheck is less than an epoch away: in the next epoch at the latest.
		nextRecheck := now + 1
		gc, logs = newLagTestClient(gloasScheduledAt(networkconfig.FarFutureEpoch))
		_, err := gc.applyBeaconConfig(t.Context(), clientAt("http://upgraded:5052"), gloasScheduledAt(nextRecheck+forkScheduleLagStopEpochs+1))
		require.NoError(t, err, "an epoch further out than the next recheck's margin, it's an error only")
		require.Equal(t, 1, logs.FilterLevelExact(zapcore.ErrorLevel).Len())
		require.Zero(t, logs.FilterLevelExact(zapcore.FatalLevel).Len())
	})

	t.Run("both schedule the fork, differently: error, naming both", func(t *testing.T) {
		gc, logs := newLagTestClient(gloasScheduledAt(now + 100))

		_, err := gc.applyBeaconConfig(t.Context(), clientAt("http://other:5052"), gloasScheduledAt(now+200))
		require.NoError(t, err)
		alarms := logs.FilterMessageSnippet("schedule a fork differently")
		require.Equal(t, 1, alarms.Len())
		require.Equal(t, zapcore.ErrorLevel, alarms.All()[0].Level)
		require.Contains(t, alarms.All()[0].Message, "the node's config source included")
	})

	t.Run("a fork active on one side only is a different chain", func(t *testing.T) {
		gc, _ := newLagTestClient(gloasScheduledAt(networkconfig.FarFutureEpoch))

		_, err := gc.applyBeaconConfig(t.Context(), clientAt("http://other:5052"), gloasScheduledAt(now))
		require.ErrorContains(t, err, "beacon config misalign")
	})
}

// newChoiceTestClient is a client with the given number of beacon nodes configured and its config not chosen yet. It
// observes logs from Info up; a Fatal log panics instead of exiting.
func newChoiceTestClient(clients int) (*GoClient, *observer.ObservedLogs) {
	core, logs := observer.New(zapcore.InfoLevel)
	logger := zap.New(core, zap.WithFatalHook(zapcore.WriteThenPanic))
	return &GoClient{
		log:                        logger,
		clients:                    make([]Client, clients),
		beaconConfigInit:           make(chan struct{}),
		beaconConfigCandidateAdded: make(chan struct{}, 1),
	}, logs
}

// At startup the node takes the newest compatible config its clients report, so the upgraded client of a staggered
// upgrade wins whichever client reports first. Of two clients that schedule a fork differently, the earlier report
// wins. A config that differs by more than a fork-schedule lag (another network, a fork active on one side only)
// never replaces an earlier one, and the activation hook rejects its client; reported first, it is kept, and the hook
// rejects the other clients instead.
func TestChooseBeaconConfig_TakesTheNewestCompatible(t *testing.T) {
	now := networkconfig.TestNetwork.EstimatedCurrentEpoch()
	lagging := gloasScheduledAt(networkconfig.FarFutureEpoch)
	upgraded := gloasScheduledAt(now + 100)
	scheduledLater := gloasScheduledAt(now + 200)
	active := gloasScheduledAt(now)
	otherNetwork := gloasScheduledAt(now + 100)
	otherNetwork.Name = "devnet"

	for name, tc := range map[string]struct {
		reported []*networkconfig.Beacon
		chosen   int
	}{
		"lagging first":                     {reported: []*networkconfig.Beacon{lagging, upgraded}, chosen: 1},
		"upgraded first":                    {reported: []*networkconfig.Beacon{upgraded, lagging}, chosen: 0},
		"scheduled differently":             {reported: []*networkconfig.Beacon{upgraded, scheduledLater}, chosen: 0},
		"the earlier of two rival upgrades": {reported: []*networkconfig.Beacon{lagging, upgraded, scheduledLater}, chosen: 1},
		"another network":                   {reported: []*networkconfig.Beacon{lagging, otherNetwork}, chosen: 0},
		"another network first":             {reported: []*networkconfig.Beacon{otherNetwork, lagging}, chosen: 0},
		"a fork active on one side":         {reported: []*networkconfig.Beacon{lagging, active}, chosen: 0},
	} {
		t.Run(name, func(t *testing.T) {
			gc, logs := newChoiceTestClient(len(tc.reported))
			for i, cfg := range tc.reported {
				require.True(t, gc.offerBeaconConfig(clientAt(fmt.Sprintf("http://bn%d:5052", i)), cfg))
			}

			start := time.Now()
			require.NoError(t, gc.chooseBeaconConfig(t.Context(), time.Minute, time.Minute))
			require.Less(t, time.Since(start), 10*time.Second, "every client reported, so there is nothing to wait for")
			require.Same(t, tc.reported[tc.chosen], gc.getBeaconConfig())
			require.Equal(t, fmt.Sprintf("http://bn%d:5052", tc.chosen), gc.beaconConfigSource)
			require.False(t, gc.offerBeaconConfig(clientAt("http://late:5052"), upgraded), "the choice is final")

			initialized := logs.FilterMessage("beacon config has been initialized")
			require.Equal(t, 1, initialized.Len())
			require.EqualValues(t, len(tc.reported), initialized.All()[0].ContextMap()["clients_reported"])
		})
	}
}

// A config most of the clients that reported don't share is still taken, but with an error naming every report, as
// it may name a fork the network doesn't schedule. The warning to upgrade a client that lacks the fork says when only
// the config source reported the node's config.
func TestChooseBeaconConfig_FlagsAConfigFewShare(t *testing.T) {
	now := networkconfig.TestNetwork.EstimatedCurrentEpoch()
	lagging, upgraded := gloasScheduledAt(networkconfig.FarFutureEpoch), gloasScheduledAt(now+100)

	for name, tc := range map[string]struct {
		reported   []*networkconfig.Beacon
		flagged    bool // most clients don't share the config: an error
		sourceOnly bool // the warning says only the config source reported it
	}{
		"one of three": {reported: []*networkconfig.Beacon{lagging, upgraded, lagging}, flagged: true, sourceOnly: true},
		"one of two":   {reported: []*networkconfig.Beacon{lagging, upgraded}, sourceOnly: true},
		"two of three": {reported: []*networkconfig.Beacon{upgraded, lagging, upgraded}},
	} {
		t.Run(name, func(t *testing.T) {
			gc, logs := newChoiceTestClient(len(tc.reported))
			for i, cfg := range tc.reported {
				require.True(t, gc.offerBeaconConfig(clientAt(fmt.Sprintf("http://bn%d:5052", i)), cfg))
			}
			require.NoError(t, gc.chooseBeaconConfig(t.Context(), time.Minute, time.Minute))
			require.Same(t, upgraded, gc.getBeaconConfig())

			alarms := logs.FilterMessageSnippet("most clients that reported at startup don't share the config the node took")
			if tc.flagged {
				require.Equal(t, 1, alarms.Len())
				require.Equal(t, zapcore.ErrorLevel, alarms.All()[0].Level)
				require.Equal(t, []any{"http://bn0:5052: gloas not scheduled", "http://bn1:5052: the node's config", "http://bn2:5052: gloas not scheduled"},
					alarms.All()[0].ContextMap()["reports"])
			} else {
				require.Zero(t, alarms.Len())
			}

			_, err := gc.applyBeaconConfig(t.Context(), clientAt("http://late:5052"), lagging)
			require.NoError(t, err)
			warnings := logs.FilterMessageSnippet("upgrade the client before that fork")
			require.Equal(t, 1, warnings.Len())
			require.Equal(t, tc.sourceOnly, strings.Contains(warnings.All()[0].Message, "a config only its source reported at startup"))
		})
	}
}

// The node waits for its other clients a bounded time once one has reported. It chooses from the clients that
// reported once all of them have, or once the wait is over, and fails, choosing nothing, when no client reports in
// time or the node shuts down first.
func TestChooseBeaconConfig_Waits(t *testing.T) {
	now := networkconfig.TestNetwork.EstimatedCurrentEpoch()
	lagging, upgraded := gloasScheduledAt(networkconfig.FarFutureEpoch), gloasScheduledAt(now+100)

	t.Run("a client that reports during the wait is in the choice", func(t *testing.T) {
		gc, _ := newChoiceTestClient(2)
		require.True(t, gc.offerBeaconConfig(clientAt("http://lagging:5052"), lagging))
		go func() {
			time.Sleep(50 * time.Millisecond)
			gc.offerBeaconConfig(clientAt("http://upgraded:5052"), upgraded)
		}()

		start := time.Now()
		require.NoError(t, gc.chooseBeaconConfig(t.Context(), time.Minute, time.Minute))
		require.Less(t, time.Since(start), 10*time.Second, "chosen as soon as both reported")
		require.Same(t, upgraded, gc.getBeaconConfig())
	})

	t.Run("a client that doesn't report in time is left out", func(t *testing.T) {
		gc, logs := newChoiceTestClient(2)
		require.True(t, gc.offerBeaconConfig(clientAt("http://lagging:5052"), lagging))

		require.NoError(t, gc.chooseBeaconConfig(t.Context(), time.Minute, 50*time.Millisecond))
		require.Same(t, lagging, gc.getBeaconConfig())
		require.EqualValues(t, 1, logs.FilterMessage("beacon config has been initialized").All()[0].ContextMap()["clients_reported"])
	})

	t.Run("no client reports: the startup times out", func(t *testing.T) {
		gc, _ := newChoiceTestClient(2)

		require.ErrorIs(t, gc.chooseBeaconConfig(t.Context(), 50*time.Millisecond, time.Minute), context.DeadlineExceeded)
		require.Nil(t, gc.getBeaconConfig())
	})

	t.Run("the node shuts down while waiting for the others", func(t *testing.T) {
		gc, _ := newChoiceTestClient(2)
		require.True(t, gc.offerBeaconConfig(clientAt("http://lagging:5052"), lagging))
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		require.ErrorIs(t, gc.chooseBeaconConfig(ctx, time.Minute, time.Minute), context.Canceled)
		require.Nil(t, gc.getBeaconConfig())
	})
}

// Candidates are keyed by client, not by the logged address: two beacon nodes that log the same masked address both
// count, and neither overwrites the other's config, while a client that reports again replaces its own config, in its
// first report's place.
func TestOfferBeaconConfig_OnePerClient(t *testing.T) {
	now := networkconfig.TestNetwork.EstimatedCurrentEpoch()
	lagging, upgraded := gloasScheduledAt(networkconfig.FarFutureEpoch), gloasScheduledAt(now+100)
	gc, _ := newChoiceTestClient(3)

	const maskedAddress = "https://provider.example/xxxxx"
	reportingTwice := clientAt("http://bn:5052")
	require.True(t, gc.offerBeaconConfig(reportingTwice, lagging))
	require.True(t, gc.offerBeaconConfig(clientAt(maskedAddress), upgraded))
	require.True(t, gc.offerBeaconConfig(clientAt(maskedAddress), lagging))
	require.True(t, gc.offerBeaconConfig(reportingTwice, upgraded))
	require.Equal(t, 3, gc.reportedBeaconConfigs())

	require.NoError(t, gc.chooseBeaconConfig(t.Context(), time.Minute, time.Minute))
	require.Same(t, upgraded, gc.getBeaconConfig())
	require.Equal(t, "http://bn:5052", gc.beaconConfigSource, "the first report's place, with the client's latest config")
}

// A client that reports at startup waits for the choice, then is checked against it as any client is: the lagging
// client of a staggered upgrade, reporting first, gets the warning to upgrade it, and both activations go on with the
// newer schedule the node took. An activation the node shuts down before the choice just ends.
func TestApplyBeaconConfig_WaitsForTheChoice(t *testing.T) {
	now := networkconfig.TestNetwork.EstimatedCurrentEpoch()
	upgraded := gloasScheduledAt(now + 100)

	t.Run("checked against the choice", func(t *testing.T) {
		gc, logs := newChoiceTestClient(2)
		type applied struct {
			config *networkconfig.Beacon
			err    error
		}
		apply := func(addr string, cfg *networkconfig.Beacon) chan applied {
			done := make(chan applied, 1)
			go func() {
				config, err := gc.applyBeaconConfig(t.Context(), clientAt(addr), cfg)
				done <- applied{config, err}
			}()
			return done
		}

		laggingDone := apply("http://lagging:5052", gloasScheduledAt(networkconfig.FarFutureEpoch))
		require.Eventually(t, func() bool { return gc.reportedBeaconConfigs() == 1 }, 5*time.Second, time.Millisecond)
		upgradedDone := apply("http://upgraded:5052", upgraded)

		require.NoError(t, gc.chooseBeaconConfig(t.Context(), time.Minute, time.Minute))
		for _, done := range []chan applied{laggingDone, upgradedDone} {
			got := <-done
			require.NoError(t, got.err)
			require.Same(t, upgraded, got.config)
		}
		require.Equal(t, "http://upgraded:5052", gc.beaconConfigSource)
		warnings := logs.FilterMessageSnippet("upgrade the client before that fork")
		require.Equal(t, 1, warnings.Len())
		require.Equal(t, "http://lagging:5052", warnings.All()[0].ContextMap()["address"])
	})

	t.Run("canceled before the choice", func(t *testing.T) {
		gc, _ := newChoiceTestClient(1)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err := gc.applyBeaconConfig(ctx, clientAt("http://bn:5052"), upgraded)
		require.ErrorIs(t, err, context.Canceled)
	})

	t.Run("the activation hook, shut down before the choice, just ends", func(t *testing.T) {
		srv := mocks.NewServer(nil)
		defer srv.Close()
		s := newHTTPService(t, srv.URL)
		gc, _ := newChoiceTestClient(2)
		ctx, cancel := context.WithCancel(t.Context())
		gc.ctx, gc.commonTimeout = ctx, 5*time.Second

		ended := make(chan any)
		go func() {
			defer func() { ended <- recover() }()
			gc.singleClientHooks().OnActive(t.Context(), s)
		}()
		require.Eventually(t, func() bool { return gc.reportedBeaconConfigs() == 1 }, 5*time.Second, time.Millisecond)
		cancel()
		require.Nil(t, <-ended, "with no config chosen, there is nothing to report against")
	})
}

// go-eth2-client runs the activation hook on the context of whichever call noticed the client is back, often a duty
// call that returns, canceling its context, at once. The hook still checks the client's config against the node's:
// once the client is active no other activation follows.
func TestActivationHook_OutlivesTheReactivatingCall(t *testing.T) {
	var up atomic.Bool
	up.Store(true)
	srv := mocks.NewServerWithHandler(func(r *http.Request, resp mocks.Response) (mocks.Response, error) {
		if r.URL.Path == syncingPath && !up.Load() {
			resp.StatusCode = http.StatusServiceUnavailable
		}
		return resp, nil
	})
	defer srv.Close()

	core, logs := observer.New(zapcore.InfoLevel)
	gc := &GoClient{
		log:              zap.New(core, zap.WithFatalHook(zapcore.WriteThenPanic)),
		ctx:              t.Context(),
		commonTimeout:    5 * time.Second,
		beaconConfigInit: make(chan struct{}),
		activatedClients: hashmap.New[string, struct{}](),
	}
	node, err := gc.fetchBeaconConfig(t.Context(), newHTTPService(t, srv.URL))
	require.NoError(t, err)
	gc.beaconConfig = node

	// The client starts out down.
	up.Store(false)
	service, err := eth2clienthttp.New(t.Context(),
		eth2clienthttp.WithAddress(srv.URL),
		eth2clienthttp.WithLogLevel(zerolog.Disabled),
		eth2clienthttp.WithTimeout(5*time.Second),
		eth2clienthttp.WithReducedMemoryUsage(true),
		eth2clienthttp.WithAllowDelayedStart(true),
		eth2clienthttp.WithHooks(gc.singleClientHooks()),
	)
	require.NoError(t, err)
	s := service.(*eth2clienthttp.Service)
	require.False(t, s.IsActive())

	// It comes back, noticed by a call that returns at once.
	up.Store(true)
	callCtx, cancel := context.WithCancel(t.Context())
	s.CheckConnectionState(callCtx)
	cancel()
	require.True(t, s.IsActive())

	require.Eventually(t, func() bool {
		return logs.FilterMessage("consensus client connected and retrieved beacon config").Len() == 1
	}, 10*time.Second, 10*time.Millisecond, "the client's config is checked")
	require.Zero(t, logs.FilterMessageSnippet("couldn't fetch").Len())
}

// newGloasBeaconNode is a mock beacon node whose spec schedules Gloas at the epoch, answered after specDelay.
func newGloasBeaconNode(t *testing.T, epoch phase0.Epoch, specDelay time.Duration) *httptest.Server {
	srv := mocks.NewServerWithHandler(func(r *http.Request, resp mocks.Response) (mocks.Response, error) {
		if r.URL.Path != specPath {
			return resp, nil
		}
		var spec struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(resp.Body, &spec); err != nil {
			return resp, err
		}
		spec.Data["GLOAS_FORK_EPOCH"] = strconv.FormatUint(uint64(epoch), 10)
		spec.Data["GLOAS_FORK_VERSION"] = "0x07000000"
		body, err := json.Marshal(spec)
		if err != nil {
			return resp, err
		}
		resp.Body, resp.Delay = body, specDelay
		return resp, nil
	})
	t.Cleanup(srv.Close)
	return srv
}

// Through real clients at startup: with the lagging beacon node listed first, the node still takes the upgraded
// one's schedule, and warns about the lagging one.
func TestNew_TakesTheNewestForkSchedule(t *testing.T) {
	const gloasEpoch = 10_000_000 // far ahead of the mock chain, yet scheduled

	lagging := mocks.NewServer(nil) // its spec leaves Gloas unscheduled
	defer lagging.Close()
	upgraded := newGloasBeaconNode(t, gloasEpoch, 0)

	core, logs := observer.New(zapcore.InfoLevel)
	client, err := New(t.Context(), zap.New(core), Options{
		BeaconNodeAddr: lagging.URL + ";" + upgraded.URL,
		CommonTimeout:  2 * time.Second, // leaves the second client ample time to report
		LongTimeout:    10 * time.Second,
	})
	require.NoError(t, err)

	initialized := logs.FilterMessage("beacon config has been initialized")
	require.Equal(t, 1, initialized.Len())
	require.EqualValues(t, 2, initialized.All()[0].ContextMap()["clients_reported"], "chosen from both clients")
	epoch, scheduled := client.getBeaconConfig().GloasForkEpoch()
	require.True(t, scheduled)
	require.EqualValues(t, gloasEpoch, epoch)
	require.Eventually(t, func() bool {
		return logs.FilterMessageSnippet("upgrade the client before that fork").Len() == 1
	}, 5*time.Second, 10*time.Millisecond)
	require.Zero(t, logs.FilterMessageSnippet("a fork the node started without").Len(), "the node has the fork: nothing to restart for")
}

// Dialing an unresponsive beacon node takes a full request timeout, and New dials them one by one, so the wait for the
// other clients runs from the end of the dialing, not from the first report: with two unresponsive beacon nodes listed
// between the lagging one and the upgraded one, which is a little slow to answer, the node still takes the upgraded
// one's schedule.
func TestNew_WaitsForTheOthersOnceAllAreDialed(t *testing.T) {
	const (
		gloasEpoch    = 10_000_000 // far ahead of the mock chain, yet scheduled
		commonTimeout = 500 * time.Millisecond
	)
	lagging := mocks.NewServer(nil) // its spec leaves Gloas unscheduled
	t.Cleanup(lagging.Close)
	unresponsive := func() string {
		srv := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
		t.Cleanup(srv.Close)
		return srv.URL
	}
	upgraded := newGloasBeaconNode(t, gloasEpoch, commonTimeout/2)

	core, logs := observer.New(zapcore.InfoLevel)
	client, err := New(t.Context(), zap.New(core), Options{
		BeaconNodeAddr: strings.Join([]string{lagging.URL, unresponsive(), unresponsive(), upgraded.URL}, ";"),
		CommonTimeout:  commonTimeout,
		LongTimeout:    10 * time.Second,
	})
	require.NoError(t, err)

	initialized := logs.FilterMessage("beacon config has been initialized")
	require.Equal(t, 1, initialized.Len())
	require.EqualValues(t, 2, initialized.All()[0].ContextMap()["clients_reported"])
	epoch, scheduled := client.getBeaconConfig().GloasForkEpoch()
	require.True(t, scheduled, "the upgraded beacon node reported in time")
	require.EqualValues(t, gloasEpoch, epoch)
}

// Whatever the phase of the recheck cadence, the node stops at the last recheck that starts before the fork comes
// within forkScheduleLagStopEpochs: before that margin opens, so the restarted node has a whole epoch ahead of the
// pre-fork window (less the time that round takes to read its clients before it decides), and no more than a
// recheck interval earlier. Before genesis the margin is as far off as it really is, however low the fork's epoch.
func TestForkScheduleLagStopDue(t *testing.T) {
	beacon := networkconfig.TestNetwork.Beacon
	const fork = phase0.Epoch(1000)
	marginStart := beacon.EpochStartTime(fork - forkScheduleLagStopEpochs)

	require.True(t, forkScheduleLagStopDue(beacon, marginStart.Add(-forkScheduleRecheckInterval), fork), "the next recheck falls inside the margin")
	require.False(t, forkScheduleLagStopDue(beacon, marginStart.Add(-forkScheduleRecheckInterval-time.Nanosecond), fork), "the next recheck still falls before it")

	for phase := time.Duration(0); phase < forkScheduleRecheckInterval; phase += beacon.SlotDuration / 4 {
		recheck := beacon.EpochStartTime(fork - 10).Add(phase)
		for !forkScheduleLagStopDue(beacon, recheck, fork) {
			recheck = recheck.Add(forkScheduleRecheckInterval)
		}
		require.True(t, recheck.Before(marginStart), "phase %v: stopped at %v, inside the margin opening at %v", phase, recheck, marginStart)
		require.False(t, recheck.Before(marginStart.Add(-forkScheduleRecheckInterval)), "phase %v: stopped at %v, more than a recheck interval before the margin opening at %v", phase, recheck, marginStart)
	}

	require.False(t, forkScheduleLagStopDue(beacon, beacon.EpochStartTime(fork), networkconfig.FarFutureEpoch), "a fork never scheduled is never close")
	require.True(t, forkScheduleLagStopDue(beacon, beacon.EpochStartTime(fork), 0), "nor does a fork long past overflow")

	// Before genesis, by how far off the margin really is rather than as at the genesis epoch, and without panicking.
	preGenesis := *beacon
	preGenesis.GenesisTime = time.Now().Add(time.Hour)
	epochDuration := preGenesis.EpochDuration()
	for _, fork := range []phase0.Epoch{0, 1, forkScheduleLagStopEpochs, forkScheduleLagStopEpochs + 1} {
		require.False(t, forkScheduleLagStopDue(&preGenesis, time.Now(), fork), "fork at epoch %d, an hour before genesis", fork)
	}
	marginStart = preGenesis.GenesisTime // a fork at forkScheduleLagStopEpochs has its margin open at genesis
	require.True(t, forkScheduleLagStopDue(&preGenesis, marginStart.Add(-forkScheduleRecheckInterval), forkScheduleLagStopEpochs))
	require.False(t, forkScheduleLagStopDue(&preGenesis, marginStart.Add(-forkScheduleRecheckInterval-time.Nanosecond), forkScheduleLagStopEpochs))
	marginStart = preGenesis.GenesisTime.Add(-epochDuration) // and one at the epoch before, an epoch before genesis
	require.True(t, forkScheduleLagStopDue(&preGenesis, marginStart.Add(-forkScheduleRecheckInterval), forkScheduleLagStopEpochs-1))
	require.False(t, forkScheduleLagStopDue(&preGenesis, marginStart.Add(-forkScheduleRecheckInterval-time.Nanosecond), forkScheduleLagStopEpochs-1))
}

// The periodic recheck reports through the same path as the activation hook, and stays quiet for a client
// whose schedule still matches the node's.
func TestCheckForkSchedule(t *testing.T) {
	now := networkconfig.TestNetwork.EstimatedCurrentEpoch()
	ours := gloasScheduledAt(networkconfig.FarFutureEpoch)
	gc, logs := newLagTestClient(ours)

	gc.checkForkSchedule("http://same:5052", gloasScheduledAt(networkconfig.FarFutureEpoch), true)
	require.Zero(t, logs.Len(), "an unchanged schedule reports nothing")

	gc.checkForkSchedule("http://upgraded:5052", gloasScheduledAt(now+100), true)
	require.Equal(t, 1, logs.FilterMessageSnippet("restart the node before that fork").Len(), "a fork the node started without is the node's to adopt")
	require.Panics(t, func() { gc.checkForkSchedule("http://upgraded:5052", gloasScheduledAt(now+1), true) }, "and close to it the node stops")

	other := gloasScheduledAt(networkconfig.FarFutureEpoch)
	other.Name = "another network"
	gc.checkForkSchedule("http://other:5052", other, true)
	require.Equal(t, 1, logs.FilterMessageSnippet("no longer matches the node's").Len(), "anything but a fork-schedule lag is an error of its own")
}

// A fork the node schedules that no active client still schedules the same way moved or was dropped after the
// node started, so the node is the stale side: an error, and close to the earlier of the two epochs a stop, as
// crossing it on a schedule no client shares fails every duty. While another client still shares the node's
// schedule, the disagreeing one is the likely stale side and gets the usual warning.
func TestCheckForkSchedule_NoClientSharesTheNodesSchedule(t *testing.T) {
	now := networkconfig.TestNetwork.EstimatedCurrentEpoch()
	const nodeStale = "no client schedules a fork as the node's config does"

	t.Run("dropped, far off: error", func(t *testing.T) {
		gc, logs := newLagTestClient(gloasScheduledAt(now + 100))

		gc.checkForkSchedule("http://only:5052", gloasScheduledAt(networkconfig.FarFutureEpoch), false)
		alarms := logs.FilterMessageSnippet(nodeStale)
		require.Equal(t, 1, alarms.Len())
		require.Equal(t, zapcore.ErrorLevel, alarms.All()[0].Level)
		require.EqualValues(t, now+100, alarms.All()[0].ContextMap()["epoch"])
	})

	t.Run("postponed, close to the node's epoch: stop", func(t *testing.T) {
		gc, logs := newLagTestClient(gloasScheduledAt(now + forkScheduleLagStopEpochs))

		require.Panics(t, func() { gc.checkForkSchedule("http://only:5052", gloasScheduledAt(now+100), false) })
		require.Equal(t, 1, logs.FilterLevelExact(zapcore.FatalLevel).Len())
	})

	t.Run("moved earlier, close to the client's epoch: stop", func(t *testing.T) {
		gc, _ := newLagTestClient(gloasScheduledAt(now + 100))

		require.Panics(t, func() {
			gc.checkForkSchedule("http://only:5052", gloasScheduledAt(now+forkScheduleLagStopEpochs), false)
		})
	})

	t.Run("another client shares the node's schedule: warn about this one", func(t *testing.T) {
		gc, logs := newLagTestClient(gloasScheduledAt(now + forkScheduleLagStopEpochs))

		gc.checkForkSchedule("http://lagging:5052", gloasScheduledAt(networkconfig.FarFutureEpoch), true)
		require.Equal(t, 1, logs.FilterMessageSnippet("upgrade the client before that fork").Len())
		require.Zero(t, logs.FilterMessageSnippet(nodeStale).Len())
	})
}

// Through a real client whose beacon node no longer schedules a fork the node's config does, with no other client
// to share the node's schedule, the recheck stops the node close to the fork.
func TestRecheckForkSchedules_StopsWhenNoClientSharesTheNodesSchedule(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	srv := mocks.NewServer(nil) // its spec leaves Gloas unscheduled
	defer srv.Close()

	logger := zap.New(core, zap.WithFatalHook(zapcore.WriteThenPanic))
	client, err := New(t.Context(), logger, Options{BeaconNodeAddr: srv.URL, CommonTimeout: 400 * time.Millisecond, LongTimeout: 500 * time.Millisecond})
	require.NoError(t, err)

	node := *client.getBeaconConfig()
	node.Forks = maps.Clone(node.Forks)
	node.Forks[networkconfig.DataVersionGloas] = phase0.Fork{Epoch: node.EstimatedCurrentEpoch() + forkScheduleLagStopEpochs, CurrentVersion: phase0.Version{0x80}}
	client.beaconConfigMu.Lock()
	client.beaconConfig = &node // the node started with Gloas scheduled; its only beacon node has since dropped it
	client.beaconConfigMu.Unlock()

	require.Panics(t, func() { client.recheckForkSchedules(t.Context()) })
	require.Equal(t, 1, logs.FilterMessageSnippet("no client schedules a fork as the node's config does").Len())
}

// Through a real client against a fake beacon node whose spec does not change, the recheck reads the config
// back and reports nothing.
func TestRecheckForkSchedules_QuietWhenUnchanged(t *testing.T) {
	core, logs := observer.New(zapcore.WarnLevel)
	srv := mocks.NewServer(nil)
	defer srv.Close()

	client, err := New(t.Context(), zap.New(core), Options{BeaconNodeAddr: srv.URL, CommonTimeout: 400 * time.Millisecond, LongTimeout: 500 * time.Millisecond})
	require.NoError(t, err)

	client.recheckForkSchedules(t.Context())
	require.Zero(t, logs.FilterMessageSnippet("beacon config").Len())
}

// flakyClient is a real client under another address. Its beacon node can be made to go down, for good (down) or
// for the next downReads read attempts: it then reports itself inactive and its spec reads fail, as go-eth2-client's
// do when the connection probe they start on an inactive client fails. Its activity flag alone can be made to read
// inactive while its beacon node is up (flagInactive), as go-eth2-client's does until its next ping, and its spec
// reads can be made to fail while it reports itself active (specFails). reads counts its read attempts: activity
// checks that find it inactive, and spec reads.
type flakyClient struct {
	Client
	address      string
	down         atomic.Bool
	downReads    atomic.Int32
	flagInactive atomic.Bool
	specFails    atomic.Bool
	reads        atomic.Int32
	// onSpec, if set, runs at the start of each spec read; a read whose context is done by then fails.
	onSpec func()
}

func (c *flakyClient) Address() string { return c.address }

// IsActive is the activity flag; finding the client inactive ends a read attempt, and uses up one of downReads.
func (c *flakyClient) IsActive() bool {
	if c.down.Load() || c.downReads.Load() > 0 || c.flagInactive.Load() {
		c.reads.Add(1)
		c.useDownRead()
		return false
	}
	return c.Client.IsActive()
}

func (c *flakyClient) Spec(ctx context.Context, opts *api.SpecOpts) (*api.Response[map[string]any], error) {
	c.reads.Add(1)
	if c.onSpec != nil {
		c.onSpec()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if c.useDownRead() || c.down.Load() {
		return nil, fmt.Errorf("not active")
	}
	if c.specFails.Load() {
		return nil, fmt.Errorf("spec read failed")
	}
	return c.Client.Spec(ctx, opts)
}

// useDownRead uses up one of downReads, reporting whether there was one left.
func (c *flakyClient) useDownRead() bool {
	if c.downReads.Load() <= 0 {
		return false
	}
	c.downReads.Add(-1)
	return true
}

// newStaggeredUpgradeClient is a node mid-way through a staggered upgrade, close to the fork: it took its config,
// Gloas scheduled within forkScheduleLagStopEpochs, from the upgraded client, and its other client is not upgraded
// yet. Both clients went through the activation hook's check. A Fatal log panics instead of exiting.
func newStaggeredUpgradeClient(t *testing.T) (gc *GoClient, upgraded, lagging *flakyClient, logs *observer.ObservedLogs) {
	return newStaggeredUpgradeClientAt(t, forkScheduleLagStopEpochs)
}

// newStaggeredUpgradeClientAt is newStaggeredUpgradeClient with Gloas scheduled the given number of epochs ahead.
func newStaggeredUpgradeClientAt(t *testing.T, epochsAhead phase0.Epoch) (gc *GoClient, upgraded, lagging *flakyClient, logs *observer.ObservedLogs) {
	core, logs := observer.New(zapcore.WarnLevel)
	gc = &GoClient{log: zap.New(core, zap.WithFatalHook(zapcore.WriteThenPanic)), beaconConfigInit: make(chan struct{})}

	laggingSrv := mocks.NewServer(nil) // its spec leaves Gloas unscheduled
	t.Cleanup(laggingSrv.Close)
	lagging = &flakyClient{Client: newHTTPService(t, laggingSrv.URL), address: "http://lagging:5052"}
	laggingCfg, err := gc.fetchBeaconConfig(t.Context(), lagging)
	require.NoError(t, err)

	upgradedSrv := newGloasBeaconNode(t, laggingCfg.EstimatedCurrentEpoch()+epochsAhead, 0)
	upgraded = &flakyClient{Client: newHTTPService(t, upgradedSrv.URL), address: "http://upgraded:5052"}
	upgradedCfg, err := gc.fetchBeaconConfig(t.Context(), upgraded)
	require.NoError(t, err)

	gc.clients = []Client{upgraded, lagging}
	gc.beaconConfig, gc.beaconConfigSource = upgradedCfg, upgraded.address
	close(gc.beaconConfigInit)
	_, err = gc.applyBeaconConfig(t.Context(), upgraded, upgradedCfg)
	require.NoError(t, err)
	_, err = gc.applyBeaconConfig(t.Context(), lagging, laggingCfg)
	require.NoError(t, err)
	require.Equal(t, 1, logs.FilterMessageSnippet("upgrade the client before that fork").Len())
	upgraded.reads.Store(0)
	lagging.reads.Store(0)
	return gc, upgraded, lagging, logs
}

// A recheck that misses the client backing the node's schedule — briefly down, or its spec read failing — has
// no evidence the fork moved or was dropped: that client's last read still vouches for the node's schedule, and the
// client that is not upgraded yet only gets the usual warning, even within the stop margin.
func TestRecheckForkSchedules_BackingClientBlip(t *testing.T) {
	for name, blip := range map[string]func(c *flakyClient){
		"down":              func(c *flakyClient) { c.down.Store(true) },
		"spec read failing": func(c *flakyClient) { c.specFails.Store(true) },
	} {
		t.Run(name, func(t *testing.T) {
			gc, upgraded, _, logs := newStaggeredUpgradeClient(t)

			gc.recheckForkSchedules(t.Context())
			require.Equal(t, 2, logs.FilterMessageSnippet("upgrade the client before that fork").Len())

			blip(upgraded)
			require.NotPanics(t, func() { gc.recheckForkSchedules(t.Context()) })
			require.Zero(t, logs.FilterMessageSnippet("no client schedules a fork as the node's config does").Len())
			warnings := logs.FilterMessageSnippet("upgrade the client before that fork")
			require.Equal(t, 3, warnings.Len(), "the client not upgraded yet is still warned about, the unread one is not reported")
			require.Equal(t, "http://lagging:5052", warnings.All()[2].ContextMap()["address"])
		})
	}
}

// The backing client's last read vouches for the node's schedule through clientConfigMissedRechecks missed rechecks
// only, counted in rounds at the real cadence: read at startup (T), missed by the rechecks at T+5min and T+10min, it
// still vouches on the first and no longer on the second, and with no other client sharing the node's schedule the
// recheck then stops the node close to the fork as before, whatever the reads' latency. A fresh read restarts the
// count, and always replaces the remembered config: once every client is read and none shares the node's schedule,
// the recheck stops the node.
func TestRecheckForkSchedules_BackingClientGone(t *testing.T) {
	const nodeStale = "no client schedules a fork as the node's config does"

	t.Run("one missed recheck tolerated, the second stops", func(t *testing.T) {
		gc, upgraded, _, logs := newStaggeredUpgradeClient(t) // read by the activation hook: T
		upgraded.down.Store(true)

		require.NotPanics(t, func() { gc.recheckForkSchedules(t.Context()) }, "T+5min")
		require.Zero(t, logs.FilterMessageSnippet(nodeStale).Len())

		upgraded.reads.Store(0)
		require.Panics(t, func() { gc.recheckForkSchedules(t.Context()) }, "T+10min")
		stops := logs.FilterLevelExact(zapcore.FatalLevel)
		require.Equal(t, 1, stops.Len())
		require.Contains(t, stops.All()[0].Message, nodeStale)
		require.Equal(t, "http://lagging:5052", stops.All()[0].ContextMap()["address"])
		require.EqualValues(t, 1+forkScheduleRereads, upgraded.reads.Load(), "re-read before the stop")
	})

	t.Run("grace used up, back on a re-read still sharing the node's schedule: no stop", func(t *testing.T) {
		gc, upgraded, _, logs := newStaggeredUpgradeClient(t)
		upgraded.down.Store(true)
		require.NotPanics(t, func() { gc.recheckForkSchedules(t.Context()) }, "T+5min")
		upgraded.down.Store(false)

		upgraded.downReads.Store(1) // missed again at T+10min, back on the first re-read
		require.NotPanics(t, func() { gc.recheckForkSchedules(t.Context()) }, "T+10min")
		require.Zero(t, logs.FilterMessageSnippet(nodeStale).Len())
		require.Zero(t, gc.clientConfigReads[upgraded].missed, "the fresh read restarted the count")
	})

	t.Run("a read in between restarts the count", func(t *testing.T) {
		gc, upgraded, _, logs := newStaggeredUpgradeClient(t)

		for range 3 {
			upgraded.down.Store(true)
			require.NotPanics(t, func() { gc.recheckForkSchedules(t.Context()) }, "missed")
			upgraded.down.Store(false)
			require.NotPanics(t, func() { gc.recheckForkSchedules(t.Context()) }, "read")
		}
		require.Zero(t, logs.FilterMessageSnippet(nodeStale).Len())
	})

	t.Run("every client read, none shares the node's schedule: stop", func(t *testing.T) {
		gc, upgraded, lagging, logs := newStaggeredUpgradeClient(t)
		upgraded.Client = lagging.Client // the upgraded client's beacon node has since dropped the fork

		require.Panics(t, func() { gc.recheckForkSchedules(t.Context()) })
		require.Equal(t, 1, logs.FilterMessageSnippet(nodeStale).Len())
	})
}

// A recheck cut short by shutdown decides nothing: the reads the shutdown canceled are no missed round, so they
// neither use up a client's grace nor end a graceful shutdown with a stop.
func TestRecheckForkSchedules_ShutdownIsNoMissedRound(t *testing.T) {
	gc, upgraded, lagging, logs := newStaggeredUpgradeClient(t)
	upgraded.down.Store(true)
	require.NotPanics(t, func() { gc.recheckForkSchedules(t.Context()) }, "the one missed round tolerated")
	upgraded.down.Store(false)

	ctx, cancel := context.WithCancel(t.Context())
	upgraded.onSpec = cancel // the node shuts down while the recheck reads the backing client
	gc.clients = []Client{lagging, upgraded}
	require.NotPanics(t, func() { gc.recheckForkSchedules(ctx) })
	require.Zero(t, logs.FilterLevelExact(zapcore.FatalLevel).Len())
	require.Equal(t, 1, gc.clientConfigReads[upgraded].missed, "the canceled read is not counted as missed")
}

// When only a missed client backs the node's schedule and a stop would be due without it, the fork may really have
// moved or been dropped while that client is down: the recheck re-reads it a few times before deciding, and goes by
// a fresh read, stopping the node now rather than a recheck later if it no longer shares the node's schedule. Still
// unread, the client keeps the node going for this round. Far from the fork, or with a stop due anyway, nothing rests
// on the client, so it is not re-read.
func TestRecheckForkSchedules_RereadsAMissedBackingClient(t *testing.T) {
	const nodeStale = "no client schedules a fork as the node's config does"

	t.Run("back, the fork dropped: stop now", func(t *testing.T) {
		gc, upgraded, lagging, logs := newStaggeredUpgradeClient(t)
		upgraded.downReads.Store(2)      // missed, and on the first re-read
		upgraded.Client = lagging.Client // the upgraded client's beacon node has since dropped the fork

		require.Panics(t, func() { gc.recheckForkSchedules(t.Context()) })
		require.Equal(t, 1, logs.FilterMessageSnippet(nodeStale).Len())
		require.EqualValues(t, 3, upgraded.reads.Load())
	})

	t.Run("back, still sharing the node's schedule: no stop", func(t *testing.T) {
		gc, upgraded, _, logs := newStaggeredUpgradeClient(t)
		upgraded.downReads.Store(2)

		require.NotPanics(t, func() { gc.recheckForkSchedules(t.Context()) })
		require.Zero(t, logs.FilterMessageSnippet(nodeStale).Len())
		require.EqualValues(t, 3, upgraded.reads.Load(), "no re-read once it is read")

		upgraded.down.Store(true)
		require.NotPanics(t, func() { gc.recheckForkSchedules(t.Context()) }, "the re-read restarted the missed count")
	})

	t.Run("back, though its activity flag still reads inactive: the re-read reads it", func(t *testing.T) {
		gc, upgraded, _, logs := newStaggeredUpgradeClient(t)
		upgraded.flagInactive.Store(true) // go-eth2-client's ping has not noticed the beacon node is back

		require.NotPanics(t, func() { gc.recheckForkSchedules(t.Context()) })
		require.Zero(t, logs.FilterMessageSnippet(nodeStale).Len())
		require.EqualValues(t, 2, upgraded.reads.Load(), "missed, then read on the first re-read")
		require.Zero(t, gc.clientConfigReads[upgraded].missed)
	})

	t.Run("still down: tolerated for this round", func(t *testing.T) {
		gc, upgraded, _, logs := newStaggeredUpgradeClient(t)
		upgraded.down.Store(true)

		require.NotPanics(t, func() { gc.recheckForkSchedules(t.Context()) })
		require.Zero(t, logs.FilterMessageSnippet(nodeStale).Len())
		require.EqualValues(t, 1+forkScheduleRereads, upgraded.reads.Load())
	})

	t.Run("waits between re-reads, and gives up when the context is done", func(t *testing.T) {
		gc, upgraded, _, _ := newStaggeredUpgradeClient(t)
		upgraded.down.Store(true)
		gc.forkScheduleRereadDelay = time.Hour
		ctx, cancel := context.WithCancel(t.Context())

		done := make(chan struct{})
		go func() {
			defer close(done)
			gc.recheckForkSchedules(ctx)
		}()
		select {
		case <-done:
			t.Fatal("returned without waiting to re-read the backing client")
		case <-time.After(200 * time.Millisecond):
		}
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatal("kept waiting once the context was done")
		}
		require.EqualValues(t, 1, upgraded.reads.Load())
	})

	t.Run("far from the fork: no re-read", func(t *testing.T) {
		gc, upgraded, _, logs := newStaggeredUpgradeClientAt(t, 100)
		upgraded.down.Store(true)

		gc.recheckForkSchedules(t.Context())
		require.Zero(t, logs.FilterMessageSnippet(nodeStale).Len())
		require.EqualValues(t, 1, upgraded.reads.Load())
	})
}

// A fork the node started without that only an unread client's last read schedules never stops the node by that
// read: the recheck re-reads the client when the stop would be due, and goes by a fresh read — the fork still
// scheduled stops the node, dropped meanwhile it does not. Still unread, the client stops nothing on the recheck: the
// fork may have been dropped while it restarts, and a node restarted meanwhile would come up without the fork anyway;
// the activation hook stops the node once the client is back with the fork still close. Not yet due, the unread
// client is not re-read and stays quiet.
func TestRecheckForkSchedules_UnreadClientSchedulesAForkTheNodeLacks(t *testing.T) {
	const nodeLags = "a client schedules a fork the node started without"
	setup := func(t *testing.T, epochsAhead phase0.Epoch) (gc *GoClient, upgraded, lagging *flakyClient, upgradedCfg *networkconfig.Beacon, logs *observer.ObservedLogs) {
		core, logs := observer.New(zapcore.WarnLevel)
		gc = &GoClient{log: zap.New(core, zap.WithFatalHook(zapcore.WriteThenPanic)), beaconConfigInit: make(chan struct{})}

		laggingSrv := mocks.NewServer(nil) // its spec leaves Gloas unscheduled, as the node's config does
		t.Cleanup(laggingSrv.Close)
		lagging = &flakyClient{Client: newHTTPService(t, laggingSrv.URL), address: "http://lagging:5052"}
		laggingCfg, err := gc.fetchBeaconConfig(t.Context(), lagging)
		require.NoError(t, err)

		upgradedSrv := newGloasBeaconNode(t, laggingCfg.EstimatedCurrentEpoch()+epochsAhead, 0)
		upgraded = &flakyClient{Client: newHTTPService(t, upgradedSrv.URL), address: "http://upgraded:5052"}
		upgradedCfg, err = gc.fetchBeaconConfig(t.Context(), upgraded)
		require.NoError(t, err)

		gc.clients = []Client{upgraded, lagging}
		gc.beaconConfig, gc.beaconConfigSource = laggingCfg, lagging.address
		close(gc.beaconConfigInit)
		gc.rememberClientConfig(upgraded, upgradedCfg) // read on the last recheck, before the stop was due
		upgraded.down.Store(true)
		upgraded.reads.Store(0)
		return gc, upgraded, lagging, upgradedCfg, logs
	}

	t.Run("due, back on a re-read with the fork: stop", func(t *testing.T) {
		gc, upgraded, _, _, logs := setup(t, forkScheduleLagStopEpochs)
		upgraded.down.Store(false)
		upgraded.downReads.Store(1) // missed, back on the first re-read

		require.Panics(t, func() { gc.recheckForkSchedules(t.Context()) })
		stops := logs.FilterLevelExact(zapcore.FatalLevel)
		require.Equal(t, 1, stops.Len())
		require.Contains(t, stops.All()[0].Message, nodeLags)
		require.Equal(t, "http://upgraded:5052", stops.All()[0].ContextMap()["address"])
		require.EqualValues(t, 2, upgraded.reads.Load())
	})

	t.Run("due, back on a re-read with the fork dropped: no stop", func(t *testing.T) {
		gc, upgraded, lagging, _, logs := setup(t, forkScheduleLagStopEpochs)
		upgraded.down.Store(false)
		upgraded.downReads.Store(1)
		upgraded.Client = lagging.Client // the fork was dropped; the upgraded client restarted on the corrected config

		require.NotPanics(t, func() { gc.recheckForkSchedules(t.Context()) })
		require.Zero(t, logs.Len())
	})

	t.Run("due, still down: no stop here, the activation hook stops once it is back", func(t *testing.T) {
		gc, upgraded, _, upgradedCfg, logs := setup(t, forkScheduleLagStopEpochs)

		require.NotPanics(t, func() { gc.recheckForkSchedules(t.Context()) })
		require.Zero(t, logs.Len())
		require.EqualValues(t, 1+forkScheduleRereads, upgraded.reads.Load())

		require.Panics(t, func() { _, _ = gc.applyBeaconConfig(t.Context(), upgraded, upgradedCfg) }, "back, the fork still close")
		require.Equal(t, 1, logs.FilterMessageSnippet(nodeLags).FilterLevelExact(zapcore.FatalLevel).Len())
	})

	t.Run("not yet due: no re-read, quiet", func(t *testing.T) {
		gc, upgraded, _, _, logs := setup(t, 100)

		require.NotPanics(t, func() { gc.recheckForkSchedules(t.Context()) })
		require.Zero(t, logs.Len())
		require.EqualValues(t, 1, upgraded.reads.Load())
	})
}

// Before genesis, with a beacon node that already serves the genesis to come, the beacon client takes its config and
// is set up, rather than panic estimating the current epoch. This covers the beacon client alone: the rest of the
// node's startup still estimates the current slot, which panics before genesis.
func TestNew_BeforeGenesis(t *testing.T) {
	srv := mocks.NewServerWithHandler(func(r *http.Request, resp mocks.Response) (mocks.Response, error) {
		if r.URL.Path != genesisPath {
			return resp, nil
		}
		var genesis struct {
			Data map[string]any `json:"data"`
		}
		if err := json.Unmarshal(resp.Body, &genesis); err != nil {
			return resp, err
		}
		genesis.Data["genesis_time"] = strconv.FormatInt(time.Now().Add(time.Hour).Unix(), 10)
		body, err := json.Marshal(genesis)
		if err != nil {
			return resp, err
		}
		resp.Body = body
		return resp, nil
	})
	defer srv.Close()

	core, logs := observer.New(zapcore.InfoLevel)
	client, err := New(t.Context(), zap.New(core), Options{BeaconNodeAddr: srv.URL, CommonTimeout: 400 * time.Millisecond, LongTimeout: 2 * time.Second})
	require.NoError(t, err)
	require.True(t, client.getBeaconConfig().GenesisTime.After(time.Now()))
	// The activation hook goes on past the check, to log the client's connection.
	require.Eventually(t, func() bool {
		return logs.FilterMessage("consensus client connected and retrieved beacon config").Len() == 1
	}, 5*time.Second, 10*time.Millisecond)
	client.recheckForkSchedules(t.Context())
}
