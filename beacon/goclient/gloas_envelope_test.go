package goclient

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/attestantio/go-eth2-client/spec/deneb"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/stretchr/testify/require"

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

	require.NoError(t, client.SubmitExecutionPayloadEnvelope(t.Context(), contents))

	want, err := contents.MarshalSSZ()
	require.NoError(t, err)
	require.Equal(t, 1, failing.requestCount())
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
// the §4 block submit). Any other refusal is an error, including the one from a node that doesn't have the
// block yet, which the proposer runner retries.
func TestSubmitExecutionPayloadEnvelopeRejections(t *testing.T) {
	var resp mocks.Response
	client := newFakeNodeClient(t, newFakeNodeFunc(t, envelopesRoute, func(*http.Request) mocks.Response { return resp }))
	publish := func(status int, message string) error {
		resp = mocks.NewResponse(json.RawMessage(message), mocks.WithStatusCode(status))
		return client.SubmitExecutionPayloadEnvelope(t.Context(), testEnvelopeContents())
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
