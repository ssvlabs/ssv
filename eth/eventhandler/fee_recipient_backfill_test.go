package eventhandler

import (
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/eth/contract"
	"github.com/ssvlabs/ssv/eth/executionclient"
	"github.com/ssvlabs/ssv/networkconfig"
	registrystorage "github.com/ssvlabs/ssv/registry/storage"
	kv "github.com/ssvlabs/ssv/storage/badger"
	"github.com/ssvlabs/ssv/storage/basedb"
)

// fakeFetch serves the given blocks like executionclient's FetchHistoricalLogs: in order, then closes the
// channels. If waitForStop is set, it waits up to two seconds for ctx to be cancelled after the last block,
// before it closes, and reports whether it was.
type fakeFetch struct {
	calls       []func(ctx context.Context) ([]executionclient.BlockLogs, error) // one per call
	fromBlocks  []uint64
	waitForStop bool
	stopped     bool
}

func (f *fakeFetch) fetch(ctx context.Context, fromBlock uint64) (<-chan executionclient.BlockLogs, <-chan error, error) {
	call := len(f.fromBlocks)
	f.fromBlocks = append(f.fromBlocks, fromBlock)
	if call >= len(f.calls) {
		return nil, nil, errors.New("unexpected fetch")
	}
	blocks, err := f.calls[call](ctx)
	if err != nil && len(blocks) == 0 {
		return nil, nil, err
	}
	logs := make(chan executionclient.BlockLogs)
	errs := make(chan error, 1)
	go func() {
		defer close(errs)
		defer close(logs)
		for _, block := range blocks {
			select {
			case logs <- block:
			case <-ctx.Done():
				return
			}
		}
		if f.waitForStop {
			select {
			case <-ctx.Done():
				f.stopped = true
			case <-time.After(2 * time.Second):
			}
		}
		if err != nil {
			errs <- err
		}
	}()
	return logs, errs, nil
}

// The fee recipient history is rebuilt from the FeeRecipientAddressUpdated events of the last processed blocks
// when it isn't kept through them: an owner with one gets no fee recipient for the cutoffs before it.
func TestBackfillFeeRecipientHistory(t *testing.T) {
	const lastProcessedBlock = 1_000

	owner := ethcommon.HexToAddress("0x1111111111111111111111111111111111111111")
	lastBlockOwner := ethcommon.HexToAddress("0x2222222222222222222222222222222222222222")
	lateOwner := ethcommon.HexToAddress("0x3333333333333333333333333333333333333333")
	recipient := ethcommon.HexToAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	contractABI, err := contract.ContractMetaData.GetAbi()
	require.NoError(t, err)
	abiEvent := contractABI.Events[FeeRecipientAddressUpdated]
	updateLog := func(owner, recipient ethcommon.Address, block, timestamp uint64) ethtypes.Log {
		data, err := abiEvent.Inputs.NonIndexed().Pack(recipient)
		require.NoError(t, err)
		return ethtypes.Log{
			BlockNumber:    block,
			BlockTimestamp: timestamp,
			Topics:         []ethcommon.Hash{abiEvent.ID, ethcommon.BytesToHash(owner.Bytes())},
			Data:           data,
		}
	}

	newHandler := func(t *testing.T, db basedb.Database) *EventHandler {
		ops, err := createOperators(1, 0)
		require.NoError(t, err)
		eh, _, err := setupEventHandlerWithDB(t, t.Context(), zap.NewNop(), networkconfig.TestNetwork, ops[0], false, db)
		require.NoError(t, err)
		eh.feeRecipientBackfillRetryDelay = time.Millisecond
		return eh
	}
	newDB := func(t *testing.T) basedb.Database {
		db, err := kv.NewInMemory(zap.NewNop(), basedb.Options{})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		return db
	}
	// setLastProcessedBlock writes the last processed block the way a version that keeps no history does.
	setLastProcessedBlock := func(t *testing.T, db basedb.Database, block uint64) {
		require.NoError(t, db.Set([]byte("operator/"), []byte("syncOffset"), new(big.Int).SetUint64(block).Bytes()))
	}
	historyThrough := func(t *testing.T, eh *EventHandler) (uint64, bool) {
		through, found, err := eh.nodeStorage.FeeRecipientHistoryThrough(nil)
		require.NoError(t, err)
		return through, found
	}
	serve := func(blocks ...executionclient.BlockLogs) func(context.Context) ([]executionclient.BlockLogs, error) {
		return func(context.Context) ([]executionclient.BlockLogs, error) { return blocks, nil }
	}

	t.Run("records the updates of the last processed blocks", func(t *testing.T) {
		db := newDB(t)
		eh := newHandler(t, db)
		setLastProcessedBlock(t, db, lastProcessedBlock)

		fetch := &fakeFetch{waitForStop: true, calls: []func(context.Context) ([]executionclient.BlockLogs, error){
			serve(
				executionclient.BlockLogs{BlockNumber: 990, Timestamp: 9_900, Logs: []ethtypes.Log{
					// Another event of the contract, and one without topics.
					{BlockNumber: 990, Topics: []ethcommon.Hash{contractABI.Events[OperatorRemoved].ID}},
					{BlockNumber: 990},
					updateLog(owner, recipient, 990, 9_900),
				}},
				// The last processed block itself is the backfill's.
				executionclient.BlockLogs{BlockNumber: lastProcessedBlock, Timestamp: 10_000, Logs: []ethtypes.Log{
					updateLog(lastBlockOwner, recipient, lastProcessedBlock, 10_000),
				}},
				// Processed by this version when the events sync on: not the backfill's.
				executionclient.BlockLogs{BlockNumber: lastProcessedBlock + 1, Timestamp: 10_012, Logs: []ethtypes.Log{
					updateLog(lateOwner, recipient, lastProcessedBlock+1, 10_012),
				}},
			),
		}}

		require.NoError(t, eh.BackfillFeeRecipientHistory(t.Context(), fetch.fetch))
		require.Equal(t, []uint64{lastProcessedBlock - executionclient.BlockTimestampFillWindow + 1}, fetch.fromBlocks)
		require.True(t, fetch.stopped, "the fetch is stopped once past the last processed block")
		through, found := historyThrough(t, eh)
		require.True(t, found)
		require.EqualValues(t, lastProcessedBlock, through)

		eh.nodeStorage.SetFeeRecipientEventCoverage(20_000)
		_, err := eh.nodeStorage.GetFeeRecipientAt(owner, 9_899)
		require.ErrorIs(t, err, registrystorage.ErrFeeRecipientUnknown)
		got, err := eh.nodeStorage.GetFeeRecipientAt(owner, 9_900)
		require.NoError(t, err)
		require.Equal(t, bellatrix.ExecutionAddress(recipient), got)
		_, err = eh.nodeStorage.GetFeeRecipientAt(lastBlockOwner, 9_999)
		require.ErrorIs(t, err, registrystorage.ErrFeeRecipientUnknown)
		got, err = eh.nodeStorage.GetFeeRecipientAt(lateOwner, 10_012)
		require.NoError(t, err)
		require.Equal(t, bellatrix.ExecutionAddress(lateOwner), got, "an update past the last processed block is left to the sync")

		// The history is kept through the last processed block now: nothing to do.
		require.NoError(t, eh.BackfillFeeRecipientHistory(t.Context(), fetch.fetch))
		require.Len(t, fetch.fromBlocks, 1)
	})

	t.Run("nothing to do for a database without processed blocks", func(t *testing.T) {
		eh := newHandler(t, newDB(t))
		fetch := &fakeFetch{}
		require.NoError(t, eh.BackfillFeeRecipientHistory(t.Context(), fetch.fetch))
		require.Empty(t, fetch.fromBlocks)
	})

	t.Run("nothing to do for blocks processed by this version", func(t *testing.T) {
		eh := newHandler(t, newDB(t))
		require.NoError(t, eh.nodeStorage.SaveLastProcessedBlock(nil, big.NewInt(lastProcessedBlock)))
		fetch := &fakeFetch{}
		require.NoError(t, eh.BackfillFeeRecipientHistory(t.Context(), fetch.fetch))
		require.Empty(t, fetch.fromBlocks)
	})

	t.Run("a failed fetch leaves the history to rebuild", func(t *testing.T) {
		db := newDB(t)
		eh := newHandler(t, db)
		setLastProcessedBlock(t, db, lastProcessedBlock)
		fetch := &fakeFetch{calls: []func(context.Context) ([]executionclient.BlockLogs, error){
			func(context.Context) ([]executionclient.BlockLogs, error) {
				return []executionclient.BlockLogs{{BlockNumber: 990}}, executionclient.ErrClosed
			},
		}}
		require.ErrorIs(t, eh.BackfillFeeRecipientHistory(t.Context(), fetch.fetch), executionclient.ErrClosed)
		_, found := historyThrough(t, eh)
		require.False(t, found)
	})

	// The fetch reads up to the execution client's head less the follow distance. While that is before the last
	// processed block, the blocks after it are unread, so the fetch is retried until it reaches it.
	t.Run("waits for an execution client behind the last processed block", func(t *testing.T) {
		db := newDB(t)
		eh := newHandler(t, db)
		setLastProcessedBlock(t, db, lastProcessedBlock)
		fetch := &fakeFetch{calls: []func(context.Context) ([]executionclient.BlockLogs, error){
			// The head is before the blocks to read.
			func(context.Context) ([]executionclient.BlockLogs, error) {
				return nil, executionclient.ErrNothingToSync
			},
			// The head is inside them: the fetch ends at block 995.
			serve(executionclient.BlockLogs{BlockNumber: 995}),
			serve(
				executionclient.BlockLogs{BlockNumber: 998, Timestamp: 9_980, Logs: []ethtypes.Log{updateLog(owner, recipient, 998, 9_980)}},
				executionclient.BlockLogs{BlockNumber: lastProcessedBlock + 5},
			),
		}}
		require.NoError(t, eh.BackfillFeeRecipientHistory(t.Context(), fetch.fetch))
		require.Len(t, fetch.fromBlocks, 3)
		through, found := historyThrough(t, eh)
		require.True(t, found)
		require.EqualValues(t, lastProcessedBlock, through)

		eh.nodeStorage.SetFeeRecipientEventCoverage(20_000)
		_, err := eh.nodeStorage.GetFeeRecipientAt(owner, 9_979)
		require.ErrorIs(t, err, registrystorage.ErrFeeRecipientUnknown)
	})

	t.Run("a context cancelled during the fetch leaves the history to rebuild", func(t *testing.T) {
		db := newDB(t)
		eh := newHandler(t, db)
		setLastProcessedBlock(t, db, lastProcessedBlock)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		fetch := &fakeFetch{calls: []func(context.Context) ([]executionclient.BlockLogs, error){
			func(context.Context) ([]executionclient.BlockLogs, error) {
				cancel() // the fetch then ends early, without an error
				return []executionclient.BlockLogs{{BlockNumber: 990}}, nil
			},
		}}
		require.ErrorIs(t, eh.BackfillFeeRecipientHistory(ctx, fetch.fetch), context.Canceled)
		require.Len(t, fetch.fromBlocks, 1)
		_, found := historyThrough(t, eh)
		require.False(t, found)
	})

	// This version records a change, then an older version processes blocks with another change of the owner
	// and rewrites its record only. Back on this version, the history is behind the last processed block, so
	// it is rebuilt: the stale value isn't read at the cutoffs after the change it missed.
	t.Run("after an older version processed blocks", func(t *testing.T) {
		db := newDB(t)
		eh := newHandler(t, db)
		v2 := ethcommon.HexToAddress("0x0000000000000000000000000000000000000002")
		v3 := ethcommon.HexToAddress("0x0000000000000000000000000000000000000003")
		require.NoError(t, processFeeRecipientBlock(t.Context(), eh, executionclient.BlockLogs{
			BlockNumber: 900, Timestamp: 9_000, Logs: []ethtypes.Log{updateLog(owner, v2, 900, 9_000)},
		}))
		through, found := historyThrough(t, eh)
		require.True(t, found)
		require.EqualValues(t, 900, through)

		// The older version processes blocks through 1,000, and block 950 sets V3.
		record, err := json.Marshal(map[string]any{"ownerAddress": owner, "feeRecipientAddress": [20]byte(v3)})
		require.NoError(t, err)
		require.NoError(t, db.Set([]byte("operator/"), append([]byte("recipients/"), owner.Bytes()...), record))
		setLastProcessedBlock(t, db, lastProcessedBlock)

		restarted := newHandler(t, db)
		fetch := &fakeFetch{calls: []func(context.Context) ([]executionclient.BlockLogs, error){
			serve(
				executionclient.BlockLogs{BlockNumber: 900, Timestamp: 9_000, Logs: []ethtypes.Log{updateLog(owner, v2, 900, 9_000)}},
				executionclient.BlockLogs{BlockNumber: 950, Timestamp: 9_500, Logs: []ethtypes.Log{updateLog(owner, v3, 950, 9_500)}},
				executionclient.BlockLogs{BlockNumber: lastProcessedBlock},
			),
		}}
		require.NoError(t, restarted.BackfillFeeRecipientHistory(t.Context(), fetch.fetch))
		require.Len(t, fetch.fromBlocks, 1)

		restarted.nodeStorage.SetFeeRecipientEventCoverage(20_000)
		got, err := restarted.nodeStorage.GetFeeRecipientAt(owner, 15_000)
		require.NoError(t, err)
		require.Equal(t, bellatrix.ExecutionAddress(v3), got)
		got, err = restarted.nodeStorage.GetFeeRecipientAt(owner, 9_499)
		require.NoError(t, err)
		require.Equal(t, bellatrix.ExecutionAddress(v2), got)
		_, err = restarted.nodeStorage.GetFeeRecipientAt(owner, 8_999)
		require.ErrorIs(t, err, registrystorage.ErrFeeRecipientUnknown)
	})
}
