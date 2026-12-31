package goclient

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/attestantio/go-eth2-client/api"
	"github.com/attestantio/go-eth2-client/spec/deneb"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/beacon/goclient/mocks"
	"github.com/ssvlabs/ssv/protocol/v2/blockchain/beacon"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

const envelopesRoute = "/eth/v1/beacon/execution_payload_envelopes"

// GoClient must satisfy the Gloas §6 envelope beacon-node surface.
var _ beacon.GloasEnvelopeCalls = (*GoClient)(nil)

func minimalExecutionPayloadEnvelope() *gloas.ExecutionPayloadEnvelope {
	return &gloas.ExecutionPayloadEnvelope{
		Payload:           &gloas.ExecutionPayload{},
		ExecutionRequests: &gloas.ExecutionRequests{},
		BuilderIndex:      gloas.BuilderIndexSelfBuild,
	}
}

func testEnvelopeContents() *gloas.SignedExecutionPayloadEnvelopeContents {
	produced := &gloas.ProducedEnvelope{
		Envelope:  minimalExecutionPayloadEnvelope(),
		KZGProofs: []deneb.KZGProof{{0x01}},
		Blobs:     []deneb.Blob{{0x02}},
	}
	return produced.Signed(phase0.BLSSignature{0x01})
}

// Every beacon node gets the reveal, not just the first to accept it, and one accepting it is enough. The
// body is SignedExecutionPayloadEnvelopeContents as SSZ: the signed full envelope (the node signs over its
// blinded form, whose root is the same) with the blobs and KZG proofs any beacon node needs to broadcast it.
func TestSubmitExecutionPayloadEnvelope(t *testing.T) {
	contents := testEnvelopeContents()
	accepting := []*fakeNode{
		newStatusNode(t, envelopesRoute, http.StatusOK),
		newStatusNode(t, envelopesRoute, http.StatusOK),
	}
	failing := newStatusNode(t, envelopesRoute, http.StatusInternalServerError)
	client := newFakeNodeClient(t, accepting[0], failing, accepting[1])

	require.NoError(t, client.SubmitExecutionPayloadEnvelope(t.Context(), contents, time.Time{}))

	want, err := contents.MarshalSSZ()
	require.NoError(t, err)
	waitForRequests(t, accepting[0], failing, accepting[1])
	for _, node := range accepting {
		req, body := node.lastRequest(t)
		require.Equal(t, http.MethodPost, req.Method)
		require.Equal(t, contentTypeSSZ, req.Header.Get("Content-Type"))
		require.Equal(t, consensusVersionGloas, req.Header.Get(consensusVersionHeader))
		// The blobs-carrying Contents form: the required beacon-APIs#624 header (SIP #94 §6).
		require.Equal(t, "true", req.Header.Get("Eth-Blob-Data-Included"))
		// The route answers with no content and JSON errors; Prysm refuses an SSZ-only Accept with 406.
		require.Equal(t, contentTypeJSON, req.Header.Get("Accept"))
		require.Equal(t, want, body)
	}
}

// An envelope the beacon node already knows is a successful publish: the builder operator publishes to each
// of its beacon nodes, and operators sharing a beacon node publish the identical reveal (the §6 analog of
// the §4 block submit). Any other refusal is an error, and so retried, including the one from a node that
// doesn't have the block yet.
func TestSubmitExecutionPayloadEnvelopeRejections(t *testing.T) {
	var resp mocks.Response
	client := newFakeNodeClient(t, newFakeNodeFunc(t, envelopesRoute, func(*http.Request) mocks.Response { return resp }))
	publish := func(status int, message string) error {
		resp = mocks.NewResponse(json.RawMessage(message), mocks.WithStatusCode(status))
		return client.SubmitExecutionPayloadEnvelope(t.Context(), testEnvelopeContents(), time.Time{})
	}

	// Lodestar's response before v1.46.
	require.NoError(t, publish(http.StatusInternalServerError, `{"code":500,"message":"EXECUTION_PAYLOAD_ENVELOPE_ERROR_ALREADY_KNOWN"}`))
	// Teku's response.
	require.NoError(t, publish(http.StatusBadRequest, `{"code":400,"message":"Failed broadcast validation: Already received execution payload envelope with block root 0x01 from builder with index 18446744073709551615"}`))
	require.ErrorContains(t, publish(http.StatusBadRequest, `{"code":400,"message":"invalid envelope"}`), "invalid envelope")

	// The responses of nodes that haven't imported the block yet.
	for name, message := range map[string]string{
		"Prysm":                      "gossip validation failed: envelope beacon block root is unknown",
		"Prysm, stored but not head": "gossip validation failed: envelope beacon block root is not canonical head",
		"Teku":                       "Failed broadcast validation",
		"Lighthouse":                 "BAD_REQUEST: envelope failed gossip verification: BlockRootUnknown { block_root: 0x01 }",
	} {
		require.ErrorContains(t, publish(http.StatusBadRequest, `{"code":400,"message":"`+message+`"}`), message, name)
	}
}

// envelopeNode is a beacon node that answers an envelope submit by the time since start, and records when each
// one came.
type envelopeNode struct {
	addressedClient
	start  time.Time
	answer func(ctx context.Context, at time.Duration) error
	asked  []time.Duration
}

func (n *envelopeNode) SubmitExecutionPayloadEnvelope(ctx context.Context, _ *api.SubmitExecutionPayloadEnvelopeOpts) error {
	at := time.Since(n.start)
	n.asked = append(n.asked, at)
	return n.answer(ctx, at)
}

// A beacon node that refuses the envelope, or hangs until the common timeout, gets it again until it accepts it
// or retryUntil passes, after a delay that doubles from 50 ms to 500 ms. Each node is retried on its own,
// whatever the others answer, and the call returns once one has accepted.
func TestSubmitExecutionPayloadEnvelopeRetries(t *testing.T) {
	type answer = func(ctx context.Context, at time.Duration) error
	refused := errors.New("envelope beacon block root is unknown")
	refuse := func(context.Context, time.Duration) error { return refused }
	importBlockFor := func(d time.Duration) answer { // refuses until the block is imported
		return func(_ context.Context, at time.Duration) error {
			if at < d {
				return refused
			}
			return nil
		}
	}
	hang := func(ctx context.Context, _ time.Duration) error {
		<-ctx.Done()
		return ctx.Err()
	}
	at := func(ms ...int) []time.Duration {
		times := make([]time.Duration, len(ms))
		for i, m := range ms {
			times[i] = time.Duration(m) * time.Millisecond
		}
		return times
	}

	const commonTimeout = time.Second
	for _, tt := range []struct {
		name     string
		nodes    []answer
		retryFor time.Duration
		shutdown time.Duration // when the caller's context is canceled, if it is
		asked    [][]time.Duration
		took     time.Duration
		err      error
	}{
		{
			name:     "one accepts once it has the block, the other hangs",
			nodes:    []answer{importBlockFor(300 * time.Millisecond), hang},
			retryFor: 2500 * time.Millisecond,
			asked:    [][]time.Duration{at(0, 50, 150, 350), at(0, 1050, 2150)},
			took:     350 * time.Millisecond,
		},
		{
			// The first may have taken it without its blobs.
			name:     "one accepts at once, the other once it has the block",
			nodes:    []answer{importBlockFor(0), importBlockFor(300 * time.Millisecond)},
			retryFor: 2500 * time.Millisecond,
			asked:    [][]time.Duration{at(0), at(0, 50, 150, 350)},
		},
		{
			name:     "refused until retryUntil",
			nodes:    []answer{refuse, refuse},
			retryFor: 2500 * time.Millisecond,
			asked:    [][]time.Duration{at(0, 50, 150, 350, 750, 1250, 1750, 2250), at(0, 50, 150, 350, 750, 1250, 1750, 2250)},
			took:     2250 * time.Millisecond,
			err:      refused,
		},
		{
			name:     "refused after retryUntil",
			nodes:    []answer{refuse},
			retryFor: -time.Millisecond,
			asked:    [][]time.Duration{at(0)},
			err:      refused,
		},
		{
			name:     "shut down",
			nodes:    []answer{refuse, hang},
			retryFor: 2500 * time.Millisecond,
			shutdown: 60 * time.Millisecond,
			asked:    [][]time.Duration{at(0, 50), at(0)},
			took:     60 * time.Millisecond,
			err:      refused,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				gc := &GoClient{log: zap.NewNop(), commonTimeout: commonTimeout}
				for _, node := range tt.nodes {
					gc.clients = append(gc.clients, &envelopeNode{start: start, answer: node})
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if tt.shutdown > 0 {
					time.AfterFunc(tt.shutdown, cancel)
				}

				err := gc.SubmitExecutionPayloadEnvelope(ctx, testEnvelopeContents(), start.Add(tt.retryFor))
				require.ErrorIs(t, err, tt.err)
				require.Equal(t, tt.took, time.Since(start))

				time.Sleep(time.Minute) // by then the retries in the background are over
				synctest.Wait()
				for i, client := range gc.clients {
					require.Equal(t, tt.asked[i], client.(*envelopeNode).asked, "node %d", i)
				}
			})
		})
	}
}
