package eventhandler

import (
	"context"
	"encoding/binary"
	"testing"

	cockroachdb "github.com/cockroachdb/pebble"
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
	"github.com/ssvlabs/ssv/storage/pebble"
)

func feeRecipientBlockDBs(t *testing.T) map[string]func() basedb.Database {
	return map[string]func() basedb.Database{
		"pebble": func() basedb.Database {
			db, err := pebble.New(zap.NewNop(), t.TempDir(), &cockroachdb.Options{})
			require.NoError(t, err)
			return db
		},
		"badger": func() basedb.Database {
			db, err := kv.NewInMemory(zap.NewNop(), basedb.Options{})
			require.NoError(t, err)
			return db
		},
	}
}

func processFeeRecipientBlock(ctx context.Context, eh *EventHandler, block executionclient.BlockLogs) error {
	eventsCh := make(chan executionclient.BlockLogs, 1)
	eventsCh <- block
	close(eventsCh)
	_, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false)
	return err
}

// The events of an execution block are applied in one database transaction. An owner's
// FeeRecipientAddressUpdated events in one block cost one small write each, so a block with thousands of them is
// applied on either storage engine, and only its last change is kept.
func TestHandleBlockEventsStream_ManyFeeRecipientUpdates(t *testing.T) {
	const events = 5_000

	owner := ethcommon.HexToAddress("0x1111111111111111111111111111111111111111")
	contractABI, err := contract.ContractMetaData.GetAbi()
	require.NoError(t, err)
	abiEvent := contractABI.Events[FeeRecipientAddressUpdated]
	recipient := func(i int) ethcommon.Address {
		var address ethcommon.Address
		address[0] = 0xfe
		binary.BigEndian.PutUint32(address[16:], uint32(i))
		return address
	}

	for name, openDB := range feeRecipientBlockDBs(t) {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			ops, err := createOperators(1, 0)
			require.NoError(t, err)
			db := openDB()
			defer func() { require.NoError(t, db.Close()) }()
			eh, _, err := setupEventHandlerWithDB(t, ctx, zap.NewNop(), networkconfig.TestNetwork, ops[0], false, db)
			require.NoError(t, err)

			block := executionclient.BlockLogs{BlockNumber: 100, Timestamp: 1_000}
			for i := range events {
				data, err := abiEvent.Inputs.NonIndexed().Pack(recipient(i))
				require.NoError(t, err)
				block.Logs = append(block.Logs, ethtypes.Log{
					BlockNumber: block.BlockNumber,
					Index:       uint(i),
					Topics:      []ethcommon.Hash{abiEvent.ID, ethcommon.BytesToHash(owner.Bytes())},
					Data:        data,
				})
			}
			require.NoError(t, processFeeRecipientBlock(ctx, eh, block))

			lastProcessed, found, err := eh.nodeStorage.GetLastProcessedBlock(nil)
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, block.BlockNumber, lastProcessed.Uint64())

			// The value before the block and the block's last change.
			count, err := db.CountPrefix([]byte("operator/recipients-history/"))
			require.NoError(t, err)
			require.EqualValues(t, 2, count)

			_, err = eh.nodeStorage.GetFeeRecipientAt(owner, block.Timestamp)
			require.ErrorIs(t, err, registrystorage.ErrFeeRecipientEventsNotCovered)
			eh.nodeStorage.SetFeeRecipientEventCoverage(block.Timestamp + 1)
			got, err := eh.nodeStorage.GetFeeRecipientAt(owner, block.Timestamp)
			require.NoError(t, err)
			require.Equal(t, recipient(events-1).Bytes(), got[:])
			got, err = eh.nodeStorage.GetFeeRecipientAt(owner, block.Timestamp-1)
			require.NoError(t, err)
			require.Equal(t, owner.Bytes(), got[:])
		})
	}
}
