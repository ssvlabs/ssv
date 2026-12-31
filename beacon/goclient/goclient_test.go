package goclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/attestantio/go-eth2-client/api"
	v1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/beacon/goclient/mocks"
)

// With no beacon clients, firstClientResult fails instead of returning the zero result as a success.
func TestFirstClientResult_NoClients(t *testing.T) {
	called := false
	_, err := firstClientResult(context.Background(), &GoClient{}, "Route", http.MethodGet, func(context.Context, Client) (int, error) {
		called = true
		return 1, nil
	})
	require.ErrorContains(t, err, "no clients available")
	require.False(t, called)
}

// firstClientResult tries the beacon clients in their configured order and stops at the first success. When
// every client fails, the error holds each one's failure, in that order.
func TestFirstClientResult_TriesClientsInOrder(t *testing.T) {
	const first, second, third = "http://first:5052", "http://second:5052", "http://third:5052"
	gc := &GoClient{
		log:           zap.NewNop(),
		commonTimeout: defaultCommonTimeout,
		clients:       []Client{clientAt(first), clientAt(second), clientAt(third)},
	}
	var tried []string
	// try fails every client but the one at succeeding.
	try := func(succeeding string) (string, error) {
		tried = nil
		return firstClientResult(t.Context(), gc, "Route", http.MethodGet, func(_ context.Context, client Client) (string, error) {
			tried = append(tried, client.Address())
			if client.Address() != succeeding {
				return "", errors.New("down")
			}
			return client.Address(), nil
		})
	}

	got, err := try(second)
	require.NoError(t, err)
	require.Equal(t, second, got)
	require.Equal(t, []string{first, second}, tried)

	_, err = try("")
	require.Error(t, err)
	failures := strings.Split(err.Error(), "\n") // joined errors read one to a line
	require.Len(t, failures, 3)
	for i, addr := range []string{first, second, third} {
		require.Contains(t, failures[i], addr)
	}
}

// With no beacon clients, fastestClientResult fails instead of returning the zero result as a success.
func TestFastestClientResult_NoClients(t *testing.T) {
	called := false
	_, err := fastestClientResult(context.Background(), &GoClient{}, "Route", http.MethodPost, func(context.Context, Client) (int, error) {
		called = true
		return 1, nil
	})
	require.ErrorContains(t, err, "no clients available")
	require.False(t, called)
}

// fastestClientResult bounds each client's attempt by the common timeout, although the caller's context
// carries no deadline: beacon nodes that never answer fail the call once the timeout is up.
func TestFastestClientResult_TimesOutEachAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gc := &GoClient{
			log:           zap.NewNop(),
			commonTimeout: defaultCommonTimeout,
			clients:       []Client{clientAt("http://first:5052"), clientAt("http://second:5052")},
		}
		_, hasDeadline := t.Context().Deadline()
		require.False(t, hasDeadline)

		start := time.Now()
		_, err := fastestClientResult(t.Context(), gc, "Route", http.MethodPost, func(ctx context.Context, _ Client) (int, error) {
			<-ctx.Done() // a beacon node that never answers
			return 0, ctx.Err()
		})
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, defaultCommonTimeout, time.Since(start))
	})
}

// Attempts that lose the race still end: the results channel has room for their results. A loser left without
// room would block on its send for good, response and all, and synctest fails a test that leaves a goroutine
// blocked. There are two losers, so that room for just one fails too.
func TestFastestClientResult_LosingAttemptsEnd(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		winner := clientAt("http://winner:5052")
		clients := []Client{clientAt("http://loser1:5052"), winner, clientAt("http://loser2:5052")}
		gc := &GoClient{log: zap.NewNop(), commonTimeout: defaultCommonTimeout, clients: clients}

		got, err := fastestClientResult(t.Context(), gc, "Route", http.MethodPost, func(ctx context.Context, client Client) (string, error) {
			if client != winner {
				<-ctx.Done() // ends only once the winner's result has canceled it
				return "", ctx.Err()
			}
			return client.Address(), nil
		})
		require.NoError(t, err)
		require.Equal(t, winner.Address(), got)
	})
}

// fastestClientResult logs, at debug, the client the result came from and no other: here a winner that is
// neither the first client configured nor the first to answer.
func TestFastestClientResult_LogsTheWinner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		winner := clientAt("http://winner:5052")
		core, logs := observer.New(zap.DebugLevel)
		gc := &GoClient{
			log:           zap.New(core),
			commonTimeout: defaultCommonTimeout,
			clients:       []Client{clientAt("http://failing:5052"), winner},
		}

		_, err := fastestClientResult(t.Context(), gc, "Route", http.MethodPost, func(_ context.Context, client Client) (int, error) {
			if client != winner {
				return 0, errors.New("down")
			}
			time.Sleep(time.Millisecond) // so that the failure is read first
			return 1, nil
		})
		require.NoError(t, err)

		entries := logs.FilterMessage("fastest client result").All()
		require.Len(t, entries, 1)
		require.Equal(t, zap.DebugLevel, entries[0].Level)
		require.Equal(t, map[string]any{"route_name": "Route", "client_addr": winner.Address()}, entries[0].ContextMap())
	})
}

// With no beacon clients, fastestClientSubmit fails instead of passing off a submit nobody got as a success.
func TestFastestClientSubmit_NoClients(t *testing.T) {
	err := (&GoClient{}).fastestClientSubmit(t.Context(), "Route", 0, time.Time{}, func(context.Context, Client) error { return nil })
	require.ErrorContains(t, err, "no clients available")
}

// A client's answer that it already has the data counts as accepting it, but is logged at debug.
func TestSubmitUntilAccepted_LogsAlreadyKnown(t *testing.T) {
	core, logs := observer.New(zap.DebugLevel)
	gc := &GoClient{log: zap.New(core), commonTimeout: defaultCommonTimeout}
	client := clientAt("http://client:5052")
	alreadyKnown := &api.Error{StatusCode: http.StatusBadRequest, Data: []byte("Already received execution payload envelope")}

	require.NoError(t, gc.submitUntilAccepted(t.Context(), "Route", client, time.Time{}, func(context.Context, Client) error { return alreadyKnown }))

	entries := logs.FilterMessage("beacon node already has the submitted data").All()
	require.Len(t, entries, 1)
	require.Equal(t, zap.DebugLevel, entries[0].Level)
	want := map[string]any{"route_name": "Route", "client_addr": client.Address(), "error": alreadyKnown.Error()}
	require.Equal(t, want, entries[0].ContextMap())
}

func TestHealthy(t *testing.T) {
	t.Parallel()

	tt := []struct {
		name                  string
		syncResponseList      []syncResponse
		syncDistanceTolerance uint64
		expectedErr           error
	}{
		{
			name:                  "single client: zero sync distance, not syncing",
			syncResponseList:      []syncResponse{{state: &v1.SyncState{SyncDistance: 0, IsSyncing: false}}},
			syncDistanceTolerance: 2,
			expectedErr:           nil,
		},
		{
			name:                  "single client: sync distance within allowed limits",
			syncResponseList:      []syncResponse{{state: &v1.SyncState{SyncDistance: 1, IsSyncing: true}}},
			syncDistanceTolerance: 2,
			expectedErr:           nil,
		},
		{
			name:                  "single client: sync distance larger than allowed",
			syncResponseList:      []syncResponse{{state: &v1.SyncState{SyncDistance: 3, IsSyncing: true}}},
			syncDistanceTolerance: 2,
			expectedErr:           errSyncing,
		},
		{
			name: "multi client: both healthy",
			syncResponseList: []syncResponse{
				{state: &v1.SyncState{SyncDistance: 0, IsSyncing: false}},
				{state: &v1.SyncState{SyncDistance: 0, IsSyncing: false}},
			},
			syncDistanceTolerance: 2,
			expectedErr:           nil,
		},
		{
			name: "multi client: only first healthy",
			syncResponseList: []syncResponse{
				{state: &v1.SyncState{SyncDistance: 0, IsSyncing: false}},
				{state: &v1.SyncState{SyncDistance: 3, IsSyncing: true}},
			},
			syncDistanceTolerance: 2,
			expectedErr:           nil,
		},
		{
			name: "multi client: only second healthy",
			syncResponseList: []syncResponse{
				{state: &v1.SyncState{SyncDistance: 3, IsSyncing: true}},
				{state: &v1.SyncState{SyncDistance: 0, IsSyncing: false}},
			},
			syncDistanceTolerance: 2,
			expectedErr:           nil,
		},
		{
			name: "multi client: no healthy",
			syncResponseList: []syncResponse{
				{state: &v1.SyncState{SyncDistance: 3, IsSyncing: true}},
				{state: &v1.SyncState{SyncDistance: 4, IsSyncing: true}},
			},
			syncDistanceTolerance: 2,
			expectedErr:           errSyncing,
		},
		{
			name: "multi client: both time out",
			syncResponseList: []syncResponse{
				{state: &v1.SyncState{SyncDistance: 0, IsSyncing: false}, delay: syncResponseTimeoutDelay},
				{state: &v1.SyncState{SyncDistance: 0, IsSyncing: false}, delay: syncResponseTimeoutDelay},
			},
			syncDistanceTolerance: 2,
			expectedErr:           context.DeadlineExceeded,
		},
		{
			name: "multi client: first times out",
			syncResponseList: []syncResponse{
				{state: &v1.SyncState{SyncDistance: 0, IsSyncing: false}, delay: syncResponseTimeoutDelay},
				{state: &v1.SyncState{SyncDistance: 0, IsSyncing: false}},
			},
			syncDistanceTolerance: 2,
			expectedErr:           nil,
		},
		{
			name: "multi client: second times out",
			syncResponseList: []syncResponse{
				{state: &v1.SyncState{SyncDistance: 0, IsSyncing: false}},
				{state: &v1.SyncState{SyncDistance: 0, IsSyncing: false}, delay: syncResponseTimeoutDelay},
			},
			syncDistanceTolerance: 2,
			expectedErr:           nil,
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			err := runHealthyTest(t, tc.syncResponseList, tc.syncDistanceTolerance)
			if tc.expectedErr == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, tc.expectedErr)
			}
		})
	}
}

// syncResponseTimeoutDelay delays the sync response in the cases that must time out, well past
// runHealthyTest's commonTimeout.
const syncResponseTimeoutDelay = 6 * time.Second

type syncResponse struct {
	state *v1.SyncState
	delay time.Duration
}

func runHealthyTest(
	t *testing.T,
	syncResponseList []syncResponse,
	syncDistanceTolerance uint64,
) error {
	const (
		// commonTimeout also bounds the requests the client makes while initializing, so it needs
		// headroom on a loaded CI runner. It must stay below syncResponseTimeoutDelay.
		commonTimeout = 2 * time.Second
		// longTimeout only bounds client initialization, which no test case delays.
		longTimeout = 5 * time.Second
	)

	mockResponses := mocks.ServerResponses()
	replaceSyncing := atomic.Bool{}
	urls := make([]string, 0, len(syncResponseList))

	for _, syncResp := range syncResponseList {
		mockServer := mocks.NewServer(func(r *http.Request, resp json.RawMessage) (json.RawMessage, error) {
			if r.URL.Path == syncingPath && replaceSyncing.Load() {
				output := struct {
					Data *v1.SyncState `json:"data"`
				}{
					Data: syncResp.state,
				}
				rawData, err := json.Marshal(output)
				if err != nil {
					return nil, err
				}

				if syncResp.delay > 0 {
					time.Sleep(syncResp.delay)
				}

				return rawData, nil
			}

			return mockResponses[r.URL.Path], nil
		})

		urls = append(urls, mockServer.URL)
	}

	c, err := New(t.Context(), zap.NewNop(), Options{
		BeaconNodeAddr:        strings.Join(urls, ";"),
		CommonTimeout:         commonTimeout,
		LongTimeout:           longTimeout,
		SyncDistanceTolerance: syncDistanceTolerance,
	})
	require.NoError(t, err)

	// Multi client library we depend on won't start if client is not synced,
	// so we need to let it start with synced state and then get the state from the test data.
	replaceSyncing.Store(true)

	return c.Healthy(t.Context())
}

func TestTimeouts(t *testing.T) {
	const (
		commonTimeout = 800 * time.Millisecond
		longTimeout   = 4000 * time.Millisecond
		timeoutMargin = 400 * time.Millisecond
		// mockServerEpoch is the epoch to use in requests to the mock server.
		mockServerEpoch = 132502
	)

	// CLs unresponsive at startup: New must wait under ctx, not fatal eagerly with "client is not active".
	//
	// The mock sleeps longer than commonTimeout on every request, so each activation ping times out at
	// commonTimeout (well before the server would respond) and the client never becomes active - forcing New
	// to wait out ctx and return DeadlineExceeded rather than eager ErrNotActive. The ctx deadline only needs
	// to exceed commonTimeout; it does not race the server response, since the per-request commonTimeout fires
	// first (here ctx and the mock sleep share a value only for convenience, not because they're timed to race).
	{
		undialableServer := mocks.NewServer(func(r *http.Request, resp json.RawMessage) (json.RawMessage, error) {
			time.Sleep(commonTimeout + timeoutMargin)
			return resp, nil
		})
		ctx, cancel := context.WithTimeout(t.Context(), commonTimeout+timeoutMargin)
		defer cancel()
		_, err := New(ctx, zap.NewNop(), Options{
			BeaconNodeAddr: undialableServer.URL,
			CommonTimeout:  commonTimeout,
			LongTimeout:    longTimeout,
		})
		require.Error(t, err)
		require.NotContains(t, err.Error(), "client is not active")
		require.ErrorIs(t, err, context.DeadlineExceeded)
	}

	// Too slow to respond to the Validators request.
	{
		unresponsiveServer := mocks.NewServer(func(r *http.Request, resp json.RawMessage) (json.RawMessage, error) {
			switch r.URL.Path {
			case "/eth/v2/debug/beacon/states/head":
				time.Sleep(longTimeout / 4)
			case "/eth/v1/beacon/states/head/validators":
				time.Sleep(longTimeout + timeoutMargin)
			}
			return resp, nil
		})
		client, err := New(t.Context(), zap.NewNop(), Options{
			BeaconNodeAddr: unresponsiveServer.URL,
			CommonTimeout:  commonTimeout,
			LongTimeout:    longTimeout,
		})
		require.NoError(t, err)

		validators, err := client.GetValidatorData(t.Context(), nil) // Should call BeaconState internally.
		require.NoError(t, err)

		validatorKeys := make([]phase0.BLSPubKey, 0, len(validators))
		for _, v := range validators {
			validatorKeys = append(validatorKeys, v.Validator.PublicKey)
		}

		_, err = client.GetValidatorData(t.Context(), validatorKeys) // Shouldn't call BeaconState internally.
		require.ErrorContains(t, err, "context deadline exceeded")

		duties, err := client.ProposerDuties(t.Context(), mockServerEpoch, nil)
		require.NoError(t, err)
		require.NotEmpty(t, duties)
	}

	// Too slow to respond to proposer duties request.
	{
		unresponsiveServer := mocks.NewServer(func(r *http.Request, resp json.RawMessage) (json.RawMessage, error) {
			switch r.URL.Path {
			case "/eth/v1/validator/duties/proposer/" + fmt.Sprint(mockServerEpoch):
				time.Sleep(longTimeout + timeoutMargin)
			}
			return resp, nil
		})
		client, err := New(t.Context(), zap.NewNop(), Options{
			BeaconNodeAddr: unresponsiveServer.URL,
			CommonTimeout:  commonTimeout,
			LongTimeout:    longTimeout,
		})
		require.NoError(t, err)

		_, err = client.ProposerDuties(t.Context(), mockServerEpoch, nil)
		require.ErrorContains(t, err, "context deadline exceeded")
	}

	// Fast enough.
	{
		fastServer := mocks.NewServer(func(r *http.Request, resp json.RawMessage) (json.RawMessage, error) {
			time.Sleep(commonTimeout / 4)
			switch r.URL.Path {
			case "/eth/v1/config/spec":
			case "/eth/v1/beacon/genesis":
			case "/eth/v1/node/syncing":
			case "/eth/v1/node/version":
			case "/eth/v2/debug/beacon/states/head":
				time.Sleep(longTimeout / 4)
			}
			return resp, nil
		})
		client, err := New(t.Context(), zap.NewNop(), Options{
			BeaconNodeAddr: fastServer.URL,
			CommonTimeout:  commonTimeout,
			LongTimeout:    longTimeout,
		})
		require.NoError(t, err)

		validators, err := client.GetValidatorData(t.Context(), nil)
		require.NoError(t, err)
		require.NotEmpty(t, validators)

		duties, err := client.ProposerDuties(t.Context(), mockServerEpoch, nil)
		require.NoError(t, err)
		require.NotEmpty(t, duties)
	}
}

func TestParseNodeClient(t *testing.T) {
	for version, want := range map[string]NodeClient{
		"Lighthouse/v9.0.0-67da032/x86_64-linux":                                   NodeLighthouse,
		"Prysm/v7.4.0-67da032 (linux amd64)":                                       NodePrysm,
		"Nimbus/v26.12.1-67da03-stateofus":                                         NodeNimbus,
		"teku/v26.12.1/linux-x86_64/-eclipseadoptium-openjdk64bitservervm-java-25": NodeTeku,
		"Lodestar/v2.1.1/67da032":                                                  NodeLodestar,
		"Grandine/3.0.0-67da0321/x86_64-linux":                                     NodeGrandine,
		"other/v1.0.0":                                                             NodeUnknown,
	} {
		require.Equal(t, want, parseNodeClient(version), version)
	}
}
