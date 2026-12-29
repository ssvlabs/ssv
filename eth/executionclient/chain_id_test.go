package executionclient

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// TestExecutionClient_ChainIDReturnsRPCError checks that a failed eth_chainId call surfaces the EL's
// error. go-ethereum returns a nil chain ID together with the error, so a nil check that runs first
// reports "chain id response is nil" and drops the cause.
func TestExecutionClient_ChainIDReturnsRPCError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
		switch req.Method {
		case "eth_syncing":
			resp["result"] = false
		case ethChainIDMethod:
			resp["error"] = map[string]any{"code": -32000, "message": "chain id unavailable"}
		default:
			resp["error"] = map[string]any{"code": -32601, "message": "method not found: " + req.Method}
		}
		w.Header().Set("Content-Type", "application/json")
		require.NoError(t, json.NewEncoder(w).Encode(resp))
	}))
	t.Cleanup(srv.Close)

	ec, err := New(t.Context(), srv.URL, ethcommon.Address{}, WithLogger(zaptest.NewLogger(t)))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, ec.Close()) })

	chainID, err := ec.ChainID(t.Context())
	require.Nil(t, chainID)
	require.ErrorContains(t, err, "fetch chain ID")
	require.ErrorContains(t, err, "chain id unavailable")
	require.NotContains(t, err.Error(), "chain id response is nil")
	var rpcErr rpc.Error
	require.ErrorAs(t, err, &rpcErr)
	require.Equal(t, -32000, rpcErr.ErrorCode())
}
