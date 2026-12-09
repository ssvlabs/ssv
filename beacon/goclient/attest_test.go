package goclient

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/jellydator/ttlcache/v3"
	"github.com/sourcegraph/conc/pool"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/beacon/goclient/mocks"
	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability"
	"github.com/ssvlabs/ssv/utils/hashmap"
)

var (
	// epochs is a bunch of random epochs.
	epochs = []phase0.Epoch{318584, 318585, 318586, 318587, 318588}

	defaultHardTimeout = time.Second * 2
	defaultSoftTimeout = time.Duration(float64(defaultHardTimeout) / 2.5)

	// roots is a bunch of random roots.
	roots = []string{
		"0x1662a3d288b0338436d74083b4ce68908a0ece0661aa236acd95c8a4c3f6e8fc",
		"0x631d529ec5a78dcdeed7c253549a937d12cecbf9090e4a6ba9bd62141d62fa46",
		"0x623ec12028d777d55a9e007c8bcd3fb6262878f2dfd00d1d810374b8f63df7b3",
		"0x623ec12028d777d55a9e007ccccc3fb6262878f2dfd00d1d810374b8f63df7b3",
		"0x623ec12028d777d55a9e007ddddd3fb6262878f2dfd00d1d810374b8f63df7b3",
	}

	beaconEndpointResponses = map[string][]byte{
		"/eth/v1/events": []byte(`{
			"slot": "4239945",
			"block": "0xa5e8aca6e7542aeb1cb4a779821880b2f8cc020b56fbe17f94ef949eee295713"
		}`),
		"/eth/v1/node/syncing": []byte(`{
			"data": {
				"head_slot": "4239945",
				"sync_distance": "1",
				"is_syncing": false,
				"is_optimistic": false,
				"el_offline": false
			}
		}`),
		"/eth/v1/node/version": []byte(`{
			"data": {
				"version": "Lighthouse/v4.5.0-441fc16/x86_64-linux"
			}
		}`),
		"/eth/v1/beacon/genesis": []byte(`{
			"data": {
				"genesis_time": "1606824023",
				"genesis_validators_root": "0x4b363db94e28612020049ce3795b0252c16c4241df2bc9ef221abde47527c0d0",
				"genesis_fork_version": "0x00000000"
			}
		}`),
		"/eth/v1/config/spec": []byte(`{
			"data": {
				"CONFIG_NAME": "mainnet",
				"GENESIS_FORK_VERSION": "0x00000000",
				"ALTAIR_FORK_VERSION": "0x01000000",
				"ALTAIR_FORK_EPOCH": "74240",
				"BELLATRIX_FORK_VERSION": "0x02000000",
				"BELLATRIX_FORK_EPOCH": "144896",
				"CAPELLA_FORK_VERSION": "0x03000000",
				"CAPELLA_FORK_EPOCH": "194048",
				"DENEB_FORK_VERSION": "0x04000000",
				"DENEB_FORK_EPOCH": "269568",
				"ELECTRA_FORK_VERSION": "0x05000000",
				"ELECTRA_FORK_EPOCH": "364032",
				"FULU_FORK_VERSION": "0x06000000",
				"FULU_FORK_EPOCH": "411392",
				"MIN_GENESIS_TIME": "1606824000",
				"SECONDS_PER_SLOT": "12",
				"SLOTS_PER_EPOCH": "32",
				"EPOCHS_PER_SYNC_COMMITTEE_PERIOD": "256",
				"SYNC_COMMITTEE_SIZE": "512",
				"SYNC_COMMITTEE_SUBNET_COUNT": "4",
				"TARGET_AGGREGATORS_PER_COMMITTEE": "16",
				"TARGET_AGGREGATORS_PER_SYNC_SUBCOMMITTEE": "16"
			}
		}`),
	}
)

// On Gloas, data.Index is the beacon node's payload-status vote (SIP #94 §2): go-eth2-client accepts a FULL
// (1), which its Electra-era check would refuse, and the node keeps it, with weighted attestation data or
// without.
func TestFetchAttestationData_GloasPayloadStatus(t *testing.T) {
	const gloasEpoch = 10_000_000 // far ahead of the mock chain, yet scheduled
	data := &phase0.AttestationData{
		Slot:            gloasEpoch * 32, // Gloas's first slot, at the mock spec's 32 slots per epoch
		Index:           1,               // FULL
		BeaconBlockRoot: phase0.Root{0xaa},
		Source:          &phase0.Checkpoint{Epoch: 1, Root: phase0.Root{0x01}},
		Target:          &phase0.Checkpoint{Epoch: 2, Root: phase0.Root{0x02}},
	}
	dataJSON, err := json.Marshal(data)
	require.NoError(t, err)

	for _, weighted := range []bool{false, true} {
		t.Run(fmt.Sprintf("weighted=%t", weighted), func(t *testing.T) {
			srv := mocks.NewServerWithHandler(func(r *http.Request, resp mocks.Response) (mocks.Response, error) {
				switch r.URL.Path {
				case specPath:
					return scheduleGloas(resp, gloasEpoch)
				case "/eth/v1/validator/attestation_data":
					return mocks.NewResponse(json.RawMessage(`{"data":` + string(dataJSON) + `}`)), nil
				}
				return resp, nil
			})
			defer srv.Close()
			client, err := createClient(t.Context(), srv.URL, weighted)
			require.NoError(t, err)

			got, err := client.fetchAttestationData(t.Context(), data.Slot)
			require.NoError(t, err)
			require.Equal(t, data, got)
		})
	}
}

func TestGoClient_GetAttestationData_Simple(t *testing.T) {
	const withWeightedAttestationData = false

	t.Run("requests must be cached (per slot)", func(t *testing.T) {
		slot1 := phase0.Slot(12345678)
		slot2 := phase0.Slot(12345679)

		server, serverGotRequests := createBeaconServer(t, beaconServerResponseOptions{
			BlockRoot: roots[0],
		})

		client, err := createClient(t.Context(), server.URL, withWeightedAttestationData)
		require.NoError(t, err)

		parsedRoot := mustParseRoot(t, roots[0])
		client.headCache.Set(slot1, parsedRoot, ttlcache.DefaultTTL)
		client.headCache.Set(slot2, parsedRoot, ttlcache.DefaultTTL)

		// First request with slot1.
		gotResult1a, gotVersion, err := client.GetAttestationData(t.Context(), slot1)
		require.NoError(t, err)
		require.Equal(t, spec.DataVersionPhase0, gotVersion)
		require.Equal(t, slot1, gotResult1a.Slot)
		require.NotEmpty(t, gotResult1a.BeaconBlockRoot)
		require.NotEmpty(t, gotResult1a.Source.Epoch)
		require.NotEmpty(t, gotResult1a.Source.Root)
		require.NotEmpty(t, gotResult1a.Target.Epoch)
		require.NotEmpty(t, gotResult1a.Target.Root)

		// Second request with slot1, result should have been cached.
		gotResult1b, gotVersion, err := client.GetAttestationData(t.Context(), slot1)
		require.NoError(t, err)
		require.Equal(t, spec.DataVersionPhase0, gotVersion)
		require.Equal(t, slot1, gotResult1b.Slot)
		require.NotEmpty(t, gotResult1b.BeaconBlockRoot)
		require.NotEmpty(t, gotResult1b.Source.Epoch)
		require.NotEmpty(t, gotResult1b.Source.Root)
		require.NotEmpty(t, gotResult1b.Target.Epoch)
		require.NotEmpty(t, gotResult1b.Target.Root)
		// Cached result returned must contain the same data.
		require.Equal(t, gotResult1b.BeaconBlockRoot, gotResult1a.BeaconBlockRoot)
		require.Equal(t, gotResult1b.Source.Epoch, gotResult1a.Source.Epoch)
		require.Equal(t, gotResult1b.Source.Root, gotResult1a.Source.Root)
		require.Equal(t, gotResult1b.Target.Epoch, gotResult1a.Target.Epoch)
		require.Equal(t, gotResult1b.Target.Root, gotResult1a.Target.Root)

		// Third request with slot2.
		gotResult2a, gotVersion, err := client.GetAttestationData(t.Context(), slot2)
		require.NoError(t, err)
		require.Equal(t, spec.DataVersionPhase0, gotVersion)
		require.Equal(t, slot2, gotResult2a.Slot)
		require.NotEmpty(t, gotResult2a.BeaconBlockRoot)
		require.NotEmpty(t, gotResult2a.Source.Epoch)
		require.NotEmpty(t, gotResult2a.Source.Root)
		require.NotEmpty(t, gotResult2a.Target.Epoch)
		require.NotEmpty(t, gotResult2a.Target.Root)

		// Fourth request with slot2, result should have been cached.
		gotResult2b, gotVersion, err := client.GetAttestationData(t.Context(), slot2)
		require.NoError(t, err)
		require.Equal(t, spec.DataVersionPhase0, gotVersion)
		require.Equal(t, slot2, gotResult2b.Slot)
		require.NotEmpty(t, gotResult2b.BeaconBlockRoot)
		require.NotEmpty(t, gotResult2b.Source.Epoch)
		require.NotEmpty(t, gotResult2b.Source.Root)
		require.NotEmpty(t, gotResult2b.Target.Epoch)
		require.NotEmpty(t, gotResult2b.Target.Root)
		// Cached result returned must contain the same data.
		require.Equal(t, gotResult2b.BeaconBlockRoot, gotResult2a.BeaconBlockRoot)
		require.Equal(t, gotResult2b.Source.Epoch, gotResult2a.Source.Epoch)
		require.Equal(t, gotResult2b.Source.Root, gotResult2a.Source.Root)
		require.Equal(t, gotResult2b.Target.Epoch, gotResult2a.Target.Epoch)
		require.Equal(t, gotResult2b.Target.Root, gotResult2a.Target.Root)

		// Second request with slot1, result STILL should be cached.
		gotResult1c, gotVersion, err := client.GetAttestationData(t.Context(), slot1)
		require.NoError(t, err)
		require.Equal(t, spec.DataVersionPhase0, gotVersion)
		require.Equal(t, slot1, gotResult1c.Slot)
		require.NotEmpty(t, gotResult1c.BeaconBlockRoot)
		require.NotEmpty(t, gotResult1c.Source.Epoch)
		require.NotEmpty(t, gotResult1c.Source.Root)
		require.NotEmpty(t, gotResult1c.Target.Epoch)
		require.NotEmpty(t, gotResult1c.Target.Root)
		// Cached result returned must contain the same data.
		require.Equal(t, gotResult1c.BeaconBlockRoot, gotResult1a.BeaconBlockRoot)
		require.Equal(t, gotResult1c.Source.Epoch, gotResult1a.Source.Epoch)
		require.Equal(t, gotResult1c.Source.Root, gotResult1a.Source.Root)
		require.Equal(t, gotResult1c.Target.Epoch, gotResult1a.Target.Epoch)
		require.Equal(t, gotResult1c.Target.Root, gotResult1a.Target.Root)

		uniqueSlots := serverGotRequests.SlowLen()
		require.Equal(t, 2, uniqueSlots)
		reqCntSlot1, ok := serverGotRequests.Get(slot1)
		require.True(t, ok)
		require.Equal(t, 1, reqCntSlot1)
		reqCntSlot2, ok := serverGotRequests.Get(slot2)
		require.True(t, ok)
		require.Equal(t, 1, reqCntSlot2)
	})

	t.Run("returns error when server responds with error", func(t *testing.T) {
		beaconServer, _ := createBeaconServer(t, beaconServerResponseOptions{WithAttestationDataEndpointError: true})
		client, err := createClient(t.Context(), beaconServer.URL, withWeightedAttestationData)
		require.NoError(t, err)

		response, dataVersion, err := client.GetAttestationData(t.Context(), phase0.Slot(100))

		require.Nil(t, response)
		require.Equal(t, DataVersionNil, dataVersion)
		require.Error(t, err)
		require.Equal(t, "multi-client request -> AttestationData: get attestation data: GET failed with status 500", err.Error())
	})

	t.Run("concurrency: race conditions and deadlocks", func(t *testing.T) {
		server, serverGotRequests := createBeaconServer(t, beaconServerResponseOptions{
			BlockRoot: roots[0],
		})

		client, err := New(
			t.Context(),
			zap.NewNop(),
			Options{
				BeaconNodeAddr: server.URL,
				CommonTimeout:  1 * time.Second,
				LongTimeout:    1 * time.Second,
			},
		)
		require.NoError(t, err)

		// slotsTotalCnt is how many slots we want to spread our GetAttestationData requests between.
		const slotsTotalCnt = 10
		// slotStartPos start at some non-0 slot (GetAttestationData requests will be made in the slot
		// range [slotStartPos, slotStartPos + slotsTotalCnt).
		const slotStartPos = 100000000

		parsedRoot := mustParseRoot(t, roots[0])
		for i := 0; i < slotsTotalCnt; i++ {
			client.headCache.Set(phase0.Slot(slotStartPos+i), parsedRoot, ttlcache.DefaultTTL)
		}

		gotResults := hashmap.New[phase0.Slot, *phase0.AttestationData]()

		p := pool.New()
		for i := 0; i < 1000; i++ {
			slot := phase0.Slot(slotStartPos + i%slotsTotalCnt)
			p.Go(func() {
				gotResult, gotVersion, err := client.GetAttestationData(t.Context(), slot)
				require.NoError(t, err)
				require.Equal(t, spec.DataVersionPhase0, gotVersion)
				require.Equal(t, slot, gotResult.Slot)

				prevResult, ok := gotResults.GetOrSet(slot, gotResult)
				if ok {
					// Compare the result we got against previously observed (should have same data).
					require.Equal(t, prevResult.BeaconBlockRoot, gotResult.BeaconBlockRoot)
					require.Equal(t, prevResult.Source.Epoch, gotResult.Source.Epoch)
					require.Equal(t, prevResult.Source.Root, gotResult.Source.Root)
					require.Equal(t, prevResult.Target.Epoch, gotResult.Target.Epoch)
					require.Equal(t, prevResult.Target.Root, gotResult.Target.Root)
				}
			})
		}

		p.Wait()

		for i := 0; i < slotsTotalCnt; i++ {
			slot := phase0.Slot(slotStartPos + i)
			// There is about ~1 % chance a particular slot didn't receive any requests, just
			// accounting for that here by setting reqCnt to 1 in this case.
			reqCnt, _ := serverGotRequests.GetOrSet(slot, 1)
			require.Equal(t, 1, reqCnt)
		}
		uniqueSlots := serverGotRequests.SlowLen()
		require.Equal(t, slotsTotalCnt, uniqueSlots)
	})
}

func TestGoClient_GetAttestationData_Weighted(t *testing.T) {
	ctx := t.Context()
	const withWeightedAttestationData = true

	t.Run("single beacon client: returns response provided by server", func(t *testing.T) {
		const testSlot = phase0.Slot(100)
		beaconServer, serverHandledRequests := createBeaconServer(t, beaconServerResponseOptions{WithAttestationDataEndpointError: false})
		client, err := createClient(ctx, beaconServer.URL, withWeightedAttestationData)
		require.NoError(t, err)

		response, dataVersion, err := client.GetAttestationData(t.Context(), testSlot)

		require.NoError(t, err)
		require.Equal(t, spec.DataVersionPhase0, dataVersion)
		require.NotNil(t, response)
		require.Contains(t, roots, "0x"+hex.EncodeToString(response.BeaconBlockRoot[:]))
		require.Contains(t, roots, "0x"+hex.EncodeToString(response.Source.Root[:]))
		require.Contains(t, roots, "0x"+hex.EncodeToString(response.Target.Root[:]))
		require.Contains(t, epochs, response.Target.Epoch)
		require.Contains(t, epochs, response.Source.Epoch)
		require.Equal(t, testSlot, response.Slot)
		slotRequests, contains := serverHandledRequests.Get(testSlot)
		require.True(t, contains)
		require.NotZero(t, slotRequests)
	})

	t.Run("single beacon client: returns response provided by server when soft timeout reached", func(t *testing.T) {
		const testSlot = phase0.Slot(100)
		beaconServer, serverHandledRequests := createBeaconServer(t, beaconServerResponseOptions{
			AttestationDataResponseDuration: time.Duration(float64(defaultSoftTimeout) * 1.1),
		})
		client, err := createClient(ctx, beaconServer.URL, withWeightedAttestationData)
		require.NoError(t, err)

		response, dataVersion, err := client.GetAttestationData(t.Context(), testSlot)

		require.NoError(t, err)
		require.Equal(t, spec.DataVersionPhase0, dataVersion)
		require.NotNil(t, response)
		require.Contains(t, roots, "0x"+hex.EncodeToString(response.BeaconBlockRoot[:]))
		require.Contains(t, roots, "0x"+hex.EncodeToString(response.Source.Root[:]))
		require.Contains(t, roots, "0x"+hex.EncodeToString(response.Target.Root[:]))
		require.Contains(t, epochs, response.Target.Epoch)
		require.Contains(t, epochs, response.Source.Epoch)
		require.Equal(t, testSlot, response.Slot)
		slotRequests, contains := serverHandledRequests.Get(testSlot)
		require.True(t, contains)
		require.NotZero(t, slotRequests)
	})

	t.Run("single beacon client: does not await soft timeout", func(t *testing.T) {
		beaconServer, _ := createBeaconServer(t, beaconServerResponseOptions{WithAttestationDataEndpointError: false})
		client, err := createClient(ctx, beaconServer.URL, withWeightedAttestationData)
		require.NoError(t, err)

		startTime := time.Now()
		_, _, err = client.GetAttestationData(t.Context(), phase0.Slot(100))

		require.NoError(t, err)
		require.Less(t, time.Since(startTime), defaultSoftTimeout)
	})

	t.Run("single beacon client: returns error when server responds with error", func(t *testing.T) {
		testSlot := phase0.Slot(100)
		beaconServer, _ := createBeaconServer(t, beaconServerResponseOptions{WithAttestationDataEndpointError: true})
		client, err := createClient(ctx, beaconServer.URL, withWeightedAttestationData)
		require.NoError(t, err)

		response, dataVersion, err := client.GetAttestationData(t.Context(), testSlot)

		require.Nil(t, response)
		require.Equal(t, DataVersionNil, dataVersion)
		require.Error(t, err)
		require.ErrorContains(t, err, "failed to get attestation data for slot 100")
	})

	t.Run("multiple beacon clients: returns aggregated error when all servers respond with error", func(t *testing.T) {
		const numberOfBeaconServers = 3
		var beaconServersURLs []string
		for i := 0; i < numberOfBeaconServers; i++ {
			server, _ := createBeaconServer(t, beaconServerResponseOptions{WithAttestationDataEndpointError: true})
			beaconServersURLs = append(beaconServersURLs, server.URL)
		}
		client, err := createClient(ctx, strings.Join(beaconServersURLs, ";"), withWeightedAttestationData)
		require.NoError(t, err)

		response, dataVersion, err := client.GetAttestationData(t.Context(), phase0.Slot(100))

		require.Nil(t, response)
		require.Equal(t, DataVersionNil, dataVersion)
		require.Error(t, err)
		require.ErrorContains(t, err, "all 3 clients failed to get attestation data for slot 100")
		require.ErrorContains(t, err, "encountered errors:")
	})

	t.Run("single beacon client: should not return error when Slot via Block Root Header returns error", func(t *testing.T) {
		beaconServer, _ := createBeaconServer(t, beaconServerResponseOptions{
			WithHeaderEndpointError: true,
		})
		client, err := createClient(ctx, beaconServer.URL, withWeightedAttestationData)
		require.NoError(t, err)

		_, _, err = client.GetAttestationData(t.Context(), phase0.Slot(100))

		require.NoError(t, err)
	})

	t.Run("single beacon client: populates blockRootToSlot cache", func(t *testing.T) {
		expectedCachedSlot := phase0.Slot(500)
		beaconServer, _ := createBeaconServer(t, beaconServerResponseOptions{
			SlotReturnedFromHeaderEndpoint: expectedCachedSlot,
		})
		client, err := createClient(ctx, beaconServer.URL, withWeightedAttestationData)
		require.NoError(t, err)

		client.GetAttestationData(t.Context(), phase0.Slot(100))

		require.Equal(t, 1, client.blockRootToSlotCache.Len())
		for root, item := range client.blockRootToSlotCache.Items() {
			require.Contains(t, roots, "0x"+hex.EncodeToString(root[:]))
			require.Equal(t, expectedCachedSlot, item.Value())
		}
	})

	t.Run("multiple beacon clients: does not await for soft timeout when all servers respond", func(t *testing.T) {
		const numberOfBeaconServers = 3
		var beaconServersURLs []string
		for i := 0; i < numberOfBeaconServers; i++ {
			server, _ := createBeaconServer(t, beaconServerResponseOptions{})
			beaconServersURLs = append(beaconServersURLs, server.URL)
		}
		client, err := createClient(ctx, strings.Join(beaconServersURLs, ";"), withWeightedAttestationData)
		require.NoError(t, err)

		startTime := time.Now()
		client.GetAttestationData(t.Context(), phase0.Slot(100))

		require.Less(t, time.Since(startTime), defaultSoftTimeout)
	})

	t.Run("multiple beacon clients: awaits for soft timeout when one of the servers is a slow responder", func(t *testing.T) {
		const numberOfFastServers = 2
		var beaconServersURLs []string
		for i := 0; i < numberOfFastServers; i++ {
			server, _ := createBeaconServer(t, beaconServerResponseOptions{})
			beaconServersURLs = append(beaconServersURLs, server.URL)
		}
		slowServer, _ := createBeaconServer(t, beaconServerResponseOptions{AttestationDataResponseDuration: time.Minute})
		beaconServersURLs = append(beaconServersURLs, slowServer.URL)

		client, err := createClient(ctx, strings.Join(beaconServersURLs, ";"), withWeightedAttestationData)
		require.NoError(t, err)

		startTime := time.Now()
		_, _, err = client.GetAttestationData(t.Context(), phase0.Slot(100))

		require.NoError(t, err)
		timeElapsed := time.Since(startTime)
		require.GreaterOrEqual(t, timeElapsed, defaultSoftTimeout)
		require.LessOrEqual(t, timeElapsed, defaultSoftTimeout+(defaultSoftTimeout/10)) //time elapsed should not be greater than soft timeout + 10%
	})

	t.Run("multiple beacon clients: awaits for hard timeout when no responses after soft timeout reached", func(t *testing.T) {
		const numberOfSlowServers = 3
		var beaconServersURLs []string
		for i := 0; i < numberOfSlowServers; i++ {
			server, _ := createBeaconServer(t, beaconServerResponseOptions{AttestationDataResponseDuration: defaultHardTimeout * 2})
			beaconServersURLs = append(beaconServersURLs, server.URL)
		}
		client, err := createClient(ctx, strings.Join(beaconServersURLs, ";"), withWeightedAttestationData)
		require.NoError(t, err)

		startTime := time.Now()
		response, version, err := client.GetAttestationData(t.Context(), phase0.Slot(100))

		require.Error(t, err)
		// The hard-timeout path returns before any per-client error is recorded, so
		// errs stays nil and the message must omit the "encountered errors:" suffix.
		require.ErrorContains(t, err, "all 3 clients failed to get attestation data for slot 100")
		require.NotContains(t, err.Error(), "encountered errors:")
		require.Nil(t, response)
		require.Equal(t, DataVersionNil, version)
		timeElapsed := time.Since(startTime)
		require.GreaterOrEqual(t, timeElapsed, defaultHardTimeout)
		require.LessOrEqual(t, timeElapsed, defaultHardTimeout+(defaultHardTimeout/10)) //time elapsed should not be greater than hard timeout + 10%
	})

	t.Run("multiple beacon clients: succeeds within soft timeout when BeaconBlockHeader(scoring) has timeout higher than hard timeout", func(t *testing.T) {
		const numberOfServers = 3
		var beaconServersURLs []string
		for i := 0; i < numberOfServers; i++ {
			server, _ := createBeaconServer(t, beaconServerResponseOptions{BeaconHeadersResponseDuration: defaultHardTimeout * 2})
			beaconServersURLs = append(beaconServersURLs, server.URL)
		}
		client, err := createClient(ctx, strings.Join(beaconServersURLs, ";"), withWeightedAttestationData)
		require.NoError(t, err)

		startTime := time.Now()
		response, version, err := client.GetAttestationData(t.Context(), phase0.Slot(100))

		require.NoError(t, err)
		require.NotNil(t, response)
		require.Equal(t, spec.DataVersionPhase0, version)
		timeElapsed := time.Since(startTime)
		require.LessOrEqual(t, timeElapsed, client.weightedAttestationDataSoftTimeout)
	})

	t.Run("multiple beacon clients: responses are correctly weighted", func(t *testing.T) {
		const testSlot, testEpoch = phase0.Slot(100), phase0.Epoch(10)
		const numberOfBeaconServers = 3
		var (
			beaconServersURLs []string
			sourceEpoch       = testEpoch
			bestSourceEpoch   = testEpoch + 1 // epoch number has a lot of weight, increasing its value  makes it 'best'
			targetEpoch       = testEpoch
		)
		for i := 0; i < numberOfBeaconServers; i++ {
			lastServer := i == numberOfBeaconServers-1
			if lastServer {
				sourceEpoch = bestSourceEpoch
			}
			attestationDataResponse := createAttestationDataResponse(
				testSlot,
				0,
				roots[1],
				roots[2],
				roots[3],
				sourceEpoch,
				targetEpoch,
			)
			server, _ := createBeaconServer(t, beaconServerResponseOptions{
				AttestationDataResponse: attestationDataResponse,
			})
			beaconServersURLs = append(beaconServersURLs, server.URL)
		}

		client, err := createClient(ctx, strings.Join(beaconServersURLs, ";"), withWeightedAttestationData)
		require.NoError(t, err)

		response, version, err := client.GetAttestationData(t.Context(), testSlot)

		require.NoError(t, err)
		require.Equal(t, spec.DataVersionPhase0, version)
		require.NotNil(t, response)
		require.Equal(t, roots[1], "0x"+hex.EncodeToString(response.BeaconBlockRoot[:]))
		require.Equal(t, roots[2], "0x"+hex.EncodeToString(response.Source.Root[:]))
		require.Equal(t, roots[3], "0x"+hex.EncodeToString(response.Target.Root[:]))
		require.Equal(t, testEpoch, response.Target.Epoch)
		require.Equal(t, bestSourceEpoch, response.Source.Epoch)
		require.Equal(t, testSlot, response.Slot)
	})
}

// blockRootToSlot records its block-header request like any other beacon request, failed or not; a root it
// has cached isn't requested again.
func TestBlockRootToSlot_RecordsRequest(t *testing.T) {
	const headerSlot = phase0.Slot(500)
	okServer, _ := createBeaconServer(t, beaconServerResponseOptions{SlotReturnedFromHeaderEndpoint: headerSlot})
	t.Cleanup(okServer.Close)
	failingServer, _ := createBeaconServer(t, beaconServerResponseOptions{WithHeaderEndpointError: true})
	t.Cleanup(failingServer.Close)
	client, err := createClient(t.Context(), okServer.URL+";"+failingServer.URL, false)
	require.NoError(t, err)
	okClient, failingClient := client.clients[0], client.clients[1]

	recordedBefore := recordedCLRequests(t, "BeaconBlockHeader", nil)
	for range 2 { // the second time from the cache
		slot, err := client.blockRootToSlot(t.Context(), okClient, phase0.Root{1}, 100, client.log)
		require.NoError(t, err)
		require.Equal(t, headerSlot, slot)
	}
	_, err = client.blockRootToSlot(t.Context(), failingClient, phase0.Root{2}, 100, client.log)
	require.Error(t, err)

	require.Equal(t, map[recordedRequest]uint64{
		{server: okClient.Address(), method: http.MethodGet}:                                                            1,
		{server: failingClient.Address(), method: http.MethodGet, failed: true, status: http.StatusInternalServerError}: 1,
	}, recordedCLRequests(t, "BeaconBlockHeader", recordedBefore))
}

func createClient(
	ctx context.Context,
	beaconServerURL string,
	withWeightedAttestationData bool) (*GoClient, error) {
	opt, err := NewOptions(
		Options{
			BeaconNodeAddr:              beaconServerURL,
			CommonTimeout:               defaultHardTimeout,
			LongTimeout:                 time.Second,
			WithWeightedAttestationData: withWeightedAttestationData,
		}, 0)
	if err != nil {
		return nil, err
	}

	return New(ctx, zap.NewNop(), opt)
}

type beaconServerResponseOptions struct {
	WithAttestationDataEndpointError,
	WithHeaderEndpointError bool
	// BeaconHeadersResponseDuration helps configure scenarios where the '/eth/v1/beacon/headers' Beacon endpoint responds with a delay specified by this variable.
	BeaconHeadersResponseDuration,
	// AttestationDataResponseDuration helps configure scenarios where the '/eth/v1/validator/attestation_data' Beacon endpoint responds with a delay specified by this variable.
	AttestationDataResponseDuration time.Duration
	AttestationDataResponse []byte
	// BlockRoot overrides the random block root in attestation data responses.
	BlockRoot                      string
	SlotReturnedFromHeaderEndpoint phase0.Slot
}

func createBeaconServer(t *testing.T, options beaconServerResponseOptions) (*httptest.Server, *hashmap.Map[phase0.Slot, int]) {
	// serverGotRequests keeps track of server requests made (in thread-safe manner).
	serverGotRequests := hashmap.New[phase0.Slot, int]()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		for endpoint, responseBody := range beaconEndpointResponses {
			if r.URL.Path == endpoint {
				if _, err := w.Write(responseBody); err != nil {
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				return
			}
		}

		//this endpoint is not called for simple attestation data
		if strings.HasPrefix(r.URL.Path, "/eth/v1/beacon/headers") {
			time.Sleep(options.BeaconHeadersResponseDuration)
			if options.WithHeaderEndpointError {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			resp := fmt.Appendf(nil, `{
				"execution_optimistic": false,
				"finalized": false,
				"data": {
					"header": {
						"message": {
							"slot": "%d",
							"proposer_index": "595427",
							"parent_root": "0xba8c80a13eecced00fe61d628d15d471694a2d253c0a9d9157055a6f19941fee",
							"state_root": "0x9689b331f33a227d54ad7c4c17e2b7c8e2e3fec9c925e6f212fe9e3941e4f6f9",
							"body_root": "0x6be1346b5e812847696c6f18d86754b930ebe4421a1d108b3ae14d02e19a7cef"
						},
						"signature": "0xb4edd7ffa8cba8e976dfcb5d375f4715fb2993fd27677776805733d454895e76f2d249b81a34a0ae6a37c1072d713bcd0fbc5617b13a51e36807bc17d8de1dd18d670a8bc8e8f9481e888822d08dba067e58844d8796653536cd450ad01acf90"
					},
					"root": "0x2922d4d36529c39ae7c463bc0a18f434d616954bdc0a38f7c24e0847a181de15",
					"canonical": true
				}
			}`, options.SlotReturnedFromHeaderEndpoint)
			if _, err := w.Write(resp); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			return
		}

		require.Equal(t, http.MethodGet, r.Method)
		require.Equal(t, "/eth/v1/validator/attestation_data", r.URL.Path)

		slotStr := r.URL.Query().Get("slot")
		slotUint, err := strconv.ParseUint(slotStr, 10, 64)
		require.NoError(t, err)
		require.NotZero(t, slotUint)
		slot := phase0.Slot(slotUint)

		// Record this server request.
		for {
			prevCnt, _ := serverGotRequests.GetOrSet(slot, 0)
			success := serverGotRequests.CompareAndSwap(slot, prevCnt, prevCnt+1)
			if success {
				break
			}
		}

		committeeIndexStr := r.URL.Query().Get("committee_index")
		committeeIndex, err := strconv.ParseUint(committeeIndexStr, 10, 64)
		require.NoError(t, err)
		require.Zero(t, committeeIndex)

		//setup scenario when the endpoint responds with the pre-configured delay (tests related to timeouts)
		time.Sleep(options.AttestationDataResponseDuration)

		if options.WithAttestationDataEndpointError {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		var attestationDataResponse []byte
		if len(options.AttestationDataResponse) != 0 {
			attestationDataResponse = options.AttestationDataResponse
		} else {
			blockRoot := options.BlockRoot
			if blockRoot == "" {
				blockRoot = roots[rand.Int()%len(roots)]
			}
			attestationDataResponse = createAttestationDataResponse(
				slot,
				phase0.CommitteeIndex(committeeIndex),
				blockRoot,
				roots[rand.Int()%len(roots)],
				roots[rand.Int()%len(roots)],
				epochs[rand.Int()%len(epochs)],
				epochs[rand.Int()%len(epochs)])
		}
		if _, err := w.Write(attestationDataResponse); err != nil {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
	}))

	return server, serverGotRequests
}

func createAttestationDataResponse(
	slot phase0.Slot,
	committeeIndex phase0.CommitteeIndex,
	blockRoot, sourceRoot, targetRoot string,
	sourceEpoch, targetEpoch phase0.Epoch,
) []byte {
	resp := fmt.Appendf(nil, `{
		"data": {
		  "slot": "%d",
		  "index": "%d",
		  "beacon_block_root": "%s",
		  "source": {
			"epoch": "%d",
			"root": "%s"
		  },
		  "target": {
			"epoch": "%d",
			"root": "%s"
		  }
		}
	  }`, slot, committeeIndex, blockRoot, sourceEpoch, sourceRoot, targetEpoch, targetRoot)

	return resp
}

// mustParseRoot converts a "0x"-prefixed hex string to phase0.Root.
func mustParseRoot(t *testing.T, hexRoot string) phase0.Root {
	t.Helper()
	var root phase0.Root
	b, err := hex.DecodeString(hexRoot[2:])
	require.NoError(t, err)
	copy(root[:], b)
	return root
}

func TestVerifyAndRefetchIfStale_CacheMiss(t *testing.T) {
	gc := &GoClient{
		headCache: ttlcache.New[phase0.Slot, phase0.Root](),
		log:       zap.NewNop(),
	}

	// Cache has no entry for slot 100
	attData := &phase0.AttestationData{
		Slot:            100,
		BeaconBlockRoot: phase0.Root{0x01},
	}

	result, stale := gc.verifyAndRefetchIfStale(context.Background(), 100, attData)

	require.Equal(t, attData, result, "should return original data on cache miss")
	require.True(t, stale, "unverified data should be marked stale on cache miss")
}

// HeadRootAtSlot exposes the head-event cache as the operator's own view for the same-slot check: the
// root a head event named for the slot, or no view.
func TestHeadRootAtSlot(t *testing.T) {
	gc := &GoClient{
		headCache: ttlcache.New[phase0.Slot, phase0.Root](),
		log:       zap.NewNop(),
	}
	gc.headCache.Set(100, phase0.Root{0x01}, ttlcache.DefaultTTL)

	root, ok := gc.HeadRootAtSlot(100)
	require.True(t, ok)
	require.Equal(t, phase0.Root{0x01}, root)

	_, ok = gc.HeadRootAtSlot(101)
	require.False(t, ok)
}

func TestVerifyAndRefetchIfStale_CacheHit_Match(t *testing.T) {
	expectedRoot := phase0.Root{0x01, 0x02, 0x03}

	gc := &GoClient{
		headCache: ttlcache.New[phase0.Slot, phase0.Root](),
		log:       zap.NewNop(),
	}
	gc.headCache.Set(100, expectedRoot, ttlcache.DefaultTTL)

	attData := &phase0.AttestationData{
		Slot:            100,
		BeaconBlockRoot: expectedRoot, // Matches cached root
	}

	result, stale := gc.verifyAndRefetchIfStale(context.Background(), 100, attData)

	require.Equal(t, attData, result, "should return original data on match")
	require.False(t, stale, "data is not stale on match")
}

func TestVerifyAndRefetchIfStale_InsufficientTimeForRetry(t *testing.T) {
	expectedRoot := phase0.Root{0x01, 0x02, 0x03}
	staleRoot := phase0.Root{0xAA, 0xBB, 0xCC}

	gc := &GoClient{
		headCache: ttlcache.New[phase0.Slot, phase0.Root](),
		log:       zap.NewNop(),
	}
	gc.headCache.Set(100, expectedRoot, ttlcache.DefaultTTL)

	staleData := &phase0.AttestationData{
		Slot:            100,
		BeaconBlockRoot: staleRoot,
	}

	// Context with deadline < minTimeForRetry (600ms)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	result, stale := gc.verifyAndRefetchIfStale(ctx, 100, staleData)

	require.Equal(t, staleData, result, "should return original data when insufficient time")
	require.True(t, stale, "data is stale when retry skipped")
}

func TestVerifyAndRefetchIfStale_RefetchSuccess(t *testing.T) {
	expectedRoot := phase0.Root{0x01, 0x02, 0x03}
	staleRoot := phase0.Root{0xAA, 0xBB, 0xCC}

	gc := &GoClient{
		headCache: ttlcache.New[phase0.Slot, phase0.Root](),
		log:       zap.NewNop(),
	}
	gc.headCache.Set(100, expectedRoot, ttlcache.DefaultTTL)

	// Mock fetch returns correct root on re-fetch.
	correctData := &phase0.AttestationData{
		Slot:            100,
		BeaconBlockRoot: expectedRoot,
	}
	gc.fetchAttestationDataFunc = func(ctx context.Context, slot phase0.Slot) (*phase0.AttestationData, error) {
		return correctData, nil
	}

	staleData := &phase0.AttestationData{
		Slot:            100,
		BeaconBlockRoot: staleRoot,
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	result, stale := gc.verifyAndRefetchIfStale(ctx, 100, staleData)

	require.Equal(t, correctData, result, "should return re-fetched data on success")
	require.False(t, stale, "data is not stale when re-fetch matches expected root")
}

func TestVerifyAndRefetchIfStale_RefetchFailed(t *testing.T) {
	expectedRoot := phase0.Root{0x01, 0x02, 0x03}
	staleRoot := phase0.Root{0xAA, 0xBB, 0xCC}

	gc := &GoClient{
		headCache: ttlcache.New[phase0.Slot, phase0.Root](),
		log:       zap.NewNop(),
	}
	gc.headCache.Set(100, expectedRoot, ttlcache.DefaultTTL)

	// Mock fetch returns error.
	gc.fetchAttestationDataFunc = func(ctx context.Context, slot phase0.Slot) (*phase0.AttestationData, error) {
		return nil, fmt.Errorf("beacon node unavailable")
	}

	staleData := &phase0.AttestationData{
		Slot:            100,
		BeaconBlockRoot: staleRoot,
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	result, stale := gc.verifyAndRefetchIfStale(ctx, 100, staleData)

	require.Equal(t, staleData, result, "should return original data on re-fetch failure")
	require.True(t, stale, "data is stale when re-fetch failed")
}

func TestVerifyAndRefetchIfStale_RefetchStillMismatch(t *testing.T) {
	expectedRoot := phase0.Root{0x01, 0x02, 0x03}
	staleRoot := phase0.Root{0xAA, 0xBB, 0xCC}
	anotherRoot := phase0.Root{0xDD, 0xEE, 0xFF}

	gc := &GoClient{
		headCache: ttlcache.New[phase0.Slot, phase0.Root](),
		log:       zap.NewNop(),
	}
	gc.headCache.Set(100, expectedRoot, ttlcache.DefaultTTL)

	// Mock fetch returns different (but still wrong) root - simulates reorg.
	refetchedData := &phase0.AttestationData{
		Slot:            100,
		BeaconBlockRoot: anotherRoot,
	}
	gc.fetchAttestationDataFunc = func(ctx context.Context, slot phase0.Slot) (*phase0.AttestationData, error) {
		return refetchedData, nil
	}

	staleData := &phase0.AttestationData{
		Slot:            100,
		BeaconBlockRoot: staleRoot,
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	result, stale := gc.verifyAndRefetchIfStale(ctx, 100, staleData)

	require.Equal(t, refetchedData, result, "should return re-fetched data (likely more recent)")
	require.True(t, stale, "data is stale when still mismatched")
}

func TestVerifyAndRefetchIfStale_ContextCancelledDuringDelay(t *testing.T) {
	expectedRoot := phase0.Root{0x01, 0x02, 0x03}
	staleRoot := phase0.Root{0xAA, 0xBB, 0xCC}

	gc := &GoClient{
		headCache: ttlcache.New[phase0.Slot, phase0.Root](),
		log:       zap.NewNop(),
	}
	gc.headCache.Set(100, expectedRoot, ttlcache.DefaultTTL)

	fetchCalled := false
	gc.fetchAttestationDataFunc = func(ctx context.Context, slot phase0.Slot) (*phase0.AttestationData, error) {
		fetchCalled = true
		return nil, fmt.Errorf("should not be called")
	}

	staleData := &phase0.AttestationData{
		Slot:            100,
		BeaconBlockRoot: staleRoot,
	}

	// Context with enough time for minTimeForRetry check but canceled during delay.
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	go func() {
		time.Sleep(20 * time.Millisecond) // Cancel before refetchDelay (100ms) completes
		cancel()
	}()

	result, stale := gc.verifyAndRefetchIfStale(ctx, 100, staleData)

	require.Equal(t, staleData, result, "should return original data when canceled during delay")
	require.True(t, stale, "data is stale when context canceled")
	require.False(t, fetchCalled, "should not have called fetch when canceled during delay")
}

// newStaleAttestationDataClient is a client whose head-event cache names one root for the slot while its beacon
// node keeps answering with another, so every GetAttestationData call takes the stale-data refetch path. onFetch,
// if set, runs inside each fetch and its error fails it.
func newStaleAttestationDataClient(slot phase0.Slot, onFetch func(ctx context.Context) error) (*GoClient, *atomic.Int32) {
	gc := &GoClient{
		headCache:            ttlcache.New[phase0.Slot, phase0.Root](),
		attestationDataCache: ttlcache.New[phase0.Slot, *phase0.AttestationData](),
		log:                  zap.NewNop(),
	}
	gc.headCache.Set(slot, phase0.Root{0x01}, ttlcache.DefaultTTL)

	var fetches atomic.Int32
	gc.fetchAttestationDataFunc = func(ctx context.Context, s phase0.Slot) (*phase0.AttestationData, error) {
		fetches.Add(1)
		if onFetch != nil {
			if err := onFetch(ctx); err != nil {
				return nil, err
			}
		}
		return &phase0.AttestationData{Slot: s, BeaconBlockRoot: phase0.Root{0xAA}}, nil
	}
	return gc, &fetches
}

// Through GetAttestationData the caller's deadline reaches the refetch guard: with too little time left the
// refetch is skipped, and counted as skipped, rather than waited out.
func TestGetAttestationData_DeadlineReachesRefetchGuard(t *testing.T) {
	gc, fetches := newStaleAttestationDataClient(100, nil)
	skipped := observability.InstrumentName(observabilityNamespace, "attestation_data.refetch_skipped")
	skippedBefore := int64CounterValue(t, skipped)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()

	start := time.Now()
	_, _, err := gc.GetAttestationData(ctx, 100)
	require.NoError(t, err)
	require.Less(t, time.Since(start), refetchDelay, "the refetch delay is not waited out")
	require.EqualValues(t, 1, fetches.Load(), "no refetch without time for it")
	require.EqualValues(t, 1, int64CounterValue(t, skipped)-skippedBefore, "the skip is counted")
}

// int64CounterValue is the cumulative value of a package-global Int64 counter, summed over its attributes.
func int64CounterValue(t *testing.T, name string) int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, pkgTestMetricReader.Collect(t.Context(), &rm))
	var total int64
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok, "%s is not an int64 counter", name)
			for _, dp := range sum.DataPoints {
				total += dp.Value
			}
		}
	}
	return total
}

// A caller that is already done starts no fetch.
func TestGetAttestationData_DoneCallerStartsNoFetch(t *testing.T) {
	gc, fetches := newStaleAttestationDataClient(100, nil)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, _, err := gc.GetAttestationData(ctx, 100)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, fetches.Load())
}

// The leader's cancellation doesn't fail the callers joined into its request, which is what the fetch runs
// detached from.
func TestGetAttestationData_LeaderCancellationDoesNotFailJoinedCaller(t *testing.T) {
	started, release := make(chan struct{}, 1), make(chan struct{})
	gc, _ := newStaleAttestationDataClient(100, func(ctx context.Context) error {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return ctx.Err()
	})

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, _, err := gc.GetAttestationData(leaderCtx, 100)
		leaderDone <- err
	}()
	<-started // the leader's fetch is in flight

	joinedDone := make(chan error, 1)
	go func() {
		_, _, err := gc.GetAttestationData(context.Background(), 100)
		joinedDone <- err
	}()
	time.Sleep(50 * time.Millisecond) // let the second caller join the in-flight request

	cancelLeader()
	close(release)
	require.NoError(t, <-joinedDone)
	require.NoError(t, <-leaderDone)
}

// scaleToAttestationWindow keeps fetch budgets proportional to the attestation window: unchanged
// pre-Gloas (1/3 of the slot), x3/4 from Gloas (1/4 of the slot).
func TestScaleToAttestationWindow(t *testing.T) {
	const gloasEpoch = 5
	netCfg := networkconfig.TestNetworkWithGloas(gloasEpoch)
	gc := &GoClient{beaconConfig: netCfg.Beacon}

	preGloasSlot := phase0.Slot(uint64(gloasEpoch-1) * netCfg.SlotsPerEpoch)
	gloasSlot := phase0.Slot(uint64(gloasEpoch) * netCfg.SlotsPerEpoch)

	// Pre-Gloas (1/3 window): unchanged.
	require.Equal(t, 2*time.Second, gc.scaleToAttestationWindow(2*time.Second, preGloasSlot))
	require.Equal(t, 5*time.Second, gc.scaleToAttestationWindow(5*time.Second, preGloasSlot))
	// Gloas (1/4 window): x3/4.
	require.Equal(t, 1500*time.Millisecond, gc.scaleToAttestationWindow(2*time.Second, gloasSlot))
	require.Equal(t, 3750*time.Millisecond, gc.scaleToAttestationWindow(5*time.Second, gloasSlot))
}
