package goclient

import (
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/beacon/goclient/mocks"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

const builderPreferencesRoute = "/eth/v1/validator/builder_preferences"

// preferencesNode is a fake beacon node that answers route with status and records the requests to it.
type preferencesNode struct {
	srv *httptest.Server

	mu       sync.Mutex
	requests []*http.Request
	bodies   [][]byte
}

func newPreferencesNode(t *testing.T, route string, status int) *preferencesNode {
	t.Helper()
	node := &preferencesNode{}
	node.srv = mocks.NewServerWithHandler(func(r *http.Request, resp mocks.Response) (mocks.Response, error) {
		if r.URL.Path != route {
			return resp, nil
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return mocks.Response{}, err
		}
		node.mu.Lock()
		node.requests = append(node.requests, r)
		node.bodies = append(node.bodies, body)
		node.mu.Unlock()
		return mocks.NewResponse(json.RawMessage(`{}`), mocks.WithStatusCode(status)), nil
	})
	t.Cleanup(node.srv.Close)
	return node
}

// lastRequest returns the last request to the node's route and its body.
func (n *preferencesNode) lastRequest(t *testing.T) (*http.Request, []byte) {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	require.NotEmpty(t, n.requests, "the node got no request")
	return n.requests[len(n.requests)-1], n.bodies[len(n.bodies)-1]
}

// newPreferencesClient returns a GoClient on the given fake beacon nodes.
func newPreferencesClient(t *testing.T, nodes ...*preferencesNode) *GoClient {
	t.Helper()
	addrs := make([]string, 0, len(nodes))
	for _, node := range nodes {
		addrs = append(addrs, node.srv.URL)
	}
	client, err := New(t.Context(), zap.NewNop(), Options{
		BeaconNodeAddr: strings.Join(addrs, ";"),
		CommonTimeout:  time.Second,
		LongTimeout:    time.Second,
	})
	require.NoError(t, err)
	return client
}

func testBuilderPreferences() []*gloas.BuilderPreferencesEntry {
	return []*gloas.BuilderPreferencesEntry{{
		ProposerPubkey: phase0.BLSPubKey{0xaa},
		URL:            []byte("https://builder.example.com"),
		Auth: &gloas.SignedBuilderRequestAuth{
			Message:   &gloas.BuilderRequestAuth{Data: []byte("builder.example.com"), Slot: 9},
			Signature: phase0.BLSSignature{0xbb},
		},
		MaxExecutionPayment: 1_000_000,
	}}
}

// sszList encodes entries as an SSZ list of variable-size elements: their offsets, then their encodings.
func sszList(t *testing.T, entries []*gloas.BuilderPreferencesEntry) []byte {
	t.Helper()
	encoded := make([][]byte, len(entries))
	size := 4 * len(entries)
	for i, entry := range entries {
		var err error
		encoded[i], err = entry.MarshalSSZ()
		require.NoError(t, err)
		size += len(encoded[i])
	}
	list := make([]byte, 0, size)
	offset := 4 * len(entries)
	for _, element := range encoded {
		list = binary.LittleEndian.AppendUint32(list, uint32(offset)) // #nosec G115 -- small test lists
		offset += len(element)
	}
	for _, element := range encoded {
		list = append(list, element...)
	}
	return list
}

// Every beacon node gets the entries, as SSZ, not just the first to accept them, and one accepting them is
// enough.
func TestSubmitBuilderPreferences(t *testing.T) {
	entries := testBuilderPreferences()
	accepting := []*preferencesNode{
		newPreferencesNode(t, builderPreferencesRoute, http.StatusOK),
		newPreferencesNode(t, builderPreferencesRoute, http.StatusOK),
	}
	failing := newPreferencesNode(t, builderPreferencesRoute, http.StatusInternalServerError)
	client := newPreferencesClient(t, accepting[0], failing, accepting[1])

	require.NoError(t, client.SubmitBuilderPreferences(t.Context(), entries))

	failing.lastRequest(t)
	for _, node := range accepting {
		req, body := node.lastRequest(t)
		require.Equal(t, http.MethodPost, req.Method)
		require.Equal(t, contentTypeSSZ, req.Header.Get("Content-Type"))
		require.Equal(t, consensusVersionGloas, req.Header.Get(consensusVersionHeader))
		require.Equal(t, sszList(t, entries), body)
	}
}

// A beacon node without the route is flagged as lacking the endpoint; other failures are not.
func TestSubmitBuilderPreferencesFailures(t *testing.T) {
	err := newPreferencesClient(t, newPreferencesNode(t, builderPreferencesRoute, http.StatusNotFound)).
		SubmitBuilderPreferences(t.Context(), testBuilderPreferences())
	require.ErrorContains(t, err, "beacon node lacks the gloas builder_preferences endpoint (beacon-APIs#630)")

	err = newPreferencesClient(t, newPreferencesNode(t, builderPreferencesRoute, http.StatusInternalServerError)).
		SubmitBuilderPreferences(t.Context(), testBuilderPreferences())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "beacon node lacks")
}
