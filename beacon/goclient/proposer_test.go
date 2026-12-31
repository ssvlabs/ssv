package goclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	eth2apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	apiv1electra "github.com/attestantio/go-eth2-client/api/v1/electra"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	ssz "github.com/ferranbt/fastssz"
	"github.com/jellydator/ttlcache/v3"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/observability/log"
	"github.com/ssvlabs/ssv/protocol/v2/types/ssvtestingutils"
	"github.com/ssvlabs/ssv/utils/hashmap"
)

const (
	// proposalPreparationEndpoint is the beacon API endpoint for submitting proposal preparations
	proposalPreparationEndpoint = "/eth/v1/validator/prepare_beacon_proposer"
	// proposalEndpointPrefix is the beacon API endpoint prefix for block proposals
	proposalEndpointPrefix = "/eth/v3/validator/blocks/"

	// Common test values
	testSlot     = phase0.Slot(100)
	testGraffiti = "test graffiti"
)

// getTestRANDAO returns a test RANDAO reveal for testing purposes
func getTestRANDAO() []byte {
	testBlock := ssvtestingutils.TestingBeaconBlockV(spec.DataVersionElectra)
	return testBlock.Electra.Block.Body.RANDAOReveal[:]
}

// Mock beacon server response options for proposal endpoints
type beaconProposalServerOptions struct {
	// Delay for proposal response
	ProposalResponseDuration time.Duration
	// Return error for proposal endpoint
	WithProposalEndpointError bool
	// Custom proposal response
	ProposalResponse []byte
	// Fee recipient to use in response
	FeeRecipient bellatrix.ExecutionAddress
	// Use blinded proposal
	BlindedProposal bool
}

// Creates a mock beacon server for proposal testing
func createProposalBeaconServer(t *testing.T, options beaconProposalServerOptions) (*httptest.Server, *hashmap.Map[phase0.Slot, int]) {
	serverGotRequests := hashmap.New[phase0.Slot, int]()

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Handle standard beacon endpoints
		if resp, ok := beaconEndpointResponses[r.URL.Path]; ok {
			w.Header().Set("Content-Type", "application/json")
			if _, err := w.Write(resp); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
			}
			return
		}

		// Handle proposal endpoint
		if strings.HasPrefix(r.URL.Path, proposalEndpointPrefix) {
			require.Equal(t, http.MethodGet, r.Method)

			if options.WithProposalEndpointError {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}

			// Extract slot from path
			parts := strings.Split(r.URL.Path, "/")
			slotStr := parts[len(parts)-1]
			slot, err := strconv.ParseUint(slotStr, 10, 64)
			require.NoError(t, err)
			require.NotZero(t, slot)

			// Add delay if specified
			time.Sleep(options.ProposalResponseDuration)

			// Return custom response if provided
			if len(options.ProposalResponse) > 0 {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Eth-Consensus-Version", "electra")
				if options.BlindedProposal {
					w.Header().Set("Eth-Execution-Payload-Blinded", "true")
				}
				if _, err := w.Write(options.ProposalResponse); err != nil {
					w.WriteHeader(http.StatusInternalServerError)
				}
				return
			}

			// Generate response dynamically
			proposalResp := createProposalResponseSafe(t, phase0.Slot(slot), options.FeeRecipient, options.BlindedProposal)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("Eth-Consensus-Version", "electra")
			if options.BlindedProposal {
				w.Header().Set("Eth-Execution-Payload-Blinded", "true")
			}
			if _, err := w.Write(proposalResp); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
			}
			return
		}

		// Handle proposal preparations endpoint
		if r.URL.Path == proposalPreparationEndpoint {
			require.Equal(t, http.MethodPost, r.Method)
			w.WriteHeader(http.StatusOK)
			return
		}

		// Unknown endpoint
		w.WriteHeader(http.StatusNotFound)
	}))

	return server, serverGotRequests
}

// createProposalResponseSafe returns a beacon node's response with a test block of the given slot and fee
// recipient. It changes a copy: the test blocks are shared, and servers build their responses concurrently.
func createProposalResponseSafe(t *testing.T, slot phase0.Slot, feeRecipient bellatrix.ExecutionAddress, blinded bool) []byte {
	t.Helper()

	var data any
	if blinded {
		block := new(apiv1electra.BlindedBeaconBlock)
		copySSZ(t, block, ssvtestingutils.TestingBlindedBeaconBlockV(spec.DataVersionElectra).ElectraBlinded)
		block.Slot = slot
		block.Body.ExecutionPayloadHeader.FeeRecipient = feeRecipient
		data = block
	} else {
		contents := new(apiv1electra.BlockContents)
		copySSZ(t, contents, ssvtestingutils.TestingBeaconBlockV(spec.DataVersionElectra).Electra)
		contents.Block.Slot = slot
		contents.Block.Body.ExecutionPayload.FeeRecipient = feeRecipient
		data = contents
	}

	response, err := json.Marshal(map[string]any{"data": data})
	require.NoError(t, err)
	return response
}

// copySSZ makes dst a deep copy of src.
func copySSZ(t *testing.T, dst ssz.Unmarshaler, src ssz.Marshaler) {
	t.Helper()
	encoded, err := src.MarshalSSZ()
	require.NoError(t, err)
	require.NoError(t, dst.UnmarshalSSZ(encoded))
}

func TestGetBeaconBlock_FeeRecipientValidation(t *testing.T) {
	ctx := context.Background()

	t.Run("zero fee recipient is logged", func(t *testing.T) {
		// Create server with zero fee recipient
		server, _ := createProposalBeaconServer(t, beaconProposalServerOptions{
			FeeRecipient: bellatrix.ExecutionAddress{}, // Zero address
		})
		defer server.Close()

		client, err := createClient(ctx, server.URL, false)
		require.NoError(t, err)

		slot := testSlot
		graffiti := []byte(testGraffiti)
		randao := getTestRANDAO()

		// Should get block successfully but fee recipient should be zero
		versionedProposal, marshaledBlk, err := client.GetBeaconBlock(t.Context(), slot, graffiti, randao)
		require.NoError(t, err)
		require.NotNil(t, versionedProposal)
		require.NotNil(t, marshaledBlk)
		require.Equal(t, spec.DataVersionElectra, versionedProposal.Version)

		feeRecipient, err := versionedProposal.FeeRecipient()
		require.NoError(t, err)
		require.True(t, feeRecipient.IsZero(), "fee recipient should be zero")
	})

	t.Run("non-zero fee recipient works correctly", func(t *testing.T) {
		// Create server with valid fee recipient
		nonZeroFeeRecipient := bellatrix.ExecutionAddress{0x12, 0x34, 0x56, 0x78}
		server, _ := createProposalBeaconServer(t, beaconProposalServerOptions{
			FeeRecipient: nonZeroFeeRecipient,
		})
		defer server.Close()

		client, err := createClient(ctx, server.URL, false)
		require.NoError(t, err)

		slot := testSlot
		graffiti := []byte(testGraffiti)
		randao := getTestRANDAO()

		versionedProposal, marshaledBlk, err := client.GetBeaconBlock(t.Context(), slot, graffiti, randao)
		require.NoError(t, err)
		require.NotNil(t, versionedProposal)
		require.NotNil(t, marshaledBlk)
		require.Equal(t, spec.DataVersionElectra, versionedProposal.Version)

		feeRecipient, err := versionedProposal.FeeRecipient()
		require.NoError(t, err)
		require.False(t, feeRecipient.IsZero(), "fee recipient should not be zero")

		// Check the actual value
		require.Equal(t, nonZeroFeeRecipient, feeRecipient)
	})

	t.Run("blinded block with zero fee recipient", func(t *testing.T) {
		// Create server with blinded block and zero fee recipient
		server, _ := createProposalBeaconServer(t, beaconProposalServerOptions{
			FeeRecipient:    bellatrix.ExecutionAddress{}, // Zero address
			BlindedProposal: true,
		})
		defer server.Close()

		client, err := createClient(ctx, server.URL, false)
		require.NoError(t, err)

		slot := testSlot
		graffiti := []byte(testGraffiti)
		randao := getTestRANDAO()

		versionedProposal, marshaledBlk, err := client.GetBeaconBlock(t.Context(), slot, graffiti, randao)
		require.NoError(t, err)
		require.NotNil(t, versionedProposal)
		require.NotNil(t, marshaledBlk)
		require.Equal(t, spec.DataVersionElectra, versionedProposal.Version)

		require.True(t, versionedProposal.Blinded, "should return a blinded block")
		feeRecipient, err := versionedProposal.FeeRecipient()
		require.NoError(t, err)
		require.True(t, feeRecipient.IsZero(), "fee recipient should be zero")
	})

	t.Run("blinded block with non-zero fee recipient", func(t *testing.T) {
		// Create server with blinded block and valid fee recipient
		nonZeroFeeRecipient := bellatrix.ExecutionAddress{0xaa, 0xbb, 0xcc, 0xdd}
		server, _ := createProposalBeaconServer(t, beaconProposalServerOptions{
			FeeRecipient:    nonZeroFeeRecipient,
			BlindedProposal: true,
		})
		defer server.Close()

		client, err := createClient(ctx, server.URL, false)
		require.NoError(t, err)

		slot := testSlot
		graffiti := []byte(testGraffiti)
		randao := getTestRANDAO()

		versionedProposal, marshaledBlk, err := client.GetBeaconBlock(t.Context(), slot, graffiti, randao)
		require.NoError(t, err)
		require.NotNil(t, versionedProposal)
		require.NotNil(t, marshaledBlk)
		require.Equal(t, spec.DataVersionElectra, versionedProposal.Version)

		require.True(t, versionedProposal.Blinded, "should return a blinded block")
		feeRecipient, err := versionedProposal.FeeRecipient()
		require.NoError(t, err)
		require.False(t, feeRecipient.IsZero(), "fee recipient should not be zero")
		require.Equal(t, nonZeroFeeRecipient, feeRecipient)
	})

	t.Run("handles proposal endpoint error", func(t *testing.T) {
		// Create server that returns error
		server, _ := createProposalBeaconServer(t, beaconProposalServerOptions{
			WithProposalEndpointError: true,
		})
		defer server.Close()

		client, err := createClient(ctx, server.URL, false)
		require.NoError(t, err)

		slot := testSlot
		graffiti := []byte(testGraffiti)
		randao := getTestRANDAO()

		versionedProposal, marshaledBlk, err := client.GetBeaconBlock(t.Context(), slot, graffiti, randao)
		require.Error(t, err)
		require.Nil(t, versionedProposal)
		require.Nil(t, marshaledBlk)
	})
}

func TestSubmitProposalPreparationBatches(t *testing.T) {
	gc := &GoClient{
		log: log.TestLogger(t),
	}

	t.Run("batches are split correctly", func(t *testing.T) {
		// Create 1500 preparations (should be 3 batches of 500)
		preparations := make([]*eth2apiv1.ProposalPreparation, 1500)
		for i := range preparations {
			preparations[i] = &eth2apiv1.ProposalPreparation{
				ValidatorIndex: phase0.ValidatorIndex(i),
				FeeRecipient:   bellatrix.ExecutionAddress{byte(i % 256)},
			}
		}

		var batchSizes []int
		err := gc.submitProposalPreparationBatches(preparations, func(batch []*eth2apiv1.ProposalPreparation) error {
			batchSizes = append(batchSizes, len(batch))
			return nil
		})

		require.NoError(t, err)
		require.Equal(t, []int{500, 500, 500}, batchSizes, "should split into 3 batches of 500")
	})

	t.Run("continues processing after batch failure", func(t *testing.T) {
		preparations := make([]*eth2apiv1.ProposalPreparation, 1500)
		for i := range preparations {
			preparations[i] = &eth2apiv1.ProposalPreparation{
				ValidatorIndex: phase0.ValidatorIndex(i),
			}
		}

		var processedBatches []int
		err := gc.submitProposalPreparationBatches(preparations, func(batch []*eth2apiv1.ProposalPreparation) error {
			batchIndex := int(batch[0].ValidatorIndex) / 500
			processedBatches = append(processedBatches, batchIndex)

			if batchIndex == 1 {
				// Second batch fails
				return fmt.Errorf("batch %d failed", batchIndex)
			}
			return nil
		})

		require.Error(t, err)
		require.Contains(t, err.Error(), "partially submitted proposal preparations: 1000/1500")
		require.Equal(t, []int{0, 1, 2}, processedBatches, "all batches should be attempted")
	})

	t.Run("handles complete failure", func(t *testing.T) {
		preparations := make([]*eth2apiv1.ProposalPreparation, 100)
		for i := range preparations {
			preparations[i] = &eth2apiv1.ProposalPreparation{
				ValidatorIndex: phase0.ValidatorIndex(i),
			}
		}

		attemptCount := 0
		err := gc.submitProposalPreparationBatches(preparations, func(batch []*eth2apiv1.ProposalPreparation) error {
			attemptCount++
			return fmt.Errorf("batch submission failed")
		})

		require.Error(t, err)
		require.Contains(t, err.Error(), fmt.Sprintf("failed to submit any of %d proposal preparations", len(preparations)))
		require.Equal(t, 1, attemptCount, "should attempt once")
	})

	t.Run("handles empty preparations", func(t *testing.T) {
		callCount := 0
		err := gc.submitProposalPreparationBatches([]*eth2apiv1.ProposalPreparation{}, func(batch []*eth2apiv1.ProposalPreparation) error {
			callCount++
			return nil
		})

		require.NoError(t, err)
		require.Equal(t, 0, callCount, "should not call submit function for empty preparations")
	})
}

func TestGetProposalParallel_MultiClient(t *testing.T) {
	ctx := context.Background()

	t.Run("races multiple clients for fastest response", func(t *testing.T) {
		// Create 3 servers with different response times
		feeRecipient1 := bellatrix.ExecutionAddress{0x11}
		feeRecipient2 := bellatrix.ExecutionAddress{0x22}
		feeRecipient3 := bellatrix.ExecutionAddress{0x33}

		// Pre-generate block responses to avoid race conditions
		blockResponse1 := createProposalResponseSafe(t, testSlot, feeRecipient1, false)
		blockResponse2 := createProposalResponseSafe(t, testSlot, feeRecipient2, false)
		blockResponse3 := createProposalResponseSafe(t, testSlot, feeRecipient3, false)

		server1, _ := createProposalBeaconServer(t, beaconProposalServerOptions{
			ProposalResponseDuration: 500 * time.Millisecond,
			ProposalResponse:         blockResponse1,
		})
		defer server1.Close()

		server2, _ := createProposalBeaconServer(t, beaconProposalServerOptions{
			ProposalResponseDuration: 50 * time.Millisecond, // Fastest
			ProposalResponse:         blockResponse2,
		})
		defer server2.Close()

		server3, _ := createProposalBeaconServer(t, beaconProposalServerOptions{
			ProposalResponseDuration: 1000 * time.Millisecond,
			ProposalResponse:         blockResponse3,
		})
		defer server3.Close()

		// Create multi-client
		client, err := createClient(ctx, strings.Join([]string{server1.URL, server2.URL, server3.URL}, ";"), false)
		require.NoError(t, err)

		graffiti := []byte(testGraffiti)
		randao := getTestRANDAO()

		startTime := time.Now()
		versionedProposal, marshaledBlk, err := client.GetBeaconBlock(t.Context(), testSlot, graffiti, randao)
		elapsed := time.Since(startTime)

		require.NoError(t, err)
		require.NotNil(t, versionedProposal)
		require.NotNil(t, marshaledBlk)
		require.Equal(t, spec.DataVersionElectra, versionedProposal.Version)

		actualFeeRecipient, err := versionedProposal.FeeRecipient()
		require.NoError(t, err)

		// Should get response from fastest server (server2 with 50ms delay)
		require.Equal(t, feeRecipient2, actualFeeRecipient, "should get response from fastest server (server2)")

		t.Logf("Response time: %v (from server with 50ms delay)", elapsed)
	})

	t.Run("handles context cancellation", func(t *testing.T) {
		// Create slow server
		server, _ := createProposalBeaconServer(t, beaconProposalServerOptions{
			ProposalResponseDuration: 5 * time.Second,
		})
		defer server.Close()

		client, err := createClient(ctx, server.URL, false)
		require.NoError(t, err)

		slot := testSlot
		graffiti := []byte(testGraffiti)
		randao := getTestRANDAO()

		// Create context with immediate cancellation
		cancelCtx, cancel := context.WithCancel(t.Context())
		cancel()

		versionedProposal, marshaledBlk, err := client.GetBeaconBlock(cancelCtx, slot, graffiti, randao)
		require.Error(t, err)
		require.Nil(t, versionedProposal)
		require.Nil(t, marshaledBlk)
	})

	t.Run("handles all clients failing", func(t *testing.T) {
		// Create servers that all return errors
		server1, _ := createProposalBeaconServer(t, beaconProposalServerOptions{
			WithProposalEndpointError: true,
		})
		defer server1.Close()

		server2, _ := createProposalBeaconServer(t, beaconProposalServerOptions{
			WithProposalEndpointError: true,
		})
		defer server2.Close()

		client, err := createClient(ctx, strings.Join([]string{server1.URL, server2.URL}, ";"), false)
		require.NoError(t, err)

		slot := testSlot
		graffiti := []byte(testGraffiti)
		randao := getTestRANDAO()

		versionedProposal, marshaledBlk, err := client.GetBeaconBlock(t.Context(), slot, graffiti, randao)
		require.Error(t, err)
		require.Contains(t, err.Error(), "all 2 clients failed")
		require.Nil(t, versionedProposal)
		require.Nil(t, marshaledBlk)
	})
}

func TestProposalPreparationReconnectLogic_SkipsOnProviderError(t *testing.T) {
	requestCounter := 0
	// Create a test server that should NOT receive any requests
	server, _ := createProposalBeaconServer(t, beaconProposalServerOptions{})
	defer server.Close()

	// Override handler to count requests
	origHandler := server.Config.Handler
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == proposalPreparationEndpoint {
			requestCounter++
		}
		origHandler.ServeHTTP(w, r)
	})

	client, err := createClientForProposerTest(t, server.URL)
	require.NoError(t, err)

	var providerCalled atomic.Bool
	client.SetProposalPreparationsProvider(func() ([]*eth2apiv1.ProposalPreparation, error) {
		providerCalled.Store(true)
		return nil, fmt.Errorf("provider error")
	})

	// Manually call the reconnect handler to test it (simulating a reconnection)
	if len(client.clients) > 0 {
		client.handleProposalPreparationsOnReconnect(t.Context(), client.clients[0], client.log)
	}

	require.True(t, providerCalled.Load(), "provider should be called")
	require.Equal(t, 0, requestCounter, "should not have made any requests")
}

func TestProposalPreparationReconnectLogic_SkipsOnEmptyPreparations(t *testing.T) {
	requestCounter := 0
	server, _ := createProposalBeaconServer(t, beaconProposalServerOptions{})
	defer server.Close()

	// Override handler to count requests
	origHandler := server.Config.Handler
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == proposalPreparationEndpoint {
			requestCounter++
		}
		origHandler.ServeHTTP(w, r)
	})

	client, err := createClientForProposerTest(t, server.URL)
	require.NoError(t, err)

	var providerCalled atomic.Bool
	client.SetProposalPreparationsProvider(func() ([]*eth2apiv1.ProposalPreparation, error) {
		providerCalled.Store(true)
		return []*eth2apiv1.ProposalPreparation{}, nil
	})

	// Should return early for empty preparations
	if len(client.clients) > 0 {
		client.handleProposalPreparationsOnReconnect(t.Context(), client.clients[0], client.log)
	}
	require.True(t, providerCalled.Load(), "provider should be called")
	require.Equal(t, 0, requestCounter, "should not have made any requests")
}

func TestProposalPreparationReconnectLogic_SubmitsSuccessfully(t *testing.T) {
	expectedPreparations := []*eth2apiv1.ProposalPreparation{
		{
			ValidatorIndex: 1,
			FeeRecipient:   bellatrix.ExecutionAddress{1, 2, 3},
		},
		{
			ValidatorIndex: 2,
			FeeRecipient:   bellatrix.ExecutionAddress{4, 5, 6},
		},
	}

	var mu sync.Mutex
	var submittedPreparations []*eth2apiv1.ProposalPreparation
	submissionCalled := false

	// Create a test server that captures the submitted preparations
	server, _ := createProposalBeaconServer(t, beaconProposalServerOptions{})
	defer server.Close()

	// Override handler to capture submissions
	origHandler := server.Config.Handler
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == proposalPreparationEndpoint {
			mu.Lock()
			submissionCalled = true
			var preps []*eth2apiv1.ProposalPreparation
			err := json.NewDecoder(r.Body).Decode(&preps)
			require.NoError(t, err)
			submittedPreparations = append(submittedPreparations, preps...)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			return
		}
		origHandler.ServeHTTP(w, r)
	})

	// First create client without provider - OnActive will skip
	client, err := createClientForProposerTest(t, server.URL)
	require.NoError(t, err)

	// Set the provider for testing
	client.SetProposalPreparationsProvider(func() ([]*eth2apiv1.ProposalPreparation, error) {
		return expectedPreparations, nil
	})

	recordedBefore := recordedCLRequests(t, "SubmitProposalPreparations", nil)
	// Manually trigger reconnection behavior
	if len(client.clients) > 0 {
		client.handleProposalPreparationsOnReconnect(t.Context(), client.clients[0], client.log)
	}

	// Verify submission was called and all preparations were submitted
	mu.Lock()
	defer mu.Unlock()
	require.True(t, submissionCalled, "submission endpoint should be called")
	require.Equal(t, expectedPreparations, submittedPreparations)
	// Recorded under the regular submit's route.
	require.Equal(t, map[recordedRequest]uint64{
		{server: client.clients[0].Address(), method: http.MethodPost}: 1,
	}, recordedCLRequests(t, "SubmitProposalPreparations", recordedBefore))
}

func TestProposalPreparationReconnectLogic_HandlesSubmissionError(t *testing.T) {
	submissionAttempts := 0

	// Create a test server that returns an error
	server, _ := createProposalBeaconServer(t, beaconProposalServerOptions{})
	defer server.Close()

	// Override handler to return error
	origHandler := server.Config.Handler
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == proposalPreparationEndpoint {
			submissionAttempts++
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"submission failed"}`))
			return
		}
		origHandler.ServeHTTP(w, r)
	})

	client, err := createClientForProposerTest(t, server.URL)
	require.NoError(t, err)

	client.SetProposalPreparationsProvider(func() ([]*eth2apiv1.ProposalPreparation, error) {
		return []*eth2apiv1.ProposalPreparation{
			{ValidatorIndex: 1, FeeRecipient: bellatrix.ExecutionAddress{1}},
		}, nil
	})

	recordedBefore := recordedCLRequests(t, "SubmitProposalPreparations", nil)
	// Should handle submission error gracefully
	if len(client.clients) > 0 {
		client.handleProposalPreparationsOnReconnect(t.Context(), client.clients[0], client.log)
	}
	require.Equal(t, 1, submissionAttempts, "should attempt submission once")
	require.Equal(t, map[recordedRequest]uint64{
		{server: client.clients[0].Address(), method: http.MethodPost, failed: true, status: http.StatusInternalServerError}: 1,
	}, recordedCLRequests(t, "SubmitProposalPreparations", recordedBefore))
}

func TestProposalPreparationReconnectLogic_SkipsOnNilProvider(t *testing.T) {
	// Create a test server that should NOT receive any requests
	server, _ := createProposalBeaconServer(t, beaconProposalServerOptions{})
	defer server.Close()

	requestCounter := 0
	// Override handler to count requests
	origHandler := server.Config.Handler
	server.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == proposalPreparationEndpoint {
			requestCounter++
		}
		origHandler.ServeHTTP(w, r)
	})

	client, err := New(t.Context(), log.TestLogger(t), Options{
		BeaconNodeAddr: server.URL,
		CommonTimeout:  time.Second * 2,
		LongTimeout:    time.Second * 5,
	})
	require.NoError(t, err)

	// Don't set the provider - it should remain nil
	// This simulates a reconnection happening before SetProposalPreparationsProvider is called

	// Manually call the reconnect handler to test it (simulating a reconnection)
	if len(client.clients) > 0 {
		client.handleProposalPreparationsOnReconnect(t.Context(), client.clients[0], client.log)
	}

	// Should not have made any requests since provider is nil
	require.Equal(t, 0, requestCounter, "should not have made any requests when provider is nil")
}

func TestVerifyProposalParent(t *testing.T) {
	parentRoot := phase0.Root{0xBB}

	tests := []struct {
		name       string
		slot       phase0.Slot
		parentHead *phase0.Root // cached head of the previous slot
		counted    map[string]int64
		logged     bool
	}{
		{name: "match", slot: testSlot, parentHead: &parentRoot, counted: map[string]int64{"verify": 1, "match": 1}},
		{name: "mismatch", slot: testSlot, parentHead: &phase0.Root{0xAA}, counted: map[string]int64{"verify": 1, "mismatch": 1}, logged: true},
		{name: "cache miss", slot: testSlot, counted: map[string]int64{"verify": 1, "cache_miss": 1}},
		{name: "genesis", slot: 0, counted: map[string]int64{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			const clientAddr = "http://verify-proposal-parent"
			core, logs := observer.New(zap.InfoLevel)
			gc := &GoClient{headCache: ttlcache.New[phase0.Slot, phase0.Root]()}
			if tt.parentHead != nil {
				gc.headCache.Set(tt.slot-1, *tt.parentHead, ttlcache.NoTTL)
			}

			before := proposalParentCounts(t, clientAddr)
			gc.verifyProposalParent(t.Context(), zap.New(core), tt.slot, parentRoot, clientAddr)
			require.Equal(t, tt.counted, countedSince(before, proposalParentCounts(t, clientAddr)))

			if !tt.logged {
				require.Empty(t, logs.All())
				return
			}
			require.Equal(t, 1, logs.Len())
			entry := logs.All()[0]
			require.Equal(t, zap.InfoLevel, entry.Level)
			require.Equal(t, clientAddr, entry.ContextMap()["client"])
		})
	}
}

// Every beacon node has its own proposal parent counters from the start, and a check counts for the one whose
// proposal is used.
func TestGetBeaconBlock_CountsParentCheckPerBeaconNode(t *testing.T) {
	parentRoot, err := ssvtestingutils.TestingBeaconBlockV(spec.DataVersionElectra).ParentRoot()
	require.NoError(t, err)

	tests := []struct {
		name        string
		beaconNodes int           // only the last one answers
		softTimeout time.Duration // how long proposals are collected
	}{
		{name: "one beacon node", beaconNodes: 1},
		{name: "proposal during collection", beaconNodes: 2, softTimeout: time.Minute},
		{name: "proposal after collection", beaconNodes: 2, softTimeout: 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			last := tt.beaconNodes - 1
			urls := make([]string, tt.beaconNodes)
			for i := range urls {
				server, _ := createProposalBeaconServer(t, beaconProposalServerOptions{WithProposalEndpointError: i != last})
				defer server.Close()
				urls[i] = server.URL
			}
			client, err := createClient(t.Context(), strings.Join(urls, ";"), false)
			require.NoError(t, err)
			client.proposalSoftTimeout = tt.softTimeout
			client.headCache.Set(testSlot-1, parentRoot, ttlcache.NoTTL)

			before := make([]map[string]int64, tt.beaconNodes)
			for i, c := range client.clients {
				before[i] = proposalParentCounts(t, c.Address())
				require.Len(t, before[i], 4, "every counter has a series before the first proposal")
			}

			_, _, err = client.GetBeaconBlock(t.Context(), testSlot, []byte(testGraffiti), getTestRANDAO())
			require.NoError(t, err)

			for i, c := range client.clients {
				want := map[string]int64{}
				if i == last {
					want = map[string]int64{"verify": 1, "match": 1}
				}
				require.Equal(t, want, countedSince(before[i], proposalParentCounts(t, c.Address())))
			}
		})
	}
}

// proposalParentCounts returns the values of the ssv.cl.proposal.parent_* counters for the beacon node at
// clientAddr, by the rest of their name.
func proposalParentCounts(t *testing.T, clientAddr string) map[string]int64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, pkgTestMetricReader.Collect(t.Context(), &rm))
	attrs := attribute.NewSet(semconv.ServerAddress(clientAddr))
	counts := make(map[string]int64)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			name, ok := strings.CutPrefix(m.Name, "ssv.cl.proposal.parent_")
			if !ok {
				continue
			}
			sum, ok := m.Data.(metricdata.Sum[int64])
			require.True(t, ok, "%s is not an int64 counter", m.Name)
			for _, dp := range sum.DataPoints {
				if dp.Attributes.Equals(&attrs) {
					counts[name] = dp.Value
				}
			}
		}
	}
	return counts
}

// countedSince returns the counters that grew between before and after, and by how much.
func countedSince(before, after map[string]int64) map[string]int64 {
	counted := make(map[string]int64)
	for name, value := range after {
		if value != before[name] {
			counted[name] = value - before[name]
		}
	}
	return counted
}

func createClientForProposerTest(t *testing.T, serverURL string) (*GoClient, error) {
	opt, err := NewOptions(
		Options{
			BeaconNodeAddr: serverURL,
			CommonTimeout:  time.Second * 2,
			LongTimeout:    time.Second * 5,
		}, 0)
	if err != nil {
		return nil, err
	}

	return New(t.Context(), log.TestLogger(t), opt)
}
