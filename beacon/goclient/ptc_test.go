package goclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/jellydator/ttlcache/v3"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/beacon/goclient/mocks"
	"github.com/ssvlabs/ssv/protocol/v2/blockchain/beacon"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

const (
	payloadAttestationDataRoute = "/eth/v1/validator/payload_attestation_data"
	payloadAttestationsRoute    = "/eth/v1/beacon/pool/payload_attestations"
)

// GoClient must satisfy the PTC beacon-node surface.
var _ beacon.PTCCalls = (*GoClient)(nil)

// The duties come with the dependent_root they were derived from; only the look-ahead reconciliation reads
// it, so a response without one still yields the duties. A response without duties fails.
func TestPayloadAttestationDuties(t *testing.T) {
	duty := &gloas.PTCDuty{PubKey: phase0.BLSPubKey{0x11, 0x22}, ValidatorIndex: 7, Slot: 3*32 + 9} // in epoch 3
	dutyJSON, err := json.Marshal(duty)
	require.NoError(t, err)
	dependentRoot := phase0.Root{0x01, 0x02}

	for _, tc := range []struct {
		name     string
		response string
		wantRoot phase0.Root
		wantErr  string
	}{
		{
			name:     "dependent root",
			response: fmt.Sprintf(`{"dependent_root":"%#x","execution_optimistic":false,"data":[%s]}`, dependentRoot, dutyJSON),
			wantRoot: dependentRoot,
		},
		{
			name:     "no dependent root",
			response: fmt.Sprintf(`{"execution_optimistic":false,"data":[%s]}`, dutyJSON),
		},
		{
			name:     "null duties",
			response: fmt.Sprintf(`{"dependent_root":"%#x","execution_optimistic":false,"data":null}`, dependentRoot),
			wantErr:  "PTC duties",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := newFakeNode(t, "/eth/v1/validator/duties/ptc/3", mocks.NewResponse(json.RawMessage(tc.response)))

			duties, err := newFakeNodeClient(t, node).PayloadAttestationDuties(t.Context(), 3, []phase0.ValidatorIndex{7, 8})
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, &gloas.PTCDuties{DependentRoot: tc.wantRoot, Duties: []*gloas.PTCDuty{duty}}, duties)

			req, body := node.lastRequest(t)
			require.Equal(t, http.MethodPost, req.Method)
			require.JSONEq(t, `["7","8"]`, string(body))
		})
	}
}

// payloadAttestationDataResponse is a beacon node's answer with data: versioned, as beacon-APIs requires.
func payloadAttestationDataResponse(t *testing.T, data *gloas.PayloadAttestationData) mocks.Response {
	t.Helper()
	dataJSON, err := json.Marshal(data)
	require.NoError(t, err)
	return mocks.NewResponse(json.RawMessage(`{"version":"gloas","data":` + string(dataJSON) + `}`))
}

// The data comes from the first beacon node that answers. A 204 is that node's answer — the abstain signal,
// (nil, nil) — so the nodes behind it aren't asked, and data for another slot is refused.
func TestFetchPayloadAttestationData(t *testing.T) {
	data := &gloas.PayloadAttestationData{BeaconBlockRoot: phase0.Root{0xaa}, Slot: 9, PayloadPresent: true}

	t.Run("data", func(t *testing.T) {
		node := newFakeNode(t, payloadAttestationDataRoute, payloadAttestationDataResponse(t, data))

		got, err := newFakeNodeClient(t, node).fetchPayloadAttestationData(t.Context(), 9)
		require.NoError(t, err)
		require.Equal(t, data, got)
		req, _ := node.lastRequest(t)
		require.Equal(t, http.MethodGet, req.Method)
		require.Equal(t, "slot=9", req.URL.RawQuery)
	})

	t.Run("failing node", func(t *testing.T) {
		failing := newStatusNode(t, payloadAttestationDataRoute, http.StatusServiceUnavailable)
		answering := newFakeNode(t, payloadAttestationDataRoute, payloadAttestationDataResponse(t, data))

		got, err := newFakeNodeClient(t, failing, answering).fetchPayloadAttestationData(t.Context(), 9)
		require.NoError(t, err)
		require.Equal(t, data, got)
		require.Equal(t, 1, failing.requestCount())
	})

	t.Run("no block seen", func(t *testing.T) {
		abstaining := newFakeNode(t, payloadAttestationDataRoute, mocks.NewResponse(nil, mocks.WithStatusCode(http.StatusNoContent)))
		behind := newFakeNode(t, payloadAttestationDataRoute, payloadAttestationDataResponse(t, data))

		got, err := newFakeNodeClient(t, abstaining, behind).fetchPayloadAttestationData(t.Context(), 9)
		require.NoError(t, err)
		require.Nil(t, got)
		require.Zero(t, behind.requestCount(), "the operator abstains on its own node's view")
	})

	t.Run("another slot", func(t *testing.T) {
		node := newFakeNode(t, payloadAttestationDataRoute, payloadAttestationDataResponse(t, data))

		got, err := newFakeNodeClient(t, node).fetchPayloadAttestationData(t.Context(), 10)
		require.ErrorContains(t, err, "payload attestation data for slot 9; expected 10")
		require.Nil(t, got)
	})
}

// Every beacon node gets the messages, as JSON, not just the first to accept them, and one accepting them is
// enough.
func TestSubmitPayloadAttestationMessages(t *testing.T) {
	msgs := []*gloas.PayloadAttestationMessage{{
		ValidatorIndex: 7,
		Data:           &gloas.PayloadAttestationData{BeaconBlockRoot: phase0.Root{0xaa}, Slot: 9, PayloadPresent: true},
		Signature:      phase0.BLSSignature{0xbb},
	}}
	accepting := []*fakeNode{
		newStatusNode(t, payloadAttestationsRoute, http.StatusOK),
		newStatusNode(t, payloadAttestationsRoute, http.StatusOK),
	}
	failing := newStatusNode(t, payloadAttestationsRoute, http.StatusInternalServerError)
	client := newFakeNodeClient(t, accepting[0], failing, accepting[1])

	require.NoError(t, client.SubmitPayloadAttestationMessages(t.Context(), msgs))

	want, err := json.Marshal(msgs)
	require.NoError(t, err)
	require.Equal(t, 1, failing.requestCount())
	for _, node := range accepting {
		req, body := node.lastRequest(t)
		require.Equal(t, http.MethodPost, req.Method)
		require.Equal(t, contentTypeJSON, req.Header.Get("Content-Type"))
		require.Equal(t, consensusVersionGloas, req.Header.Get(consensusVersionHeader))
		require.JSONEq(t, string(want), string(body))
	}
}

// newPayloadAttestationTestClient wires a GoClient whose payload-attestation fetch is the given fake, with
// the real client's coalescing and caching around it. The returned stop ends the cache's expiry loop.
func newPayloadAttestationTestClient(fetch func(context.Context, phase0.Slot) (*gloas.PayloadAttestationData, error)) (*GoClient, func()) {
	cache := ttlcache.New(ttlcache.WithTTL[phase0.Slot, *gloas.PayloadAttestationData](time.Minute))
	go cache.Start()
	return &GoClient{
		log:                             zap.NewNop(),
		payloadAttestationDataCache:     cache,
		fetchPayloadAttestationDataFunc: fetch,
	}, cache.Stop
}

// Every PTC member of a slot fetches the slot-level payload-attestation data at the same cutoff; the calls
// in flight together are served by one request, and all of them get its result (issue #3031).
func TestPayloadAttestationData_CoalescesConcurrentCalls(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		data := &gloas.PayloadAttestationData{BeaconBlockRoot: phase0.Root{0xaa}, Slot: 9, PayloadPresent: true}
		var fetches atomic.Int32
		release := make(chan struct{})
		gc, stop := newPayloadAttestationTestClient(func(context.Context, phase0.Slot) (*gloas.PayloadAttestationData, error) {
			fetches.Add(1)
			<-release
			return data, nil
		})
		defer stop()

		type result struct {
			data *gloas.PayloadAttestationData
			err  error
		}
		const members = 8
		results := make(chan result, members)
		for range members {
			go func() {
				got, err := gc.PayloadAttestationData(context.Background(), 9)
				results <- result{got, err}
			}()
		}
		synctest.Wait() // every member is now either the in-flight leader or waiting on it
		close(release)

		for range members {
			r := <-results
			require.NoError(t, r.err)
			require.Same(t, data, r.data)
		}
		require.Equal(t, int32(1), fetches.Load())
	})
}

// A slot's data is fetched once and served from the cache to later callers; another slot is a new fetch.
func TestPayloadAttestationData_CachesPerSlot(t *testing.T) {
	fetches := 0
	gc, stop := newPayloadAttestationTestClient(func(_ context.Context, slot phase0.Slot) (*gloas.PayloadAttestationData, error) {
		fetches++
		return &gloas.PayloadAttestationData{BeaconBlockRoot: phase0.Root{byte(slot)}, Slot: slot, PayloadPresent: true}, nil
	})
	defer stop()

	first, err := gc.PayloadAttestationData(context.Background(), 9)
	require.NoError(t, err)
	second, err := gc.PayloadAttestationData(context.Background(), 9)
	require.NoError(t, err)
	require.Same(t, first, second)
	require.Equal(t, 1, fetches)

	_, err = gc.PayloadAttestationData(context.Background(), 10)
	require.NoError(t, err)
	require.Equal(t, 2, fetches)
}

// Neither the abstain signal (nil: a block may still arrive) nor a failure is cached: the next caller asks
// the beacon node again.
func TestPayloadAttestationData_DoesNotCacheAbstainOrError(t *testing.T) {
	data := &gloas.PayloadAttestationData{BeaconBlockRoot: phase0.Root{0xaa}, Slot: 9, PayloadPresent: true}
	answers := []func() (*gloas.PayloadAttestationData, error){
		func() (*gloas.PayloadAttestationData, error) { return nil, nil },
		func() (*gloas.PayloadAttestationData, error) { return nil, errors.New("beacon node unavailable") },
		func() (*gloas.PayloadAttestationData, error) { return data, nil },
	}
	fetches := 0
	gc, stop := newPayloadAttestationTestClient(func(context.Context, phase0.Slot) (*gloas.PayloadAttestationData, error) {
		answer := answers[fetches]
		fetches++
		return answer()
	})
	defer stop()

	got, err := gc.PayloadAttestationData(context.Background(), 9)
	require.NoError(t, err)
	require.Nil(t, got, "abstain passes through")

	_, err = gc.PayloadAttestationData(context.Background(), 9)
	require.Error(t, err)

	got, err = gc.PayloadAttestationData(context.Background(), 9)
	require.NoError(t, err)
	require.Same(t, data, got)
	require.Equal(t, 3, fetches)
}
