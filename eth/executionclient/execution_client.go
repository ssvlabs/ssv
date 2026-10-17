// Package executionclient implements functions for interacting with Ethereum execution clients.
package executionclient

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/eth/contract"
	"github.com/ssvlabs/ssv/observability/log/fields"
	"github.com/ssvlabs/ssv/observability/metrics"
)

//go:generate go tool -modfile=../../tool.mod mockgen -package=executionclient -destination=./mocks.go -source=./execution_client.go

type Provider interface {
	FetchHistoricalLogs(ctx context.Context, fromBlock uint64, verify bool) (logsCh <-chan BlockLogs, errsCh <-chan error, err error)
	VerifyLogs(ctx context.Context, fromBlock, toBlock uint64) ([]BlockLogs, error)
	BlockContractLogs(ctx context.Context, block uint64) (logs []ethtypes.Log, receiptsAvailable bool, err error)
	StreamLogs(ctx context.Context, fromBlock uint64) (logsCh chan BlockLogs)
	Filterer() (*contract.ContractFilterer, error)
	HeaderByNumber(ctx context.Context, blockNumber *big.Int) (*ethtypes.Header, error)
	// BlockTimestamp returns the timestamp of the block with the given number and hash. It errors
	// unless the EL returns that very block.
	BlockTimestamp(ctx context.Context, number uint64, hash ethcommon.Hash) (uint64, error)
	ChainID(ctx context.Context) (*big.Int, error)
	Healthy(ctx context.Context) error
	SubscribeFilterLogs(ctx context.Context, q ethereum.FilterQuery, ch chan<- ethtypes.Log) (ethereum.Subscription, error)
	FilterLogs(ctx context.Context, q ethereum.FilterQuery) ([]ethtypes.Log, error)
	Close() error
}

type SingleClientProvider interface {
	Provider
	SyncProgress(ctx context.Context) (*ethereum.SyncProgress, error)
	streamLogsToChan(ctx context.Context, logCh chan<- BlockLogs, fromBlock uint64) (lastBlock uint64, progressed bool, err error)
}

var _ Provider = &ExecutionClient{}

// ExecutionClient represents a client for interacting with Ethereum execution client.
type ExecutionClient struct {
	// mandatory
	nodeAddr        string
	contractAddress ethcommon.Address

	logger *zap.Logger

	reqTimeout      time.Duration
	reqRetryDelay   time.Duration
	bloomRetryDelay time.Duration

	syncDistanceTolerance uint64
	// syncProgressFn is a struct-field so it can be overwritten for testing
	syncProgressFn func(context.Context) (*ethereum.SyncProgress, error)

	client *ethClient
	closed chan struct{}

	// healthInvalidationInterval ensures we don't spam EL with health-check type requests too much.
	healthInvalidationInterval time.Duration
	lastHealthyTime            atomic.Int64

	// receiptsUnsupportedAt is when (unix seconds) the EL last rejected eth_getBlockReceipts, 0 if
	// never. Log verification skips the method while that's recent, then probes it again, so an EL
	// upgraded behind the same endpoint is picked up without a restart.
	receiptsUnsupportedAt atomic.Int64

	// receiptsFallback, set by MultiClient, serves a block's receipts-derived contract logs from the
	// other clients when this one can't.
	receiptsFallback func(ctx context.Context, block uint64) ([]ethtypes.Log, bool, error)
}

// New creates a new instance of ExecutionClient.
func New(ctx context.Context, nodeAddr string, contractAddr ethcommon.Address, opts ...Option) (*ExecutionClient, error) {
	ec := &ExecutionClient{
		nodeAddr:                   nodeAddr,
		contractAddress:            contractAddr,
		logger:                     zap.NewNop(),
		reqTimeout:                 DefaultReqTimeout,
		reqRetryDelay:              DefaultReqRetryDelay,
		bloomRetryDelay:            DefaultBloomRetryDelay,
		healthInvalidationInterval: DefaultHealthInvalidationInterval,
		syncDistanceTolerance:      DefaultSyncDistanceTolerance,
		closed:                     make(chan struct{}),
	}
	for _, opt := range opts {
		opt(ec)
	}

	ec.syncProgressFn = func(ctx context.Context) (*ethereum.SyncProgress, error) {
		sp, err := ec.client.SyncProgress(ctx)
		if err != nil {
			return nil, ec.errSingleClient(fmt.Errorf("fetch sync progress: %w", err), "eth_syncing")
		}
		return sp, nil
	}

	ec.logger = ec.logger.With(fields.Address(nodeAddr))

	ec.logger.Debug("connecting")

	err := ec.connect(ctx)
	if err != nil {
		return nil, fmt.Errorf("connect EL client: %w", err)
	}

	ec.logger.Debug("connected successfully")

	return ec, nil
}

func (ec *ExecutionClient) Address() string {
	return ec.nodeAddr
}

func (ec *ExecutionClient) SyncProgress(ctx context.Context) (*ethereum.SyncProgress, error) {
	return ec.syncProgressFn(ctx)
}

// Close shuts down ExecutionClient.
func (ec *ExecutionClient) Close() error {
	close(ec.closed)
	ec.client.Close()
	return nil
}

// FetchHistoricalLogs retrieves historical logs emitted by the contract starting from
// fromBlock. When verify is false the logs are returned optimistically (plain getLogs, fast)
// and their completeness is checked afterwards by the background verifier; when true, each
// batch is verified for completeness inline (used by the resync-repair path).
func (ec *ExecutionClient) FetchHistoricalLogs(ctx context.Context, fromBlock uint64, verify bool) (
	logsCh <-chan BlockLogs,
	errsCh <-chan error,
	err error,
) {
	start := time.Now()
	currentBlock, err := ec.client.BlockNumber(ctx)
	recordRequest(ctx, ec.logger, "BlockNumber", ec, time.Since(start), err)
	if err != nil {
		return nil, nil, ec.errSingleClient(fmt.Errorf("get current block: %w", err), "eth_blockNumber")
	}
	if currentBlock < FollowDistance {
		return nil, nil, ErrNothingToSync
	}
	toBlock := currentBlock - FollowDistance
	if toBlock < fromBlock {
		return nil, nil, ErrNothingToSync
	}

	logsCh, errsCh = ec.fetchLogsInBatches(ctx, fromBlock, toBlock, verify)
	return
}

// Calls FilterLogs multiple times (in batches) gradually sending the results on logCh to avoid fetching
// an enormous number of events. If an error is encountered, the fetching terminates and the error is sent
// on errCh. Both logCh and errCh are closed upon this function termination.
//
// When verify is true, each batch's logs are cross-checked against block blooms (and receipts)
// and any the EL omitted are recovered before the batch is emitted. When false, logs are
// emitted as-is (optimistic); completeness is then established by the background verifier.
func (ec *ExecutionClient) fetchLogsInBatches(ctx context.Context, startBlock, endBlock uint64, verify bool) (logCh chan BlockLogs, errCh chan error) {
	// All errors are buffered so we don't block the execution of this func (waiting on the caller to
	// handle the error before we can continue further) + it provides more flexibility for the caller
	// allowing him to process logCh before continuing to checking the errCh channel.
	errCh = make(chan error, 1) // we send 1 error at most on this channel

	if startBlock > endBlock {
		logCh = make(chan BlockLogs)
		errCh <- ErrBadInput
		close(logCh)
		close(errCh)
		return logCh, errCh // must return a non-nil closed logCh channel to prevent the caller misusing it
	}

	const maxBufferSize = 8 * 1024
	bufferSize := min(endBlock-startBlock+1, maxBufferSize)
	logCh = make(chan BlockLogs, bufferSize)

	go func() {
		defer close(logCh)
		defer close(errCh)

		const logBatchSize = 200 // subdivideLogFetch splits a batch the EL fails to serve

		var timestampFillFrom uint64
		if endBlock >= BlockTimestampFillWindow {
			timestampFillFrom = endBlock - BlockTimestampFillWindow + 1
		}

		for fromBlock := startBlock; fromBlock <= endBlock; fromBlock += logBatchSize {
			toBlock := min(fromBlock+logBatchSize-1, endBlock)

			start := time.Now()
			results, err := ec.subdivideLogFetch(ctx, fromBlock, toBlock, 0)
			if errors.Is(err, context.Canceled) {
				return
			}
			if err != nil {
				errCh <- err
				return
			}

			// When verifying, cross-check each block's logs against its bloom filter and
			// recover anything the EL silently dropped, before any BlockLogs is emitted
			// (once emitted, a block's number becomes the marker and is never revisited).
			// When optimistic, this is skipped for speed and the background verifier checks
			// the range afterwards. timestamps holds the timestamps of the blocks without logs,
			// learned from their headers.
			var unsettled []uint64
			var timestamps map[uint64]uint64
			if verify {
				results, unsettled, timestamps, err = ec.verifyLogCompleteness(ctx, results, fromBlock, toBlock)
				if err != nil {
					errCh <- err
					return
				}
			}

			// Blocks near the end of the range get a timestamp even if the logs came without one.
			if err := fillBlockTimestamps(ctx, results, timestampFillFrom, ec.headerByHash); err != nil {
				if errors.Is(err, context.Canceled) {
					return
				}
				errCh <- err
				return
			}

			ec.logger.Info("fetched registry events",
				fields.FromBlock(fromBlock),
				fields.ToBlock(toBlock),
				zap.Uint64("target_block", endBlock),
				zap.String("progress", fmt.Sprintf("%.2f%%", float64(toBlock-startBlock+1)/float64(endBlock-startBlock+1)*100)),
				zap.Int("events", len(results)),
				fields.Took(time.Since(start)),
			)

			select {
			case <-ctx.Done():
				return

			case <-ec.closed:
				errCh <- ErrClosed
				return

			default:
				validLogs := make([]ethtypes.Log, 0, len(results))
				for _, log := range results {
					if log.Removed {
						// This shouldn't happen unless there was a reorg!
						ec.logger.Warn("log is removed",
							zap.String("block_hash", log.BlockHash.Hex()),
							fields.TxHash(log.TxHash),
							zap.Uint("log_index", log.Index))
						continue
					}
					validLogs = append(validLogs, log)
				}
				var highestBlock uint64
				for _, blockLogs := range packWithUnsettled(validLogs, unsettled) {
					logCh <- blockLogs
					if blockLogs.BlockNumber > highestBlock {
						highestBlock = blockLogs.BlockNumber
					}
				}
				// Emit an empty BlockLogs to indicate progression to the next block.
				if highestBlock < toBlock {
					logCh <- BlockLogs{BlockNumber: toBlock, Timestamp: timestamps[toBlock]}
				}
			}
		}
	}()

	return logCh, errCh
}

// subdivideLogFetch fetches the contract's logs in [fromBlock, toBlock]. If eth_getLogs fails while ctx is alive and
// the client is open, it fetches each half of the range the same way, since ELs refuse a range that is too large in
// their own ways: custom error codes, a reply slower than reqTimeout, or one over the websocket read limit, which
// drops the connection until go-ethereum redials on the next request. A failure on a single block fails the whole
// range, so an EL that fails every request costs 9 of them per 200-block batch. depth is 0 for a batch.
func (ec *ExecutionClient) subdivideLogFetch(ctx context.Context, fromBlock, toBlock uint64, depth int) ([]ethtypes.Log, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-ec.closed:
		return nil, ErrClosed
	default:
	}

	logs, err := ec.FilterLogs(ctx, ethereum.FilterQuery{
		Addresses: []ethcommon.Address{ec.contractAddress},
		FromBlock: new(big.Int).SetUint64(fromBlock),
		ToBlock:   new(big.Int).SetUint64(toBlock),
	})
	if err == nil {
		return logs, nil
	}
	if fromBlock >= toBlock || ctx.Err() != nil || isSingleClientInterruptedError(err) {
		return nil, err
	}

	// Info for a batch's first split so operators see it, Debug for the possibly many deeper ones.
	logSplit := ec.logger.Debug
	if depth == 0 {
		logSplit = ec.logger.Info
	}
	logSplit("eth_getLogs failed, splitting the block range",
		fields.FromBlock(fromBlock),
		fields.ToBlock(toBlock),
		zap.Error(err))

	midBlock := fromBlock + (toBlock-fromBlock)/2
	leftLogs, err := ec.subdivideLogFetch(ctx, fromBlock, midBlock, depth+1)
	if err != nil {
		return nil, err
	}
	rightLogs, err := ec.subdivideLogFetch(ctx, midBlock+1, toBlock, depth+1)
	if err != nil {
		return nil, err
	}
	return append(leftLogs, rightLogs...), nil
}

// StreamLogs subscribes to events emitted by the Ethereum SSV contract(s) starting at fromBlock.
// It spawns a go-routine that spins in a perpetual retry loop, terminating only on unrecoverable
// interruptions (such as context cancels, client closure, etc.) as defined by isSingleClientInterruptedError
// func. The logsCh is closed once the streaming go-routine terminates. Any errors encountered during
// streaming are logged.
func (ec *ExecutionClient) StreamLogs(ctx context.Context, fromBlock uint64) (logsCh chan BlockLogs) {
	logsCh = make(chan BlockLogs)

	go func() {
		defer close(logsCh)

		attemptDelay := time.Duration(0) // no delay on the 1st attempt

		for {
			select {
			case <-ctx.Done():
				return
			case <-ec.closed:
				return
			case <-time.After(attemptDelay):
				// waited out the delay (precautionary measure to avoid overloading EL with requests)
			}

			lastProcessedBlock, progressed, err := ec.streamLogsToChan(ctx, logsCh, fromBlock)
			if progressed {
				fromBlock = lastProcessedBlock + 1
			}
			if isSingleClientInterruptedError(err) {
				// This is a valid way to finish streamLogsToChan call. We are done with log streaming.
				return
			}
			if err == nil {
				// streamLogsToChan should never return without an error, so we treat a nil error as
				// an error by itself.
				err = fmt.Errorf("streamLogsToChan halted without an error")
			}

			ec.logger.Error("failed to stream registry events, gonna retry", zap.Error(err))
			attemptDelay = ec.reqRetryDelay // any retry attempt should be delayed
		}
	}()

	return logsCh
}

// Healthy returns if execution client is currently healthy: responds to requests and not in the syncing state.
func (ec *ExecutionClient) Healthy(ctx context.Context) error {
	if ec.isClosed() {
		return ErrClosed
	}

	lastHealthyTime := time.Unix(ec.lastHealthyTime.Load(), 0)
	if ec.healthInvalidationInterval != 0 && time.Since(lastHealthyTime) <= ec.healthInvalidationInterval {
		// Synced recently, reuse the result (only if ec.healthInvalidationInterval is set).
		return nil
	}

	start := time.Now()
	sp, err := ec.SyncProgress(ctx)
	recordRequest(ctx, ec.logger, "SyncProgress", ec, time.Since(start), err)
	if err != nil {
		recordExecutionClientStatus(ctx, statusFailure, ec.nodeAddr)
		return ec.errSingleClient(fmt.Errorf("get sync progress: %w", err), "eth_syncing")
	}

	if sp != nil {
		syncDistance := max(sp.HighestBlock, sp.CurrentBlock) - sp.CurrentBlock
		metrics.RecordUint64Value(ctx, syncDistance, syncDistanceGauge.Record, metric.WithAttributes(semconv.ServerAddress(ec.nodeAddr)))

		// block out of sync distance tolerance
		if syncDistance > ec.syncDistanceTolerance {
			recordExecutionClientStatus(ctx, statusSyncing, ec.nodeAddr)
			return fmt.Errorf("sync distance exceeds tolerance (%d): %w", syncDistance, ErrSyncing)
		}
	} else {
		syncDistanceGauge.Record(ctx, 0, metric.WithAttributes(semconv.ServerAddress(ec.nodeAddr)))
	}

	recordExecutionClientStatus(ctx, statusReady, ec.nodeAddr)

	ec.lastHealthyTime.Store(time.Now().Unix())

	return nil
}

func (ec *ExecutionClient) HeaderByNumber(ctx context.Context, blockNumber *big.Int) (*ethtypes.Header, error) {
	start := time.Now()
	h, err := ec.client.HeaderByNumber(ctx, blockNumber)
	recordRequest(ctx, ec.logger, "HeaderByNumber", ec, time.Since(start), err)
	if err != nil {
		return nil, ec.errSingleClient(fmt.Errorf("get header by block number %s: %w", blockNumber, err), "eth_getBlockByNumber")
	}
	return h, nil
}

// headerByHash retrieves a block header by the block's hash.
func (ec *ExecutionClient) headerByHash(ctx context.Context, hash ethcommon.Hash) (*ethtypes.Header, error) {
	start := time.Now()
	h, err := ec.client.HeaderByHash(ctx, hash)
	recordRequest(ctx, ec.logger, "HeaderByHash", ec, time.Since(start), err)
	if err != nil {
		return nil, ec.errSingleClient(fmt.Errorf("get header by block hash %s: %w", hash.Hex(), err), "eth_getBlockByHash")
	}
	return h, nil
}

// BlockTimestamp returns the timestamp of the block with the given number and hash.
func (ec *ExecutionClient) BlockTimestamp(ctx context.Context, number uint64, hash ethcommon.Hash) (uint64, error) {
	start := time.Now()
	ts, err := ec.client.BlockTimestamp(ctx, number, hash)
	recordRequest(ctx, ec.logger, "BlockTimestamp", ec, time.Since(start), err)
	if err != nil {
		return 0, ec.errSingleClient(fmt.Errorf("fetch block timestamp: %w", err), "eth_getBlockByHash")
	}
	return ts, nil
}

func (ec *ExecutionClient) SubscribeFilterLogs(ctx context.Context, q ethereum.FilterQuery, ch chan<- ethtypes.Log) (ethereum.Subscription, error) {
	start := time.Now()
	logs, err := ec.client.SubscribeFilterLogs(ctx, q, ch)
	recordRequest(ctx, ec.logger, "SubscribeFilterLogs", ec, time.Since(start), err)
	if err != nil {
		return nil, ec.errSingleClient(fmt.Errorf("subscribe to filtered logs (query=%s): %w", q, err), "logs")
	}
	return logs, nil
}

func (ec *ExecutionClient) FilterLogs(ctx context.Context, q ethereum.FilterQuery) ([]ethtypes.Log, error) {
	start := time.Now()
	logs, err := ec.client.FilterLogs(ctx, q)
	recordRequest(ctx, ec.logger, "FilterLogs", ec, time.Since(start), err)
	if err != nil {
		return nil, ec.errSingleClient(fmt.Errorf("get filtered logs (query=%s): %w", q, err), "eth_getLogs")
	}
	return logs, nil
}

func (ec *ExecutionClient) isClosed() bool {
	select {
	case <-ec.closed:
		return true
	default:
		return false
	}
}

// streamLogsToChan streams ongoing logs from the given block to the given channel. This func blocks forever until
// it returns an error along with the progressed-flag indicating whether or not it was able to stream at least 1 block,
// and, when progressed=true, the last block number that streamed to logCh.
func (ec *ExecutionClient) streamLogsToChan(
	ctx context.Context,
	logCh chan<- BlockLogs,
	fromBlock uint64,
) (lastBlock uint64, progressed bool, err error) {
	heads := make(chan *ethtypes.Header)

	// Generally, execution client can stream logs using SubscribeFilterLogs, but we chose to use SubscribeNewHead + FilterLogs.
	//
	// We must receive all events as they determine the state of the ssv network, so a discrepancy can result in slashing.
	// Therefore, we must be sure that we don't miss any log while streaming.
	//
	// With SubscribeFilterLogs we cannot specify the block we subscribe from, it always starts at the highest.
	// So with streaming we had some bugs because of missing blocks:
	// - first sync history from genesis to block 100, but then stream sometimes starts late at 102 (missed 101)
	// - inevitably miss blocks during any stream connection interruptions (such as EL restarts)
	//
	// Thus, we decided not to rely on log streaming and use SubscribeNewHead + FilterLogs.
	//
	// It also allowed us to implement more 'atomic' behavior easier:
	// We can revert the tx if there was an error in processing all the events of a block.
	// So we can restart from this block once everything is good.
	start := time.Now()
	sub, err := ec.client.SubscribeNewHead(ctx, heads)
	recordRequest(ctx, ec.logger, "SubscribeNewHead", ec, time.Since(start), err)
	if err != nil {
		return 0, false, ec.errSingleClient(fmt.Errorf("subscribe new head: %w", err), "newHeads")
	}
	defer sub.Unsubscribe()

	for {
		select {
		case <-ctx.Done():
			return lastBlock, progressed, ctx.Err()

		case <-ec.closed:
			return lastBlock, progressed, ErrClosed

		case err := <-sub.Err():
			if err == nil {
				return lastBlock, progressed, fmt.Errorf("subscription error: nil error")
			}
			return lastBlock, progressed, fmt.Errorf("subscription error: %w", err)

		case header := <-heads:
			if header.Number.Uint64() < FollowDistance {
				continue
			}
			toBlock := header.Number.Uint64() - FollowDistance
			if toBlock < fromBlock {
				continue
			}

			logStream, fetchErrors := ec.fetchLogsInBatches(ctx, fromBlock, toBlock, true)
			for block := range logStream {
				logCh <- block
				progressed = true
				lastBlock = block.BlockNumber
			}

			if err := <-fetchErrors; err != nil {
				// If we get an error while fetching, we return the last block we fetched.
				return lastBlock, progressed, fmt.Errorf("fetch logs: %w", err)
			}

			fromBlock = toBlock + 1

			metrics.RecordUint64Value(ctx, fromBlock, lastProcessedBlockGauge.Record, metric.WithAttributes(semconv.ServerAddress(ec.nodeAddr)))

		case <-time.After(2 * time.Minute):
			return lastBlock, progressed, fmt.Errorf("subscription timed out: no block header received in 2m")
		}
	}
}

// connect connects to Ethereum execution client.
func (ec *ExecutionClient) connect(ctx context.Context) error {
	reqCtx, cancel := context.WithTimeout(ctx, ec.reqTimeout)
	defer cancel()
	reqStart := time.Now()
	c, err := ethclient.DialContext(reqCtx, ec.nodeAddr)
	recordRequest(ctx, ec.logger, "DialContext", ec, time.Since(reqStart), err)
	if err != nil {
		return ec.errSingleClient(fmt.Errorf("ethclient dial: %w", err), "dial")
	}

	ec.client = newEthClient(c, ec.reqTimeout, ec.logger)

	return nil
}

func (ec *ExecutionClient) Filterer() (*contract.ContractFilterer, error) {
	return contract.NewContractFilterer(ec.contractAddress, ec.client)
}

func (ec *ExecutionClient) ChainID(ctx context.Context) (*big.Int, error) {
	start := time.Now()
	chainID, err := ec.client.ChainID(ctx)
	recordRequest(ctx, ec.logger, "ChainID", ec, time.Since(start), err)
	if err != nil {
		return nil, ec.errSingleClient(fmt.Errorf("fetch chain ID: %w", err), "eth_chainId")
	}
	if chainID == nil {
		return nil, ec.errSingleClient(fmt.Errorf("chain id response is nil"), "eth_chainId")
	}

	return chainID, nil
}
