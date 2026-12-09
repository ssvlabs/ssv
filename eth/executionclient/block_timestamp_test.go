package executionclient

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

// headerNotAvailable is the error a stub or failing EL returns for a block it does not have.
const headerNotAvailable = "header not available"

// blockTimestampEnv returns a client connected to a simulated backend over WebSocket RPC, and the
// header of a block of it that is not the head.
func blockTimestampEnv(t *testing.T) (*testEnv, *ethtypes.Header) {
	t.Helper()
	env := setupTestEnv(t)
	require.NoError(t, env.createClient(WithLogger(zaptest.NewLogger(t))))
	for range 3 {
		env.sim.Commit()
	}
	header, err := env.sim.Client().HeaderByNumber(env.ctx, nil)
	require.NoError(t, err)
	env.sim.Commit()
	return env, header
}

func TestExecutionClient_BlockTimestamp(t *testing.T) {
	env, header := blockTimestampEnv(t)
	require.NotZero(t, header.Time)

	t.Run("existing block", func(t *testing.T) {
		ts, err := env.client.BlockTimestamp(env.ctx, header.Number.Uint64(), header.Hash())
		require.NoError(t, err)
		require.Equal(t, header.Time, ts)
	})

	t.Run("unknown hash", func(t *testing.T) {
		_, err := env.client.BlockTimestamp(env.ctx, header.Number.Uint64(), ethcommon.HexToHash("0xdead"))
		require.ErrorContains(t, err, "not found")
	})

	t.Run("number mismatch", func(t *testing.T) {
		_, err := env.client.BlockTimestamp(env.ctx, header.Number.Uint64()+1, header.Hash())
		require.ErrorContains(t, err, "EL returned block")
	})
}

// stubBlockServer serves JSON-RPC over HTTP: eth_syncing answers false (healthy), and
// eth_getBlockByHash is answered by getBlock with the raw result, or an RPC error message.
func stubBlockServer(t *testing.T, getBlock func(ctx context.Context, params []json.RawMessage) (result string, rpcErr string)) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var req struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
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
			resp["result"] = "0x539"
		case ethGetBlockByHashMethod:
			result, rpcErr := getBlock(r.Context(), req.Params)
			if rpcErr != "" {
				resp["error"] = map[string]any{"code": -32000, "message": rpcErr}
			} else {
				resp["result"] = json.RawMessage(result)
			}
		default:
			resp["error"] = map[string]any{"code": -32601, "message": "method not found"}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestExecutionClient_BlockTimestamp_StubEL(t *testing.T) {
	const number = 0x1234
	hash := ethcommon.HexToHash("0x0102030405060708091011121314151617181920212223242526272829303132")
	otherHash := ethcommon.HexToHash("0xff")

	newClient := func(t *testing.T, url string, opts ...Option) *ExecutionClient {
		t.Helper()
		ec, err := New(t.Context(), url, ethcommon.Address{}, append([]Option{WithLogger(zaptest.NewLogger(t))}, opts...)...)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, ec.Close()) })
		return ec
	}

	t.Run("future-fork header with extra and missing fields", func(t *testing.T) {
		var gotParams []json.RawMessage
		// No parentHash, stateRoot, logsBloom etc., and fields that no header type knows today.
		url := stubBlockServer(t, func(_ context.Context, params []json.RawMessage) (string, string) {
			gotParams = params
			return `{"number":"0x1234","hash":"` + hash.Hex() + `","timestamp":"0x6553f100",` +
				`"slotNumber":"0x1","blockAccessListHash":"0x` + otherHash.Hex()[2:] + `","someFutureField":[1,2,3]}`, ""
		})
		ts, err := newClient(t, url).BlockTimestamp(t.Context(), number, hash)
		require.NoError(t, err)
		require.Equal(t, uint64(0x6553f100), ts)

		// Requested by hash, without transactions.
		require.Len(t, gotParams, 2)
		var gotHash ethcommon.Hash
		require.NoError(t, json.Unmarshal(gotParams[0], &gotHash))
		require.Equal(t, hash, gotHash)
		require.JSONEq(t, "false", string(gotParams[1]))
	})

	t.Run("different hash", func(t *testing.T) {
		url := stubBlockServer(t, func(context.Context, []json.RawMessage) (string, string) {
			return `{"number":"0x1234","hash":"` + otherHash.Hex() + `","timestamp":"0x1"}`, ""
		})
		_, err := newClient(t, url).BlockTimestamp(t.Context(), number, hash)
		require.ErrorContains(t, err, "EL returned block")
	})

	t.Run("different number", func(t *testing.T) {
		url := stubBlockServer(t, func(context.Context, []json.RawMessage) (string, string) {
			return `{"number":"0x1235","hash":"` + hash.Hex() + `","timestamp":"0x1"}`, ""
		})
		_, err := newClient(t, url).BlockTimestamp(t.Context(), number, hash)
		require.ErrorContains(t, err, "EL returned block")
	})

	t.Run("no timestamp", func(t *testing.T) {
		url := stubBlockServer(t, func(context.Context, []json.RawMessage) (string, string) {
			return `{"number":"0x1234","hash":"` + hash.Hex() + `"}`, ""
		})
		_, err := newClient(t, url).BlockTimestamp(t.Context(), number, hash)
		require.ErrorContains(t, err, "without a timestamp")
	})

	t.Run("null block", func(t *testing.T) {
		url := stubBlockServer(t, func(context.Context, []json.RawMessage) (string, string) {
			return "null", ""
		})
		_, err := newClient(t, url).BlockTimestamp(t.Context(), number, hash)
		require.ErrorContains(t, err, "not found")
	})

	t.Run("rpc error", func(t *testing.T) {
		url := stubBlockServer(t, func(context.Context, []json.RawMessage) (string, string) {
			return "", headerNotAvailable
		})
		_, err := newClient(t, url).BlockTimestamp(t.Context(), number, hash)
		require.ErrorContains(t, err, headerNotAvailable)
		require.ErrorContains(t, err, ethGetBlockByHashMethod)
	})

	t.Run("request timeout", func(t *testing.T) {
		url := stubBlockServer(t, func(ctx context.Context, _ []json.RawMessage) (string, string) {
			select {
			case <-ctx.Done():
			case <-time.After(10 * time.Second):
			}
			return "null", ""
		})
		ec := newClient(t, url, WithReqTimeout(200*time.Millisecond))
		start := time.Now()
		_, err := ec.BlockTimestamp(t.Context(), number, hash)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Less(t, time.Since(start), 5*time.Second)
	})
}

func TestMultiClient_BlockTimestamp(t *testing.T) {
	t.Run("real clients", func(t *testing.T) {
		env, header := blockTimestampEnv(t)
		mc, err := NewMulti(env.ctx, []string{env.wsURL, env.wsURL}, ethcommon.Address{}, WithLoggerMulti(zaptest.NewLogger(t)))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, mc.Close()) })

		ts, err := mc.BlockTimestamp(env.ctx, header.Number.Uint64(), header.Hash())
		require.NoError(t, err)
		require.Equal(t, header.Time, ts)
	})

	t.Run("fails over to the next client", func(t *testing.T) {
		env, header := blockTimestampEnv(t)
		url := stubBlockServer(t, func(context.Context, []json.RawMessage) (string, string) {
			return "", headerNotAvailable
		})
		failing, err := New(env.ctx, url, ethcommon.Address{}, WithLogger(zaptest.NewLogger(t)))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, failing.Close()) })

		mc := newTestMultiClient(t, failing, env.client)
		ts, err := mc.BlockTimestamp(env.ctx, header.Number.Uint64(), header.Hash())
		require.NoError(t, err)
		require.Equal(t, header.Time, ts)
		require.EqualValues(t, 1, mc.currentClientIndex.Load())
	})

	t.Run("all clients fail", func(t *testing.T) {
		url := stubBlockServer(t, func(context.Context, []json.RawMessage) (string, string) {
			return "", headerNotAvailable
		})
		failing, err := New(t.Context(), url, ethcommon.Address{}, WithLogger(zaptest.NewLogger(t)))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, failing.Close()) })

		mc := newTestMultiClient(t, failing)
		_, err = mc.BlockTimestamp(t.Context(), 1, ethcommon.HexToHash("0x01"))
		require.ErrorContains(t, err, "all clients failed")
		require.ErrorContains(t, err, headerNotAvailable)
	})
}
