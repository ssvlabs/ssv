package executionclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient/simulated"
	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"

	"github.com/ssvlabs/ssv/eth/simulator"
	"github.com/ssvlabs/ssv/eth/simulator/simcontract"
)

var (
	// testKey is a private key to use for funding a tester account.
	testKey, _ = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	// testAddr is the Ethereum address of the tester account.
	testAddr = crypto.PubkeyToAddress(testKey.PublicKey)
)

/*
Example contract to test event emission:

	pragma solidity >=0.7.0 <0.9.0;
	contract Callable {
		event Called();
		function Call() public { emit Called(); }
	}
*/
const callableAbi = "[{\"anonymous\":false,\"inputs\":[],\"name\":\"Called\",\"type\":\"event\"},{\"inputs\":[],\"name\":\"Call\",\"outputs\":[],\"stateMutability\":\"nonpayable\",\"type\":\"function\"}]"
const callableBin = "6080604052348015600f57600080fd5b5060998061001e6000396000f3fe6080604052348015600f57600080fd5b506004361060285760003560e01c806334e2292114602d575b600080fd5b60336035565b005b7f81fab7a4a0aa961db47eefc81f143a5220e8c8495260dd65b1356f1d19d3c7b860405160405180910390a156fea2646970667358221220029436d24f3ac598ceca41d4d712e13ced6d70727f4cdc580667de66d2f51d8b64736f6c63430008010033"

const blocksWithLogsLength = 30

func simTestBackend(testAddr ethcommon.Address) *simulator.Backend {
	return simulator.NewBackend(
		ethtypes.GenesisAlloc{
			testAddr: {Balance: big.NewInt(10000000000000000)},
		},
		simulated.WithBlockGasLimit(10000000),
	)
}

// testEnv is a helper struct to set up and manage test environment.
type testEnv struct {
	ctx          context.Context
	t            *testing.T
	sim          *simulator.Backend
	rpcServer    *httptest.Server
	wsURL        string
	contractAddr ethcommon.Address
	auth         *bind.TransactOpts
	client       *ExecutionClient
}

// testTimeout bounds each test's context. Waits end as soon as their condition
// holds, so this only caps how long a test may take on a loaded CI runner;
// waits shouldn't add tighter timeouts of their own.
const testTimeout = 30 * time.Second

// setupTestEnv starts a simulated backend served over WebSocket RPC, with a
// context that expires after testTimeout.
func setupTestEnv(t *testing.T) *testEnv {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	t.Cleanup(cancel)

	// Create simulator instance
	sim := simTestBackend(testAddr)
	t.Cleanup(func() { require.NoError(t, sim.Close()) })

	// Create JSON-RPC handler and setup WS server
	rpcServer, err := sim.Node().RPCHandler()
	require.NoError(t, err)
	httpsrv := httptest.NewServer(rpcServer.WebsocketHandler([]string{"*"}))
	t.Cleanup(func() {
		rpcServer.Stop()
		httpsrv.Close()
	})
	wsURL := httpToWebSocketURL(httpsrv.URL)

	// Setup auth for transactions
	auth, _ := bind.NewKeyedTransactorWithChainID(testKey, big.NewInt(1337))

	return &testEnv{
		ctx:       ctx,
		t:         t,
		sim:       sim,
		rpcServer: httpsrv,
		wsURL:     wsURL,
		auth:      auth,
	}
}

// deployCallableContract deploys the test contract for event testing.
func (env *testEnv) deployCallableContract() (*bind.BoundContract, error) {
	parsed, _ := abi.JSON(strings.NewReader(callableAbi))
	contractAddr, _, contract, err := bind.DeployContract(
		env.auth,
		parsed,
		ethcommon.FromHex(callableBin),
		env.sim.Client(),
	)
	if err != nil {
		return nil, err
	}
	env.contractAddr = contractAddr
	env.sim.Commit()
	return contract, nil
}

// createClient creates and validates a new execution client with given options.
func (env *testEnv) createClient(options ...Option) error {
	return env.createClientWithCleanup(true, options...)
}

// createClientWithCleanup creates and initializes an execution client, optionally registering it for cleanup.
// If registerCleanup is false, the caller is responsible for closing the client.
func (env *testEnv) createClientWithCleanup(registerCleanup bool, options ...Option) error {
	var err error
	env.client, err = New(env.ctx, env.wsURL, env.contractAddr, options...)
	if err != nil {
		return err
	}
	if registerCleanup {
		env.t.Cleanup(func() { require.NoError(env.t, env.client.Close()) })
	}

	return env.client.Healthy(env.ctx)
}

// createBlocksWithLogs creates a specified number of blocks with Call transactions.
func (env *testEnv) createBlocksWithLogs(contract *bind.BoundContract, count int, delay time.Duration) error {
	for i := 0; i < count; i++ {
		_, err := contract.Transact(env.auth, "Call")
		if err != nil {
			return err
		}
		env.sim.Commit()
		if delay > 0 {
			time.Sleep(delay)
		}
	}
	return nil
}

// TestFetchHistoricalLogs tests the FetchHistoricalLogs function of the client.
func TestFetchHistoricalLogs(t *testing.T) {
	logger := zaptest.NewLogger(t)

	t.Run("successfully fetches historical logs within follow distance", func(t *testing.T) {
		env := setupTestEnv(t)
		contract, err := env.deployCallableContract()
		require.NoError(t, err)

		// Create a client and connect to the simulator
		err = env.createClient(WithLogger(logger))
		require.NoError(t, err)

		// Create blocks with transactions
		err = env.createBlocksWithLogs(contract, blocksWithLogsLength, 0)
		require.NoError(t, err)

		// Fetch all logs history starting from block 0
		fetchedLogs := make([]ethtypes.Log, 0, blocksWithLogsLength)
		logs, fetchErrCh, err := env.client.FetchHistoricalLogs(env.ctx, 0, false)
		require.NoError(t, err)

		for block := range logs {
			fetchedLogs = append(fetchedLogs, block.Logs...)
		}
		// Check the error first: it explains a short read.
		require.NoError(t, <-fetchErrCh)

		expectedSeenLogs := blocksWithLogsLength - FollowDistance
		require.Equal(t, expectedSeenLogs, len(fetchedLogs))
	})

	t.Run("error when currentBlock < FollowDistance", func(t *testing.T) {
		env := setupTestEnv(t)
		_, err := env.deployCallableContract()
		require.NoError(t, err)

		// Create a client. The simulator is at block 1 after deployCallableContract,
		// which is below FollowDistance (=8) so FetchHistoricalLogs should bail out
		// with ErrNothingToSync.
		err = env.createClient(WithLogger(logger))
		require.NoError(t, err)

		logs, fetchErrCh, err := env.client.FetchHistoricalLogs(env.ctx, 0, false)
		require.ErrorIs(t, err, ErrNothingToSync)
		require.Nil(t, logs)
		require.Nil(t, fetchErrCh)
	})

	t.Run("error when toBlock < fromBlock", func(t *testing.T) {
		env := setupTestEnv(t)
		contract, err := env.deployCallableContract()
		require.NoError(t, err)

		// Create a client
		err = env.createClient(WithLogger(logger))
		require.NoError(t, err)

		// Create some blocks
		err = env.createBlocksWithLogs(contract, 10, 0)
		require.NoError(t, err)

		// Fetch logs with fromBlock > toBlock
		currentBlock, err := env.client.client.BlockNumber(env.ctx)
		require.NoError(t, err)

		// Set fromBlock to a value greater than the currentBlock - FollowDistance
		fromBlock := currentBlock - FollowDistance + 10

		logs, fetchErrCh, err := env.client.FetchHistoricalLogs(env.ctx, fromBlock, false)
		require.ErrorIs(t, err, ErrNothingToSync)
		require.Nil(t, logs)
		require.Nil(t, fetchErrCh)
	})

	t.Run("error when BlockNumber fails", func(t *testing.T) {
		env := setupTestEnv(t)
		_, err := env.deployCallableContract()
		require.NoError(t, err)

		// Create a client and connect to the simulator
		err = env.createClient(WithLogger(logger))
		require.NoError(t, err)

		// Create a context with a very short timeout to ensure BlockNumber fails
		blockNumCtx, blockNumCancel := context.WithTimeout(env.ctx, 1*time.Nanosecond)
		defer blockNumCancel()

		// Fetch logs - should fail because BlockNumber returns an error
		logs, fetchErrCh, err := env.client.FetchHistoricalLogs(blockNumCtx, 0, false)
		require.Error(t, err)
		require.Nil(t, logs)
		require.Nil(t, fetchErrCh)
		require.ErrorContains(t, err, "get current block")
	})
}

// TestFetchHistoricalLogs_Subdivide checks that a failed eth_getLogs is retried on the halves of its block
// range. The server answers ranges wider than threshold with EIP-1474's -32005 "limit exceeded", or every
// range with an HTTP 500. The chain has blocks 0 to totalBlocks+1: the contract is deployed in block 1.
func TestFetchHistoricalLogs_Subdivide(t *testing.T) {
	testCases := []struct {
		name        string
		totalBlocks int
		threshold   uint64 // widest range (to-from) that is answered
		wantLogs    int
		wantCalls   int32
		httpError   bool // answer every eth_getLogs with an HTTP 500
	}{
		// [0-2] ok.
		{"single log", 1, 5, 1, 1, false},
		// [0-3] ok.
		{"multiple logs", 2, 5, 2, 1, false},
		// [0-5] fails, [0-2] [3-5] ok.
		{"full subdivision", 4, 2, 4, 3, false},
		// [0-10] fails, [0-5] fails, [0-2] [3-5] ok, [6-10] ok.
		{"partial subdivision", 9, 4, 9, 5, false},
		// [0-5] [0-2] [0-1] [0] fail: the error on a single block is returned.
		{"http error", 4, 1, 0, 4, true},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			env := setupTestEnv(t)
			contract, err := env.deployCallableContract()
			require.NoError(t, err)

			// mine some blocks
			for i := 0; i < tc.totalBlocks; i++ {
				_, err := contract.Transact(env.auth, "Call")
				require.NoError(t, err)
				env.sim.Commit()
			}

			// custom eth_getLogs with call count
			rpcSrv, err := env.sim.Node().RPCHandler()
			require.NoError(t, err)
			base := http.Handler(rpcSrv)
			var callCount atomic.Int32

			wrapped := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var req map[string]any
				_ = json.Unmarshal(raw, &req)

				if req["method"] == ethGetLogsMethod {
					callCount.Add(1)

					if tc.httpError {
						http.Error(w, "Internal Server Error", http.StatusInternalServerError)
						return
					}

					from, to := getLogsBlockRange(req)
					if to-from > tc.threshold {
						w.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(w).Encode(map[string]any{
							"jsonrpc": "2.0",
							"id":      req["id"],
							"error": map[string]any{
								"code":    -32005,
								"message": "query limit exceeded",
							},
						})
						return
					}
				}
				base.ServeHTTP(w, r)
			})
			srv := httptest.NewServer(wrapped)
			t.Cleanup(srv.Close)

			client, err := New(env.ctx,
				srv.URL,
				env.contractAddr,
			)
			require.NoError(t, err)

			t.Cleanup(func() { require.NoError(t, client.Close()) })

			// Bypass the FetchHistoricalLogs follow-distance window so the
			// subdivision algorithm operates on the full mined range and the
			// per-case eth_getLogs call counts remain meaningful.
			currentBlock, err := client.client.BlockNumber(env.ctx)
			require.NoError(t, err)
			logsCh, errCh := client.fetchLogsInBatches(env.ctx, 0, currentBlock, false)

			all := make([]ethtypes.Log, 0, tc.wantLogs)
			for blk := range logsCh {
				all = append(all, blk.Logs...)
			}

			err = <-errCh
			if tc.httpError {
				require.Error(t, err)
				require.Equal(t, tc.wantCalls, callCount.Load())

				return
			}

			require.NoError(t, err)
			require.Len(t, all, tc.wantLogs)
			require.Equal(t, tc.wantCalls, callCount.Load())
		})
	}
}

func TestStreamLogs(t *testing.T) {
	t.Run("successfully streams logs", func(t *testing.T) {
		logger, err := zap.NewDevelopment()
		require.NoError(t, err)

		env := setupTestEnv(t)

		// Deploy the contract
		contract, err := env.deployCallableContract()
		require.NoError(t, err)

		// Create a client and connect to the simulator
		err = env.createClient(WithLogger(logger))
		require.NoError(t, err)

		logs := env.client.StreamLogs(env.ctx, 0)
		var streamedLogsCount atomic.Int64
		var streamedMu sync.Mutex
		streamedTimestamps := map[uint64]uint64{}
		go func() {
			// Count streamed logs until StreamLogs closes the channel at test cleanup.
			for block := range logs {
				streamedMu.Lock()
				streamedTimestamps[block.BlockNumber] = block.Timestamp
				streamedMu.Unlock()
				streamedLogsCount.Add(int64(len(block.Logs)))
			}
		}()

		// Create blocks with transactions
		delay := time.Millisecond * 10
		err = env.createBlocksWithLogs(contract, blocksWithLogsLength, delay)
		require.NoError(t, err)

		// Wait for blocksWithLogsLength-FollowDistance blocks to be streamed.
	Wait1:
		for {
			select {
			case <-env.ctx.Done():
				require.Failf(t, "timed out", "err: %v, streamedLogsCount: %d", env.ctx.Err(), streamedLogsCount.Load())
			case <-time.After(time.Millisecond * 5):
				if streamedLogsCount.Load() == int64(blocksWithLogsLength-FollowDistance) {
					break Wait1
				}
			}
		}

		// Create empty blocks with no transactions to advance the chain
		// FollowDistance blocks ahead.
		for i := 0; i < FollowDistance; i++ {
			env.sim.Commit()
			time.Sleep(delay)
		}
		// Wait for all blocksWithLogsLength logs to be streamed.
	Wait2:
		for {
			select {
			case <-env.ctx.Done():
				require.Failf(t, "timed out", "err: %v, streamedLogsCount: %d", env.ctx.Err(), streamedLogsCount.Load())
			case <-time.After(time.Millisecond * 5):
				if streamedLogsCount.Load() == int64(blocksWithLogsLength) {
					break Wait2
				}
			}
		}

		// Every streamed block carries its timestamp, with or without logs: the event handler dates fee
		// recipient changes by it, and tracks how far the events are processed.
		streamedMu.Lock()
		defer streamedMu.Unlock()
		require.NotEmpty(t, streamedTimestamps)
		for blockNumber, timestamp := range streamedTimestamps {
			header, err := env.client.HeaderByNumber(env.ctx, new(big.Int).SetUint64(blockNumber))
			require.NoError(t, err)
			require.Equal(t, header.Time, timestamp, "block %d", blockNumber)
		}
	})

	t.Run("returns when context is canceled", func(t *testing.T) {
		logger, err := zap.NewDevelopment()
		require.NoError(t, err)

		env := setupTestEnv(t)

		// Deploy the contract
		_, err = env.deployCallableContract()
		require.NoError(t, err)

		// Create a client and connect to the simulator
		err = env.createClient(WithLogger(logger))
		require.NoError(t, err)

		// Create a context that can be canceled
		ctx, cancel := context.WithCancel(env.ctx)
		defer cancel()

		// Start streaming logs
		logsCh := env.client.StreamLogs(ctx, 0)

		// Set up a channel to detect when the log channel is closed
		done := make(chan struct{})
		go func() {
			// This goroutine should exit when the log channel is closed
			for range logsCh {
				// Just consume logsCh
			}
			close(done)
		}()

		// Cancel the context to trigger the first return case
		cancel()

		// Wait for the log channel to be closed
		select {
		case <-done:
			// Success - the log channel was closed
		case <-env.ctx.Done():
			require.Fail(t, "StreamLogs did not return when context was canceled")
		}
	})

	t.Run("returns when client is closed", func(t *testing.T) {
		logger, err := zap.NewDevelopment()
		require.NoError(t, err)

		env := setupTestEnv(t)

		// Deploy the contract
		_, err = env.deployCallableContract()
		require.NoError(t, err)

		// Create a client and connect to the simulator.
		// Don't register cleanup since we'll explicitly close the client in this test.
		err = env.createClientWithCleanup(false, WithLogger(logger))
		require.NoError(t, err)

		// Start streaming logs
		logsCh := env.client.StreamLogs(env.ctx, 0)

		// Set up a channel to detect when the log channel is closed
		done := make(chan struct{})
		go func() {
			// This goroutine should exit when the log channel is closed
			for range logsCh {
				// Just consume logsCh
			}
			close(done)
		}()

		// Close the client to trigger the second return case
		require.NoError(t, env.client.Close())

		// Wait for the log channel to be closed
		select {
		case <-done:
			// Success - the log channel was closed
		case <-env.ctx.Done():
			require.Fail(t, "StreamLogs did not return when client was closed")
		}
	})
}

// TestFetchLogsInBatches tests the fetchLogsInBatches function of the client.
func TestFetchLogsInBatches(t *testing.T) {
	logger := zaptest.NewLogger(t)
	env := setupTestEnv(t)

	// Deploy the contract
	contract, err := env.deployCallableContract()
	require.NoError(t, err)

	err = env.createClient(WithLogger(logger))
	require.NoError(t, err)

	// Create blocks with transactions
	err = env.createBlocksWithLogs(contract, blocksWithLogsLength, 0)
	require.NoError(t, err)

	t.Run("startBlock is greater than endBlock", func(t *testing.T) {
		// Both channels are ready on return; a select would check only one of them.
		logChan, errChan := env.client.fetchLogsInBatches(env.ctx, 10, 5, false)
		require.ErrorIs(t, <-errChan, ErrBadInput)
		log, ok := <-logChan
		require.Falsef(t, ok, "should not receive log when startBlock > endBlock, received log with block number: %d", log.BlockNumber)
	})

	t.Run("startBlock is same as endBlock", func(t *testing.T) {
		blockNumbers := make([]uint64, 0, 1)

		logChan, errChan := env.client.fetchLogsInBatches(env.ctx, 5, 5, false)
		for block := range logChan {
			blockNumbers = append(blockNumbers, block.BlockNumber)
		}
		// errChan is closed before logChan, so this never blocks.
		require.NoError(t, <-errChan)
		require.Equal(t, []uint64{5}, blockNumbers)
	})

	t.Run("startBlock is less than endBlock", func(t *testing.T) {
		const (
			fromBlock uint64 = 3
			toBlock   uint64 = 11
		)
		blockNumbers := make([]uint64, 0, int(toBlock-fromBlock+1))

		logChan, errChan := env.client.fetchLogsInBatches(env.ctx, fromBlock, toBlock, false)
		for block := range logChan {
			blockNumbers = append(blockNumbers, block.BlockNumber)
		}
		require.NoError(t, <-errChan)
		require.Equal(t, []uint64{fromBlock, 4, 5, 6, 7, 8, 9, 10, toBlock}, blockNumbers)
	})

	t.Run("context is canceled", func(t *testing.T) {
		canceledCtx, cancel := context.WithCancel(env.ctx)
		cancel()

		logChan, errChan := env.client.fetchLogsInBatches(canceledCtx, 0, 5, false)
		err, ok := <-errChan
		require.Falsef(t, ok, "should not receive error when context was canceled: %v", err)
		_, ok = <-logChan
		require.Falsef(t, ok, "should not receive log when context was canceled")
	})
}

// TestChainReorganizationLogs verifies that logs marked as Removed=true (which
// indicates a chain reorganization on the execution layer) are filtered out by
// fetchLogsInBatches and never delivered to consumers.
//
// The test drives the client against a fake JSON-RPC server that returns a
// canned eth_getLogs response containing a mix of normal and Removed logs.
// This isolates the reorg-handling branch in fetchLogsInBatches without the
// timing fragility of driving a full simulated beacon fork.
func TestChainReorganizationLogs(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
	defer cancel()

	contractAddr := ethcommon.HexToAddress("0x1234567890123456789012345678901234567890")
	topic := ethcommon.HexToHash("0x81fab7a4a0aa961db47eefc81f143a5220e8c8495260dd65b1356f1d19d3c7b8")

	keepTxHash := ethcommon.HexToHash("0xaa")
	removedTxHash := ethcommon.HexToHash("0xbb")
	cannedLogs := []ethtypes.Log{
		{
			Address:     contractAddr,
			Topics:      []ethcommon.Hash{topic},
			BlockNumber: 3,
			TxHash:      keepTxHash,
			BlockHash:   ethcommon.HexToHash("0x03"),
			Removed:     false,
			// With a timestamp, as most execution clients send it: one without is looked up in the block's header.
			BlockTimestamp: 1_000,
		},
		{
			Address:     contractAddr,
			Topics:      []ethcommon.Hash{topic},
			BlockNumber: 4,
			TxHash:      removedTxHash,
			BlockHash:   ethcommon.HexToHash("0x04"),
			Removed:     true,
		},
		{
			Address:        contractAddr,
			Topics:         []ethcommon.Hash{topic},
			BlockNumber:    5,
			TxHash:         ethcommon.HexToHash("0xcc"),
			BlockHash:      ethcommon.HexToHash("0x05"),
			Removed:        false,
			BlockTimestamp: 1_024,
		},
	}

	// A zero logsBloom lets log verification prove the blocks without canned logs are
	// genuinely empty, keeping this test focused on the reorg-handling branch.
	zeroHash := "0x" + strings.Repeat("0", 64)
	cannedHeader := map[string]any{
		"parentHash":       zeroHash,
		"sha3Uncles":       zeroHash,
		"miner":            "0x" + strings.Repeat("0", 40),
		"stateRoot":        zeroHash,
		"transactionsRoot": zeroHash,
		"receiptsRoot":     zeroHash,
		"logsBloom":        "0x" + strings.Repeat("0", 512),
		"difficulty":       "0x0",
		"number":           "0x1",
		"gasLimit":         "0x0",
		"gasUsed":          "0x0",
		"timestamp":        "0x0",
		"extraData":        "0x",
		"mixHash":          zeroHash,
		"nonce":            "0x0000000000000000",
	}

	type rpcReq struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
	}
	type rpcResp struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  any             `json:"result"`
	}
	makeResp := func(req rpcReq) rpcResp {
		var result any
		switch req.Method {
		case ethGetLogsMethod:
			result = cannedLogs
		case ethChainIDMethod:
			result = "0x1"
		case "eth_blockNumber":
			result = "0xa"
		case "eth_getBlockByNumber":
			result = cannedHeader
		default:
			result = nil
		}
		return rpcResp{"2.0", req.ID, result}
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		if bytes.HasPrefix(bytes.TrimSpace(body), []byte("[")) {
			var reqs []rpcReq
			if err := json.Unmarshal(body, &reqs); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			resps := make([]rpcResp, 0, len(reqs))
			for _, req := range reqs {
				resps = append(resps, makeResp(req))
			}
			if err := json.NewEncoder(w).Encode(resps); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		}

		var req rpcReq
		if err := json.Unmarshal(body, &req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err := json.NewEncoder(w).Encode(makeResp(req)); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	client, err := New(ctx, srv.URL, contractAddr, WithLogger(zaptest.NewLogger(t)))
	require.NoError(t, err)
	defer func() { require.NoError(t, client.Close()) }()

	logCh, errCh := client.fetchLogsInBatches(ctx, 1, 10, false)

	received := make([]ethtypes.Log, 0, len(cannedLogs))
	for blockLogs := range logCh {
		received = append(received, blockLogs.Logs...)
	}
	require.NoError(t, <-errCh)

	require.Len(t, received, 2, "removed log should be filtered out")
	for _, log := range received {
		require.False(t, log.Removed, "no Removed=true log should reach consumers")
		require.NotEqual(t, removedTxHash, log.TxHash)
	}
	require.Equal(t, keepTxHash, received[0].TxHash)
}

// deploySimContract deploys the SSV simulator contract.
func (env *testEnv) deploySimContract() (*simcontract.Simcontract, error) {
	parsed, _ := abi.JSON(strings.NewReader(simcontract.SimcontractMetaData.ABI))
	contractAddr, _, _, err := bind.DeployContract(
		env.auth,
		parsed,
		ethcommon.FromHex(simcontract.SimcontractMetaData.Bin),
		env.sim.Client(),
	)
	if err != nil {
		return nil, err
	}
	env.contractAddr = contractAddr
	env.sim.Commit()

	// Verify contract code exists
	contractCode, err := env.sim.Client().CodeAt(env.ctx, contractAddr, nil)
	if err != nil {
		return nil, err
	}
	if len(contractCode) == 0 {
		return nil, fmt.Errorf("empty contract code")
	}

	// Return the bound contract
	return simcontract.NewSimcontract(contractAddr, env.sim.Client())
}

// TestSimSSV deploys the simplified SSVNetwork contract to generate events and receive at the client.
func TestSimSSV(t *testing.T) {
	logger, err := zap.NewDevelopment()
	require.NoError(t, err)

	env := setupTestEnv(t)

	// Deploy the SSV contract
	boundContract, err := env.deploySimContract()
	require.NoError(t, err)

	// Create a client and connect to the simulator
	err = env.createClient(WithLogger(logger))
	require.NoError(t, err)

	logs := env.client.StreamLogs(env.ctx, 0)

	// commitAndAdvance commits the supplied transaction and then mines FollowDistance
	// empty blocks so the tx block clears the EL log stream's follow-distance window.
	commitAndAdvance := func(t *testing.T, tx *ethtypes.Transaction) {
		env.sim.Commit()
		receipt, err := env.sim.Client().TransactionReceipt(env.ctx, tx.Hash())
		require.NoError(t, err, "get receipt")
		require.Equal(t, uint64(0x1), receipt.Status)
		for i := 0; i < FollowDistance; i++ {
			env.sim.Commit()
		}
	}
	// nextEventBlock drains empty progression markers and returns the next block
	// carrying actual logs from the stream.
	var lastStreamedBlock uint64
	nextEventBlock := func(t *testing.T) BlockLogs {
		for {
			select {
			case block, ok := <-logs:
				require.True(t, ok, "logs channel closed unexpectedly")
				lastStreamedBlock = block.BlockNumber
				if len(block.Logs) > 0 {
					return block
				}
			case <-env.ctx.Done():
				t.Fatalf("timed out waiting for event: %v (last streamed block: %d)", env.ctx.Err(), lastStreamedBlock)
			}
		}
	}

	// Emit event OperatorAdded
	tx, err := boundContract.RegisterOperator(env.auth, ethcommon.Hex2Bytes("0xb24454393691331ee6eba4ffa2dbb2600b9859f908c3e648b6c6de9e1dea3e9329866015d08355c8d451427762b913d1"), big.NewInt(100_000_000))
	require.NoError(t, err)
	commitAndAdvance(t, tx)
	block := nextEventBlock(t)
	require.Equal(t, ethcommon.HexToHash("0xd839f31c14bd632f424e307b36abff63ca33684f77f28e35dc13718ef338f7f4"), block.Logs[0].Topics[0])

	// Emit event OperatorRemoved
	tx, err = boundContract.RemoveOperator(env.auth, 1)
	require.NoError(t, err)
	commitAndAdvance(t, tx)
	block = nextEventBlock(t)
	require.Equal(t, ethcommon.HexToHash("0x0e0ba6c2b04de36d6d509ec5bd155c43a9fe862f8052096dd54f3902a74cca3e"), block.Logs[0].Topics[0])

	// Emit event ValidatorAdded
	tx, err = boundContract.RegisterValidator(
		env.auth, ethcommon.Hex2Bytes("0x1"),
		[]uint64{1, 2, 3},
		ethcommon.Hex2Bytes("0x2"),
		big.NewInt(100_000_000),
		simcontract.CallableCluster{
			ValidatorCount:  3,
			NetworkFeeIndex: 1,
			Index:           1,
			Active:          true,
			Balance:         big.NewInt(100_000_000),
		})
	require.NoError(t, err)
	commitAndAdvance(t, tx)
	block = nextEventBlock(t)
	require.Equal(t, ethcommon.HexToHash("0x48a3ea0796746043948f6341d17ff8200937b99262a0b48c2663b951ed7114e5"), block.Logs[0].Topics[0])

	// Emit event ValidatorRemoved
	tx, err = boundContract.RemoveValidator(
		env.auth,
		ethcommon.Hex2Bytes("0x1"),
		[]uint64{1, 2, 3},
		simcontract.CallableCluster{
			ValidatorCount:  3,
			NetworkFeeIndex: 1,
			Index:           1,
			Active:          true,
			Balance:         big.NewInt(100_000_000),
		})
	require.NoError(t, err)
	commitAndAdvance(t, tx)
	block = nextEventBlock(t)
	require.Equal(t, ethcommon.HexToHash("0xccf4370403e5fbbde0cd3f13426479dcd8a5916b05db424b7a2c04978cf8ce6e"), block.Logs[0].Topics[0])

	// Emit event ClusterLiquidated
	tx, err = boundContract.Liquidate(
		env.auth,
		ethcommon.HexToAddress("0x1"),
		[]uint64{1, 2, 3},
		simcontract.CallableCluster{
			ValidatorCount:  3,
			NetworkFeeIndex: 1,
			Index:           1,
			Active:          true,
			Balance:         big.NewInt(100_000_000),
		})
	require.NoError(t, err)
	commitAndAdvance(t, tx)
	block = nextEventBlock(t)
	require.Equal(t, ethcommon.HexToHash("0x1fce24c373e07f89214e9187598635036111dbb363e99f4ce498488cdc66e688"), block.Logs[0].Topics[0])

	// Emit event ClusterReactivated
	tx, err = boundContract.Reactivate(
		env.auth,
		[]uint64{1, 2, 3},
		big.NewInt(100_000_000),
		simcontract.CallableCluster{
			ValidatorCount:  3,
			NetworkFeeIndex: 1,
			Index:           1,
			Active:          true,
			Balance:         big.NewInt(100_000_000),
		})
	require.NoError(t, err)
	commitAndAdvance(t, tx)
	block = nextEventBlock(t)
	require.Equal(t, ethcommon.HexToHash("0xc803f8c01343fcdaf32068f4c283951623ef2b3fa0c547551931356f456b6859"), block.Logs[0].Topics[0])

	// Emit event FeeRecipientAddressUpdated
	tx, err = boundContract.SetFeeRecipientAddress(
		env.auth,
		ethcommon.HexToAddress("0x1"),
	)
	require.NoError(t, err)
	commitAndAdvance(t, tx)
	block = nextEventBlock(t)
	require.Equal(t, ethcommon.HexToHash("0x259235c230d57def1521657e7c7951d3b385e76193378bc87ef6b56bc2ec3548"), block.Logs[0].Topics[0])
}

// TestFilterLogs tests the FilterLogs method of the client.
func TestFilterLogs(t *testing.T) {
	logger := zaptest.NewLogger(t)

	t.Run("successfully filters logs", func(t *testing.T) {
		env := setupTestEnv(t)

		// Deploy the contract
		contract, err := env.deployCallableContract()
		require.NoError(t, err)

		// Create a client and connect to the simulator
		err = env.createClient(WithLogger(logger))
		require.NoError(t, err)

		// Create blocks with transactions
		err = env.createBlocksWithLogs(contract, 5, 0)
		require.NoError(t, err)

		// Test the FilterLogs method
		logs, err := env.client.FilterLogs(env.ctx, ethereum.FilterQuery{
			Addresses: []ethcommon.Address{env.contractAddr},
			FromBlock: big.NewInt(0),
			ToBlock:   big.NewInt(6),
		})
		require.NoError(t, err)
		require.NotEmpty(t, logs)
		require.Equal(t, 5, len(logs))

		// Verify log details
		for _, log := range logs {
			require.Equal(t, env.contractAddr, log.Address)
			require.Equal(t, ethcommon.HexToHash("0x81fab7a4a0aa961db47eefc81f143a5220e8c8495260dd65b1356f1d19d3c7b8"), log.Topics[0])
		}
	})

	t.Run("error when FilterLogs fails", func(t *testing.T) {
		env := setupTestEnv(t)
		_, err := env.deployCallableContract()
		require.NoError(t, err)

		// Create a client and connect to the simulator
		err = env.createClient(WithLogger(logger))
		require.NoError(t, err)

		// Create a context with a very short timeout to ensure FilterLogs fails
		timeoutCtx, cancel := context.WithTimeout(env.ctx, 1*time.Nanosecond)
		defer cancel()

		// FilterLogs should fail because of the short timeout
		logs, err := env.client.FilterLogs(timeoutCtx, ethereum.FilterQuery{
			Addresses: []ethcommon.Address{env.contractAddr},
			FromBlock: big.NewInt(0),
			ToBlock:   big.NewInt(1),
		})
		require.Error(t, err)
		require.Empty(t, logs)
	})
}

// TestSubscribeFilterLogs tests the SubscribeFilterLogs method of the client.
func TestSubscribeFilterLogs(t *testing.T) {
	logger := zaptest.NewLogger(t)

	t.Run("successfully subscribes to filter logs", func(t *testing.T) {
		env := setupTestEnv(t)

		// Deploy the contract
		contract, err := env.deployCallableContract()
		require.NoError(t, err)

		// Create a client and connect to the simulator
		err = env.createClient(WithLogger(logger))
		require.NoError(t, err)

		// Set up a channel to receive logs
		logCh := make(chan ethtypes.Log)

		// Subscribe to filter logs
		query := ethereum.FilterQuery{
			Addresses: []ethcommon.Address{env.contractAddr},
		}
		sub, err := env.client.SubscribeFilterLogs(env.ctx, query, logCh)
		require.NoError(t, err)
		require.NotNil(t, sub)

		// Create a goroutine to collect logs
		var receivedLogs []ethtypes.Log
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 3; i++ {
				select {
				case log := <-logCh:
					receivedLogs = append(receivedLogs, log)
				case err := <-sub.Err():
					// assert, not require: FailNow must run on the test goroutine.
					assert.NoError(t, err)
					return
				case <-env.ctx.Done():
					return
				}
			}
		}()

		// Create blocks with transactions
		err = env.createBlocksWithLogs(contract, 3, 10*time.Millisecond)
		require.NoError(t, err)

		// Wait for logs to be received
		wg.Wait()
		require.NoError(t, env.ctx.Err(), "timed out after receiving %d logs", len(receivedLogs))

		// Verify logs were received
		require.Equal(t, 3, len(receivedLogs))
		for _, log := range receivedLogs {
			require.Equal(t, env.contractAddr, log.Address)
			require.Equal(t, ethcommon.HexToHash("0x81fab7a4a0aa961db47eefc81f143a5220e8c8495260dd65b1356f1d19d3c7b8"), log.Topics[0])
		}

		// Unsubscribe
		sub.Unsubscribe()
	})

	t.Run("error when SubscribeFilterLogs fails", func(t *testing.T) {
		env := setupTestEnv(t)
		_, err := env.deployCallableContract()
		require.NoError(t, err)

		// Create a client and connect to the simulator
		err = env.createClient(WithLogger(logger))
		require.NoError(t, err)

		// Create a context with a very short timeout to ensure SubscribeFilterLogs fails
		timeoutCtx, cancel := context.WithTimeout(env.ctx, 1*time.Nanosecond)
		defer cancel()

		// Set up a channel to receive logs
		logCh := make(chan ethtypes.Log)

		// Subscribe to filter logs - should fail because of the short timeout
		query := ethereum.FilterQuery{
			Addresses: []ethcommon.Address{env.contractAddr},
		}
		sub, err := env.client.SubscribeFilterLogs(timeoutCtx, query, logCh)
		require.Error(t, err)
		require.Nil(t, sub)
	})
}

// TestHeaderByNumber tests the HeaderByNumber method of the client.
func TestHeaderByNumber(t *testing.T) {
	logger := zaptest.NewLogger(t)

	t.Run("successfully gets header by number", func(t *testing.T) {
		env := setupTestEnv(t)

		// Deploy the contract
		_, err := env.deployCallableContract()
		require.NoError(t, err)

		// Create a client and connect to the simulator
		err = env.createClient(WithLogger(logger))
		require.NoError(t, err)

		// Create some blocks
		for i := 0; i < 5; i++ {
			env.sim.Commit()
		}

		// Test the HeaderByNumber method with specific block number
		header, err := env.client.HeaderByNumber(env.ctx, big.NewInt(2))
		require.NoError(t, err)
		require.NotNil(t, header)
		require.Equal(t, uint64(2), header.Number.Uint64())

		// Test the HeaderByNumber method with nil (latest block)
		latestHeader, err := env.client.HeaderByNumber(env.ctx, nil)
		require.NoError(t, err)
		require.NotNil(t, latestHeader)
		require.Equal(t, uint64(6), latestHeader.Number.Uint64()) // Genesis + 1 from deploy + 5 from loop
	})

	t.Run("error when HeaderByNumber fails", func(t *testing.T) {
		env := setupTestEnv(t)
		_, err := env.deployCallableContract()
		require.NoError(t, err)

		// Create a client and connect to the simulator
		err = env.createClient(WithLogger(logger))
		require.NoError(t, err)

		// Create a context with a very short timeout to ensure HeaderByNumber fails
		timeoutCtx, cancel := context.WithTimeout(env.ctx, 1*time.Nanosecond)
		defer cancel()

		// HeaderByNumber should fail because of the short timeout
		header, err := env.client.HeaderByNumber(timeoutCtx, big.NewInt(1))
		require.Error(t, err)
		require.Nil(t, header)
	})
}

// TestFilterer tests the Filterer method of the client.
func TestFilterer(t *testing.T) {
	logger := zaptest.NewLogger(t)
	env := setupTestEnv(t)

	// Deploy the contract
	_, err := env.deployCallableContract()
	require.NoError(t, err)

	// Create a client and connect to the simulator
	err = env.createClient(WithLogger(logger))
	require.NoError(t, err)

	// Test the Filterer method
	filterer, err := env.client.Filterer()
	require.NoError(t, err)
	require.NotNil(t, filterer)
}

// TestSyncProgress tests the sync progress of the client.
func TestSyncProgress(t *testing.T) {
	t.Run("out of sync", func(t *testing.T) {
		env := setupTestEnv(t)

		// Deploy the contract
		_, err := env.deploySimContract()
		require.NoError(t, err)

		// Create a client and connect to the simulator
		err = env.createClient(
			WithHealthInvalidationInterval(0), // makes sure we don't skip the health-check
			WithSyncDistanceTolerance(0),
		)
		require.NoError(t, err)

		env.client.syncProgressFn = func(context.Context) (*ethereum.SyncProgress, error) {
			p := new(ethereum.SyncProgress)
			p.CurrentBlock = 5
			p.HighestBlock = 6
			return p, nil
		}

		err = env.client.Healthy(env.ctx)
		require.Error(t, err)
		require.ErrorIs(t, err, ErrSyncing)
	})

	t.Run("within tolerable limits", func(t *testing.T) {
		env := setupTestEnv(t)

		// Deploy the contract
		_, err := env.deploySimContract()
		require.NoError(t, err)

		// Create a client and connect to the simulator
		err = env.createClient(
			WithHealthInvalidationInterval(0), // makes sure we don't skip the health-check
			WithSyncDistanceTolerance(2),
		)
		require.NoError(t, err)

		env.client.syncProgressFn = func(context.Context) (*ethereum.SyncProgress, error) {
			p := new(ethereum.SyncProgress)
			p.CurrentBlock = 5
			p.HighestBlock = 7
			return p, nil
		}

		err = env.client.Healthy(env.ctx)
		require.NoError(t, err)
	})
}

// TestHealthy tests the Healthy method of the client.
func TestHealthy(t *testing.T) {
	t.Run("returns ErrClosed when client is closed", func(t *testing.T) {
		env := setupTestEnv(t)
		_, err := env.deploySimContract()
		require.NoError(t, err)

		// Create a client and connect to the simulator.
		// Don't register cleanup since we'll explicitly close the client in this test.
		err = env.createClientWithCleanup(false)
		require.NoError(t, err)

		// Close the client using our safe method
		require.NoError(t, env.client.Close())

		// Healthy should return ErrClosed
		err = env.client.Healthy(env.ctx)
		require.ErrorIs(t, err, ErrClosed)
	})

	t.Run("returns nil when health check was recently performed", func(t *testing.T) {
		env := setupTestEnv(t)
		_, err := env.deploySimContract()
		require.NoError(t, err)

		// Create a client with a health invalidation interval
		err = env.createClient(WithHealthInvalidationInterval(10 * time.Second))
		require.NoError(t, err)

		// First call to Healthy should perform the actual health check
		err = env.client.Healthy(env.ctx)
		require.NoError(t, err)

		// Mock the syncProgressFn to return an error, to verify it's not called
		env.client.syncProgressFn = func(context.Context) (*ethereum.SyncProgress, error) {
			return nil, errors.New("this should not be called")
		}

		// Second call to Healthy should return nil without performing the health check
		err = env.client.Healthy(env.ctx)
		require.NoError(t, err)
	})
}

// httpToWebSocketURL converts an HTTP URL to a WebSocket URL.
func httpToWebSocketURL(url string) string {
	return "ws:" + strings.TrimPrefix(url, "http:")
}

// TestFetchLogsInBatches_SubdivideOnLargeResponse serves eth_getLogs for blocks 0-3 over a websocket, answering
// the ranges tc.fails picks the way an EL refuses a range that is too large: with a response over go-ethereum's
// 32 MiB websocket read limit, a reply slower than the request timeout, or the -32602 error reth returns for too
// many results. Other ranges get one log per block.
func TestFetchLogsInBatches_SubdivideOnLargeResponse(t *testing.T) {
	const slowTimeout = 300 * time.Millisecond

	type failure int
	const (
		readLimit failure = iota
		timeout
		rpcError
	)
	wide := func(from, to uint64) bool { return to > from }
	all := func(from, to uint64) bool { return true }
	wideOrLast := func(from, to uint64) bool { return to > from || from == 3 }

	testCases := []struct {
		name      string
		failure   failure
		fails     func(from, to uint64) bool
		wantErr   error // nil: all four blocks are fetched
		wantCalls int32
	}{
		// [0-3] fails, [0-1] fails, [0] [1] ok, [2-3] fails, [2] [3] ok.
		{name: "read limit", failure: readLimit, fails: wide, wantCalls: 7},
		{name: "timeout", failure: timeout, fails: wide, wantCalls: 7},
		{name: "rpc error", failure: rpcError, fails: wide, wantCalls: 7},
		// [0-3] fails, [0-1] fails, [0] fails: a single block is not split further.
		{name: "read limit on single block", failure: readLimit, fails: all, wantErr: websocket.ErrReadLimit, wantCalls: 3},
		{name: "timeout on single block", failure: timeout, fails: all, wantErr: context.DeadlineExceeded, wantCalls: 3},
		// As "read limit", but [3] fails too: blocks 0-2 were fetched, yet the batch emits nothing.
		{name: "read limit mid-split", failure: readLimit, fails: wideOrLast, wantErr: websocket.ErrReadLimit, wantCalls: 7},
	}

	contractAddr := ethcommon.HexToAddress("0x1234")
	oversized := bytes.Repeat([]byte("0"), 33<<20)

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), testTimeout)
			defer cancel()

			var calls, conns atomic.Int32

			upgrader := websocket.Upgrader{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				conn, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer conn.Close()
				conns.Add(1)

				var writeMu sync.Mutex
				write := func(msg map[string]any) {
					writeMu.Lock()
					defer writeMu.Unlock()
					msg["jsonrpc"] = "2.0"
					_ = conn.WriteJSON(msg)
				}
				for {
					var req struct {
						ID     json.RawMessage `json:"id"`
						Method string          `json:"method"`
						Params []struct {
							FromBlock hexutil.Uint64 `json:"fromBlock"`
							ToBlock   hexutil.Uint64 `json:"toBlock"`
						} `json:"params"`
					}
					if err := conn.ReadJSON(&req); err != nil {
						return
					}
					if req.Method != ethGetLogsMethod {
						write(map[string]any{"id": req.ID, "result": nil})
						continue
					}
					calls.Add(1)
					from, to := uint64(req.Params[0].FromBlock), uint64(req.Params[0].ToBlock)
					if !tc.fails(from, to) {
						logs := make([]ethtypes.Log, 0, to-from+1)
						for b := from; b <= to; b++ {
							// With a timestamp, so that no header is requested for it.
							logs = append(logs, ethtypes.Log{Address: contractAddr, BlockNumber: b, Topics: []ethcommon.Hash{}, BlockTimestamp: 1_000 + b})
						}
						write(map[string]any{"id": req.ID, "result": logs})
						continue
					}
					switch tc.failure {
					case readLimit:
						writeMu.Lock()
						_ = conn.WriteMessage(websocket.TextMessage, oversized)
						writeMu.Unlock()
					case timeout:
						go func() {
							time.Sleep(3 * slowTimeout)
							write(map[string]any{"id": req.ID, "result": []any{}})
						}()
					case rpcError:
						write(map[string]any{"id": req.ID, "error": map[string]any{"code": -32602, "message": "query exceeds max results 20000"}})
					}
				}
			}))
			defer srv.Close()

			// The other cases get a generous timeout so a slow CI machine can't turn them into timeout cases.
			reqTimeout := 10 * time.Second
			if tc.failure == timeout {
				reqTimeout = slowTimeout
			}
			client, err := New(ctx, httpToWebSocketURL(srv.URL), contractAddr,
				WithLogger(zaptest.NewLogger(t)), WithReqTimeout(reqTimeout))
			require.NoError(t, err)
			defer func() { require.NoError(t, client.Close()) }()

			logCh, errCh := client.fetchLogsInBatches(ctx, 0, 3, false)
			emitted := make([]BlockLogs, 0, 4)
			for blockLogs := range logCh {
				emitted = append(emitted, blockLogs)
			}
			err = <-errCh

			require.Equal(t, tc.wantCalls, calls.Load())
			if tc.failure == readLimit {
				// The read limit closes the socket, so the later requests went over a new connection.
				require.Greater(t, conns.Load(), int32(1))
			}
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				require.Empty(t, emitted, "a failed batch must emit nothing")
				return
			}
			require.NoError(t, err)
			blocks := make([]uint64, 0, 4)
			for _, blockLogs := range emitted {
				for _, log := range blockLogs.Logs {
					blocks = append(blocks, log.BlockNumber)
				}
			}
			require.Equal(t, []uint64{0, 1, 2, 3}, blocks)
		})
	}
}

// Some execution clients return logs without blockTimestamp. The blocks at the end of a fetched range then get
// their timestamp from the block's header, fetched by hash and once per block; older blocks are left without
// one, so that syncing the history costs no header requests.
func TestFetchLogsInBatches_LogsWithoutBlockTimestamp(t *testing.T) {
	for _, verifyBloom := range []bool{false, true} {
		t.Run(fmt.Sprintf("verifyBloom=%t", verifyBloom), func(t *testing.T) {
			t.Parallel()

			env := setupTestEnv(t)
			contract, err := env.deployCallableContract()
			require.NoError(t, err)

			// A block with a log, enough empty blocks to push it out of the fill window, and three more with a log.
			const recentBlocksWithLogs = 3
			require.NoError(t, env.createBlocksWithLogs(contract, 1, 0))
			for range BlockTimestampFillWindow {
				env.sim.Commit()
			}
			require.NoError(t, env.createBlocksWithLogs(contract, recentBlocksWithLogs, 0))

			rpcSrv, err := env.sim.Node().RPCHandler()
			require.NoError(t, err)
			var headerByHashCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				r.Body = io.NopCloser(bytes.NewReader(raw))
				var req map[string]any
				_ = json.Unmarshal(raw, &req)

				switch req["method"] {
				case ethGetBlockByHashMethod:
					headerByHashCalls.Add(1)
				case ethGetLogsMethod:
					// Serve the logs the way an execution client that doesn't know the field does.
					rec := httptest.NewRecorder()
					rpcSrv.ServeHTTP(rec, r)
					var resp map[string]any
					if !assert.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp)) {
						return
					}
					logs, _ := resp["result"].([]any)
					for _, log := range logs {
						delete(log.(map[string]any), "blockTimestamp")
					}
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(resp)
					return
				}
				rpcSrv.ServeHTTP(w, r)
			}))
			t.Cleanup(srv.Close)

			client, err := New(env.ctx, srv.URL, env.contractAddr)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, client.Close()) })

			currentBlock, err := client.client.BlockNumber(env.ctx)
			require.NoError(t, err)
			logsCh, errCh := client.fetchLogsInBatches(env.ctx, 0, currentBlock, verifyBloom)

			var withLogs []BlockLogs
			for block := range logsCh {
				if len(block.Logs) > 0 {
					withLogs = append(withLogs, block)
				}
			}
			require.NoError(t, <-errCh)
			require.Len(t, withLogs, 1+recentBlocksWithLogs)

			require.Less(t, withLogs[0].BlockNumber, currentBlock-BlockTimestampFillWindow+1)
			require.Zero(t, withLogs[0].Timestamp, "a block before the fill window keeps an unknown timestamp")
			for _, block := range withLogs[1:] {
				header, err := env.sim.Client().HeaderByNumber(env.ctx, new(big.Int).SetUint64(block.BlockNumber))
				require.NoError(t, err)
				require.NotZero(t, header.Time)
				require.Equal(t, header.Time, block.Timestamp, "block %d", block.BlockNumber)
				for _, log := range block.Logs {
					require.Equal(t, header.Time, log.BlockTimestamp)
				}
			}
			require.EqualValues(t, recentBlocksWithLogs, headerByHashCalls.Load())
		})
	}
}

// A header that can't be fetched for a block's timestamp fails the batch before any of its logs is sent, so the
// caller retries the fetch rather than process the batch's blocks without their timestamps.
func TestFetchLogsInBatches_BlockTimestampHeaderFails(t *testing.T) {
	env := setupTestEnv(t)
	contract, err := env.deployCallableContract()
	require.NoError(t, err)

	// A block with a log in the first batch, before the fill window, and two in the last batch, inside it.
	require.NoError(t, env.createBlocksWithLogs(contract, 1, 0))
	for range BlockTimestampFillWindow {
		env.sim.Commit()
	}
	require.NoError(t, env.createBlocksWithLogs(contract, 2, 0))

	rpcSrv, err := env.sim.Node().RPCHandler()
	require.NoError(t, err)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(raw))
		var req map[string]any
		_ = json.Unmarshal(raw, &req)

		switch req["method"] {
		case ethGetBlockByHashMethod:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req["id"],
				"error":   map[string]any{"code": -32000, "message": "header unavailable"},
			})
			return
		case ethGetLogsMethod:
			rec := httptest.NewRecorder()
			rpcSrv.ServeHTTP(rec, r)
			var resp map[string]any
			if !assert.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp)) {
				return
			}
			logs, _ := resp["result"].([]any)
			for _, log := range logs {
				delete(log.(map[string]any), "blockTimestamp")
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(resp)
			return
		}
		rpcSrv.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	client, err := New(env.ctx, srv.URL, env.contractAddr)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	currentBlock, err := client.client.BlockNumber(env.ctx)
	require.NoError(t, err)
	fillFrom := currentBlock - BlockTimestampFillWindow + 1
	logsCh, errCh := client.fetchLogsInBatches(env.ctx, 0, currentBlock, false)

	var withLogs []BlockLogs
	for block := range logsCh {
		if len(block.Logs) > 0 {
			require.Less(t, block.BlockNumber, fillFrom, "a block whose timestamp couldn't be fetched is sent")
			withLogs = append(withLogs, block)
		}
	}
	require.ErrorContains(t, <-errCh, "header unavailable")
	require.Len(t, withLogs, 1, "the block before the fill window, in an earlier batch, is sent")
}

// getLogsBlockRange returns the block range of an eth_getLogs request.
func getLogsBlockRange(req map[string]any) (from, to uint64) {
	flt := req["params"].([]any)[0].(map[string]any)
	from, _ = hexutil.DecodeUint64(flt["fromBlock"].(string))
	to, _ = hexutil.DecodeUint64(flt["toBlock"].(string))
	return from, to
}
