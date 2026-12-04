package goclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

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

// fastestClientResult bounds each client's attempt by the common timeout, whatever fn itself bounds and
// although the caller's context carries no deadline: beacon nodes that never answer fail the call once the
// timeout is up.
func TestFastestClientResult_TimesOutEachAttempt(t *testing.T) {
	gc := &GoClient{
		log:           zap.NewNop(),
		commonTimeout: 50 * time.Millisecond,
		clients:       []Client{clientAt("http://first:5052"), clientAt("http://second:5052")},
	}
	_, hasDeadline := t.Context().Deadline()
	require.False(t, hasDeadline)

	done := make(chan error, 1)
	go func() {
		_, err := fastestClientResult(t.Context(), gc, "Route", http.MethodPost, func(ctx context.Context, _ Client) (int, error) {
			<-ctx.Done() // a beacon node that never answers
			return 0, ctx.Err()
		})
		done <- err
	}()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(defaultCommonTimeout):
		t.Fatal("the clients' attempts were not timed out")
	}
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
