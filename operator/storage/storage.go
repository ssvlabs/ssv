package storage

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	"github.com/ethereum/go-ethereum/common"
	"go.uber.org/zap"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/networkconfig"
	registry "github.com/ssvlabs/ssv/protocol/v2/blockchain/eth1"
	registrystorage "github.com/ssvlabs/ssv/registry/storage"
	"github.com/ssvlabs/ssv/storage/basedb"
)

var (
	OperatorStoragePrefix = []byte("operator/")
	lastProcessedBlockKey = []byte("syncOffset") // TODO: temporarily left as syncOffset for compatibility, consider renaming and adding a migration for that
	configKey             = []byte("config")
	operatorKeyCheckDBKey = "key-check"
	hashedPrivkeyDBKey    = "hashed-private-key"
	pubkeyDBKey           = "public-key"
)

// Storage represents the interface for ssv node storage
type Storage interface {
	// TODO: de-anonymize the sub-storages, like Shares() below

	Begin() basedb.Txn
	BeginRead() basedb.ReadTxn

	SaveLastProcessedBlock(rw basedb.ReadWriter, offset *big.Int) error
	GetLastProcessedBlock(r basedb.Reader) (*big.Int, bool, error)

	GetRegistryForkSchedule(r basedb.Reader) (*RegistryForkSchedule, bool, error)
	SaveRegistryForkSchedule(rw basedb.ReadWriter, schedule *RegistryForkSchedule) error
	RegistryDropPending() (bool, error)

	// Background-verification state (see the verifier in eth/eventsyncer): ranges synced
	// optimistically that await verification, per-block log IDs to verify them against, blocks
	// not yet authoritatively verified, and a flag requesting a full resync when a miss is found.
	SaveUnverifiedRange(rw basedb.ReadWriter, r UnverifiedRange) error
	ListUnverifiedRanges(r basedb.Reader) ([]UnverifiedRange, error)
	DeleteUnverifiedRange(rw basedb.ReadWriter, from uint64) error
	SaveBlockLogIDs(rw basedb.ReadWriter, block uint64, ids []byte) error
	GetBlockLogIDs(r basedb.Reader, block uint64) ([]byte, bool, error)
	DeleteBlockLogIDs(rw basedb.ReadWriter, block uint64) error
	SaveUnsettledBlock(rw basedb.ReadWriter, block uint64) error
	ListUnsettledBlocks(r basedb.Reader) ([]uint64, error)
	CountUnsettledBlocks() (int, error)
	DeleteUnsettledBlock(rw basedb.ReadWriter, block uint64) error
	SetResyncRequired(rw basedb.ReadWriter) error
	IsResyncRequired(r basedb.Reader) (bool, error)
	ClearResyncRequired(rw basedb.ReadWriter) error
	SetResyncInProgress(rw basedb.ReadWriter) error
	IsResyncInProgress(r basedb.Reader) (bool, error)
	ClearResyncInProgress(rw basedb.ReadWriter) error
	SetLastResyncTime(rw basedb.ReadWriter, t time.Time) error
	GetLastResyncTime(r basedb.Reader) (time.Time, bool, error)

	GetConfig(rw basedb.ReadWriter) (*ConfigLock, bool, error)
	SaveConfig(rw basedb.ReadWriter, config *ConfigLock) error
	DeleteConfig(rw basedb.ReadWriter) error

	registry.RegistryStore

	registrystorage.Operators
	registrystorage.Recipients
	Shares() registrystorage.Shares
	ValidatorStore() registrystorage.ValidatorStore

	GetOperatorKeyCheckValue() ([]byte, bool, error)
	SaveOperatorKeyCheckValue(value []byte) error
	GetPrivateKeyHash() ([]byte, bool, error)
	DropPrivateKeyHash() error

	GetPublicKey() (string, bool, error)
	SavePublicKey(pubKey string) error
}

type storage struct {
	logger *zap.Logger
	db     basedb.Database

	operatorStore  registrystorage.Operators
	recipientStore registrystorage.Recipients
	shareStore     registrystorage.Shares
	validatorStore registrystorage.ValidatorStore
}

// NewNodeStorage creates a new instance of Storage
func NewNodeStorage(beaconCfg *networkconfig.Beacon, logger *zap.Logger, db basedb.Database) (Storage, error) {
	recipientStore, err := registrystorage.NewRecipientsStorage(logger, db, OperatorStoragePrefix)
	if err != nil {
		return nil, fmt.Errorf("failed to create recipients storage: %w", err)
	}

	operatorStore, err := registrystorage.NewOperatorsStorage(logger, db, OperatorStoragePrefix)
	if err != nil {
		return nil, fmt.Errorf("create operators storage: %w", err)
	}

	stg := &storage{
		logger:         logger,
		db:             db,
		operatorStore:  operatorStore,
		recipientStore: recipientStore,
	}

	// Create shares storage with recipients dependency
	stg.shareStore, stg.validatorStore, err = registrystorage.NewSharesStorage(beaconCfg, db, recipientStore.GetFeeRecipient, OperatorStoragePrefix)
	if err != nil {
		return nil, err
	}

	return stg, nil
}

func (s *storage) Begin() basedb.Txn {
	return s.db.Begin()
}

func (s *storage) BeginRead() basedb.ReadTxn {
	return s.db.BeginRead()
}

func (s *storage) Shares() registrystorage.Shares {
	return s.shareStore
}

func (s *storage) ValidatorStore() registrystorage.ValidatorStore {
	return s.validatorStore
}

func (s *storage) GetOperatorDataByPubKey(r basedb.Reader, operatorPubKey string) (*registrystorage.OperatorData, bool, error) {
	return s.operatorStore.GetOperatorDataByPubKey(r, operatorPubKey)
}

func (s *storage) GetOperatorData(r basedb.Reader, id spectypes.OperatorID) (*registrystorage.OperatorData, bool, error) {
	return s.operatorStore.GetOperatorData(r, id)
}

func (s *storage) OperatorsExist(r basedb.Reader, ids []spectypes.OperatorID) (bool, error) {
	return s.operatorStore.OperatorsExist(r, ids)
}

func (s *storage) SaveOperatorData(rw basedb.ReadWriter, operatorData *registrystorage.OperatorData) (bool, error) {
	return s.operatorStore.SaveOperatorData(rw, operatorData)
}

func (s *storage) DeleteOperatorData(rw basedb.ReadWriter, id spectypes.OperatorID) error {
	return s.operatorStore.DeleteOperatorData(rw, id)
}

func (s *storage) ListOperatorsAll(r basedb.Reader) ([]registrystorage.OperatorData, error) {
	return s.operatorStore.ListOperatorsAll(r)
}

func (s *storage) ListOperators(r basedb.Reader, from uint64, to uint64) ([]registrystorage.OperatorData, error) {
	return s.operatorStore.ListOperators(r, from, to)
}

func (s *storage) GetOperatorsPrefix() []byte {
	return s.operatorStore.GetOperatorsPrefix()
}

func (s *storage) GetFeeRecipient(owner common.Address) (bellatrix.ExecutionAddress, error) {
	return s.recipientStore.GetFeeRecipient(owner)
}

func (s *storage) GetFeeRecipientAt(owner common.Address, cutoff uint64) (bellatrix.ExecutionAddress, error) {
	return s.recipientStore.GetFeeRecipientAt(owner, cutoff)
}

func (s *storage) FeeRecipientHistoryThrough(r basedb.Reader) (uint64, bool, error) {
	return s.recipientStore.FeeRecipientHistoryThrough(r)
}

func (s *storage) SetFeeRecipientHistoryThrough(rw basedb.ReadWriter, block uint64) error {
	return s.recipientStore.SetFeeRecipientHistoryThrough(rw, block)
}

func (s *storage) RebuildFeeRecipientHistory(updates []registrystorage.FeeRecipientUpdate, throughBlock uint64) error {
	return s.recipientStore.RebuildFeeRecipientHistory(updates, throughBlock)
}

func (s *storage) FeeRecipientEventCoverage() uint64 {
	return s.recipientStore.FeeRecipientEventCoverage()
}

func (s *storage) SetFeeRecipientEventCoverage(blockTimestamp uint64) {
	s.recipientStore.SetFeeRecipientEventCoverage(blockTimestamp)
}

func (s *storage) SaveRecipientData(rw basedb.ReadWriter, owner common.Address, feeRecipient bellatrix.ExecutionAddress, block registrystorage.EventBlock) (*registrystorage.RecipientData, error) {
	return s.recipientStore.SaveRecipientData(rw, owner, feeRecipient, block)
}

func (s *storage) FlushRecipientData(rw basedb.ReadWriter) error {
	return s.recipientStore.FlushRecipientData(rw)
}

func (s *storage) DeleteRecipientData(rw basedb.ReadWriter, owner common.Address) error {
	return s.recipientStore.DeleteRecipientData(rw, owner)
}

func (s *storage) GetNextNonce(r basedb.Reader, owner common.Address) (registrystorage.Nonce, error) {
	return s.recipientStore.GetNextNonce(r, owner)
}

func (s *storage) BumpNonce(rw basedb.ReadWriter, owner common.Address) error {
	return s.recipientStore.BumpNonce(rw, owner)
}

// DropRegistryData drops what the node builds from the contract's events: shares, operators, recipients
// with their nonces, the last processed block, the fork schedule record and the verification journal of
// the sync that built them. The drops are separate writes, so a mark is set before the first and removed
// after the last: a node that stopped in between finds it at the next start (RegistryDropPending) and has
// to drop again before it syncs.
func (s *storage) DropRegistryData() error {
	err := s.db.Set(OperatorStoragePrefix, registryDropPendingKey, []byte{1})
	if err != nil {
		return fmt.Errorf("mark registry drop pending: %w", err)
	}
	err = s.dropLastProcessedBlock()
	if err != nil {
		return fmt.Errorf("drop last processed block: %w", err)
	}
	err = s.dropRegistryForkSchedule()
	if err != nil {
		return fmt.Errorf("drop registry fork schedule: %w", err)
	}
	err = s.DropShares()
	if err != nil {
		return fmt.Errorf("drop shares: %w", err)
	}
	err = s.DropOperators()
	if err != nil {
		return fmt.Errorf("drop operators: %w", err)
	}
	err = s.DropRecipients()
	if err != nil {
		return fmt.Errorf("drop recipients: %w", err)
	}
	err = s.dropVerificationJournal()
	if err != nil {
		return fmt.Errorf("drop verification journal: %w", err)
	}
	err = s.db.Delete(OperatorStoragePrefix, registryDropPendingKey)
	if err != nil {
		return fmt.Errorf("clear registry drop pending: %w", err)
	}
	return nil
}

// RegistryDropPending reports whether a DropRegistryData started and didn't finish.
func (s *storage) RegistryDropPending() (bool, error) {
	_, found, err := s.db.Get(OperatorStoragePrefix, registryDropPendingKey)
	if err != nil {
		return false, fmt.Errorf("db: %w", err)
	}
	return found, nil
}

// TODO: review what's not needed anymore and delete

// SaveLastProcessedBlock also records that the fee recipient history is kept through the block: the events
// are processed by this version, which keeps it.
func (s *storage) SaveLastProcessedBlock(rw basedb.ReadWriter, offset *big.Int) error {
	if err := s.db.Using(rw).Set(OperatorStoragePrefix, lastProcessedBlockKey, offset.Bytes()); err != nil {
		return err
	}
	return s.recipientStore.SetFeeRecipientHistoryThrough(rw, offset.Uint64())
}

func (s *storage) dropLastProcessedBlock() error {
	return s.db.DropPrefix(append(OperatorStoragePrefix, lastProcessedBlockKey...))
}

func (s *storage) DropOperators() error {
	return s.operatorStore.DropOperators()
}

func (s *storage) DropRecipients() error {
	return s.recipientStore.DropRecipients()
}

func (s *storage) DropShares() error {
	return s.shareStore.Drop()
}

// GetLastProcessedBlock returns the last processed block.
func (s *storage) GetLastProcessedBlock(r basedb.Reader) (*big.Int, bool, error) {
	obj, found, err := s.db.UsingReader(r).Get(OperatorStoragePrefix, lastProcessedBlockKey)
	if !found {
		return nil, found, nil
	}
	if err != nil {
		return nil, found, err
	}

	offset := new(big.Int).SetBytes(obj.Value)
	return offset, found, nil
}

// GetOperatorKeyCheckValue returns the value that identifies the operator key.
func (s *storage) GetOperatorKeyCheckValue() ([]byte, bool, error) {
	obj, found, err := s.db.Get(OperatorStoragePrefix, []byte(operatorKeyCheckDBKey))
	if err != nil || !found {
		return nil, found, err
	}
	return obj.Value, true, nil
}

// SaveOperatorKeyCheckValue saves the value that identifies the operator key.
func (s *storage) SaveOperatorKeyCheckValue(value []byte) error {
	return s.db.Set(OperatorStoragePrefix, []byte(operatorKeyCheckDBKey), value)
}

// GetPrivateKeyHash returns the private key hash older versions store.
func (s *storage) GetPrivateKeyHash() ([]byte, bool, error) {
	obj, found, err := s.db.Get(OperatorStoragePrefix, []byte(hashedPrivkeyDBKey))
	if !found {
		return nil, found, nil
	}
	if err != nil {
		return nil, found, err
	}

	privateKeyHex := string(obj.Value)
	privateKeyBytes, err := hex.DecodeString(privateKeyHex)
	if err != nil {
		// Not passing an error to avoid leaking the private key.
		return nil, found, fmt.Errorf("expected private key to be hex encoded")
	}

	return privateKeyBytes, found, nil
}

// DropPrivateKeyHash drops every stored version of the private key hash, rather than deleting it:
// a delete would leave older versions on disk until compaction. Badger rewrites the
// tables holding it; pebble's DropPrefix only writes tombstones (local signing always uses badger).
func (s *storage) DropPrivateKeyHash() error {
	if err := s.db.DropPrefix([]byte(string(OperatorStoragePrefix) + hashedPrivkeyDBKey)); err != nil {
		return err
	}

	// Badger's DropPrefix returns nil even if compacting level 0 fails, which leaves the hash there.
	_, found, err := s.db.Get(OperatorStoragePrefix, []byte(hashedPrivkeyDBKey))
	if err != nil {
		return err
	}
	if found {
		return errors.New("private key hash still stored: badger could not compact level 0 (out of disk space?); the next start retries")
	}
	return nil
}

// GetPublicKey returns public key.
func (s *storage) GetPublicKey() (string, bool, error) {
	obj, found, err := s.db.Get(OperatorStoragePrefix, []byte(pubkeyDBKey))
	if !found {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}

	return string(obj.Value), true, nil
}

// SavePublicKey saves operator public key.
func (s *storage) SavePublicKey(publicKey string) error {
	return s.db.Set(OperatorStoragePrefix, []byte(pubkeyDBKey), []byte(publicKey))
}

func (s *storage) GetConfig(rw basedb.ReadWriter) (*ConfigLock, bool, error) {
	obj, found, err := s.db.Using(rw).Get(OperatorStoragePrefix, configKey)
	if err != nil {
		return nil, false, fmt.Errorf("db: %w", err)
	}
	if !found {
		return nil, false, nil
	}

	config := &ConfigLock{}
	if err := json.Unmarshal(obj.Value, &config); err != nil {
		return nil, false, fmt.Errorf("unmarshal: %w", err)
	}

	return config, true, nil
}

func (s *storage) SaveConfig(rw basedb.ReadWriter, config *ConfigLock) error {
	b, err := json.Marshal(config)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}

	if err := s.db.Using(rw).Set(OperatorStoragePrefix, configKey, b); err != nil {
		return fmt.Errorf("db: %w", err)
	}

	return nil
}

func (s *storage) DeleteConfig(rw basedb.ReadWriter) error {
	return s.db.Using(rw).Delete(OperatorStoragePrefix, configKey)
}
