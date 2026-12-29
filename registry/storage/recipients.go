package storage

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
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
	// recipientsHistoryThroughKey holds the last block the fee recipient history is kept through. It is written
	// with the last processed block (see SetFeeRecipientHistoryThrough), so a version that keeps no history and
	// processes blocks after it leaves it behind, and the history is rebuilt (see RebuildFeeRecipientHistory).
	recipientsHistoryThroughKey = []byte("recipients-history-through")
)

type Nonce uint16

// feeRecipientHistoryRetention is how far back an owner's fee recipient changes are kept, counted from the
// owner's newest change. Older changes are folded into the single entry that precedes the window, at most
// maxPrunedFeeRecipientChanges of them per block.
//
// The fee recipient is read as of a cutoff, the start of the epoch MIN_SEED_LOOKAHEAD before the proposal
// epoch (SIP-94 §5), and the readers come within a slot of MIN_SEED_LOOKAHEAD + 1 epochs after it: the
// preferences of an epoch's last slot are collected until that slot, and the checks of whom a proposal pays read
// it in that slot (SIP-94 §4). A cutoff older than the oldest kept entry fails the read, so the window must be
// longer than that with a margin: MIN_SEED_LOOKAHEAD + 2 epochs are about 19 minutes on mainnet.
const feeRecipientHistoryRetention = 30 * time.Minute

// maxPrunedFeeRecipientChanges bounds the history entries one owner's changes in a block delete. An owner gains
// at most one entry per block, so the entries left past the window stay few, and the reads ignore them.
const maxPrunedFeeRecipientChanges = 2

// feeRecipientRebuildBatchSize is how many history entries RebuildFeeRecipientHistory writes per transaction.
const feeRecipientRebuildBatchSize = 1_000

// ErrFeeRecipientEventsNotCovered is returned by GetFeeRecipientAt while the contract events have not been
// processed past the cutoff: a FeeRecipientAddressUpdated event at or before it may still be unseen.
var ErrFeeRecipientEventsNotCovered = errors.New("contract events are not processed past the fee recipient cutoff")

// ErrFeeRecipientUnknown is returned by GetFeeRecipientAt for a cutoff that precedes the owner's first
// recorded change in a rebuilt history (see RebuildFeeRecipientHistory): the value the change replaced isn't
// known. Nothing can be signed for such a cutoff. It stops once the cutoffs in use are past that change, at
// most MIN_SEED_LOOKAHEAD + 1 epochs after the rebuild.
var ErrFeeRecipientUnknown = errors.New("fee recipient as of the cutoff is unknown")

// EventBlock is the execution block a contract event was emitted in.
type EventBlock struct {
	Number uint64
	// Timestamp is the block's Unix timestamp. Zero means it is unknown; the change is then recorded at the
	// time of the owner's last recorded change (see appendFeeRecipientChange). The execution client leaves it
	// unknown only for blocks too old for a cutoff still in use (see executionclient's
	// BlockTimestampFillWindow), and local events have none.
	Timestamp uint64
}

// FeeRecipientChange is one change of an owner's fee recipient, as set by a FeeRecipientAddressUpdated event.
// It is stored under its own key (owner, block number), so recording a change writes one small entry however
// long the owner's history is. An owner's changes with the same timestamp, and so those within one block,
// share an entry: only the last one can be the answer for a cutoff, which is a block timestamp.
type FeeRecipientChange struct {
	FeeRecipient bellatrix.ExecutionAddress
	BlockNumber  uint64
	// Timestamp is the Unix timestamp of the event's execution block. Zero means it is unknown: the entry is
	// the value that preceded the owner's first recorded change, or the event came without a timestamp.
	Timestamp uint64
	// Unknown marks the entry that precedes the owner's first recorded change when the value that change
	// replaced isn't known (see ErrFeeRecipientUnknown). FeeRecipient is then empty.
	Unknown bool
}

const feeRecipientChangeValueLen = bellatrix.ExecutionAddressLength + 8 + 1

// encodeValue returns the stored value of the change: the fee recipient, the big-endian timestamp, and a byte
// that is 1 for an unknown value.
func (c FeeRecipientChange) encodeValue() []byte {
	value := make([]byte, feeRecipientChangeValueLen)
	copy(value, c.FeeRecipient[:])
	binary.BigEndian.PutUint64(value[bellatrix.ExecutionAddressLength:], c.Timestamp)
	if c.Unknown {
		value[feeRecipientChangeValueLen-1] = 1
	}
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
		Unknown:     value[feeRecipientChangeValueLen-1] == 1,
	}
	copy(change.FeeRecipient[:], value)
	return common.BytesToAddress(key[:common.AddressLength]), change, nil
}

// FeeRecipientUpdate is a FeeRecipientAddressUpdated event: the owner's new fee recipient and its block.
type FeeRecipientUpdate struct {
	Owner        common.Address
	FeeRecipient bellatrix.ExecutionAddress
	Block        EventBlock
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
	// ErrFeeRecipientEventsNotCovered until the contract events are processed past the cutoff, and with
	// ErrFeeRecipientUnknown for a cutoff before a rebuilt history's first change.
	GetFeeRecipientAt(owner common.Address, cutoff uint64) (bellatrix.ExecutionAddress, error)
	// FeeRecipientHistoryThrough returns the last block the fee recipient history is kept through. The
	// history is complete if that is the last processed block. found is false for a database written by a
	// version that keeps no history.
	FeeRecipientHistoryThrough(r basedb.Reader) (block uint64, found bool, err error)
	// SetFeeRecipientHistoryThrough records that the history is kept through the block. It is written with
	// the last processed block, in the same transaction.
	SetFeeRecipientHistoryThrough(rw basedb.ReadWriter, block uint64) error
	// RebuildFeeRecipientHistory replaces the history with the changes in updates, the
	// FeeRecipientAddressUpdated events of the last blocks processed through throughBlock, in the order they
	// were emitted, and then records the history as kept through throughBlock. It is for a history that is
	// not kept through the last processed block: a version that keeps none processed blocks. It writes in
	// transactions of its own, the mark last.
	RebuildFeeRecipientHistory(updates []FeeRecipientUpdate, throughBlock uint64) error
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
	// saved in canonical execution order. It returns nil if the fee recipient didn't change.
	//
	// With a transaction, the change takes effect in memory at once but is written by FlushRecipientData,
	// which must be called with the same transaction before it commits: an owner's record and history are
	// then written once however many changes the transaction saved. Without one (rw nil), it is written at
	// once.
	SaveRecipientData(rw basedb.ReadWriter, owner common.Address, feeRecipient bellatrix.ExecutionAddress, block EventBlock) (*RecipientData, error)
	// FlushRecipientData writes the changes SaveRecipientData saved in the transaction: per owner, its record,
	// at most two history entries, and the deletion of at most maxPrunedFeeRecipientChanges old ones.
	FlushRecipientData(rw basedb.ReadWriter) error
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

	// pending holds the changes SaveRecipientData saved in the transaction pendingRW that FlushRecipientData
	// has not written yet, by owner.
	pending   map[common.Address]*pendingRecipient
	pendingRW basedb.ReadWriter

	// eventCoverage is the timestamp of the latest execution block whose contract events are processed.
	// It is not persisted: after a restart it is unknown until the event syncer processes a block.
	eventCoverage atomic.Uint64
}

// pendingRecipient is an owner's fee recipient changes saved in a transaction and not written yet.
type pendingRecipient struct {
	// record is the owner's record as read before the first change, with the latest fee recipient.
	record RecipientData
	// history is the owner's history with the changes, a copy owned by the pending entry.
	history []FeeRecipientChange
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
		// A change of the block being processed is already in feeRecipients and reaches histories only when
		// the block is flushed. Until then the pending history answers as the flushed one will: the value
		// before the change at the cutoffs before it.
		if pending := s.pending[owner]; pending != nil {
			history = pending.history
		}
	}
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
	asOfCutoff := history[0]
	for _, change := range history[1:] {
		if change.Timestamp > cutoff {
			break
		}
		asOfCutoff = change
	}
	if asOfCutoff.Unknown {
		return bellatrix.ExecutionAddress{}, fmt.Errorf("%w: owner %s, cutoff %d", ErrFeeRecipientUnknown, owner.Hex(), cutoff)
	}
	return asOfCutoff.FeeRecipient, nil
}

// FeeRecipientHistoryThrough implements Recipients.
func (s *recipientsStorage) FeeRecipientHistoryThrough(r basedb.Reader) (uint64, bool, error) {
	obj, found, err := s.db.UsingReader(r).Get(s.prefix, recipientsHistoryThroughKey)
	if err != nil {
		return 0, false, fmt.Errorf("could not get the block the fee recipient history is kept through: %w", err)
	}
	if !found {
		return 0, false, nil
	}
	if len(obj.Value) != 8 {
		return 0, false, fmt.Errorf("invalid fee recipient history block length: %d", len(obj.Value))
	}
	return binary.BigEndian.Uint64(obj.Value), true, nil
}

// SetFeeRecipientHistoryThrough implements Recipients.
func (s *recipientsStorage) SetFeeRecipientHistoryThrough(rw basedb.ReadWriter, block uint64) error {
	if err := s.db.Using(rw).Set(s.prefix, recipientsHistoryThroughKey, binary.BigEndian.AppendUint64(nil, block)); err != nil {
		return fmt.Errorf("could not set the block the fee recipient history is kept through: %w", err)
	}
	return nil
}

// RebuildFeeRecipientHistory implements Recipients.
//
// A history that isn't kept through the last processed block can't be trusted: a version that keeps none
// processed the blocks after it, and updated the owners' records without it. That happens on the first start
// on a version that keeps the history, and again after running an older version in between. Each owner's
// record holds its current fee recipient, which is the value at every cutoff for an owner whose fee recipient
// didn't change in the blocks a cutoff still in use can fall in. For one that changed there, the value before
// the change isn't stored anywhere, and its event may be arbitrarily old. So each such owner gets a history
// that starts with an unknown value, followed by its changes from updates. A cutoff before the first of them
// then fails with ErrFeeRecipientUnknown, and the operator signs nothing for it rather than a value its peers
// don't sign.
//
// Only the updates with a known timestamp matter. One without is too old for a cutoff still in use (see
// EventBlock.Timestamp), and so is the value it replaced. An update that sets the value the owner's previous
// one set changes nothing and isn't recorded.
func (s *recipientsStorage) RebuildFeeRecipientHistory(updates []FeeRecipientUpdate, throughBlock uint64) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	histories := make(map[common.Address][]FeeRecipientChange)
	var owners []common.Address // in order of their first update, for deterministic writes
	for _, update := range updates {
		if update.Block.Timestamp == 0 {
			continue
		}
		history, ok := histories[update.Owner]
		if !ok {
			history = []FeeRecipientChange{{Unknown: true}}
			owners = append(owners, update.Owner)
		}
		if last := history[len(history)-1]; !last.Unknown && last.FeeRecipient == update.FeeRecipient {
			continue
		}
		histories[update.Owner] = appendFeeRecipientChange(history, FeeRecipientChange{
			FeeRecipient: update.FeeRecipient,
			BlockNumber:  update.Block.Number,
			Timestamp:    update.Block.Timestamp,
		})
	}

	// The old history goes first. Until the mark is written last, a failure leaves the history to rebuild on
	// the next start.
	if err := s.db.DropPrefix(recipientsHistoryDBPrefix(s.prefix)); err != nil {
		return fmt.Errorf("could not drop the fee recipient history: %w", err)
	}
	s.histories = make(map[common.Address][]FeeRecipientChange)
	s.pending, s.pendingRW = nil, nil

	txn := s.db.Begin()
	defer func() { txn.Discard() }()
	written := 0
	for _, owner := range owners {
		for _, change := range histories[owner] {
			if written == feeRecipientRebuildBatchSize {
				if err := txn.Commit(); err != nil {
					return fmt.Errorf("could not commit fee recipient history entries: %w", err)
				}
				txn.Discard()
				txn = s.db.Begin()
				written = 0
			}
			if err := txn.Set(s.prefix, buildRecipientHistoryKey(owner, change.BlockNumber), change.encodeValue()); err != nil {
				return fmt.Errorf("could not set fee recipient history entry: %w", err)
			}
			written++
		}
	}
	if err := txn.Commit(); err != nil {
		return fmt.Errorf("could not commit fee recipient history entries: %w", err)
	}

	if err := s.SetFeeRecipientHistoryThrough(nil, throughBlock); err != nil {
		return err
	}

	s.histories = histories
	return nil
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

// appendFeeRecipientChange records the change at the end of a non-empty history, which it may modify, and
// returns the history.
//
// A change whose timestamp is the same as the last entry's takes that entry's place and key, and so does a
// change in the same block, which has the same timestamp: only the last one can be the answer for a cutoff. A
// change without a timestamp (zero) is recorded at the last entry's, since block timestamps only grow: it
// takes the last entry's place too, and counts as made when that entry was.
func appendFeeRecipientChange(history []FeeRecipientChange, change FeeRecipientChange) []FeeRecipientChange {
	last := history[len(history)-1]
	if change.Timestamp < last.Timestamp {
		change.Timestamp = last.Timestamp
	}
	if change.Timestamp == last.Timestamp || change.BlockNumber <= last.BlockNumber {
		// Events are saved in canonical order, so an earlier block isn't expected.
		change.BlockNumber = last.BlockNumber
		history[len(history)-1] = change
		return history
	}
	return append(history, change)
}

// pruneFeeRecipientHistory drops the entries that can no longer be the answer for a cutoff inside the retention
// window, which ends at the history's newest change, keeping the last entry at or before the window's start: it
// is the value in effect when the window opens. It drops at most maxPrunedFeeRecipientChanges, the oldest; the
// rest go with later changes, and the reads skip them meanwhile.
func pruneFeeRecipientHistory(history []FeeRecipientChange) []FeeRecipientChange {
	retention := uint64(feeRecipientHistoryRetention / time.Second)
	newest := history[len(history)-1].Timestamp
	if newest <= retention {
		return history
	}
	oldest := newest - retention
	first := 0
	for i := range history {
		if history[i].Timestamp > oldest {
			break
		}
		first = i
	}
	return history[min(first, maxPrunedFeeRecipientChanges):]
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

	pending := s.pendingChange(rw, owner)

	if !found {
		// Create a variable of type Nonce
		nonce := Nonce(0)

		// Create an instance of RecipientData and assign the Nonce and Owner address values
		rData = &RecipientData{
			Owner:        owner,
			Nonce:        &nonce, // Assign the address of nonceValue to Nonce field
			FeeRecipient: bellatrix.ExecutionAddress(owner),
		}
		// A fee recipient saved earlier in the transaction is written by FlushRecipientData.
		if pending != nil {
			rData.FeeRecipient = pending.record.FeeRecipient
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

// pendingChange returns the owner's changes saved in the transaction rw and not written yet, or nil.
func (s *recipientsStorage) pendingChange(rw basedb.ReadWriter, owner common.Address) *pendingRecipient {
	if rw == nil || rw != s.pendingRW {
		return nil
	}
	return s.pending[owner]
}

// SaveRecipientData implements Recipients.
func (s *recipientsStorage) SaveRecipientData(rw basedb.ReadWriter, owner common.Address, feeRecipient bellatrix.ExecutionAddress, block EventBlock) (*RecipientData, error) {
	s.lock.Lock()
	defer s.lock.Unlock()

	if rw == nil || rw != s.pendingRW {
		// Changes saved in another transaction were never flushed: it was discarded.
		s.pending, s.pendingRW = make(map[common.Address]*pendingRecipient), rw
	}

	pending := s.pending[owner]
	if pending == nil {
		existingData, found, err := s.getRecipientData(rw, owner)
		if err != nil {
			return nil, fmt.Errorf("could not get recipient data: %w", err)
		}
		// If fee recipient hasn't changed, return nil
		if found && existingData.FeeRecipient == feeRecipient {
			return nil, nil
		}

		// Until an owner sets a fee recipient, it is the owner's own address.
		pending = &pendingRecipient{record: RecipientData{Owner: owner, FeeRecipient: bellatrix.ExecutionAddress(owner)}}
		if found {
			pending.record = *existingData
		}
		pending.history = slices.Clone(s.histories[owner])
		if len(pending.history) == 0 {
			// The value in effect before the first recorded change, with an unknown block and timestamp.
			pending.history = []FeeRecipientChange{{FeeRecipient: pending.record.FeeRecipient}}
		}
		s.pending[owner] = pending
	} else if pending.record.FeeRecipient == feeRecipient {
		return nil, nil
	}

	pending.record.FeeRecipient = feeRecipient
	pending.history = appendFeeRecipientChange(pending.history, FeeRecipientChange{
		FeeRecipient: feeRecipient,
		BlockNumber:  block.Number,
		Timestamp:    block.Timestamp,
	})
	// Readers within the transaction, such as a share added after the change, see it at once.
	s.feeRecipients[owner] = feeRecipient

	saved := pending.record
	if rw == nil {
		if err := s.flush(nil); err != nil {
			return nil, err
		}
	}
	return &saved, nil
}

// FlushRecipientData implements Recipients.
func (s *recipientsStorage) FlushRecipientData(rw basedb.ReadWriter) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	if rw != s.pendingRW {
		return nil // nothing saved in this transaction
	}
	return s.flush(rw)
}

// flush writes the pending changes. The caller holds the lock.
func (s *recipientsStorage) flush(rw basedb.ReadWriter) error {
	histories := make(map[common.Address][]FeeRecipientChange, len(s.pending))
	for owner, pending := range s.pending {
		// The nonce may have been bumped since the change was saved: keep it.
		record, found, err := s.getRecipientData(rw, owner)
		if err != nil {
			return fmt.Errorf("could not get recipient data: %w", err)
		}
		if !found {
			record = &RecipientData{Owner: owner}
		}
		record.FeeRecipient = pending.record.FeeRecipient
		raw, err := json.Marshal(record)
		if err != nil {
			return fmt.Errorf("could not marshal recipient data: %w", err)
		}
		if err := s.db.Using(rw).Set(s.prefix, buildRecipientKey(owner), raw); err != nil {
			return fmt.Errorf("could not set recipient data: %w", err)
		}

		// Write only the entries that differ from the stored history. The changes of a block share an entry, and
		// an owner's first change also stores the value before it, so that's at most two; the pruning deletes at
		// most maxPrunedFeeRecipientChanges.
		history := pruneFeeRecipientHistory(pending.history)
		stored := make(map[uint64]FeeRecipientChange, len(s.histories[owner]))
		for _, change := range s.histories[owner] {
			stored[change.BlockNumber] = change
		}
		for _, change := range history {
			if previous, ok := stored[change.BlockNumber]; ok {
				delete(stored, change.BlockNumber)
				if previous == change {
					continue
				}
			}
			if err := s.db.Using(rw).Set(s.prefix, buildRecipientHistoryKey(owner, change.BlockNumber), change.encodeValue()); err != nil {
				return fmt.Errorf("could not set fee recipient history entry: %w", err)
			}
		}
		for blockNumber := range stored {
			if err := s.db.Using(rw).Delete(s.prefix, buildRecipientHistoryKey(owner, blockNumber)); err != nil {
				return fmt.Errorf("could not delete fee recipient history entry: %w", err)
			}
		}
		histories[owner] = history
	}

	maps.Copy(s.histories, histories)
	s.pending, s.pendingRW = nil, nil
	return nil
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
	delete(s.pending, owner)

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
	if err := s.db.Delete(s.prefix, recipientsHistoryThroughKey); err != nil {
		return fmt.Errorf("could not delete the block the fee recipient history is kept through: %w", err)
	}

	// Clear in-memory maps. The coverage goes too: the events are about to be synced again from the start.
	s.feeRecipients = make(map[common.Address]bellatrix.ExecutionAddress)
	s.histories = make(map[common.Address][]FeeRecipientChange)
	s.pending, s.pendingRW = nil, nil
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
