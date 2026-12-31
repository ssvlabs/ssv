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
	"github.com/ssvlabs/ssv/eth/localevents"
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
	_, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
	return err
}

// The events of an execution block are applied in one database transaction. An owner's
// FeeRecipientAddressUpdated events in one block are written once, when the block is done, so a block with
// thousands of them is applied on either storage engine, and only its last change is kept.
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

// The storage operations of a block depend on the number of owners whose fee recipient it changes, not on the
// number of its events or on the length of the owners' histories.
func TestHandleBlockEventsStream_FeeRecipientStorageOperationsPerBlock(t *testing.T) {
	owners := []ethcommon.Address{
		ethcommon.HexToAddress("0x1111111111111111111111111111111111111111"),
		ethcommon.HexToAddress("0x2222222222222222222222222222222222222222"),
		ethcommon.HexToAddress("0x3333333333333333333333333333333333333333"),
	}
	contractABI, err := contract.ContractMetaData.GetAbi()
	require.NoError(t, err)
	abiEvent := contractABI.Events[FeeRecipientAddressUpdated]

	ctx := t.Context()
	ops, err := createOperators(1, 0)
	require.NoError(t, err)
	inMemory, err := kv.NewInMemory(zap.NewNop(), basedb.Options{})
	require.NoError(t, err)
	defer func() { require.NoError(t, inMemory.Close()) }()
	db := &countingDB{Database: inMemory}
	eh, _, err := setupEventHandlerWithDB(t, ctx, zap.NewNop(), networkconfig.TestNetwork, ops[0], false, db)
	require.NoError(t, err)

	// process applies a block where each owner changes its fee recipient events times, and returns the storage
	// operations the block took.
	process := func(number uint64, events int) int {
		block := executionclient.BlockLogs{BlockNumber: number, Timestamp: 1_000 + 12*number}
		for i := range events {
			for _, owner := range owners {
				var recipient ethcommon.Address
				recipient[0] = 0xfe
				binary.BigEndian.PutUint64(recipient[8:], number)
				binary.BigEndian.PutUint32(recipient[16:], uint32(i))
				data, err := abiEvent.Inputs.NonIndexed().Pack(recipient)
				require.NoError(t, err)
				block.Logs = append(block.Logs, ethtypes.Log{
					BlockNumber: number,
					Index:       uint(len(block.Logs)),
					Topics:      []ethcommon.Hash{abiEvent.ID, ethcommon.BytesToHash(owner.Bytes())},
					Data:        data,
				})
			}
		}
		db.ops = 0
		require.NoError(t, processFeeRecipientBlock(ctx, eh, block))
		return db.ops
	}

	// The block's own operations (the last processed block read, and it and the history mark written), and per
	// owner: its record read when the first change is saved, then read and written when the block is done, with
	// at most two history entries written and two deleted.
	bound := 3 + 7*len(owners)
	require.LessOrEqual(t, process(10, 1), bound)
	require.LessOrEqual(t, process(11, 2_000), bound)
	// A change every block for two hours, so that the history keeps leaving the retention window.
	for n := uint64(12); n < 612; n++ {
		require.LessOrEqual(t, process(n, 2), bound, "block %d", n)
	}
	// A change long after: every older entry is out of the window.
	require.LessOrEqual(t, process(100_000, 1), bound)
}

// countingDB counts the storage operations made through it and its transactions.
type countingDB struct {
	basedb.Database
	ops int
}

func (d *countingDB) Begin() basedb.Txn { return &countingTxn{Txn: d.Database.Begin(), db: d} }

func (d *countingDB) Using(rw basedb.ReadWriter) basedb.ReadWriter {
	if rw == nil {
		return &countingTxn{Txn: nil, rw: d.Database, db: d}
	}
	return rw
}

func (d *countingDB) UsingReader(r basedb.Reader) basedb.Reader {
	if r == nil {
		return &countingTxn{rw: d.Database, db: d}
	}
	return r
}

type countingTxn struct {
	basedb.Txn
	rw basedb.ReadWriter // set instead of Txn outside a transaction
	db *countingDB
}

func (c *countingTxn) target() basedb.ReadWriter {
	if c.rw != nil {
		return c.rw
	}
	return c.Txn
}

func (c *countingTxn) Get(prefix, key []byte) (basedb.Obj, bool, error) {
	c.db.ops++
	return c.target().Get(prefix, key)
}

func (c *countingTxn) Set(prefix, key, value []byte) error {
	c.db.ops++
	return c.target().Set(prefix, key, value)
}

func (c *countingTxn) Delete(prefix, key []byte) error {
	c.db.ops++
	return c.target().Delete(prefix, key)
}

func (c *countingTxn) GetMany(prefix []byte, keys [][]byte, iterator func(basedb.Obj) error) error {
	c.db.ops++
	return c.target().GetMany(prefix, keys, iterator)
}

func (c *countingTxn) GetAll(prefix []byte, handler func(int, basedb.Obj) error) error {
	c.db.ops++
	return c.target().GetAll(prefix, handler)
}

func (c *countingTxn) SetMany(prefix []byte, n int, next func(int) (basedb.Obj, error)) error {
	c.db.ops++
	return c.target().SetMany(prefix, n, next)
}

// Local events are applied in one transaction too: their fee recipient changes are written before it commits.
func TestHandleLocalEvents_FeeRecipientUpdatesAreWritten(t *testing.T) {
	owner := ethcommon.HexToAddress("0x1111111111111111111111111111111111111111")
	recipient := ethcommon.HexToAddress("0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	ctx := t.Context()
	ops, err := createOperators(1, 0)
	require.NoError(t, err)
	db, err := kv.NewInMemory(zap.NewNop(), basedb.Options{})
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	eh, _, err := setupEventHandlerWithDB(t, ctx, zap.NewNop(), networkconfig.TestNetwork, ops[0], false, db)
	require.NoError(t, err)

	require.NoError(t, eh.HandleLocalEvents(ctx, []localevents.Event{{
		Name: FeeRecipientAddressUpdated,
		Data: contract.ContractFeeRecipientAddressUpdated{Owner: owner, RecipientAddress: recipient},
	}}))

	reopened, err := registrystorage.NewRecipientsStorage(zap.NewNop(), db, []byte("operator/"))
	require.NoError(t, err)
	got, err := reopened.GetFeeRecipient(owner)
	require.NoError(t, err)
	require.Equal(t, recipient.Bytes(), got[:])
}
