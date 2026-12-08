package storage

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/storage/basedb"
)

var (
	recipientsPrefix = []byte("recipients")
	// recipientsHistoryPrefix holds the fee recipient changes, one key per owner and block. It must not start
	// with "recipients/", the prefix the recipient records are listed under.
	recipientsHistoryPrefix = []byte("recipients-history")
)

type Nonce uint16

// feeRecipientHistoryRetention is how far back an owner's fee recipient changes are kept, counted from the
// owner's newest change. Proposer preferences read the fee recipient as of a cutoff at most
// MIN_SEED_LOOKAHEAD + 1 epochs in the past (SIP-94 §5), about 13 minutes on mainnet, so this is twice what
// is needed there. Older changes are folded into the single entry that precedes the window.
const feeRecipientHistoryRetention = 30 * time.Minute

// ErrFeeRecipientEventsNotCovered is returned by GetFeeRecipientAt while the contract events have not been
// processed past the cutoff: a FeeRecipientAddressUpdated event at or before it may still be unseen.
var ErrFeeRecipientEventsNotCovered = errors.New("contract events are not processed past the fee recipient cutoff")

// EventBlock is the execution block a contract event was emitted in.
type EventBlock struct {
	Number uint64
	// Timestamp is the block's Unix timestamp. Zero means it is unknown; the event then counts as preceding
	// every cutoff.
	Timestamp uint64
}

// FeeRecipientChange is one change of an owner's fee recipient, as set by a FeeRecipientAddressUpdated event.
// It is stored under its own key (owner, block number), so recording a change writes one small entry however
// long the owner's history is. An owner's changes within one block share the key: only the last one can be
// the answer for a cutoff, which is a block timestamp.
type FeeRecipientChange struct {
	FeeRecipient bellatrix.ExecutionAddress
	BlockNumber  uint64
	// Timestamp is the Unix timestamp of the event's execution block. Zero means it is unknown: the entry is
	// the value that preceded the owner's first recorded change, or the event came without a timestamp.
	Timestamp uint64
}

const feeRecipientChangeValueLen = bellatrix.ExecutionAddressLength + 8

// encodeValue returns the stored value of the change: the fee recipient, then the big-endian timestamp.
func (c FeeRecipientChange) encodeValue() []byte {
	value := make([]byte, feeRecipientChangeValueLen)
	copy(value, c.FeeRecipient[:])
	binary.BigEndian.PutUint64(value[bellatrix.ExecutionAddressLength:], c.Timestamp)
	return value
}

// decodeFeeRecipientChange decodes a history entry from its key without the history prefix (the owner, then
// the big-endian block number) and its value.
func decodeFeeRecipientChange(key, value []byte) (common.Address, FeeRecipientChange, error) {
	if len(key) != common.AddressLength+8 {
		return common.Address{}, FeeRecipientChange{}, fmt.Errorf("invalid fee recipient history key length: %d", len(key))
	}
	if len(value) != feeRecipientChangeValueLen {
		return common.Address{}, FeeRecipientChange{}, fmt.Errorf("invalid fee recipient history value length: %d", len(value))
	}
	change := FeeRecipientChange{
		BlockNumber: binary.BigEndian.Uint64(key[common.AddressLength:]),
		Timestamp:   binary.BigEndian.Uint64(value[bellatrix.ExecutionAddressLength:]),
	}
	copy(change.FeeRecipient[:], value)
	return common.BytesToAddress(key[:common.AddressLength]), change, nil
}

// RecipientData the public data of a recipient
type RecipientData struct {
	Owner        common.Address             `json:"ownerAddress"`
	FeeRecipient bellatrix.ExecutionAddress `json:"feeRecipientAddress"`

	// Nonce: This field represents the 'ValidatorAdded Event' nonce.
	// It serves a crucial role in protecting against replay attacks.
	// Each time a new validator added event is triggered, regardless of whether the event is malformed or not,
	// we increment this nonce by 1.
	// ** The Nonce field can be nil because the 'FeeRecipientAddressUpdatedEvent'
	// might occur before the addition of a validator to the network, and this event does not increment the nonce.
	Nonce *Nonce `json:"nonce"`
}

func (r *RecipientData) MarshalJSON() ([]byte, error) {
	return json.Marshal(recipientDataJSON{
		Owner:        r.Owner,
		FeeRecipient: r.FeeRecipient,
		Nonce:        r.Nonce,
	})
}

func (r *RecipientData) UnmarshalJSON(input []byte) error {
	var data recipientDataJSON
	if err := json.Unmarshal(input, &data); err != nil {
		return fmt.Errorf("invalid JSON: %w", err)
	}
	r.Owner = data.Owner
	r.FeeRecipient = data.FeeRecipient
	r.Nonce = data.Nonce
	return nil
}

type recipientDataJSON struct {
	Owner        common.Address `json:"ownerAddress"`
	FeeRecipient [20]byte       `json:"feeRecipientAddress"`
	Nonce        *Nonce         `json:"nonce"`
}

// Recipients is the interface for managing recipients data
type Recipients interface {
	GetFeeRecipient(owner common.Address) (bellatrix.ExecutionAddress, error)
	// GetFeeRecipientAt returns the owner's fee recipient as of the cutoff, a Unix timestamp: the one set by
	// the owner's last FeeRecipientAddressUpdated event in an execution block whose timestamp is at or before
	// the cutoff, or the owner's own address if there is none (SIP-94 §5). It returns
	// ErrFeeRecipientEventsNotCovered until the contract events are processed past the cutoff.
	GetFeeRecipientAt(owner common.Address, cutoff uint64) (bellatrix.ExecutionAddress, error)
	// FeeRecipientEventCoverage returns the timestamp of the latest execution block whose contract events are
	// processed, zero while it is unknown. Every FeeRecipientAddressUpdated event in a block with an earlier
	// or equal timestamp has been applied.
	FeeRecipientEventCoverage() uint64
	// SetFeeRecipientEventCoverage records that the contract events are processed through an execution block
	// with the given timestamp. The coverage never moves backwards.
	SetFeeRecipientEventCoverage(blockTimestamp uint64)
	GetNextNonce(r basedb.Reader, owner common.Address) (Nonce, error)
	BumpNonce(rw basedb.ReadWriter, owner common.Address) error
	// SaveRecipientData records the fee recipient an owner set in the given execution block. Events must be
	// saved in canonical execution order.
	SaveRecipientData(rw basedb.ReadWriter, owner common.Address, feeRecipient bellatrix.ExecutionAddress, block EventBlock) (*RecipientData, error)
	DeleteRecipientData(rw basedb.ReadWriter, owner common.Address) error
	DropRecipients() error
}

// recipientsStorage implements the Recipients interface for managing fee recipient data.
// It maintains an in-memory cache of all fee recipients for fast access while
// persisting data to the underlying database.
type recipientsStorage struct {
	logger *zap.Logger
	db     basedb.Database
	// lock protects concurrent access to recipient data, ensuring atomic operations
	// across both the in-memory feeRecipients map and database operations (nonce management)
	lock   sync.RWMutex
	prefix []byte

	// In-memory map of all fee recipients for fast access
	feeRecipients map[common.Address]bellatrix.ExecutionAddress

	// In-memory copy of the owners' fee recipient histories, oldest change first; an owner without one isn't
	// in the map. A history's first entry is the value in effect before the changes that follow it. An owner
	// whose fee recipient hasn't changed since the history was introduced has none: its current fee recipient
	// then holds at every cutoff.
	histories map[common.Address][]FeeRecipientChange

	// eventCoverage is the timestamp of the latest execution block whose contract events are processed.
	// It is not persisted: after a restart it is unknown until the event syncer processes a block.
	eventCoverage atomic.Uint64
}

// NewRecipientsStorage creates a new instance of Storage.
// The returned *recipientsStorage implements the Recipients interface.
func NewRecipientsStorage(logger *zap.Logger, db basedb.Database, prefix []byte) (*recipientsStorage, error) {
	rs := &recipientsStorage{
		logger:        logger,
		db:            db,
		prefix:        prefix,
		feeRecipients: make(map[common.Address]bellatrix.ExecutionAddress),
		histories:     make(map[common.Address][]FeeRecipientChange),
	}

	// Load all recipients into memory
	if err := rs.loadFromDB(); err != nil {
		return nil, fmt.Errorf("could not load recipients from database: %w", err)
	}

	return rs, nil
}

// loadFromDB loads all recipients and their fee recipient histories from database into memory
func (s *recipientsStorage) loadFromDB() error {
	err := s.db.GetAll(RecipientsDBPrefix(s.prefix), func(i int, obj basedb.Obj) error {
		// Extract owner address from the key
		// Key format after prefix: just the 20-byte owner address
		if len(obj.Key) != bellatrix.ExecutionAddressLength {
			return fmt.Errorf("invalid owner address length: %d", len(obj.Key))
		}

		var recipientData RecipientData
		if err := json.Unmarshal(obj.Value, &recipientData); err != nil {
			return fmt.Errorf("failed to decode recipient data: %w", err)
		}

		// Use the owner from the decoded data for consistency
		s.feeRecipients[recipientData.Owner] = recipientData.FeeRecipient
		return nil
	})
	if err != nil {
		return err
	}

	// The keys are the owner, then the big-endian block number, so each owner's changes come oldest first.
	return s.db.GetAll(recipientsHistoryDBPrefix(s.prefix), func(i int, obj basedb.Obj) error {
		owner, change, err := decodeFeeRecipientChange(obj.Key, obj.Value)
		if err != nil {
			return err
		}
		s.histories[owner] = append(s.histories[owner], change)
		return nil
	})
}

// GetFeeRecipient returns the fee recipient for a specific owner.
// IMPORTANT: This method returns an error if no fee recipient is configured.
// It does NOT automatically fall back to the owner address.
// The system design ensures that every active validator has a fee recipient configured
// through BumpNonce or SaveRecipientData before this method is called.
func (s *recipientsStorage) GetFeeRecipient(owner common.Address) (bellatrix.ExecutionAddress, error) {
	s.lock.RLock()
	defer s.lock.RUnlock()

	recipient, found := s.feeRecipients[owner]
	if !found {
		return bellatrix.ExecutionAddress{}, fmt.Errorf("fee recipient not found for owner %s", owner.Hex())
	}
	return recipient, nil
}

// GetFeeRecipientAt implements Recipients.
func (s *recipientsStorage) GetFeeRecipientAt(owner common.Address, cutoff uint64) (bellatrix.ExecutionAddress, error) {
	if coverage := s.eventCoverage.Load(); coverage <= cutoff {
		return bellatrix.ExecutionAddress{}, fmt.Errorf("%w: processed through timestamp %d, cutoff %d",
			ErrFeeRecipientEventsNotCovered, coverage, cutoff)
	}

	s.lock.RLock()
	defer s.lock.RUnlock()

	history := s.histories[owner]
	if len(history) == 0 {
		// No change since the history was introduced: the current value holds at every cutoff. An owner
		// without a record has never set a fee recipient, so the default applies.
		if recipient, found := s.feeRecipients[owner]; found {
			return recipient, nil
		}
		return bellatrix.ExecutionAddress(owner), nil
	}
	if history[0].Timestamp > cutoff {
		// Can't happen for a cutoff inside the retention window: the first entry is the value that preceded it.
		return bellatrix.ExecutionAddress{}, fmt.Errorf("fee recipient history of owner %s starts at timestamp %d, after cutoff %d",
			owner.Hex(), history[0].Timestamp, cutoff)
	}
	recipient := history[0].FeeRecipient
	for _, change := range history[1:] {
		if change.Timestamp > cutoff {
			break
		}
		recipient = change.FeeRecipient
	}
	return recipient, nil
}

// FeeRecipientEventCoverage implements Recipients.
func (s *recipientsStorage) FeeRecipientEventCoverage() uint64 {
	return s.eventCoverage.Load()
}

// SetFeeRecipientEventCoverage implements Recipients.
func (s *recipientsStorage) SetFeeRecipientEventCoverage(blockTimestamp uint64) {
	for {
		current := s.eventCoverage.Load()
		if blockTimestamp <= current || s.eventCoverage.CompareAndSwap(current, blockTimestamp) {
			return
		}
	}
}

// appendFeeRecipientChange records the change in the owner's history. It returns the new history, the
// entries to store and the entries to delete from the store.
//
// A history starts with the value in effect before its first recorded change (previous, with an unknown
// timestamp and block). A change in the same block as the history's last one replaces it. The history loses
// the entries that can no longer be the answer for a cutoff inside the retention window, which ends at the new
// change.
func appendFeeRecipientChange(
	history []FeeRecipientChange,
	previous bellatrix.ExecutionAddress,
	change FeeRecipientChange,
) (updated, stored, removed []FeeRecipientChange) {
	if len(history) == 0 {
		history = []FeeRecipientChange{{FeeRecipient: previous}}
		// A change in block 0 has the key of this entry and is stored in its place.
		if change.BlockNumber != 0 {
			stored = append(stored, history[0])
		}
	}
	last := history[len(history)-1]
	// Block timestamps only grow, but an unknown one is zero: don't let it sort before the entries it follows.
	if change.Timestamp < last.Timestamp {
		change.Timestamp = last.Timestamp
	}
	if change.BlockNumber <= last.BlockNumber {
		// Same block as the last change (events are saved in canonical order, so an earlier block isn't
		// expected): the change takes its place and its key.
		change.BlockNumber = last.BlockNumber
		// Don't modify the slice in place: the caller's in-memory history must stay intact if storing fails.
		history = append(history[:len(history)-1:len(history)-1], change)
	} else {
		history = append(history[:len(history):len(history)], change)
	}
	stored = append(stored, change)

	retention := uint64(feeRecipientHistoryRetention / time.Second)
	if change.Timestamp <= retention {
		return history, stored, nil
	}
	oldest := change.Timestamp - retention
	// Keep the last entry at or before the window's start: it is the value in effect when the window opens.
	first := 0
	for i := range history {
		if history[i].Timestamp > oldest {
			break
		}
		first = i
	}
	return history[first:], stored, history[:first]
}

func (s *recipientsStorage) getRecipientData(r basedb.Reader, owner common.Address) (*RecipientData, bool, error) {
	obj, found, err := s.db.UsingReader(r).Get(s.prefix, buildRecipientKey(owner))
	if err != nil {
		return nil, found, err
	}
	if !found {
		return nil, found, nil
	}

	var recipientData RecipientData
	err = json.Unmarshal(obj.Value, &recipientData)
	return &recipientData, found, err
}

func (s *recipientsStorage) GetNextNonce(r basedb.Reader, owner common.Address) (Nonce, error) {
	s.lock.RLock()
	defer s.lock.RUnlock()

	data, found, err := s.getRecipientData(r, owner)
	if err != nil {
		return Nonce(0), fmt.Errorf("could not get recipient data: %w", err)
	}
	if !found {
		return Nonce(0), nil
	}
	if data == nil {
		return Nonce(0), fmt.Errorf("recipient data is nil")
	}
	if data.Nonce == nil {
		return Nonce(0), nil
	}

	return *data.Nonce + 1, nil
}

func (s *recipientsStorage) BumpNonce(rw basedb.ReadWriter, owner common.Address) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	rData, found, err := s.getRecipientData(rw, owner)
	if err != nil {
		return fmt.Errorf("could not get recipient data: %w", err)
	}

	if !found {
		// Create a variable of type Nonce
		nonce := Nonce(0)

		// Create an instance of RecipientData and assign the Nonce and Owner address values
		rData = &RecipientData{
			Owner:        owner,
			Nonce:        &nonce, // Assign the address of nonceValue to Nonce field
			FeeRecipient: bellatrix.ExecutionAddress(owner),
		}
	}

	if rData == nil {
		return fmt.Errorf("recipient data is nil")
	}

	if rData.Nonce == nil {
		nonce := Nonce(0)
		rData.Nonce = &nonce
	} else if found {
		// Bump the nonce
		*rData.Nonce++
	}

	raw, err := json.Marshal(rData)
	if err != nil {
		return fmt.Errorf("could not marshal recipient data: %w", err)
	}

	if err = s.db.Using(rw).Set(s.prefix, buildRecipientKey(rData.Owner), raw); err != nil {
		return fmt.Errorf("could not set recipient data: %w", err)
	}

	// Update in-memory map only if this is a new recipient
	// This handles the case where a validator is added before fee recipient is set
	if !found {
		s.feeRecipients[owner] = rData.FeeRecipient
	}

	return nil
}

// SaveRecipientData saves or updates fee recipient for an owner, recording the change in the owner's history.
// Returns the saved data, or nil if the fee recipient didn't change
func (s *recipientsStorage) SaveRecipientData(rw basedb.ReadWriter, owner common.Address, feeRecipient bellatrix.ExecutionAddress, block EventBlock) (*RecipientData, error) {
	s.lock.Lock()
	defer s.lock.Unlock()

	// Check if recipient data exists
	existingData, found, err := s.getRecipientData(rw, owner)
	if err != nil {
		return nil, fmt.Errorf("could not get recipient data: %w", err)
	}

	// If fee recipient hasn't changed, return nil
	if found && existingData.FeeRecipient == feeRecipient {
		return nil, nil
	}

	// Prepare recipient data. Until an owner sets a fee recipient, it is the owner's own address.
	recipientData := existingData
	previous := bellatrix.ExecutionAddress(owner)
	if !found {
		recipientData = &RecipientData{
			Owner: owner,
		}
	} else {
		previous = existingData.FeeRecipient
	}
	recipientData.FeeRecipient = feeRecipient
	history, stored, removed := appendFeeRecipientChange(s.histories[owner], previous, FeeRecipientChange{
		FeeRecipient: feeRecipient,
		BlockNumber:  block.Number,
		Timestamp:    block.Timestamp,
	})

	// Marshal and save
	raw, err := json.Marshal(recipientData)
	if err != nil {
		return nil, fmt.Errorf("could not marshal recipient data: %w", err)
	}

	if err = s.db.Using(rw).Set(s.prefix, buildRecipientKey(owner), raw); err != nil {
		return nil, fmt.Errorf("could not set recipient data: %w", err)
	}

	// The history is stored one entry per key, so a change costs a constant number of small writes.
	for _, change := range removed {
		if err = s.db.Using(rw).Delete(s.prefix, buildRecipientHistoryKey(owner, change.BlockNumber)); err != nil {
			return nil, fmt.Errorf("could not delete fee recipient history entry: %w", err)
		}
	}
	for _, change := range stored {
		if err = s.db.Using(rw).Set(s.prefix, buildRecipientHistoryKey(owner, change.BlockNumber), change.encodeValue()); err != nil {
			return nil, fmt.Errorf("could not set fee recipient history entry: %w", err)
		}
	}

	// Update in-memory maps
	s.feeRecipients[owner] = feeRecipient
	s.histories[owner] = history

	return recipientData, nil
}

func (s *recipientsStorage) DeleteRecipientData(rw basedb.ReadWriter, owner common.Address) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	if err := s.db.Using(rw).Delete(s.prefix, buildRecipientKey(owner)); err != nil {
		return fmt.Errorf("could not delete recipient data: %w", err)
	}
	for _, change := range s.histories[owner] {
		if err := s.db.Using(rw).Delete(s.prefix, buildRecipientHistoryKey(owner, change.BlockNumber)); err != nil {
			return fmt.Errorf("could not delete fee recipient history entry: %w", err)
		}
	}

	// Remove from in-memory maps
	delete(s.feeRecipients, owner)
	delete(s.histories, owner)

	return nil
}

func (s *recipientsStorage) DropRecipients() error {
	s.lock.Lock()
	defer s.lock.Unlock()

	if err := s.db.DropPrefix(RecipientsDBPrefix(s.prefix)); err != nil {
		return fmt.Errorf("could not drop recipients prefix: %w", err)
	}
	if err := s.db.DropPrefix(recipientsHistoryDBPrefix(s.prefix)); err != nil {
		return fmt.Errorf("could not drop fee recipient history prefix: %w", err)
	}

	// Clear in-memory maps. The coverage goes too: the events are about to be synced again from the start.
	s.feeRecipients = make(map[common.Address]bellatrix.ExecutionAddress)
	s.histories = make(map[common.Address][]FeeRecipientChange)
	s.eventCoverage.Store(0)

	return nil
}

// RecipientsDBPrefix builds a DB prefix all recipient keys are stored under.
func RecipientsDBPrefix(storagePrefix []byte) []byte {
	return bytes.Join([][]byte{storagePrefix, recipientsPrefix, []byte("/")}, nil)
}

// buildRecipientKey builds recipient key using recipientsPrefix & owner address, e.g. "recipients/0x00..01"
func buildRecipientKey(owner common.Address) []byte {
	return bytes.Join([][]byte{recipientsPrefix, owner.Bytes()}, []byte("/"))
}

// recipientsHistoryDBPrefix builds a DB prefix all fee recipient history keys are stored under.
func recipientsHistoryDBPrefix(storagePrefix []byte) []byte {
	return bytes.Join([][]byte{storagePrefix, recipientsHistoryPrefix, []byte("/")}, nil)
}

// buildRecipientHistoryKey builds the key of an owner's fee recipient change in a block: the history prefix,
// the owner address and the big-endian block number, so an owner's changes are listed oldest first.
func buildRecipientHistoryKey(owner common.Address, blockNumber uint64) []byte {
	key := make([]byte, 0, len(recipientsHistoryPrefix)+1+common.AddressLength+8)
	key = append(key, recipientsHistoryPrefix...)
	key = append(key, '/')
	key = append(key, owner.Bytes()...)
	return binary.BigEndian.AppendUint64(key, blockNumber)
}
