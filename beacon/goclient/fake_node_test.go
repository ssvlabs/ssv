package goclient

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/beacon/goclient/mocks"
)

// The beacon-APIs media types and consensus-version header the tests check go-eth2-client's requests for.
const (
	contentTypeJSON        = "application/json"
	contentTypeSSZ         = "application/octet-stream"
	consensusVersionHeader = "Eth-Consensus-Version"
	consensusVersionGloas  = "gloas"
)

// fakeNode is a fake beacon node that answers route with a fixed response, every other path as the mocks
// package does, and records the requests to route.
type fakeNode struct {
	srv *httptest.Server

	mu       sync.Mutex
	requests []*http.Request
	bodies   [][]byte
}

func newFakeNode(t *testing.T, route string, resp mocks.Response) *fakeNode {
	t.Helper()
	node := &fakeNode{}
	node.srv = mocks.NewServerWithHandler(func(r *http.Request, defaultResp mocks.Response) (mocks.Response, error) {
		if r.URL.Path != route {
			return defaultResp, nil
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			return mocks.Response{}, err
		}
		node.mu.Lock()
		node.requests = append(node.requests, r)
		node.bodies = append(node.bodies, body)
		node.mu.Unlock()
		return resp, nil
	})
	t.Cleanup(node.srv.Close)
	return node
}

// newStatusNode returns a fakeNode that answers route with status and an empty JSON object.
func newStatusNode(t *testing.T, route string, status int) *fakeNode {
	t.Helper()
	return newFakeNode(t, route, mocks.NewResponse(json.RawMessage(`{}`), mocks.WithStatusCode(status)))
}

// requestCount returns the number of requests to the node's route.
func (n *fakeNode) requestCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.requests)
}

// lastRequest returns the last request to the node's route and its body.
func (n *fakeNode) lastRequest(t *testing.T) (*http.Request, []byte) {
	t.Helper()
	n.mu.Lock()
	defer n.mu.Unlock()
	require.NotEmpty(t, n.requests, "the node got no request")
	return n.requests[len(n.requests)-1], n.bodies[len(n.bodies)-1]
}

// newFakeNodeClient returns a GoClient on the given fake beacon nodes, in order.
func newFakeNodeClient(t *testing.T, nodes ...*fakeNode) *GoClient {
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
