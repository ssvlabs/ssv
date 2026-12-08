package storage_test

import (
	"encoding/json"
	"fmt"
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

// A database that an earlier version synced has each owner's current fee recipient only. The backfill records
// the changes of the last blocks that version processed, and what an owner had before the first of them is
// unknown: a cutoff there gets no answer, rather than the current value.
func TestStorage_BackfillFeeRecipientHistory(t *testing.T) {
	logger := log.TestLogger(t)
	changed := common.HexToAddress("0x1111111111111111111111111111111111111111")
	unchanged := common.HexToAddress("0x2222222222222222222222222222222222222222")
	recipientA := bellatrix.ExecutionAddress{0xa}
	recipientB := bellatrix.ExecutionAddress{0xb}
	recipientC := bellatrix.ExecutionAddress{0xc}

	db, err := kv.NewInMemory(logger, basedb.Options{})
	require.NoError(t, err)
	defer db.Close()

	// What the earlier version stored: the current values.
	for owner, current := range map[common.Address]bellatrix.ExecutionAddress{changed: recipientC, unchanged: recipientA} {
		legacy, err := json.Marshal(map[string]any{"ownerAddress": owner, "feeRecipientAddress": [20]byte(current), "nonce": 3})
		require.NoError(t, err)
		require.NoError(t, db.Set([]byte("test"), append([]byte("recipients/"), owner.Bytes()...), legacy))
	}

	s, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
	require.NoError(t, err)
	s.SetFeeRecipientEventCoverage(1_000)
	backfilled, err := s.FeeRecipientHistoryBackfilled(nil)
	require.NoError(t, err)
	require.False(t, backfilled)

	// Without the backfill the current value is read at every cutoff, also before the change that set it.
	got, err := s.GetFeeRecipientAt(changed, 100)
	require.NoError(t, err)
	require.Equal(t, recipientC, got)

	require.NoError(t, s.BackfillFeeRecipientHistory(nil, []storage.FeeRecipientUpdate{
		// Too old to have a timestamp, and so for any cutoff still in use: not recorded.
		{Owner: changed, FeeRecipient: recipientA, Block: storage.EventBlock{Number: 10}},
		{Owner: changed, FeeRecipient: recipientA, Block: storage.EventBlock{Number: 20, Timestamp: 200}},
		// Two changes in one block: the last one is the block's.
		{Owner: changed, FeeRecipient: recipientB, Block: storage.EventBlock{Number: 30, Timestamp: 300}},
		{Owner: changed, FeeRecipient: recipientC, Block: storage.EventBlock{Number: 30, Timestamp: 300}},
	}))
	backfilled, err = s.FeeRecipientHistoryBackfilled(nil)
	require.NoError(t, err)
	require.True(t, backfilled)
	// The unknown value and the changes of blocks 20 and 30.
	requireHistoryKeys(t, db, 3)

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
	check(t, s)

	// It survives a restart.
	reopened, err := storage.NewRecipientsStorage(logger, db, []byte("test"))
	require.NoError(t, err)
	reopened.SetFeeRecipientEventCoverage(1_000)
	check(t, reopened)
	backfilled, err = reopened.FeeRecipientHistoryBackfilled(nil)
	require.NoError(t, err)
	require.True(t, backfilled)

	// Later changes are recorded after the backfilled ones.
	_, err = reopened.SaveRecipientData(nil, changed, recipientB, storage.EventBlock{Number: 40, Timestamp: 400})
	require.NoError(t, err)
	check(t, s)
	got, err = reopened.GetFeeRecipientAt(changed, 400)
	require.NoError(t, err)
	require.Equal(t, recipientB, got)
	_, err = reopened.GetFeeRecipientAt(changed, 199)
	require.ErrorIs(t, err, storage.ErrFeeRecipientUnknown)

	t.Run("a database without processed events is marked with no updates", func(t *testing.T) {
		s, done := newRecipientStorageForTest(logger)
		defer done()
		require.NoError(t, s.BackfillFeeRecipientHistory(nil, nil))
		backfilled, err := s.FeeRecipientHistoryBackfilled(nil)
		require.NoError(t, err)
		require.True(t, backfilled)
	})
}

// requireHistoryKeys checks how many fee recipient history entries the database holds under the "test" prefix.
func requireHistoryKeys(t *testing.T, db basedb.Database, want int64) {
	t.Helper()
	count, err := db.CountPrefix([]byte("testrecipients-history/"))
	require.NoError(t, err)
	require.Equal(t, want, count)
}
