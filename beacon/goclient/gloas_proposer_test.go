package goclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/attestantio/go-eth2-client/api"
	"github.com/attestantio/go-eth2-client/spec/deneb"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/beacon/goclient/mocks"
	"github.com/ssvlabs/ssv/observability"
	"github.com/ssvlabs/ssv/protocol/v2/blockchain/beacon"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

// GoClient must satisfy the Gloas proposer beacon-node surface.
var _ beacon.GloasProposerCalls = (*GoClient)(nil)

// recordedRequest is one request a route recorded: the beacon node it went to, its HTTP method, and for a
// failed one the response status (0 when the failure carries none).
type recordedRequest struct {
	server string
	method string
	failed bool
	status int
}

// recordedCLRequests counts, per series, the requests ssv.cl.request.duration has recorded for routeName
// beyond those counted in since (nil for all of them).
func recordedCLRequests(t *testing.T, routeName string, since map[recordedRequest]uint64) map[recordedRequest]uint64 {
	t.Helper()
	var rm metricdata.ResourceMetrics
	require.NoError(t, pkgTestMetricReader.Collect(t.Context(), &rm))
	name := observability.InstrumentName(observabilityNamespace, "request.duration")
	counts := make(map[recordedRequest]uint64)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			hist, ok := m.Data.(metricdata.Histogram[float64])
			require.True(t, ok, "%s is not a float64 histogram", name)
			for _, dp := range hist.DataPoints {
				if route, _ := dp.Attributes.Value("http.route_name"); route.AsString() != routeName {
					continue
				}
				server, _ := dp.Attributes.Value(semconv.ServerAddressKey)
				method, _ := dp.Attributes.Value(semconv.HTTPRequestMethodKey)
				status, failed := dp.Attributes.Value("http.response.error_status_code")
				series := recordedRequest{server: server.AsString(), method: method.AsString(), failed: failed, status: int(status.AsInt64())}
				counts[series] += dp.Count
			}
		}
	}
	for series, n := range since {
		counts[series] -= n
		if counts[series] == 0 {
			delete(counts, series)
		}
	}
	return counts
}

// waitForRecordedCLRequest waits until routeName has recorded series once, beyond the requests counted in
// since. GetGloasBeaconBlock asks its beacon nodes at once, so a test that needs their requests to end in a
// set order waits for one to be on record before it lets the next node answer. It polls in a loop rather
// than with require.Eventually, which would run recordedCLRequests' assertions off the test's goroutine,
// and fails the test after the common timeout.
func waitForRecordedCLRequest(t *testing.T, routeName string, since map[recordedRequest]uint64, series recordedRequest) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), defaultCommonTimeout)
	defer cancel()
	for recordedCLRequests(t, routeName, since)[series] != 1 {
		select {
		case <-ctx.Done():
			require.FailNowf(t, ctx.Err().Error(), "%s has not recorded %+v", routeName, series)
		case <-time.After(time.Millisecond):
		}
	}
}

const produceRoute = "/eth/v4/validator/blocks/7"

// testRandao is the RANDAO reveal the produce tests request; go-eth2-client checks the block carries it.
var testRandao = []byte{0x01}

// testGloasBlock is a self-built block for slot 7 that carries testRandao.
func testGloasBlock() *gloas.BeaconBlock {
	block := gloas.TestingBeaconBlock(7)
	block.Body.RANDAOReveal = phase0.BLSSignature{0x01}
	return block
}

// testGloasContents is testGloasBlock with its payload, as a beacon node answers a self-build: the block
// plus its envelope, blobs and KZG proofs.
func testGloasContents(t *testing.T) *gloas.BlockContents {
	t.Helper()
	block := testGloasBlock()
	blockRoot, err := block.HashTreeRoot()
	require.NoError(t, err)
	envelope := minimalExecutionPayloadEnvelope()
	envelope.BeaconBlockRoot = blockRoot // go-eth2-client checks the envelope is the block's
	return &gloas.BlockContents{
		Block:                    block,
		ExecutionPayloadEnvelope: envelope,
		KZGProofs:                []deneb.KZGProof{{0x01}, {0x02}},
		Blobs:                    []deneb.Blob{{0x03}},
	}
}

// produceResponse is a produceBlockV4 SSZ response carrying body, flagged by Eth-Execution-Payload-Included as
// the block contents or the bare block, with any further headers.
func produceResponse(t *testing.T, body interface{ MarshalSSZ() ([]byte, error) }, included bool, opts ...mocks.ResponseOption) mocks.Response {
	t.Helper()
	ssz, err := body.MarshalSSZ()
	require.NoError(t, err)
	opts = append([]mocks.ResponseOption{
		mocks.WithHeader("Content-Type", contentTypeSSZ),
		mocks.WithHeader(consensusVersionHeader, consensusVersionGloas),
		mocks.WithHeader("Eth-Execution-Payload-Included", strconv.FormatBool(included)),
	}, opts...)
	return mocks.NewResponse(ssz, opts...)
}

// testBuilderConfig is a produce config with one builder entry for url, whose bids must reach minBid.
func testBuilderConfig(url string, minBid phase0.Gwei) *gloas.ProduceBuilderConfig {
	return &gloas.ProduceBuilderConfig{
		BuilderBoostFactor: 100,
		Builders: []*gloas.ProduceBuilderEntry{{
			URL:                []byte(url),
			Auth:               &gloas.SignedBuilderRequestAuth{Message: &gloas.BuilderRequestAuth{Data: []byte{0x01}, Slot: 7}},
			BuilderPubkeys:     []phase0.BLSPubKey{{0xab}},
			MinBid:             minBid,
			BuilderBoostFactor: 100,
		}},
	}
}

// hangUntilGivenUpOn is the answer of a beacon node that never produces a block: it holds the request until
// the client gives up on it.
func hangUntilGivenUpOn(r *http.Request) mocks.Response {
	<-r.Context().Done()
	return mocks.NewResponse(nil, mocks.WithStatusCode(http.StatusServiceUnavailable))
}

// producedResult is what a GetGloasBeaconBlock call started by produceAsync returned.
type producedResult struct {
	block *gloas.ProducedBlock
	err   error
}

// produceAsync asks client for slot 7's block in the background, for a test that steers the beacon nodes
// while the request is in flight.
func produceAsync(ctx context.Context, client *GoClient, builderConfig *gloas.ProduceBuilderConfig) <-chan producedResult {
	result := make(chan producedResult, 1)
	go func() {
		block, err := client.GetGloasBeaconBlock(ctx, 7, nil, testRandao, builderConfig)
		result <- producedResult{block: block, err: err}
	}()
	return result
}

// awaitProduced returns what a produceAsync call ended with, failing the test when it hasn't ended in time.
func awaitProduced(t *testing.T, result <-chan producedResult, wait time.Duration) producedResult {
	t.Helper()
	select {
	case produced := <-result:
		return produced
	case <-time.After(wait):
		t.Fatalf("GetGloasBeaconBlock did not return within %s", wait)
		return producedResult{}
	}
}

// With no builder config, produce POSTs a neutral local-build config as SSZ and asks for the payload. A
// self-build answers with BlockContents, flagged by Eth-Execution-Payload-Included: the block plus the
// envelope, blobs and KZG proofs the operator reveals in §6.
func TestGetGloasBeaconBlock(t *testing.T) {
	contents := testGloasContents(t)
	node := newFakeNode(t, produceRoute, produceResponse(t, contents, true))

	got, err := newFakeNodeClient(t, node).GetGloasBeaconBlock(t.Context(), 7, []byte{0x02}, testRandao, nil)
	require.NoError(t, err)
	require.Equal(t, phase0.Slot(7), got.Block.Slot)
	require.Empty(t, got.BuilderURL)
	require.NotNil(t, got.Envelope)
	require.Equal(t, contents.ExecutionPayloadEnvelope.BeaconBlockRoot, got.Envelope.Envelope.BeaconBlockRoot)
	require.Equal(t, gloas.BuilderIndexSelfBuild, got.Envelope.Envelope.BuilderIndex)
	require.Equal(t, contents.KZGProofs, got.Envelope.KZGProofs)
	require.Equal(t, contents.Blobs, got.Envelope.Blobs)

	req, body := node.lastRequest(t)
	require.Equal(t, http.MethodPost, req.Method)
	query := req.URL.Query()
	require.Equal(t, "true", query.Get("include_payload"))
	require.Equal(t, "0x01"+strings.Repeat("00", 95), query.Get("randao_reveal"))
	require.Equal(t, "0x02"+strings.Repeat("00", 31), query.Get("graffiti"))
	require.Equal(t, contentTypeSSZ, req.Header.Get("Content-Type"))
	require.Equal(t, consensusVersionGloas, req.Header.Get(consensusVersionHeader))
	neutral, err := gloas.NeutralProduceBuilderConfig().MarshalSSZ()
	require.NoError(t, err)
	require.Equal(t, neutral, body)
}

// A self-build that comes back without its payload fails its beacon node: the payload was asked for, and the
// proposer runner can't propose the block without it.
func TestGetGloasBeaconBlock_SelfBuildWithoutPayload(t *testing.T) {
	node := newFakeNode(t, produceRoute, produceResponse(t, testGloasBlock(), false))

	got, err := newFakeNodeClient(t, node).GetGloasBeaconBlock(t.Context(), 7, nil, testRandao, nil)
	require.ErrorContains(t, err, "self-build block without its payload")
	require.Nil(t, got)
}

// With a builder config, produce sends it as the SSZ body, and a block built on a builder's bid comes back bare,
// with the winning builder's Eth-Builder-Url (beacon-APIs#630).
func TestGetGloasBeaconBlock_BuilderBid(t *testing.T) {
	const builderURL = "https://builder.example.com"
	cfg := testBuilderConfig(builderURL, 10)
	block := testGloasBlock()
	bid := block.Body.SignedExecutionPayloadBid.Message
	bid.BuilderIndex, bid.Value = 5, 10 // a builder's bid at its entry's min_bid
	node := newFakeNode(t, produceRoute, produceResponse(t, block, false, mocks.WithHeader("Eth-Builder-Url", builderURL)))

	got, err := newFakeNodeClient(t, node).GetGloasBeaconBlock(t.Context(), 7, nil, testRandao, cfg)
	require.NoError(t, err)
	require.Equal(t, builderURL, got.BuilderURL)
	require.Equal(t, gloas.BuilderIndex(5), got.Block.Body.SignedExecutionPayloadBid.Message.BuilderIndex)
	require.Nil(t, got.Envelope, "the winning builder releases its envelope")

	_, body := node.lastRequest(t)
	want, err := cfg.MarshalSSZ()
	require.NoError(t, err)
	require.Equal(t, want, body)
}

// GetGloasBeaconBlock logs, at debug, which beacon node's block it uses (here not the first one configured,
// which fails) and whether that node built the block itself.
func TestGetGloasBeaconBlock_LogsTheBlockUsed(t *testing.T) {
	bid := testGloasBlock()
	bid.Body.SignedExecutionPayloadBid.Message.BuilderIndex, bid.Body.SignedExecutionPayloadBid.Message.Value = 5, 10

	tests := []struct {
		name      string
		response  mocks.Response
		selfBuild bool
	}{
		{name: "self-build", response: produceResponse(t, testGloasContents(t), true), selfBuild: true},
		{name: "builder's bid", response: produceResponse(t, bid, false), selfBuild: false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			failing := newFakeNode(t, produceRoute, mocks.NewResponse(nil, mocks.WithStatusCode(http.StatusMethodNotAllowed)))
			serving := newFakeNode(t, produceRoute, tc.response)
			core, logs := observer.New(zap.DebugLevel)
			client, err := New(t.Context(), zap.New(core), Options{
				BeaconNodeAddr: failing.srv.URL + ";" + serving.srv.URL,
				CommonTimeout:  time.Second,
				LongTimeout:    time.Second,
			})
			require.NoError(t, err)

			_, err = client.GetGloasBeaconBlock(t.Context(), 7, nil, testRandao, testBuilderConfig("https://builder.example.com", 10))
			require.NoError(t, err)

			entries := logs.FilterMessage("selected fastest gloas proposal").All()
			require.Len(t, entries, 1)
			require.Equal(t, zap.DebugLevel, entries[0].Level)
			logged := entries[0].ContextMap()
			require.IsType(t, time.Duration(0), logged["took"])
			delete(logged, "took")
			require.Equal(t, map[string]any{
				"slot":        uint64(7),
				"client_addr": client.clients[1].Address(),
				"self_build":  tc.selfBuild,
			}, logged)
		})
	}
}

// GetGloasBeaconBlock isn't stopped by a beacon node that is down, by one that predates the beacon-APIs#630
// POST, by one whose block go-eth2-client refuses (here a builder's bid for another slot), or by one that
// self-builds without the payload: another beacon node serves the block. Each request is recorded against
// the beacon node it went to.
func TestGetGloasBeaconBlock_FailingNodes(t *testing.T) {
	const builderURL = "https://builder.example.com"
	otherSlot := testGloasBlock()
	otherSlot.Slot = 8
	otherSlot.Body.SignedExecutionPayloadBid.Message.BuilderIndex = 5 // a bid, so only its slot fails it

	down := httptest.NewServer(http.NotFoundHandler())
	down.Close() // refuses connections: the first beacon node is down
	predating := newFakeNode(t, produceRoute, mocks.NewResponse(nil, mocks.WithStatusCode(http.StatusMethodNotAllowed)))
	refused := newFakeNode(t, produceRoute, produceResponse(t, otherSlot, false, mocks.WithHeader("Eth-Builder-Url", builderURL)))
	bare := newFakeNode(t, produceRoute, produceResponse(t, testGloasBlock(), false))
	block := produceResponse(t, testGloasContents(t), true)
	serveBlock := make(chan struct{})
	serving := newFakeNodeFunc(t, produceRoute, func(r *http.Request) mocks.Response {
		select {
		case <-serveBlock:
		case <-r.Context().Done():
		}
		return block
	})

	client, err := New(t.Context(), zap.NewNop(), Options{
		BeaconNodeAddr: strings.Join([]string{down.URL, predating.srv.URL, refused.srv.URL, bare.srv.URL, serving.srv.URL}, ";"),
		CommonTimeout:  400 * time.Millisecond,
		LongTimeout:    500 * time.Millisecond,
	})
	require.NoError(t, err)
	downAddr, predatingAddr, refusedAddr := client.clients[0].Address(), client.clients[1].Address(), client.clients[2].Address()
	bareAddr, servingAddr := client.clients[3].Address(), client.clients[4].Address()
	want := map[recordedRequest]uint64{
		{server: downAddr, method: http.MethodPost, failed: true}:                                           1, // refused: no status
		{server: predatingAddr, method: http.MethodPost, failed: true, status: http.StatusMethodNotAllowed}: 1,
		{server: refusedAddr, method: http.MethodPost, failed: true}:                                        1, // a block refused after a 200
		{server: bareAddr, method: http.MethodPost, failed: true}:                                           1, // a self-build without its payload, after a 200
		{server: servingAddr, method: http.MethodPost}:                                                      1,
	}

	recordedBefore := recordedCLRequests(t, "GetGloasBeaconBlock", nil)
	result := produceAsync(t.Context(), client, testBuilderConfig(builderURL, 10))
	// The beacon nodes are asked at once, and the first block cancels the requests still in flight. So the
	// block is held back until the other nodes' failures are on record: each request then has one possible
	// outcome.
	for series := range want {
		if series.failed {
			waitForRecordedCLRequest(t, "GetGloasBeaconBlock", recordedBefore, series)
		}
	}
	close(serveBlock)

	produced := awaitProduced(t, result, defaultCommonTimeout)
	require.NoError(t, produced.err)
	// The serving node's block: a self-build, unlike the refused bid, with its payload, unlike the bare one.
	require.Equal(t, gloas.BuilderIndexSelfBuild, produced.block.Block.Body.SignedExecutionPayloadBid.Message.BuilderIndex)
	require.NotNil(t, produced.block.Envelope)
	for _, node := range []*fakeNode{predating, refused, bare, serving} {
		require.Equal(t, 1, node.requestCount())
		req, _ := node.lastRequest(t)
		require.Equal(t, http.MethodPost, req.Method)
	}
	require.Equal(t, want, recordedCLRequests(t, "GetGloasBeaconBlock", recordedBefore))
}

// A beacon node that is slow to produce doesn't hold back the block another beacon node already has, even
// when it is the first one configured: every node is asked at once, the first block wins, and the request
// still in flight is canceled.
func TestGetGloasBeaconBlock_SlowNodeDoesNotDelayTheBlock(t *testing.T) {
	const commonTimeout = defaultCommonTimeout

	slowAsked, slowGivenUpOn := make(chan struct{}), make(chan struct{})
	slow := newFakeNodeFunc(t, produceRoute, func(r *http.Request) mocks.Response {
		close(slowAsked)
		defer close(slowGivenUpOn)
		return hangUntilGivenUpOn(r)
	})
	block := produceResponse(t, testGloasContents(t), true)
	fast := newFakeNodeFunc(t, produceRoute, func(r *http.Request) mocks.Response {
		// Answer only once the slow node has its request, so that the block finds that request in flight.
		select {
		case <-slowAsked:
		case <-r.Context().Done():
		}
		return block
	})
	client := newFakeNodeClientWithTimeout(t, commonTimeout, slow, fast)
	slowAddr := client.clients[0].Address()

	recordedBefore := recordedCLRequests(t, "GetGloasBeaconBlock", nil)
	start := time.Now()
	got, err := client.GetGloasBeaconBlock(t.Context(), 7, nil, testRandao, nil)
	took := time.Since(start)
	require.NoError(t, err)
	require.Equal(t, phase0.Slot(7), got.Block.Slot)
	// Asked one at a time, the slow node would have held the block back for its whole timeout.
	require.Less(t, took, commonTimeout, "the block waited for the slow beacon node")

	select {
	case <-slowGivenUpOn:
	case <-time.After(commonTimeout / 2):
		t.Fatal("the request to the slow beacon node was left running")
	}
	// The canceled request is recorded the way every route records one the node canceled itself: with no
	// error status.
	waitForRecordedCLRequest(t, "GetGloasBeaconBlock", recordedBefore, recordedRequest{server: slowAddr, method: http.MethodPost})
}

// When every beacon node fails, the error holds each one's failure in the configured order, whichever failed
// first.
func TestGetGloasBeaconBlock_EveryNodeFails(t *testing.T) {
	failFirst := make(chan struct{})
	first := newFakeNodeFunc(t, produceRoute, func(r *http.Request) mocks.Response {
		select {
		case <-failFirst:
		case <-r.Context().Done():
		}
		return mocks.NewResponse(nil, mocks.WithStatusCode(http.StatusInternalServerError))
	})
	second := newStatusNode(t, produceRoute, http.StatusServiceUnavailable)
	client := newFakeNodeClientWithTimeout(t, defaultCommonTimeout, first, second)
	firstAddr, secondAddr := client.clients[0].Address(), client.clients[1].Address()

	recordedBefore := recordedCLRequests(t, "GetGloasBeaconBlock", nil)
	result := produceAsync(t.Context(), client, nil)
	// The first node fails only after the second one's failure is on record.
	waitForRecordedCLRequest(t, "GetGloasBeaconBlock", recordedBefore, recordedRequest{
		server: secondAddr, method: http.MethodPost, failed: true, status: http.StatusServiceUnavailable,
	})
	close(failFirst)

	produced := awaitProduced(t, result, defaultCommonTimeout)
	require.Nil(t, produced.block)
	var joined interface{ Unwrap() []error }
	require.ErrorAs(t, produced.err, &joined)
	errs := joined.Unwrap()
	require.Len(t, errs, 2)
	require.ErrorContains(t, errs[0], firstAddr)
	require.Equal(t, http.StatusInternalServerError, responseStatusCode(errs[0]))
	require.ErrorContains(t, errs[1], secondAddr)
	require.Equal(t, http.StatusServiceUnavailable, responseStatusCode(errs[1]))
}

// Canceling the caller's context ends the request without waiting out the common timeout.
func TestGetGloasBeaconBlock_CallerCancels(t *testing.T) {
	hung := newFakeNodeFunc(t, produceRoute, hangUntilGivenUpOn)
	client := newFakeNodeClientWithTimeout(t, defaultCommonTimeout, hung)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	result := produceAsync(ctx, client, nil)
	require.Eventually(t, func() bool { return hung.requestCount() == 1 }, defaultCommonTimeout, time.Millisecond,
		"the beacon node was not asked for a block")
	cancel()

	produced := awaitProduced(t, result, defaultCommonTimeout/2)
	require.Nil(t, produced.block)
	require.ErrorIs(t, produced.err, context.Canceled)
}

// go-eth2-client's bid checks are skipped, so a builder's bid comes back although they would refuse it: below
// its entry's min_bid, or with a reported value that counts an execution payment above the entry's cap, as
// Lighthouse and Lodestar report it.
func TestGetGloasBeaconBlock_BidChecksSkipped(t *testing.T) {
	const builderURL = "https://builder.example.com"
	for _, tc := range []struct {
		name     string
		value    phase0.Gwei
		payment  phase0.Gwei
		reported string // Eth-Execution-Payload-Value, in wei
	}{
		{name: "below min_bid", value: 9, reported: "9000000000"},
		{name: "uncapped payment in the reported value", value: 10, payment: 5, reported: "15000000000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			block := testGloasBlock()
			bid := block.Body.SignedExecutionPayloadBid.Message
			bid.BuilderIndex, bid.Value, bid.ExecutionPayment = 5, tc.value, tc.payment
			node := newFakeNode(t, produceRoute, produceResponse(t, block, false,
				mocks.WithHeader("Eth-Builder-Url", builderURL), mocks.WithHeader("Eth-Execution-Payload-Value", tc.reported)))

			got, err := newFakeNodeClient(t, node).GetGloasBeaconBlock(t.Context(), 7, nil, testRandao, testBuilderConfig(builderURL, 10))
			require.NoError(t, err)
			require.Equal(t, gloas.BuilderIndex(5), got.Block.Body.SignedExecutionPayloadBid.Message.BuilderIndex)
			require.Equal(t, builderURL, got.BuilderURL)
		})
	}
}

// beacon-APIs requires a produce response to carry Eth-Consensus-Version and, as SSZ,
// Eth-Execution-Payload-Included; go-eth2-client refuses one without either.
func TestGetGloasBeaconBlock_RequiredHeaders(t *testing.T) {
	ssz, err := testGloasBlock().MarshalSSZ()
	require.NoError(t, err)
	contentType := mocks.WithHeader("Content-Type", contentTypeSSZ)
	for _, tc := range []struct {
		name    string
		header  mocks.ResponseOption
		missing string
	}{
		{name: "no consensus version", header: mocks.WithHeader("Eth-Execution-Payload-Included", "false"), missing: consensusVersionHeader},
		{name: "no payload flag", header: mocks.WithHeader(consensusVersionHeader, consensusVersionGloas), missing: "Eth-Execution-Payload-Included"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			node := newFakeNode(t, produceRoute, mocks.NewResponse(ssz, contentType, tc.header))

			_, err := newFakeNodeClient(t, node).GetGloasBeaconBlock(t.Context(), 7, nil, testRandao, nil)
			require.ErrorContains(t, err, tc.missing)
		})
	}
}

const blocksRoute = "/eth/v2/beacon/blocks"

// Every beacon node gets the signed block, as SSZ, not just the first to accept it, and one accepting it is
// enough. A builder URL is echoed as Eth-Builder-Url (owner-match forwarding, beacon-APIs#630) so the beacon
// node forwards the block to the winning builder; without one the header is absent.
func TestSubmitGloasBeaconBlock(t *testing.T) {
	block := &gloas.SignedBeaconBlock{Message: gloas.TestingBeaconBlock(9), Signature: phase0.BLSSignature{0x01}}
	want, err := block.MarshalSSZ()
	require.NoError(t, err)

	for name, builderURL := range map[string]string{"builder URL": "https://builder.example.com", "no builder URL": ""} {
		t.Run(name, func(t *testing.T) {
			accepting := []*fakeNode{
				newStatusNode(t, blocksRoute, http.StatusOK),
				newStatusNode(t, blocksRoute, http.StatusOK),
			}
			failing := newStatusNode(t, blocksRoute, http.StatusInternalServerError)
			client := newFakeNodeClient(t, accepting[0], failing, accepting[1])

			require.NoError(t, client.SubmitGloasBeaconBlock(t.Context(), block, builderURL))

			waitForRequests(t, accepting[0], failing, accepting[1])
			for _, node := range accepting {
				req, body := node.lastRequest(t)
				require.Equal(t, http.MethodPost, req.Method)
				require.Equal(t, contentTypeSSZ, req.Header.Get("Content-Type"))
				require.Equal(t, consensusVersionGloas, req.Header.Get(consensusVersionHeader))
				// The route answers with no content and JSON errors; Prysm refuses an SSZ-only Accept with 406.
				require.Equal(t, contentTypeJSON, req.Header.Get("Accept"))
				require.Equal(t, builderURL, req.Header.Get("Eth-Builder-Url"))
				require.Equal(t, want, body)
			}
		})
	}
}

// blockNode is a beacon node that answers a block submit with err after a delay, if the request lasts that long.
type blockNode struct {
	addressedClient
	delay time.Duration
	err   error
	asked int
	ended error // how the request ended
}

func (n *blockNode) SubmitProposal(ctx context.Context, _ *api.SubmitProposalOpts) error {
	n.asked++
	select {
	case <-time.After(n.delay):
		n.ended = n.err
	case <-ctx.Done():
		n.ended = ctx.Err()
	}
	return n.ended
}

// Once a beacon node has accepted the block, the others have blockSubmitGrace to answer, so one that hangs
// doesn't hold up the §6 reveal. A slow node still gets the block, as its request goes on after that. Each node
// is asked once.
func TestSubmitGloasBeaconBlockSlowNodes(t *testing.T) {
	const (
		commonTimeout = 2 * time.Second
		hang          = time.Hour
	)
	refused := errors.New("refused")
	alreadyKnown := &api.Error{StatusCode: http.StatusInternalServerError, Data: []byte("BLOCK_ERROR_ALREADY_KNOWN")}
	for _, tt := range []struct {
		name     string
		nodes    []*blockNode
		shutdown time.Duration // when the caller's context is canceled, if it is
		took     time.Duration
		err      error
		ended    []error
	}{
		{
			name:  "every node answers",
			nodes: []*blockNode{{delay: 100 * time.Millisecond}, {delay: 300 * time.Millisecond, err: refused}},
			took:  300 * time.Millisecond,
			ended: []error{nil, refused},
		},
		{
			name:  "one is slow",
			nodes: []*blockNode{{delay: 100 * time.Millisecond}, {delay: 900 * time.Millisecond}},
			took:  100*time.Millisecond + blockSubmitGrace,
			ended: []error{nil, nil},
		},
		{
			name:  "one hangs",
			nodes: []*blockNode{{delay: hang}, {delay: 100 * time.Millisecond}, {delay: 300 * time.Millisecond}},
			took:  100*time.Millisecond + blockSubmitGrace,
			ended: []error{context.DeadlineExceeded, nil, nil},
		},
		{
			name:  "one hangs, the other knows the block",
			nodes: []*blockNode{{delay: hang}, {delay: 100 * time.Millisecond, err: alreadyKnown}},
			took:  100*time.Millisecond + blockSubmitGrace,
			ended: []error{context.DeadlineExceeded, alreadyKnown},
		},
		{
			name:  "one hangs, the other refuses",
			nodes: []*blockNode{{delay: hang}, {delay: 100 * time.Millisecond, err: refused}},
			took:  commonTimeout,
			err:   refused,
			ended: []error{context.DeadlineExceeded, refused},
		},
		{
			name:     "shut down",
			nodes:    []*blockNode{{delay: 100 * time.Millisecond}, {delay: hang}},
			shutdown: 300 * time.Millisecond,
			took:     300 * time.Millisecond,
			ended:    []error{nil, context.Canceled},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				gc := &GoClient{log: zap.NewNop(), commonTimeout: commonTimeout}
				for _, node := range tt.nodes {
					gc.clients = append(gc.clients, node)
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tt.shutdown > 0 {
					time.AfterFunc(tt.shutdown, cancel)
				}

				err := gc.SubmitGloasBeaconBlock(ctx, &gloas.SignedBeaconBlock{}, "")
				require.ErrorIs(t, err, tt.err)
				require.Equal(t, tt.took, time.Since(start))

				time.Sleep(commonTimeout) // by then every request has ended
				synctest.Wait()
				for i, node := range tt.nodes {
					require.ErrorIs(t, node.ended, tt.ended[i], "node %d", i)
					require.Equal(t, 1, node.asked, "node %d", i)
				}
			})
		})
	}
}

// A block the beacon node already knows is a successful submit: every operator submits the decided block for
// redundancy, so non-leader duplicates must not surface as errors. A genuine rejection still fails.
func TestSubmitGloasBeaconBlockRejections(t *testing.T) {
	block := &gloas.SignedBeaconBlock{Message: gloas.TestingBeaconBlock(9)}
	submit := func(status int, message string) error {
		node := newFakeNode(t, blocksRoute, mocks.NewResponse(json.RawMessage(message), mocks.WithStatusCode(status)))
		return newFakeNodeClient(t, node).SubmitGloasBeaconBlock(t.Context(), block, "")
	}

	// Lodestar's response before v1.47.
	require.NoError(t, submit(http.StatusInternalServerError, `{"code":500,"message":"BLOCK_ERROR_ALREADY_KNOWN"}`))
	require.Error(t, submit(http.StatusBadRequest, `{"code":400,"message":"invalid block"}`))
}
