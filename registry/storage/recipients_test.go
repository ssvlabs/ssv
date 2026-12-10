package storage_test

import (
	"encoding/json"
	"fmt"
	"math/big"
	"testing"

	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/observability/log"
	"github.com/ssvlabs/ssv/registry/storage"
	kv "github.com/ssvlabs/ssv/storage/badger"
	"github.com/ssvlabs/ssv/storage/basedb"
)

func TestStorage_DropRecipients(t *testing.T) {
	logger := log.TestLogger(t)
	storageCollection, done := newRecipientStorageForTest(logger)
	require.NotNil(t, storageCollection)
	defer done()

	owner := common.BytesToAddress([]byte("0x3"))
	var feeRecipient bellatrix.ExecutionAddress
	copy(feeRecipient[:], "0x3")

	// First bump nonce to create recipient with nonce
	err := storageCollection.BumpNonce(nil, owner)
	require.NoError(t, err)

	// Update fee recipient
	rd, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient, storage.EventBlock{})
	require.NoError(t, err)
	require.NotNil(t, rd)
	require.NotNil(t, rd.Nonce)
	require.Equal(t, storage.Nonce(0), *rd.Nonce)

	// Try to save same fee recipient again - should return nil
	rdDup, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient, storage.EventBlock{})
	require.NoError(t, err)
	require.Nil(t, rdDup)

	// Verify fee recipient is saved
	recipient, err := storageCollection.GetFeeRecipient(owner)
	require.NoError(t, err)
	require.Equal(t, feeRecipient, recipient)

	err = storageCollection.DropRecipients()
	require.NoError(t, err)

	_, err = storageCollection.GetFeeRecipient(owner)
	require.Error(t, err)
}

func TestStorage_SaveAndGetRecipientData(t *testing.T) {
	logger := log.TestLogger(t)
	storageCollection, done := newRecipientStorageForTest(logger)
	require.NotNil(t, storageCollection)
	defer done()

	t.Run("get non-existing recipient", func(t *testing.T) {
		owner := common.BytesToAddress([]byte("0x1"))
		_, err := storageCollection.GetFeeRecipient(owner)
		require.Error(t, err)
	})

	t.Run("create and get recipient", func(t *testing.T) {
		owner := common.BytesToAddress([]byte("0x1"))
		var feeRecipient bellatrix.ExecutionAddress
		copy(feeRecipient[:], "0x2")

		rd, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient, storage.EventBlock{})
		require.NoError(t, err)
		require.NotNil(t, rd)
		require.Equal(t, owner, rd.Owner)
		require.Equal(t, feeRecipient, rd.FeeRecipient)

		// Get from in-memory map
		recipientFromMap, err := storageCollection.GetFeeRecipient(owner)
		require.NoError(t, err)
		require.Equal(t, feeRecipient, recipientFromMap)
	})

	t.Run("create existing recipient with same fee", func(t *testing.T) {
		owner := common.BytesToAddress([]byte("0x2"))
		var feeRecipient bellatrix.ExecutionAddress
		copy(feeRecipient[:], "0x2")

		rd, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient, storage.EventBlock{})
		require.NoError(t, err)
		require.NotNil(t, rd)

		// Save again with same fee recipient - should return nil
		rdDup, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient, storage.EventBlock{})
		require.NoError(t, err)
		require.Nil(t, rdDup)

		// Verify it still exists
		recipient, err := storageCollection.GetFeeRecipient(owner)
		require.NoError(t, err)
		require.Equal(t, feeRecipient, recipient)
	})

	t.Run("update fee recipient preserves nonce", func(t *testing.T) {
		owner := common.BytesToAddress([]byte("0x3"))
		var feeRecipient1 bellatrix.ExecutionAddress
		copy(feeRecipient1[:], "0x3")
		var feeRecipient2 bellatrix.ExecutionAddress
		copy(feeRecipient2[:], "0x4")

		// First create with nonce by bumping
		err := storageCollection.BumpNonce(nil, owner)
		require.NoError(t, err)

		// Set initial fee recipient
		rd, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient1, storage.EventBlock{})
		require.NoError(t, err)
		require.NotNil(t, rd)
		require.NotNil(t, rd.Nonce)
		require.Equal(t, storage.Nonce(0), *rd.Nonce)

		// Update fee recipient
		rdNew, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient2, storage.EventBlock{})
		require.NoError(t, err)
		require.NotNil(t, rdNew)
		require.NotNil(t, rdNew.Nonce)
		require.Equal(t, storage.Nonce(0), *rdNew.Nonce, "nonce should be preserved")

		// Verify in-memory map is updated
		recipient, err := storageCollection.GetFeeRecipient(owner)
		require.NoError(t, err)
		require.Equal(t, feeRecipient2, recipient)
	})

	t.Run("update existing recipient", func(t *testing.T) {
		owner := common.BytesToAddress([]byte("0x4"))
		var feeRecipient1 bellatrix.ExecutionAddress
		copy(feeRecipient1[:], "0x2")
		var feeRecipient2 bellatrix.ExecutionAddress
		copy(feeRecipient2[:], "0x3")

		rd, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient1, storage.EventBlock{})
		require.NoError(t, err)
		require.NotNil(t, rd)
		require.Nil(t, rd.Nonce)

		rdNew, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient2, storage.EventBlock{})
		require.NoError(t, err)
		require.NotNil(t, rdNew)
		require.Nil(t, rdNew.Nonce)
		require.Equal(t, feeRecipient2, rdNew.FeeRecipient)

		recipient, err := storageCollection.GetFeeRecipient(owner)
		require.NoError(t, err)
		require.Equal(t, feeRecipient2, recipient)
	})

	t.Run("delete recipient", func(t *testing.T) {
		owner := common.BytesToAddress([]byte("0x5"))
		var feeRecipient bellatrix.ExecutionAddress
		copy(feeRecipient[:], "0x2")

		rd, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient, storage.EventBlock{})
		require.NoError(t, err)
		require.NotNil(t, rd)

		err = storageCollection.DeleteRecipientData(nil, owner)
		require.NoError(t, err)

		_, err = storageCollection.GetFeeRecipient(owner)
		require.Error(t, err)
	})

	t.Run("create and get many recipients", func(t *testing.T) {
		var owners []common.Address
		var expectedRecipients []bellatrix.ExecutionAddress

		for i := 0; i < 10; i++ {
			owner := common.BytesToAddress(fmt.Appendf(nil, "owner%d", i))
			var feeRecipient bellatrix.ExecutionAddress
			copy(feeRecipient[:], fmt.Sprintf("fee%d", i))

			owners = append(owners, owner)
			expectedRecipients = append(expectedRecipients, feeRecipient)

			_, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient, storage.EventBlock{})
			require.NoError(t, err)
		}

		// Verify all recipients are saved correctly
		for i, owner := range owners {
			recipient, err := storageCollection.GetFeeRecipient(owner)
			require.NoError(t, err)
			require.Equal(t, expectedRecipients[i], recipient)
		}
	})

	t.Run("create recipient does not initialize nonce", func(t *testing.T) {
		owner := common.BytesToAddress([]byte("0x11111"))
		feeRecipient := bellatrix.ExecutionAddress(owner)

		rd, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient, storage.EventBlock{})
		require.NoError(t, err)
		require.NotNil(t, rd)
		require.Equal(t, owner, rd.Owner)
		require.Equal(t, feeRecipient, rd.FeeRecipient)
		require.Nil(t, rd.Nonce)
	})
}

func TestStorage_NonceManagement(t *testing.T) {
	logger := log.TestLogger(t)
	storageCollection, done := newRecipientStorageForTest(logger)
	require.NotNil(t, storageCollection)
	defer done()

	t.Run("bump nonce before fee recipient created", func(t *testing.T) {
		owner := common.BytesToAddress([]byte("0x11112"))
		expectedFeeRecipient := bellatrix.ExecutionAddress(owner)

		// Verify doesn't exist
		_, err := storageCollection.GetFeeRecipient(owner)
		require.Error(t, err)

		// Bump nonce - creates recipient with owner as default fee recipient
		err = storageCollection.BumpNonce(nil, owner)
		require.NoError(t, err)

		// Verify created with owner as fee recipient
		feeRecipient, err := storageCollection.GetFeeRecipient(owner)
		require.NoError(t, err)
		require.Equal(t, expectedFeeRecipient, feeRecipient)

		// Verify nonce is 0
		nonce, err := storageCollection.GetNextNonce(nil, owner)
		require.NoError(t, err)
		require.Equal(t, storage.Nonce(1), nonce)
	})

	t.Run("bump nonce after fee recipient created", func(t *testing.T) {
		owner := common.BytesToAddress([]byte("0x11113"))
		var feeRecipient bellatrix.ExecutionAddress
		copy(feeRecipient[:], "custom_fee")

		rd, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient, storage.EventBlock{})
		require.NoError(t, err)
		require.NotNil(t, rd)
		require.Nil(t, rd.Nonce)

		err = storageCollection.BumpNonce(nil, owner)
		require.NoError(t, err)

		// Verify fee recipient unchanged
		recipient, err := storageCollection.GetFeeRecipient(owner)
		require.NoError(t, err)
		require.Equal(t, feeRecipient, recipient)

		// Verify nonce is now 0
		nonce, err := storageCollection.GetNextNonce(nil, owner)
		require.NoError(t, err)
		require.Equal(t, storage.Nonce(1), nonce)
	})

	t.Run("bump non-zero nonce", func(t *testing.T) {
		owner := common.BytesToAddress([]byte("0x11114"))

		// Bump twice
		err := storageCollection.BumpNonce(nil, owner)
		require.NoError(t, err)

		err = storageCollection.BumpNonce(nil, owner)
		require.NoError(t, err)

		nonce, err := storageCollection.GetNextNonce(nil, owner)
		require.NoError(t, err)
		require.Equal(t, storage.Nonce(2), nonce)
	})

	t.Run("get next nonce before fee recipient created", func(t *testing.T) {
		owner := common.BytesToAddress([]byte("0x11115"))

		nonce, err := storageCollection.GetNextNonce(nil, owner)
		require.NoError(t, err)
		require.Equal(t, storage.Nonce(0), nonce)

		// Should not create recipient
		_, err = storageCollection.GetFeeRecipient(owner)
		require.Error(t, err)
	})

	t.Run("get next nonce after fee recipient created", func(t *testing.T) {
		owner := common.BytesToAddress([]byte("0x11116"))
		feeRecipient := bellatrix.ExecutionAddress(owner)

		rd, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient, storage.EventBlock{})
		require.NoError(t, err)
		require.NotNil(t, rd)

		nonce, err := storageCollection.GetNextNonce(nil, owner)
		require.NoError(t, err)
		require.Equal(t, storage.Nonce(0), nonce)
	})

	t.Run("get next nonce progression", func(t *testing.T) {
		owner := common.BytesToAddress([]byte("0x11117"))
		feeRecipient := bellatrix.ExecutionAddress(owner)

		rd, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient, storage.EventBlock{})
		require.NoError(t, err)
		require.NotNil(t, rd)

		// Initially should be 0
		nonce, err := storageCollection.GetNextNonce(nil, owner)
		require.NoError(t, err)
		require.Equal(t, storage.Nonce(0), nonce)

		// After bump should be 1
		err = storageCollection.BumpNonce(nil, owner)
		require.NoError(t, err)

		nonce, err = storageCollection.GetNextNonce(nil, owner)
		require.NoError(t, err)
		require.Equal(t, storage.Nonce(1), nonce)
	})
}

func TestStorage_Persistence(t *testing.T) {
	logger := log.TestLogger(t)
	db, err := kv.NewInMemory(logger, basedb.Options{})
	require.NoError(t, err)
	defer db.Close()

	owner1 := common.BytesToAddress([]byte("owner1"))
	owner2 := common.BytesToAddress([]byte("owner2"))
	var feeRecipient1, feeRecipient2, newFeeRecipient bellatrix.ExecutionAddress
	copy(feeRecipient1[:], "fee1")
	copy(feeRecipient2[:], "fee2")
	copy(newFeeRecipient[:], "newfee")

	// Create first instance and save data
	{
		storage1, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
		require.NoError(t, err)

		_, err = storage1.SaveRecipientData(nil, owner1, feeRecipient1, storage.EventBlock{})
		require.NoError(t, err)
		_, err = storage1.SaveRecipientData(nil, owner2, feeRecipient2, storage.EventBlock{})
		require.NoError(t, err)

		// Bump nonce for owner1
		err = storage1.BumpNonce(nil, owner1)
		require.NoError(t, err)
		err = storage1.BumpNonce(nil, owner1)
		require.NoError(t, err)
	}

	// Create second instance - should load from DB
	{
		storage2, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
		require.NoError(t, err)

		// Check that in-memory map was loaded correctly
		recipient1, err := storage2.GetFeeRecipient(owner1)
		require.NoError(t, err)
		require.Equal(t, feeRecipient1, recipient1)

		recipient2, err := storage2.GetFeeRecipient(owner2)
		require.NoError(t, err)
		require.Equal(t, feeRecipient2, recipient2)

		// Check nonce was preserved
		nonce, err := storage2.GetNextNonce(nil, owner1)
		require.NoError(t, err)
		require.Equal(t, storage.Nonce(2), nonce)

		// Update fee recipient and verify in-memory map
		_, err = storage2.SaveRecipientData(nil, owner1, newFeeRecipient, storage.EventBlock{})
		require.NoError(t, err)

		recipient1New, err := storage2.GetFeeRecipient(owner1)
		require.NoError(t, err)
		require.Equal(t, newFeeRecipient, recipient1New)
	}

	// Create third instance to verify update was persisted
	{
		storage3, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
		require.NoError(t, err)

		recipient1, err := storage3.GetFeeRecipient(owner1)
		require.NoError(t, err)
		require.Equal(t, newFeeRecipient, recipient1, "should have updated fee recipient")
	}
}

func TestGetFeeRecipient(t *testing.T) {
	logger := log.TestLogger(t)
	storageCollection, done := newRecipientStorageForTest(logger)
	require.NotNil(t, storageCollection)
	defer done()

	t.Run("get non-existing fee recipient", func(t *testing.T) {
		owner := common.BytesToAddress([]byte("0x1"))
		_, err := storageCollection.GetFeeRecipient(owner)
		require.Error(t, err)
	})

	t.Run("save and get fee recipient", func(t *testing.T) {
		owner := common.BytesToAddress([]byte("0x2"))
		var feeRecipient bellatrix.ExecutionAddress
		copy(feeRecipient[:], []byte("0xFEE"))

		// Save fee recipient
		rd, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient, storage.EventBlock{})
		require.NoError(t, err)
		require.NotNil(t, rd)
		require.Equal(t, owner, rd.Owner)
		require.Equal(t, feeRecipient, rd.FeeRecipient)

		// Get fee recipient from in-memory map
		recipient, err := storageCollection.GetFeeRecipient(owner)
		require.NoError(t, err)
		require.Equal(t, feeRecipient, recipient)
	})

	t.Run("update fee recipient", func(t *testing.T) {
		owner := common.BytesToAddress([]byte("0x3"))
		var feeRecipient1 bellatrix.ExecutionAddress
		copy(feeRecipient1[:], []byte("0xFEE1"))
		var feeRecipient2 bellatrix.ExecutionAddress
		copy(feeRecipient2[:], []byte("0xFEE2"))

		// Save initial fee recipient
		rd, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient1, storage.EventBlock{})
		require.NoError(t, err)
		require.NotNil(t, rd)

		// Update fee recipient
		rd, err = storageCollection.SaveRecipientData(nil, owner, feeRecipient2, storage.EventBlock{})
		require.NoError(t, err)
		require.NotNil(t, rd)
		require.Equal(t, feeRecipient2, rd.FeeRecipient)

		// Verify in-memory map is updated
		recipient, err := storageCollection.GetFeeRecipient(owner)
		require.NoError(t, err)
		require.Equal(t, feeRecipient2, recipient)
	})

	t.Run("delete removes from in-memory map", func(t *testing.T) {
		owner := common.BytesToAddress([]byte("0x4"))
		var feeRecipient bellatrix.ExecutionAddress
		copy(feeRecipient[:], []byte("0xFEE"))

		// Save fee recipient
		_, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient, storage.EventBlock{})
		require.NoError(t, err)

		// Verify it exists
		_, err = storageCollection.GetFeeRecipient(owner)
		require.NoError(t, err)

		// Delete
		err = storageCollection.DeleteRecipientData(nil, owner)
		require.NoError(t, err)

		// Verify it's removed from in-memory map
		_, err = storageCollection.GetFeeRecipient(owner)
		require.Error(t, err)
	})

	t.Run("drop clears in-memory map", func(t *testing.T) {
		// Add multiple recipients
		for i := 0; i < 5; i++ {
			owner := common.BytesToAddress(fmt.Appendf(nil, "drop%d", i))
			var feeRecipient bellatrix.ExecutionAddress
			copy(feeRecipient[:], fmt.Sprintf("fee%d", i))

			_, err := storageCollection.SaveRecipientData(nil, owner, feeRecipient, storage.EventBlock{})
			require.NoError(t, err)
		}

		// Verify they exist
		for i := 0; i < 5; i++ {
			owner := common.BytesToAddress(fmt.Appendf(nil, "drop%d", i))
			_, err := storageCollection.GetFeeRecipient(owner)
			require.NoError(t, err)
		}

		// Drop all
		err := storageCollection.DropRecipients()
		require.NoError(t, err)

		// Verify all are gone
		for i := 0; i < 5; i++ {
			owner := common.BytesToAddress(fmt.Appendf(nil, "drop%d", i))
			_, err := storageCollection.GetFeeRecipient(owner)
			require.Error(t, err)
		}
	})
}

func newRecipientStorageForTest(logger *zap.Logger) (storage.Recipients, func()) {
	db, err := kv.NewInMemory(logger, basedb.Options{})
	if err != nil {
		return nil, func() {}
	}

	s, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
	if err != nil {
		db.Close()
		return nil, func() { db.Close() }
	}
	return s, func() {
		db.Close()
	}
}

// GetFeeRecipientAt answers with the fee recipient the owner had set by the cutoff, and only once the contract
// events are processed past it (SIP-94 §5).
func TestStorage_GetFeeRecipientAt(t *testing.T) {
	logger := log.TestLogger(t)
	owner := common.HexToAddress("0x1111111111111111111111111111111111111111")
	ownerDefault := bellatrix.ExecutionAddress(owner)
	recipientA := bellatrix.ExecutionAddress{0xa}
	recipientB := bellatrix.ExecutionAddress{0xb}

	t.Run("refuses until the events are processed past the cutoff", func(t *testing.T) {
		s, done := newRecipientStorageForTest(logger)
		defer done()

		_, err := s.GetFeeRecipientAt(owner, 100)
		require.ErrorIs(t, err, storage.ErrFeeRecipientEventsNotCovered)

		// Coverage has to be strictly past the cutoff (SIP-94 §5).
		s.SetFeeRecipientEventCoverage(100)
		_, err = s.GetFeeRecipientAt(owner, 100)
		require.ErrorIs(t, err, storage.ErrFeeRecipientEventsNotCovered)

		s.SetFeeRecipientEventCoverage(101)
		_, err = s.GetFeeRecipientAt(owner, 100)
		require.NoError(t, err)
	})

	t.Run("coverage never moves backwards", func(t *testing.T) {
		s, done := newRecipientStorageForTest(logger)
		defer done()

		s.SetFeeRecipientEventCoverage(500)
		s.SetFeeRecipientEventCoverage(400)
		require.Equal(t, uint64(500), s.FeeRecipientEventCoverage())
	})

	t.Run("owner without an event gets its own address", func(t *testing.T) {
		s, done := newRecipientStorageForTest(logger)
		defer done()
		s.SetFeeRecipientEventCoverage(1_000)

		got, err := s.GetFeeRecipientAt(owner, 100)
		require.NoError(t, err)
		require.Equal(t, ownerDefault, got)

		// A validator registration creates the record with the default.
		require.NoError(t, s.BumpNonce(nil, owner))
		got, err = s.GetFeeRecipientAt(owner, 100)
		require.NoError(t, err)
		require.Equal(t, ownerDefault, got)
	})

	t.Run("reads the last change at or before the cutoff", func(t *testing.T) {
		db, err := kv.NewInMemory(logger, basedb.Options{})
		require.NoError(t, err)
		defer db.Close()
		s, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
		require.NoError(t, err)
		s.SetFeeRecipientEventCoverage(1_000)

		require.NoError(t, s.BumpNonce(nil, owner))
		_, err = s.SaveRecipientData(nil, owner, recipientA, storage.EventBlock{Number: 10, Timestamp: 100})
		require.NoError(t, err)
		_, err = s.SaveRecipientData(nil, owner, recipientB, storage.EventBlock{Number: 20, Timestamp: 200})
		require.NoError(t, err)

		check := func(t *testing.T, s storage.Recipients) {
			t.Helper()
			for cutoff, want := range map[uint64]bellatrix.ExecutionAddress{
				99:  ownerDefault,
				100: recipientA, // the cutoff block is included
				199: recipientA,
				200: recipientB,
				999: recipientB,
			} {
				got, err := s.GetFeeRecipientAt(owner, cutoff)
				require.NoError(t, err)
				require.Equal(t, want, got, "cutoff %d", cutoff)
			}
			current, err := s.GetFeeRecipient(owner)
			require.NoError(t, err)
			require.Equal(t, recipientB, current)
		}
		check(t, s)

		// The history survives a restart.
		reloaded, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
		require.NoError(t, err)
		reloaded.SetFeeRecipientEventCoverage(1_000)
		check(t, reloaded)

		// The nonce is kept through the changes.
		nonce, err := reloaded.GetNextNonce(nil, owner)
		require.NoError(t, err)
		require.Equal(t, storage.Nonce(1), nonce)
	})

	t.Run("an event before any validator starts from the owner's address", func(t *testing.T) {
		s, done := newRecipientStorageForTest(logger)
		defer done()
		s.SetFeeRecipientEventCoverage(1_000)

		_, err := s.SaveRecipientData(nil, owner, recipientA, storage.EventBlock{Number: 10, Timestamp: 100})
		require.NoError(t, err)

		got, err := s.GetFeeRecipientAt(owner, 99)
		require.NoError(t, err)
		require.Equal(t, ownerDefault, got)
		got, err = s.GetFeeRecipientAt(owner, 100)
		require.NoError(t, err)
		require.Equal(t, recipientA, got)
	})

	t.Run("a record written before the history holds at every cutoff", func(t *testing.T) {
		db, err := kv.NewInMemory(logger, basedb.Options{})
		require.NoError(t, err)
		defer db.Close()

		// What an earlier version stored: the current value only.
		legacy, err := json.Marshal(map[string]any{
			"ownerAddress":        owner,
			"feeRecipientAddress": [20]byte(recipientA),
			"nonce":               3,
		})
		require.NoError(t, err)
		require.NoError(t, db.Set([]byte("test"), append([]byte("recipients/"), owner.Bytes()...), legacy))

		s, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
		require.NoError(t, err)
		s.SetFeeRecipientEventCoverage(1_000)

		got, err := s.GetFeeRecipientAt(owner, 1)
		require.NoError(t, err)
		require.Equal(t, recipientA, got)

		// Its first change keeps the earlier value for the cutoffs before it.
		_, err = s.SaveRecipientData(nil, owner, recipientB, storage.EventBlock{Number: 20, Timestamp: 200})
		require.NoError(t, err)
		got, err = s.GetFeeRecipientAt(owner, 199)
		require.NoError(t, err)
		require.Equal(t, recipientA, got)
		got, err = s.GetFeeRecipientAt(owner, 200)
		require.NoError(t, err)
		require.Equal(t, recipientB, got)

		nonce, err := s.GetNextNonce(nil, owner)
		require.NoError(t, err)
		require.Equal(t, storage.Nonce(4), nonce)
	})

	t.Run("setting the same value records no change", func(t *testing.T) {
		s, done := newRecipientStorageForTest(logger)
		defer done()
		s.SetFeeRecipientEventCoverage(1_000)

		rd, err := s.SaveRecipientData(nil, owner, recipientA, storage.EventBlock{Number: 10, Timestamp: 100})
		require.NoError(t, err)
		require.NotNil(t, rd)
		rd, err = s.SaveRecipientData(nil, owner, recipientA, storage.EventBlock{Number: 20, Timestamp: 200})
		require.NoError(t, err)
		require.Nil(t, rd)
	})

	t.Run("changes older than the retention fold into the entry before the window", func(t *testing.T) {
		db, err := kv.NewInMemory(logger, basedb.Options{})
		require.NoError(t, err)
		defer db.Close()
		s, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
		require.NoError(t, err)

		const day = 24 * 60 * 60
		start := uint64(1_700_000_000)
		recipientC := bellatrix.ExecutionAddress{0xc}
		_, err = s.SaveRecipientData(nil, owner, recipientA, storage.EventBlock{Number: 10, Timestamp: start})
		require.NoError(t, err)
		_, err = s.SaveRecipientData(nil, owner, recipientB, storage.EventBlock{Number: 20, Timestamp: start + 3600})
		require.NoError(t, err)
		// The owner's address (the value before the first change) and A are older than the retention.
		requireHistoryKeys(t, db, 2)
		_, err = s.SaveRecipientData(nil, owner, recipientC, storage.EventBlock{Number: 30, Timestamp: start + 2*day})
		require.NoError(t, err)

		// Only the value in effect when the window opens (B) and the changes inside it (C) are left.
		requireHistoryKeys(t, db, 2)

		check := func(s storage.Recipients) {
			s.SetFeeRecipientEventCoverage(start + 3*day)
			got, err := s.GetFeeRecipientAt(owner, start+2*day-1)
			require.NoError(t, err)
			require.Equal(t, recipientB, got)
			got, err = s.GetFeeRecipientAt(owner, start+2*day)
			require.NoError(t, err)
			require.Equal(t, recipientC, got)

			// A cutoff before the retained history can't be answered.
			_, err = s.GetFeeRecipientAt(owner, start)
			require.Error(t, err)
			require.NotErrorIs(t, err, storage.ErrFeeRecipientEventsNotCovered)
		}
		check(s)

		// The history is read back the same from the database.
		reloaded, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
		require.NoError(t, err)
		check(reloaded)
	})

	t.Run("changes in one block share an entry and the last one wins", func(t *testing.T) {
		db, err := kv.NewInMemory(logger, basedb.Options{})
		require.NoError(t, err)
		defer db.Close()
		s, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
		require.NoError(t, err)

		_, err = s.SaveRecipientData(nil, owner, recipientA, storage.EventBlock{Number: 10, Timestamp: 100})
		require.NoError(t, err)
		// One transaction for the block, as the event handler does.
		txn := db.Begin()
		for i := range 300 {
			recipient := bellatrix.ExecutionAddress{0xc, byte(i >> 8), byte(i)}
			_, err = s.SaveRecipientData(txn, owner, recipient, storage.EventBlock{Number: 20, Timestamp: 200})
			require.NoError(t, err)
		}
		_, err = s.SaveRecipientData(txn, owner, recipientB, storage.EventBlock{Number: 20, Timestamp: 200})
		require.NoError(t, err)
		require.NoError(t, s.FlushRecipientData(txn))
		require.NoError(t, txn.Commit())

		// The value before the first change, block 10 and block 20.
		requireHistoryKeys(t, db, 3)

		check := func(s storage.Recipients) {
			s.SetFeeRecipientEventCoverage(1_000)
			for cutoff, want := range map[uint64]bellatrix.ExecutionAddress{
				99: ownerDefault, 100: recipientA, 199: recipientA, 200: recipientB, 500: recipientB,
			} {
				got, err := s.GetFeeRecipientAt(owner, cutoff)
				require.NoError(t, err)
				require.Equal(t, want, got, "cutoff %d", cutoff)
			}
		}
		check(s)
		reloaded, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
		require.NoError(t, err)
		check(reloaded)
	})

	t.Run("deleting a recipient deletes its history", func(t *testing.T) {
		db, err := kv.NewInMemory(logger, basedb.Options{})
		require.NoError(t, err)
		defer db.Close()
		s, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
		require.NoError(t, err)

		_, err = s.SaveRecipientData(nil, owner, recipientA, storage.EventBlock{Number: 10, Timestamp: 100})
		require.NoError(t, err)
		_, err = s.SaveRecipientData(nil, owner, recipientB, storage.EventBlock{Number: 20, Timestamp: 200})
		require.NoError(t, err)
		requireHistoryKeys(t, db, 3)

		require.NoError(t, s.DeleteRecipientData(nil, owner))
		requireHistoryKeys(t, db, 0)

		_, err = s.SaveRecipientData(nil, owner, recipientA, storage.EventBlock{Number: 30, Timestamp: 300})
		require.NoError(t, err)
		require.NoError(t, s.DropRecipients())
		requireHistoryKeys(t, db, 0)
	})

	t.Run("dropping the recipients resets the coverage", func(t *testing.T) {
		s, done := newRecipientStorageForTest(logger)
		defer done()
		s.SetFeeRecipientEventCoverage(1_000)
		_, err := s.SaveRecipientData(nil, owner, recipientA, storage.EventBlock{Number: 10, Timestamp: 100})
		require.NoError(t, err)

		require.NoError(t, s.DropRecipients())
		require.Zero(t, s.FeeRecipientEventCoverage())
		s.SetFeeRecipientEventCoverage(1_000)
		got, err := s.GetFeeRecipientAt(owner, 500)
		require.NoError(t, err)
		require.Equal(t, ownerDefault, got)
	})
}

// A history that isn't kept through the last processed block is rebuilt from the changes of the last blocks
// processed: what an owner had before the first of them is unknown, so a cutoff there gets no answer, rather
// than the current value.
func TestStorage_RebuildFeeRecipientHistory(t *testing.T) {
	logger := log.TestLogger(t)
	changed := common.HexToAddress("0x1111111111111111111111111111111111111111")
	unchanged := common.HexToAddress("0x2222222222222222222222222222222222222222")
	recipientA := bellatrix.ExecutionAddress{0xa}
	recipientB := bellatrix.ExecutionAddress{0xb}
	recipientC := bellatrix.ExecutionAddress{0xc}

	db, err := kv.NewInMemory(logger, basedb.Options{})
	require.NoError(t, err)
	defer db.Close()

	// What an earlier version stored: the current values.
	for owner, current := range map[common.Address]bellatrix.ExecutionAddress{changed: recipientC, unchanged: recipientA} {
		setLegacyRecord(t, db, owner, current)
	}

	s, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
	require.NoError(t, err)
	s.SetFeeRecipientEventCoverage(1_000)
	_, found, err := s.FeeRecipientHistoryThrough(nil)
	require.NoError(t, err)
	require.False(t, found)

	// Without the rebuild the current value is read at every cutoff, also before the change that set it.
	got, err := s.GetFeeRecipientAt(changed, 100)
	require.NoError(t, err)
	require.Equal(t, recipientC, got)

	counting := &countingDB{Database: db}
	rebuilt, err := storage.NewRecipientsStorage(logger, counting, []byte("test"))
	require.NoError(t, err)
	rebuilt.SetFeeRecipientEventCoverage(1_000)
	counting.reset()
	require.NoError(t, rebuilt.RebuildFeeRecipientHistory([]storage.FeeRecipientUpdate{
		// Too old to have a timestamp, and so for any cutoff still in use: not recorded.
		{Owner: changed, FeeRecipient: recipientA, Block: storage.EventBlock{Number: 10}},
		{Owner: changed, FeeRecipient: recipientA, Block: storage.EventBlock{Number: 20, Timestamp: 200}},
		// Setting the same value again changes nothing.
		{Owner: changed, FeeRecipient: recipientA, Block: storage.EventBlock{Number: 25, Timestamp: 250}},
		// Two changes in one block: the last one is the block's.
		{Owner: changed, FeeRecipient: recipientB, Block: storage.EventBlock{Number: 30, Timestamp: 300}},
		{Owner: changed, FeeRecipient: recipientC, Block: storage.EventBlock{Number: 30, Timestamp: 300}},
	}, 40))
	through, found, err := rebuilt.FeeRecipientHistoryThrough(nil)
	require.NoError(t, err)
	require.True(t, found)
	require.EqualValues(t, 40, through)
	// The unknown value and the changes of blocks 20 and 30, then the mark.
	requireHistoryKeys(t, db, 3)
	require.Equal(t, 4, counting.writes, "one write per entry and the mark")

	check := func(t *testing.T, s storage.Recipients) {
		t.Helper()
		_, err := s.GetFeeRecipientAt(changed, 199)
		require.ErrorIs(t, err, storage.ErrFeeRecipientUnknown)
		for cutoff, want := range map[uint64]bellatrix.ExecutionAddress{200: recipientA, 299: recipientA, 300: recipientC, 999: recipientC} {
			atCutoff, err := s.GetFeeRecipientAt(changed, cutoff)
			require.NoError(t, err)
			require.Equal(t, want, atCutoff, "cutoff %d", cutoff)
		}
		// An owner without a change in those blocks had its current value at every cutoff still in use.
		ofUnchanged, err := s.GetFeeRecipientAt(unchanged, 100)
		require.NoError(t, err)
		require.Equal(t, recipientA, ofUnchanged)
	}
	check(t, rebuilt)

	// It survives a restart.
	reopened, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
	require.NoError(t, err)
	reopened.SetFeeRecipientEventCoverage(1_000)
	check(t, reopened)

	// Later changes are recorded after the rebuilt ones.
	_, err = reopened.SaveRecipientData(nil, changed, recipientB, storage.EventBlock{Number: 50, Timestamp: 500})
	require.NoError(t, err)
	got, err = reopened.GetFeeRecipientAt(changed, 500)
	require.NoError(t, err)
	require.Equal(t, recipientB, got)
	_, err = reopened.GetFeeRecipientAt(changed, 199)
	require.ErrorIs(t, err, storage.ErrFeeRecipientUnknown)

	t.Run("writes in bounded transactions, the mark last", func(t *testing.T) {
		db, err := kv.NewInMemory(logger, basedb.Options{})
		require.NoError(t, err)
		defer db.Close()
		counting := &countingDB{Database: db}
		s, err := storage.NewRecipientsStorage(logger, counting, []byte("test"))
		require.NoError(t, err)

		// 2,500 owners with a change each: 5,000 entries.
		updates := make([]storage.FeeRecipientUpdate, 0, 2_500)
		for i := range 2_500 {
			owner := common.BigToAddress(new(big.Int).SetInt64(int64(i + 1)))
			updates = append(updates, storage.FeeRecipientUpdate{Owner: owner, FeeRecipient: recipientA, Block: storage.EventBlock{Number: 10, Timestamp: 100}})
		}
		counting.reset()
		require.NoError(t, s.RebuildFeeRecipientHistory(updates, 10))
		requireHistoryKeys(t, db, 5_000)
		require.Equal(t, 5_001, counting.writes)
		require.Equal(t, []int{1_000, 1_000, 1_000, 1_000, 1_000}, counting.commits, "entries per transaction")
		require.Equal(t, "testrecipients-history-through", counting.lastWrite, "the mark is written last")
	})
}

// A version that keeps no history may process blocks after this one did: a rollback, then an upgrade again. It
// rewrites the owners' records but not their history, and leaves the history's mark behind. The rebuild drops
// that history, so a cutoff after the change it missed doesn't read the stale value.
func TestStorage_RebuildFeeRecipientHistory_afterAnOlderVersion(t *testing.T) {
	logger := log.TestLogger(t)
	owner := common.HexToAddress("0x1111111111111111111111111111111111111111")
	v2 := bellatrix.ExecutionAddress{0x2}
	v3 := bellatrix.ExecutionAddress{0x3}

	db, err := kv.NewInMemory(logger, basedb.Options{})
	require.NoError(t, err)
	defer db.Close()

	s, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
	require.NoError(t, err)
	_, err = s.SaveRecipientData(nil, owner, v2, storage.EventBlock{Number: 100, Timestamp: 1_000})
	require.NoError(t, err)
	require.NoError(t, s.SetFeeRecipientHistoryThrough(nil, 100))

	// The older version processes block 120, which sets V3, and writes only the record.
	setLegacyRecord(t, db, owner, v3)

	reopened, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
	require.NoError(t, err)
	reopened.SetFeeRecipientEventCoverage(10_000)
	through, found, err := reopened.FeeRecipientHistoryThrough(nil)
	require.NoError(t, err)
	require.True(t, found)
	require.EqualValues(t, 100, through, "behind the last processed block, 120")
	got, err := reopened.GetFeeRecipientAt(owner, 5_000)
	require.NoError(t, err)
	require.Equal(t, v2, got, "the stale history")

	t.Run("the change is in the rebuilt blocks", func(t *testing.T) {
		require.NoError(t, reopened.RebuildFeeRecipientHistory([]storage.FeeRecipientUpdate{
			{Owner: owner, FeeRecipient: v3, Block: storage.EventBlock{Number: 120, Timestamp: 1_240}},
		}, 120))
		got, err := reopened.GetFeeRecipientAt(owner, 5_000)
		require.NoError(t, err)
		require.Equal(t, v3, got)
		_, err = reopened.GetFeeRecipientAt(owner, 1_239)
		require.ErrorIs(t, err, storage.ErrFeeRecipientUnknown)
	})

	t.Run("no change in the rebuilt blocks", func(t *testing.T) {
		require.NoError(t, reopened.RebuildFeeRecipientHistory(nil, 120))
		requireHistoryKeys(t, db, 0)
		for _, s := range []storage.Recipients{reopened, mustOpenRecipients(t, db)} {
			s.SetFeeRecipientEventCoverage(10_000)
			got, err := s.GetFeeRecipientAt(owner, 5_000)
			require.NoError(t, err)
			require.Equal(t, v3, got)
		}
	})
}

// The storage operations of a block's fee recipient changes depend on the number of owners that changed, not
// on the number of events or on the length of the owners' histories.
func TestStorage_FeeRecipientWritesPerBlock(t *testing.T) {
	logger := log.TestLogger(t)
	owners := []common.Address{
		common.HexToAddress("0x1111111111111111111111111111111111111111"),
		common.HexToAddress("0x2222222222222222222222222222222222222222"),
		common.HexToAddress("0x3333333333333333333333333333333333333333"),
	}
	recipient := func(i int) bellatrix.ExecutionAddress {
		return bellatrix.ExecutionAddress{0xfe, byte(i >> 16), byte(i >> 8), byte(i)}
	}

	// block saves events changes for each owner in one block, as the event handler does, and returns the
	// storage operations it took.
	block := func(t *testing.T, s storage.Recipients, db *countingDB, number, timestamp uint64, events int) int {
		t.Helper()
		db.reset()
		txn := db.Begin()
		defer txn.Discard()
		for i := range events {
			for _, owner := range owners {
				_, err := s.SaveRecipientData(txn, owner, recipient(int(number)*100_000+i), storage.EventBlock{Number: number, Timestamp: timestamp})
				require.NoError(t, err)
			}
		}
		require.NoError(t, s.FlushRecipientData(txn))
		require.NoError(t, txn.Commit())
		return db.ops
	}

	newStorage := func(t *testing.T) (storage.Recipients, *countingDB) {
		db, err := kv.NewInMemory(logger, basedb.Options{})
		require.NoError(t, err)
		t.Cleanup(func() { db.Close() })
		counting := &countingDB{Database: db}
		s, err := storage.NewRecipientsStorage(logger, counting, []byte("test"))
		require.NoError(t, err)
		return s, counting
	}

	t.Run("one event or thousands", func(t *testing.T) {
		s, db := newStorage(t)
		one := block(t, s, db, 10, 1_000, 1)
		// Per owner: the record read, then at the flush the record read and written and two history entries
		// (the value before the first change, and the change).
		require.Equal(t, 5*len(owners), one)
		many := block(t, s, db, 11, 1_012, 2_000)
		require.LessOrEqual(t, many, one, "2,000 events per owner")
		requireHistoryKeys(t, db.Database, int64(3*len(owners)))
	})

	t.Run("a long history", func(t *testing.T) {
		s, db := newStorage(t)
		// A change every block for two hours: most of it leaves the retention window on the way.
		for n := range uint64(600) {
			ops := block(t, s, db, 10+n, 1_000+12*n, 3)
			require.LessOrEqual(t, ops, 7*len(owners), "block %d", 10+n)
		}
		// Then a change long after: everything before it is out of the window, but at most two entries go per
		// block.
		ops := block(t, s, db, 10_000, 1_000_000, 1)
		require.LessOrEqual(t, ops, 7*len(owners))
		require.Equal(t, 2*len(owners), db.deletes)
	})
}

// A change without a timestamp counts as made at the owner's last recorded change, so it takes that entry's
// place: the history of an owner synced from an execution client that omits the block timestamps doesn't grow.
func TestStorage_ChangesWithTheSameTimestampShareAnEntry(t *testing.T) {
	logger := log.TestLogger(t)
	owner := common.HexToAddress("0x1111111111111111111111111111111111111111")

	db, err := kv.NewInMemory(logger, basedb.Options{})
	require.NoError(t, err)
	defer db.Close()
	s, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
	require.NoError(t, err)

	for n := range 5 {
		_, err := s.SaveRecipientData(nil, owner, bellatrix.ExecutionAddress{0xa, byte(n)}, storage.EventBlock{Number: uint64(10 + n)})
		require.NoError(t, err)
	}
	requireHistoryKeys(t, db, 1)

	_, err = s.SaveRecipientData(nil, owner, bellatrix.ExecutionAddress{0xb}, storage.EventBlock{Number: 20, Timestamp: 200})
	require.NoError(t, err)
	_, err = s.SaveRecipientData(nil, owner, bellatrix.ExecutionAddress{0xc}, storage.EventBlock{Number: 21})
	require.NoError(t, err)
	requireHistoryKeys(t, db, 2)

	for _, s := range []storage.Recipients{s, mustOpenRecipients(t, db)} {
		s.SetFeeRecipientEventCoverage(1_000)
		got, err := s.GetFeeRecipientAt(owner, 199)
		require.NoError(t, err)
		require.Equal(t, bellatrix.ExecutionAddress{0xa, 4}, got)
		got, err = s.GetFeeRecipientAt(owner, 200)
		require.NoError(t, err)
		require.Equal(t, bellatrix.ExecutionAddress{0xc}, got)
	}
}

// Two changes in one block share an entry. A change past the retention later prunes the entries before the
// window, and the block's last change is still read back after a restart.
func TestStorage_SameBlockChangesSurvivePruning(t *testing.T) {
	logger := log.TestLogger(t)
	owner := common.HexToAddress("0x1111111111111111111111111111111111111111")
	recipientA := bellatrix.ExecutionAddress{0xa}
	recipientB := bellatrix.ExecutionAddress{0xb}
	recipientC := bellatrix.ExecutionAddress{0xc}

	db, err := kv.NewInMemory(logger, basedb.Options{})
	require.NoError(t, err)
	defer db.Close()
	s, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
	require.NoError(t, err)

	const start = 1_700_000_000
	txn := db.Begin()
	for _, recipient := range []bellatrix.ExecutionAddress{recipientA, recipientB} {
		_, err := s.SaveRecipientData(txn, owner, recipient, storage.EventBlock{Number: 10, Timestamp: start})
		require.NoError(t, err)
	}
	require.NoError(t, s.FlushRecipientData(txn))
	require.NoError(t, txn.Commit())

	_, err = s.SaveRecipientData(nil, owner, recipientC, storage.EventBlock{Number: 200, Timestamp: start + 1_900})
	require.NoError(t, err)

	for _, s := range []storage.Recipients{s, mustOpenRecipients(t, db)} {
		s.SetFeeRecipientEventCoverage(start + 10_000)
		got, err := s.GetFeeRecipientAt(owner, start+50)
		require.NoError(t, err)
		require.Equal(t, recipientB, got)
		got, err = s.GetFeeRecipientAt(owner, start+1_900)
		require.NoError(t, err)
		require.Equal(t, recipientC, got)
	}
}

// The oldest cutoff still in use is two epochs less the follow distance behind the newest change: the history
// keeps the value in effect then.
func TestStorage_RetentionCoversTheOldestCutoffInUse(t *testing.T) {
	logger := log.TestLogger(t)
	owner := common.HexToAddress("0x1111111111111111111111111111111111111111")
	recipientA := bellatrix.ExecutionAddress{0xa}
	recipientB := bellatrix.ExecutionAddress{0xb}
	recipientC := bellatrix.ExecutionAddress{0xc}

	db, err := kv.NewInMemory(logger, basedb.Options{})
	require.NoError(t, err)
	defer db.Close()
	s, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
	require.NoError(t, err)

	const (
		start         = 1_700_000_000
		newest        = start + 800
		oldestInUse   = newest - (2*32-8)*12 // 672 s
		changedBefore = oldestInUse - 28
		changedAfter  = oldestInUse + 22
	)
	for _, change := range []struct {
		recipient bellatrix.ExecutionAddress
		number    uint64
		timestamp uint64
	}{{recipientA, 10, changedBefore}, {recipientB, 20, changedAfter}, {recipientC, 30, newest}} {
		_, err := s.SaveRecipientData(nil, owner, change.recipient, storage.EventBlock{Number: change.number, Timestamp: change.timestamp})
		require.NoError(t, err)
	}

	for _, s := range []storage.Recipients{s, mustOpenRecipients(t, db)} {
		s.SetFeeRecipientEventCoverage(newest + 1)
		got, err := s.GetFeeRecipientAt(owner, oldestInUse)
		require.NoError(t, err)
		require.Equal(t, recipientA, got)
	}
}

// Within the block's transaction, a fee recipient saved before or after a validator registration ends up in the
// same record as the nonce, and is read at once.
func TestStorage_SaveRecipientDataWithNonceInOneTransaction(t *testing.T) {
	logger := log.TestLogger(t)
	recipient := bellatrix.ExecutionAddress{0xa}

	for name, saveFirst := range map[string]bool{"fee recipient first": true, "nonce first": false} {
		t.Run(name, func(t *testing.T) {
			owner := common.HexToAddress("0x1111111111111111111111111111111111111111")
			db, err := kv.NewInMemory(logger, basedb.Options{})
			require.NoError(t, err)
			defer db.Close()
			s, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
			require.NoError(t, err)

			txn := db.Begin()
			save := func() {
				_, err := s.SaveRecipientData(txn, owner, recipient, storage.EventBlock{Number: 10, Timestamp: 100})
				require.NoError(t, err)
				got, err := s.GetFeeRecipient(owner)
				require.NoError(t, err)
				require.Equal(t, recipient, got)
			}
			if saveFirst {
				save()
			}
			require.NoError(t, s.BumpNonce(txn, owner))
			if !saveFirst {
				save()
			}
			require.NoError(t, s.FlushRecipientData(txn))
			require.NoError(t, txn.Commit())

			for _, s := range []storage.Recipients{s, mustOpenRecipients(t, db)} {
				got, err := s.GetFeeRecipient(owner)
				require.NoError(t, err)
				require.Equal(t, recipient, got)
				nonce, err := s.GetNextNonce(nil, owner)
				require.NoError(t, err)
				require.Equal(t, storage.Nonce(1), nonce)
			}
		})
	}
}

// Changes saved in a transaction that was discarded aren't written with the next one.
func TestStorage_DiscardedChangesAreNotFlushed(t *testing.T) {
	logger := log.TestLogger(t)
	owner := common.HexToAddress("0x1111111111111111111111111111111111111111")
	other := common.HexToAddress("0x2222222222222222222222222222222222222222")

	db, err := kv.NewInMemory(logger, basedb.Options{})
	require.NoError(t, err)
	defer db.Close()
	s, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
	require.NoError(t, err)

	discarded := db.Begin()
	_, err = s.SaveRecipientData(discarded, owner, bellatrix.ExecutionAddress{0xa}, storage.EventBlock{Number: 10, Timestamp: 100})
	require.NoError(t, err)
	discarded.Discard()

	txn := db.Begin()
	_, err = s.SaveRecipientData(txn, other, bellatrix.ExecutionAddress{0xb}, storage.EventBlock{Number: 10, Timestamp: 100})
	require.NoError(t, err)
	require.NoError(t, s.FlushRecipientData(txn))
	require.NoError(t, txn.Commit())

	_, found, err := db.Get([]byte("test"), append([]byte("recipients/"), owner.Bytes()...))
	require.NoError(t, err)
	require.False(t, found)
	requireHistoryKeys(t, db, 2)
}

// A change is visible to the transaction's own readers as soon as it is saved, and reaches the history when
// the block is flushed. In between, a cutoff before the change must still get the value before it.
func TestStorage_GetFeeRecipientAt_changeOfTheBlockInFlight(t *testing.T) {
	logger := log.TestLogger(t)
	owner := common.HexToAddress("0x1111111111111111111111111111111111111111")
	before := bellatrix.ExecutionAddress{0xa}
	after := bellatrix.ExecutionAddress{0xb}

	tests := []struct {
		name  string
		setup func(t *testing.T, db basedb.Database, s storage.Recipients)
		want  bellatrix.ExecutionAddress
	}{
		{
			name: "owner that never set a fee recipient",
			setup: func(t *testing.T, _ basedb.Database, s storage.Recipients) {
				require.NoError(t, s.BumpNonce(nil, owner))
			},
			want: bellatrix.ExecutionAddress(owner),
		},
		{
			name:  "owner without a record",
			setup: func(*testing.T, basedb.Database, storage.Recipients) {},
			want:  bellatrix.ExecutionAddress(owner),
		},
		{
			name: "owner with a fee recipient set before the history was kept",
			setup: func(t *testing.T, db basedb.Database, _ storage.Recipients) {
				setLegacyRecord(t, db, owner, before)
			},
			want: before,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			db, err := kv.NewInMemory(logger, basedb.Options{})
			require.NoError(t, err)
			defer db.Close()
			tc.setup(t, db, mustOpenRecipients(t, db))
			// Load the records the setup wrote.
			s := mustOpenRecipients(t, db)
			// The blocks before the one in flight are processed.
			s.SetFeeRecipientEventCoverage(1_000)

			txn := db.Begin()
			defer txn.Discard()
			_, err = s.SaveRecipientData(txn, owner, after, storage.EventBlock{Number: 20, Timestamp: 1_012})
			require.NoError(t, err)

			// The current value is the new one within the block.
			current, err := s.GetFeeRecipient(owner)
			require.NoError(t, err)
			require.Equal(t, after, current)

			got, err := s.GetFeeRecipientAt(owner, 990)
			require.NoError(t, err)
			require.Equal(t, tc.want, got, "before the flush")

			require.NoError(t, s.FlushRecipientData(txn))
			require.NoError(t, txn.Commit())

			got, err = s.GetFeeRecipientAt(owner, 990)
			require.NoError(t, err)
			require.Equal(t, tc.want, got, "after the flush")

			s.SetFeeRecipientEventCoverage(1_013)
			got, err = s.GetFeeRecipientAt(owner, 1_012)
			require.NoError(t, err)
			require.Equal(t, after, got)
		})
	}
}

func setLegacyRecord(t *testing.T, db basedb.Database, owner common.Address, feeRecipient bellatrix.ExecutionAddress) {
	t.Helper()
	legacy, err := json.Marshal(map[string]any{"ownerAddress": owner, "feeRecipientAddress": [20]byte(feeRecipient), "nonce": 3})
	require.NoError(t, err)
	require.NoError(t, db.Set([]byte("test"), append([]byte("recipients/"), owner.Bytes()...), legacy))
}

func mustOpenRecipients(t *testing.T, db basedb.Database) storage.Recipients {
	t.Helper()
	s, err := storage.NewRecipientsStorage(log.TestLogger(t), db, []byte("test"))
	require.NoError(t, err)
	return s
}

// countingDB counts the storage operations made through it and its transactions.
type countingDB struct {
	basedb.Database
	ops, writes, deletes int
	commits              []int // writes per committed transaction
	lastWrite            string
}

func (d *countingDB) reset() {
	d.ops, d.writes, d.deletes, d.commits, d.lastWrite = 0, 0, 0, nil, ""
}

func (d *countingDB) Begin() basedb.Txn {
	return &countingTxn{Txn: d.Database.Begin(), db: d}
}

func (d *countingDB) Using(rw basedb.ReadWriter) basedb.ReadWriter {
	if rw == nil {
		return &countingRW{ReadWriter: d.Database, db: d}
	}
	return rw
}

func (d *countingDB) UsingReader(r basedb.Reader) basedb.Reader {
	if r == nil {
		return &countingRW{ReadWriter: d.Database, db: d}
	}
	return r
}

func (d *countingDB) Get(prefix, key []byte) (basedb.Obj, bool, error) {
	d.ops++
	return d.Database.Get(prefix, key)
}

func (d *countingDB) Set(prefix, key, value []byte) error {
	d.ops++
	d.writes++
	d.lastWrite = string(prefix) + string(key)
	return d.Database.Set(prefix, key, value)
}

func (d *countingDB) Delete(prefix, key []byte) error {
	d.ops++
	d.deletes++
	return d.Database.Delete(prefix, key)
}

type countingRW struct {
	basedb.ReadWriter
	db *countingDB
}

func (rw *countingRW) Get(prefix, key []byte) (basedb.Obj, bool, error) {
	rw.db.ops++
	return rw.ReadWriter.Get(prefix, key)
}

func (rw *countingRW) Set(prefix, key, value []byte) error {
	rw.db.ops++
	rw.db.writes++
	rw.db.lastWrite = string(prefix) + string(key)
	return rw.ReadWriter.Set(prefix, key, value)
}

func (rw *countingRW) Delete(prefix, key []byte) error {
	rw.db.ops++
	rw.db.deletes++
	return rw.ReadWriter.Delete(prefix, key)
}

type countingTxn struct {
	basedb.Txn
	db     *countingDB
	writes int
}

func (txn *countingTxn) Get(prefix, key []byte) (basedb.Obj, bool, error) {
	txn.db.ops++
	return txn.Txn.Get(prefix, key)
}

func (txn *countingTxn) Set(prefix, key, value []byte) error {
	txn.db.ops++
	txn.db.writes++
	txn.writes++
	txn.db.lastWrite = string(prefix) + string(key)
	return txn.Txn.Set(prefix, key, value)
}

func (txn *countingTxn) Delete(prefix, key []byte) error {
	txn.db.ops++
	txn.db.deletes++
	txn.writes++
	return txn.Txn.Delete(prefix, key)
}

func (txn *countingTxn) Commit() error {
	txn.db.commits = append(txn.db.commits, txn.writes)
	return txn.Txn.Commit()
}

// requireHistoryKeys checks how many fee recipient history entries the database holds under the "test" prefix.
func requireHistoryKeys(t *testing.T, db basedb.Database, want int64) {
	t.Helper()
	count, err := db.CountPrefix([]byte("testrecipients-history/"))
	require.NoError(t, err)
	require.Equal(t, want, count)
}
