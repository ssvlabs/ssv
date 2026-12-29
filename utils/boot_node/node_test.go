package bootnode

import (
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

// TestBootNode_ExternalIP checks that the ENR carries ExternalIP when it's set and the local IP otherwise, and that
// an ExternalIP that isn't an IPv4 address is an error.
func TestBootNode_ExternalIP(t *testing.T) {
	privKey, err := crypto.GenerateKey()
	require.NoError(t, err)
	localIP := net.IPv4(10, 0, 0, 5)

	tests := []struct {
		name       string
		externalIP string
		wantIP     string
		wantErr    string
	}{
		{name: "unset", wantIP: "10.0.0.5"},
		{name: "set", externalIP: "203.0.113.7", wantIP: "203.0.113.7"},
		{name: "not an IP", externalIP: "203.0.113", wantErr: `external IP "203.0.113" is not an IPv4 address`},
		{name: "IPv6", externalIP: "2001:db8::1", wantErr: `external IP "2001:db8::1" is not an IPv4 address`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			n := &bootNode{logger: zap.NewNop(), externalIP: tt.externalIP, dbPath: t.TempDir(), tcpPort: 5000}
			localNode, err := n.createLocalNode(privKey, localIP, 4000)
			if tt.wantErr != "" {
				require.EqualError(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			t.Cleanup(localNode.Database().Close)
			require.Equal(t, tt.wantIP, localNode.Node().IP().String())
		})
	}
}

// TestBootNode_P2PHandler checks that /p2p lists the routing table, and stops at
// the first failed write: a client that hung up costs one, not one per line.
func TestBootNode_P2PHandler(t *testing.T) {
	nodes := make(staticLister, 2)
	for i := range nodes {
		key, err := crypto.GenerateKey()
		require.NoError(t, err)
		nodes[i] = enode.NewV4(&key.PublicKey, net.IPv4(10, 0, 0, byte(i+1)), 13000+i, 12000+i)
	}
	h := &handler{listener: nodes}

	rr := httptest.NewRecorder()
	h.httpHandler()(rr, httptest.NewRequest(http.MethodGet, "/p2p", nil))
	require.Equal(t, http.StatusOK, rr.Code)
	require.Equal(t, "Nodes stored in the table:\n"+
		"Node 0\n"+nodes[0].String()+"\nNode ID: "+nodes[0].ID().String()+"\nIP: 10.0.0.1\nUDP Port: 12000\nTCP Port: 13000\n\n"+
		"Node 1\n"+nodes[1].String()+"\nNode ID: "+nodes[1].ID().String()+"\nIP: 10.0.0.2\nUDP Port: 12001\nTCP Port: 13001\n\n",
		rr.Body.String())

	// The client hangs up at the header (write 1) or at a node (write 2).
	for failAt := 1; failAt <= 2; failAt++ {
		w := &failingWriter{ResponseRecorder: httptest.NewRecorder(), failAt: failAt}
		h.httpHandler()(w, httptest.NewRequest(http.MethodGet, "/p2p", nil))
		require.Equal(t, failAt, w.writes)
	}
}

// staticLister serves a fixed routing table.
type staticLister []*enode.Node

func (l staticLister) AllNodes() []*enode.Node { return l }

// failingWriter is a ResponseWriter whose client hangs up at write failAt.
type failingWriter struct {
	*httptest.ResponseRecorder
	failAt, writes int
}

func (w *failingWriter) Write(b []byte) (int, error) {
	w.writes++
	if w.writes >= w.failAt {
		return 0, errors.New("broken pipe")
	}
	return len(b), nil
}

// WriteString overrides ResponseRecorder's, which would bypass Write.
func (w *failingWriter) WriteString(s string) (int, error) { return w.Write([]byte(s)) }
