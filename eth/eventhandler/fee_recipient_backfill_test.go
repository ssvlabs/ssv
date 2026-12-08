package eventhandler

import (
	"context"
	"testing"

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

// The first start on a version that keeps the fee recipient history reads the FeeRecipientAddressUpdated
// events of the last blocks the earlier version processed, once: an owner with one gets no fee recipient for
// the cutoffs before it.
func TestBackfillFeeRecipientHistory(t *testing.T) {
	const lastProcessedBlock = 1_000

	owner := ethcommon.HexToAddress("0x1111111111111111111111111111111111111111")
	lateOwner := ethcommon.HexToAddress("0x2222222222222222222222222222222222222222")
	recipient := ethcommon.HexToAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	contractABI, err := contract.ContractMetaData.GetAbi()
	require.NoError(t, err)
	abiEvent := contractABI.Events[FeeRecipientAddressUpdated]
	updateLog := func(owner ethcommon.Address, block, timestamp uint64) ethtypes.Log {
		data, err := abiEvent.Inputs.NonIndexed().Pack(recipient)
		require.NoError(t, err)
		return ethtypes.Log{
			BlockNumber:    block,
			BlockTimestamp: timestamp,
			Topics:         []ethcommon.Hash{abiEvent.ID, ethcommon.BytesToHash(owner.Bytes())},
			Data:           data,
		}
	}

	newHandler := func(t *testing.T) *EventHandler {
		ops, err := createOperators(1, 0)
		require.NoError(t, err)
		db, err := kv.NewInMemory(zap.NewNop(), basedb.Options{})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, db.Close()) })
		eh, _, err := setupEventHandlerWithDB(t, t.Context(), zap.NewNop(), networkconfig.TestNetwork, ops[0], false, db)
		require.NoError(t, err)
		return eh
	}

	t.Run("records the updates of the last processed blocks", func(t *testing.T) {
		eh := newHandler(t)

		var (
			fetches     int
			fetchedFrom uint64
			fetchCtx    context.Context
		)
		fetch := func(ctx context.Context, fromBlock uint64) (<-chan executionclient.BlockLogs, <-chan error, error) {
			fetches++
			fetchedFrom, fetchCtx = fromBlock, ctx
			logs := make(chan executionclient.BlockLogs, 4)
			logs <- executionclient.BlockLogs{BlockNumber: 990, Timestamp: 9_900, Logs: []ethtypes.Log{
				// Another event of the contract, and one without topics.
				{BlockNumber: 990, Topics: []ethcommon.Hash{contractABI.Events[OperatorRemoved].ID}},
				{BlockNumber: 990},
				updateLog(owner, 990, 9_900),
			}}
			// Processed by this version when the events sync on: not the backfill's.
			logs <- executionclient.BlockLogs{BlockNumber: lastProcessedBlock + 1, Timestamp: 10_010, Logs: []ethtypes.Log{
				updateLog(lateOwner, lastProcessedBlock+1, 10_010),
			}}
			logs <- executionclient.BlockLogs{BlockNumber: lastProcessedBlock + 2}
			close(logs)
			errs := make(chan error)
			close(errs)
			return logs, errs, nil
		}

		require.NoError(t, eh.BackfillFeeRecipientHistory(t.Context(), lastProcessedBlock, fetch))
		require.Equal(t, 1, fetches)
		require.EqualValues(t, lastProcessedBlock-executionclient.BlockTimestampFillWindow+1, fetchedFrom)
		require.ErrorIs(t, fetchCtx.Err(), context.Canceled, "the fetch is stopped past the last processed block")

		eh.nodeStorage.SetFeeRecipientEventCoverage(20_000)
		_, err := eh.nodeStorage.GetFeeRecipientAt(owner, 9_899)
		require.ErrorIs(t, err, registrystorage.ErrFeeRecipientUnknown)
		got, err := eh.nodeStorage.GetFeeRecipientAt(owner, 9_900)
		require.NoError(t, err)
		require.Equal(t, bellatrix.ExecutionAddress(recipient), got)
		got, err = eh.nodeStorage.GetFeeRecipientAt(lateOwner, 10_010)
		require.NoError(t, err)
		require.Equal(t, bellatrix.ExecutionAddress(lateOwner), got, "an update past the last processed block is left to the sync")

		// It runs once.
		require.NoError(t, eh.BackfillFeeRecipientHistory(t.Context(), lastProcessedBlock, fetch))
		require.Equal(t, 1, fetches)
	})

	t.Run("a failed fetch leaves the history to backfill", func(t *testing.T) {
		eh := newHandler(t)
		fetch := func(context.Context, uint64) (<-chan executionclient.BlockLogs, <-chan error, error) {
			logs := make(chan executionclient.BlockLogs)
			close(logs)
			errs := make(chan error, 1)
			errs <- executionclient.ErrClosed
			close(errs)
			return logs, errs, nil
		}
		require.ErrorIs(t, eh.BackfillFeeRecipientHistory(t.Context(), lastProcessedBlock, fetch), executionclient.ErrClosed)
		backfilled, err := eh.nodeStorage.FeeRecipientHistoryBackfilled(nil)
		require.NoError(t, err)
		require.False(t, backfilled)
	})

	t.Run("an execution client behind the processed blocks leaves the history to backfill", func(t *testing.T) {
		eh := newHandler(t)
		fetch := func(context.Context, uint64) (<-chan executionclient.BlockLogs, <-chan error, error) {
			return nil, nil, executionclient.ErrNothingToSync
		}
		require.NoError(t, eh.BackfillFeeRecipientHistory(t.Context(), 10, fetch))
		backfilled, err := eh.nodeStorage.FeeRecipientHistoryBackfilled(nil)
		require.NoError(t, err)
		require.False(t, backfilled)
	})
}
