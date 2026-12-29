package eventhandler

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"sync"
	"time"

	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/eth/executionclient"
)

// BlockTimeSource returns the timestamp of a block, which places an event relative to the share PoP
// fork. Implemented by the execution clients.
type BlockTimeSource interface {
	// BlockTimestamp returns the timestamp of the block with the given number and hash.
	BlockTimestamp(ctx context.Context, number uint64, hash ethcommon.Hash) (uint64, error)
	// HeaderByNumber returns the header of the block with the given number on the EL's chain, or of
	// the latest block if number is nil. It serves the look-ahead of forkBounds.
	HeaderByNumber(ctx context.Context, number *big.Int) (*ethtypes.Header, error)
}

// WithBlockTimeSource sets where block timestamps come from when a log doesn't carry one.
func WithBlockTimeSource(src BlockTimeSource) Option {
	return func(eh *EventHandler) {
		eh.blockTimeSource = src
	}
}

var errNoBlockTimeSource = errors.New("log has no block timestamp and no block time source is set")

// A block timestamp fetch is retried with a doubling delay, from blockTimeRetryDelay up to
// blockTimeRetryMaxDelay, for blockTimeRetryFor in total. A failure after that stops event sync at the
// block, and with it the node (HandleBlockEventsStream errors are not retried), so an EL that restarts
// or is briefly unreachable must not get that far. The verdict cannot be guessed instead: it has to
// match every other node's.
var (
	blockTimeRetryDelay    = time.Second
	blockTimeRetryMaxDelay = 15 * time.Second
	blockTimeRetryFor      = 5 * time.Minute
)

// errLogWithoutBlockHash is returned for a contract log that does not name its block.
var errLogWithoutBlockHash = errors.New("ValidatorAdded log has no block hash")

// sharePoPActiveInBlock reports whether the share PoP fork is active for the ValidatorAdded events of
// block. processBlockEvents calls it before it opens the block's transaction, since it may wait on the
// EL. Every log of a BlockLogs is in the same block, so one verdict serves all of them. Without a
// scheduled fork, or without a ValidatorAdded log in the block, it is false and costs nothing.
//
// The block is placed through its first ValidatorAdded log, and the verdict covers the others. So each
// of them must name that same block: a log without a block hash, or with another one, fails the block
// instead of taking a verdict that may not be its own.
func (eh *EventHandler) sharePoPActiveInBlock(ctx context.Context, block executionclient.BlockLogs) (bool, error) {
	if !eh.networkConfig.SharePoPForkScheduled() {
		return false, nil
	}
	var first *ethtypes.Log
	for i := range block.Logs {
		log := &block.Logs[i]
		if !eh.isValidatorAdded(*log) {
			continue
		}
		if log.BlockHash == (ethcommon.Hash{}) {
			return false, fmt.Errorf("log %d of tx %s: %w", log.Index, log.TxHash, errLogWithoutBlockHash)
		}
		if first == nil {
			first = log
		} else if log.BlockHash != first.BlockHash {
			return false, fmt.Errorf("ValidatorAdded logs of two blocks (%s and %s) under one block number", first.BlockHash, log.BlockHash)
		}
	}
	if first == nil {
		return false, nil
	}
	return eh.sharePoPActive(ctx, *first)
}

// isValidatorAdded reports whether log is a ValidatorAdded event, as processEvent would classify it.
func (eh *EventHandler) isValidatorAdded(log ethtypes.Log) bool {
	if len(log.Topics) == 0 {
		return false
	}
	abiEvent, err := eh.eventParser.EventByID(log.Topics[0])
	return err == nil && abiEvent.Name == ValidatorAdded
}

// sharePoPActive reports whether the share PoP fork is active for the block of raw. Without a
// scheduled fork it is false and costs nothing. Otherwise it needs the timestamp of the log's block:
// from the log when the EL fills blockTimestamp (current ELs do). If the log carries none, the block
// is placed by the bounds known so far (see forkBounds) and, only if they don't decide it, by its
// timestamp from the EL by block hash, which also looks ahead to bound the blocks that follow.
//
// raw must be a contract log, which names its block. Local events have no block and never get here:
// HandleLocalEvents handles them as before the fork.
func (eh *EventHandler) sharePoPActive(ctx context.Context, raw ethtypes.Log) (bool, error) {
	if !eh.networkConfig.SharePoPForkScheduled() {
		return false, nil
	}
	if raw.BlockHash == (ethcommon.Hash{}) {
		return false, errLogWithoutBlockHash
	}
	if raw.BlockTimestamp != 0 {
		active := eh.networkConfig.SharePoPAtBlockTime(raw.BlockTimestamp)
		eh.forkBounds.learn(raw.BlockNumber, active)
		return active, nil
	}
	if active, known := eh.forkBounds.verdict(raw.BlockNumber); known {
		return active, nil
	}
	ts, err := eh.fetchBlockTimestamp(ctx, raw)
	if err != nil {
		return false, err
	}
	active := eh.networkConfig.SharePoPAtBlockTime(ts)
	eh.forkBounds.learn(raw.BlockNumber, active)
	if !active {
		eh.lookAhead(ctx, raw.BlockNumber)
	}
	return active, nil
}

// forkBounds is what is known about where the share PoP fork starts along the chain the node follows,
// in block numbers. Block timestamps strictly increase with the block number along a chain, and the
// node only processes blocks FollowDistance deep, without reorgs. So a block before the fork start
// places every lower block before it too, and a block at or after the start places every higher one
// at or after it. With these bounds, an EL that does not fill blockTimestamp on logs costs a bounded
// number of fetches over a whole resync, instead of one per block with a ValidatorAdded event.
type forkBounds struct {
	mu sync.Mutex
	// before is the highest block known to be before the fork start, if hasBefore.
	before    uint64
	hasBefore bool
	// from is the lowest block known to be at or after the fork start, if hasFrom.
	from    uint64
	hasFrom bool
	// lookedAheadTo is the last block the node could process at the latest look-ahead that finished; 0
	// if none.
	lookedAheadTo uint64
	// retryFrom is the first block a look-ahead may start from after one that failed on a block read.
	retryFrom uint64
}

// shouldLookAhead reports whether a look-ahead from block number may extend the bounds: not if the
// latest one already reached nearly as far, and not right after one that failed.
func (b *forkBounds) shouldLookAhead(number uint64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if number < b.retryFrom {
		return false
	}
	return b.lookedAheadTo == 0 || number >= b.lookedAheadTo+lookAheadMinBlocks
}

// lookedAhead records a look-ahead that finished: everything it could learn up to last is in the bounds.
func (b *forkBounds) lookedAhead(last uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.lookedAheadTo = max(b.lookedAheadTo, last)
}

// lookAheadFailed records a look-ahead from block number that could not read a block. It learned less
// than it could have, so it does not count as done up to its last block: the next one runs
// lookAheadMinBlocks blocks later, which bounds the requests against an EL that keeps failing them.
func (b *forkBounds) lookAheadFailed(number uint64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.retryFrom = max(b.retryFrom, number+lookAheadMinBlocks)
}

// verdict returns whether the fork is active at block number, if the bounds decide it.
func (b *forkBounds) verdict(number uint64) (active, known bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case b.hasBefore && number <= b.before:
		return false, true
	case b.hasFrom && number >= b.from:
		return true, true
	default:
		return false, false
	}
}

// learn records whether the fork is active at block number.
func (b *forkBounds) learn(number uint64, active bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if active {
		if !b.hasFrom || number < b.from {
			b.from, b.hasFrom = number, true
		}
		return
	}
	if !b.hasBefore || number > b.before {
		b.before, b.hasBefore = number, true
	}
}

// lookAheadMinBlocks is the smallest distance from a block found before the fork to the last block the
// node may process (head - FollowDistance) for which lookAhead probes ahead, and the number of blocks
// after the latest look-ahead before the next one. In ongoing sync the block is about FollowDistance
// from the head, so each later block costs its own fetch, as without bounds, plus one head request
// every lookAheadMinBlocks blocks at most.
const lookAheadMinBlocks = 64

// lookAhead extends the bounds after block number was found before the fork start. It reads the
// timestamp of the last block the node may process now, head - FollowDistance, by number. If that
// block is still before the fork start, so is every block up to it: a resync before the fork costs
// this one probe (plus the head). Otherwise it binary-searches the first block at or after the start
// between the two, so a resync after the fork costs about log2 of the distance (24 for mainnet's
// registry history), after which every block is placed without a fetch.
//
// Blocks are read by number only up to FollowDistance deep, the depth the node processes logs at and
// treats as final. A failure only ends the look-ahead: what was learned stays, a block the bounds
// don't decide is fetched by its hash, with retries, as before, and the look-ahead runs again
// lookAheadMinBlocks blocks later (a failed head request, on the next such block).
func (eh *EventHandler) lookAhead(ctx context.Context, number uint64) {
	if !eh.forkBounds.shouldLookAhead(number) {
		return
	}
	logger := eh.logger.With(zap.Uint64("block", number))
	head, err := eh.blockTimeSource.HeaderByNumber(ctx, nil)
	if err != nil || head == nil || head.Number == nil {
		logger.Debug("share PoP fork look-ahead: could not get the head", zap.Error(err))
		return
	}
	if !head.Number.IsUint64() || head.Number.Uint64() < executionclient.FollowDistance {
		return
	}
	last := head.Number.Uint64() - executionclient.FollowDistance
	if last < number+lookAheadMinBlocks {
		eh.forkBounds.lookedAhead(last)
		return
	}

	activeAt := func(n uint64) (bool, error) {
		header, err := eh.blockTimeSource.HeaderByNumber(ctx, new(big.Int).SetUint64(n))
		if err != nil {
			return false, err
		}
		if header == nil || header.Number == nil || !header.Number.IsUint64() || header.Number.Uint64() != n {
			return false, fmt.Errorf("EL returned another header for block %d", n)
		}
		active := eh.networkConfig.SharePoPAtBlockTime(header.Time)
		eh.forkBounds.learn(n, active)
		return active, nil
	}

	active, err := activeAt(last)
	if err != nil {
		logger.Debug("share PoP fork look-ahead: could not read a block", zap.Uint64("probe", last), zap.Error(err))
		eh.forkBounds.lookAheadFailed(number)
		return
	}
	if !active {
		logger.Debug("share PoP fork look-ahead: still before the fork", zap.Uint64("before_fork_up_to", last))
		eh.forkBounds.lookedAhead(last)
		return
	}

	// Invariant: lo is before the fork start, hi at or after it.
	lo, hi := number, last
	probes := 2 // the head and last
	for hi-lo > 1 {
		mid := lo + (hi-lo)/2
		active, err := activeAt(mid)
		probes++
		if err != nil {
			logger.Debug("share PoP fork look-ahead: could not read a block", zap.Uint64("probe", mid), zap.Error(err))
			eh.forkBounds.lookAheadFailed(number)
			return
		}
		if active {
			hi = mid
		} else {
			lo = mid
		}
	}
	eh.forkBounds.lookedAhead(last)
	logger.Info("located the first block of the share PoP fork", zap.Uint64("fork_block", hi), zap.Int("probes", probes))
}

// fetchBlockTimestamp fetches the timestamp of the block of raw from the EL by hash, with retries.
func (eh *EventHandler) fetchBlockTimestamp(ctx context.Context, raw ethtypes.Log) (uint64, error) {
	if eh.blockTimeSource == nil {
		return 0, errNoBlockTimeSource
	}

	deadline := time.Now().Add(blockTimeRetryFor)
	delay := blockTimeRetryDelay
	for attempt := 1; ; attempt++ {
		ts, err := eh.blockTimeSource.BlockTimestamp(ctx, raw.BlockNumber, raw.BlockHash)
		if err == nil {
			return ts, nil
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if !time.Now().Add(delay).Before(deadline) {
			return 0, fmt.Errorf("block %d timestamp after %d attempts over %s: %w", raw.BlockNumber, attempt, blockTimeRetryFor, err)
		}
		eh.logger.Warn("could not fetch block timestamp, retrying",
			zap.Uint64("block", raw.BlockNumber), zap.Int("attempt", attempt), zap.Duration("retry_in", delay), zap.Error(err))
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(delay):
		}
		delay = min(2*delay, blockTimeRetryMaxDelay)
	}
}
