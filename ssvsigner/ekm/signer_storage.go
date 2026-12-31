package ekm

import (
	"encoding/json"
	"errors"
	"fmt"
	"sync"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	ssz "github.com/ferranbt/fastssz"
	"github.com/google/uuid"
	"github.com/ssvlabs/eth2-key-manager/core"
	"github.com/ssvlabs/eth2-key-manager/encryptor"
	"github.com/ssvlabs/eth2-key-manager/wallets"
	"github.com/ssvlabs/eth2-key-manager/wallets/hd"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/ssvsigner/keys"
)

// signer_storage.go provides a concrete implementation of Storage (backed by a
// Database adapter) to store wallet, account and slashing data. It also supports
// optional encryption of the account data via SetEncryptionKey.

const (
	signerStorageLoggerName = "SignerStorage"
	prefix                  = "signer_data-"
	walletPrefix            = prefix + "wallet-"
	walletPath              = "wallet"
	accountsPrefix          = prefix + "accounts-"
	accountsPath            = "accounts_%s"
	highestAttPrefix        = prefix + "highest_att-"
	highestProposalPrefix   = prefix + "highest_prop-"
)

var (
	errWalletNotFound  = errors.New("could not find wallet")
	errAccountNotFound = errors.New("account not found")
)

// Storage is the key manager's store: the eth2-key-manager wallet and accounts (core.Storage), the
// slashing records (core.SlashingStore), and the account operations the migrations run in their own
// transaction (AccountStoreTxn).
//
// Slashing records are read and written immediately, never through a caller's transaction, and
// can't be deleted: callers only ever raise them, and a removed share keeps them (see
// KeyManager.RemoveShare).
type Storage interface {
	// DropRegistryData drops what the key manager builds from the registry contract's events: the share
	// accounts and the wallet, which finds them by public key. Syncing the events again adds them back.
	// The slashing records stay.
	//
	// Call it only before a LocalKeyManager opens the wallet: it keeps the wallet in memory, and saves
	// it again with the next share.
	DropRegistryData() error

	core.Storage
	core.SlashingStore
	AccountStoreTxn

	SetEncryptionKey(hexKey []byte)
}

// AccountStoreTxn holds the account operations that can run in a caller's transaction.
type AccountStoreTxn interface {
	ListAccountsTxn(txn ReadTxn) ([]core.ValidatorAccount, error)
	SaveAccountTxn(txn ReadWriteTxn, account core.ValidatorAccount) error
}

// storage is an internal struct implementing the Storage interface. It uses
// a Database adapter for persistence, locks for concurrency protection, and
// an optional encryption key to secure stored account data.
//
// The object keys are prefixed by network name and entity name
// (walletPrefix, highestAttPrefix, etc.).
type storage struct {
	db            Database
	networkName   string
	encryptionKey []byte
	logger        *zap.Logger // struct logger is used because core.Storage does not support passing a logger
	lock          sync.RWMutex
}

func NewSignerStorage(db Database, networkName string, logger *zap.Logger) Storage {
	return &storage{
		db:          db,
		networkName: networkName,
		logger:      logger.Named(signerStorageLoggerName).Named(prefix + "storage"),
		lock:        sync.RWMutex{},
	}
}

// SetEncryptionKey sets the encryption key used to encrypt/decrypt account data.
// Empty/nil key results in plaintext storage (no encryption).
func (s *storage) SetEncryptionKey(key []byte) {
	s.lock.Lock()
	defer s.lock.Unlock()

	s.encryptionKey = key
}

func (s *storage) DropRegistryData() error {
	s.lock.Lock()
	defer s.lock.Unlock()

	// The accounts go first: if the wallet's drop fails, the wallet lists missing accounts, which AddShare
	// adds again. The other way around, accounts would be left that no wallet lists and nothing removes.
	if err := s.db.DropPrefix(s.objPrefix(accountsPrefix)); err != nil {
		return fmt.Errorf("drop accounts: %w", err)
	}
	if err := s.db.DropPrefix(s.objPrefix(walletPrefix)); err != nil {
		return fmt.Errorf("drop wallet: %w", err)
	}
	return nil
}

func (s *storage) objPrefix(obj string) []byte {
	return []byte(s.networkName + obj)
}

// Name returns storage name.
func (s *storage) Name() string {
	return "SSV Storage"
}

// Network returns the network storage is related to.
func (s *storage) Network() core.Network {
	return core.Network(s.networkName)
}

// SaveWallet stores the given wallet.
func (s *storage) SaveWallet(wallet core.Wallet) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	data, err := json.Marshal(wallet)
	if err != nil {
		return fmt.Errorf("marshal wallet: %w", err)
	}

	return s.db.Set(nil, s.objPrefix(walletPrefix), []byte(walletPath), data)
}

// OpenWallet returns the stored wallet as an HD wallet, with this storage as its backend, or
// errWalletNotFound if there is none.
func (s *storage) OpenWallet() (core.Wallet, error) {
	s.lock.RLock()
	defer s.lock.RUnlock()

	obj, found, err := s.db.Get(nil, s.objPrefix(walletPrefix), []byte(walletPath))
	if err != nil {
		return nil, fmt.Errorf("open wallet: %w", err)
	}
	if !found {
		return nil, errWalletNotFound
	}
	if len(obj.Value) == 0 {
		return nil, errors.New("failed to open wallet")
	}
	var ret *hd.Wallet
	if err := json.Unmarshal(obj.Value, &ret); err != nil {
		return nil, fmt.Errorf("unmarshal HD Wallet object: %w", err)
	}
	ret.SetContext(&core.WalletContext{Storage: s})
	return ret, nil
}

// ListAccounts returns all validator accounts known to the wallet storage.
// If no accounts are found, returns an empty slice with no error.
func (s *storage) ListAccounts() ([]core.ValidatorAccount, error) {
	return s.ListAccountsTxn(nil)
}

// ListAccountsTxn returns an empty array for no accounts.
func (s *storage) ListAccountsTxn(txn ReadTxn) ([]core.ValidatorAccount, error) {
	s.lock.RLock()
	defer s.lock.RUnlock()

	ret := make([]core.ValidatorAccount, 0)

	err := s.db.GetAll(txn, s.objPrefix(accountsPrefix), func(i int, obj Obj) error {
		value, err := s.decryptData(obj.Value)
		if err != nil {
			return fmt.Errorf("decrypt accounts: %w", err)
		}
		acc, err := s.decodeAccount(value)
		if err != nil {
			return fmt.Errorf("list accounts: %w", err)
		}
		ret = append(ret, acc)
		return nil
	})

	return ret, err
}

func (s *storage) SaveAccountTxn(txn ReadWriteTxn, account core.ValidatorAccount) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	data, err := json.Marshal(account)
	if err != nil {
		return fmt.Errorf("marshal account: %w", err)
	}

	key := fmt.Sprintf(accountsPath, account.ID().String())

	encryptedValue, err := s.encryptData(data)
	if err != nil {
		return fmt.Errorf("encrypt account: %w", err)
	}

	return s.db.Set(txn, s.objPrefix(accountsPrefix), []byte(key), encryptedValue)
}

// SaveAccount saves the given account.
func (s *storage) SaveAccount(account core.ValidatorAccount) error {
	return s.SaveAccountTxn(nil, account)
}

// DeleteAccount deletes account by uuid.
func (s *storage) DeleteAccount(accountID uuid.UUID) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	key := fmt.Sprintf(accountsPath, accountID.String())
	return s.db.Delete(nil, s.objPrefix(accountsPrefix), []byte(key))
}

// OpenAccount returns the account with the given ID, or errAccountNotFound if there is none.
func (s *storage) OpenAccount(accountID uuid.UUID) (core.ValidatorAccount, error) {
	s.lock.RLock()
	defer s.lock.RUnlock()

	key := fmt.Sprintf(accountsPath, accountID.String())

	obj, found, err := s.db.Get(nil, s.objPrefix(accountsPrefix), []byte(key))
	if err != nil {
		return nil, fmt.Errorf("open account: %w", err)
	}
	if !found {
		return nil, errAccountNotFound
	}
	decryptedData, err := s.decryptData(obj.Value)
	if err != nil {
		return nil, fmt.Errorf("decrypt stored account (wrong encryption key?): %w", err)
	}
	return s.decodeAccount(decryptedData)
}

func (s *storage) decodeAccount(byts []byte) (core.ValidatorAccount, error) {
	if len(byts) == 0 {
		return nil, errors.New("bytes are empty")
	}

	// decode
	var ret *wallets.HDAccount
	if err := json.Unmarshal(byts, &ret); err != nil {
		return nil, fmt.Errorf("unmarshal HD account object: %w", err)
	}
	ret.SetContext(&core.WalletContext{Storage: s})

	return ret, nil
}

// SetEncryptor sets the given encryptor to the wallet. It's a no-op to match the core.AccountStorage interface.
func (s *storage) SetEncryptor(encryptor encryptor.Encryptor, password []byte) {}

// SaveHighestAttestation persists the highest known AttestationData for the
// given public key. Used to ensure we do not sign slashable attestations.
func (s *storage) SaveHighestAttestation(pubKey []byte, attestation *phase0.AttestationData) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	if pubKey == nil {
		return errors.New("pubKey must not be nil")
	}

	if attestation == nil {
		return errors.New("attestation data could not be nil")
	}

	data, err := attestation.MarshalSSZ()
	if err != nil {
		return fmt.Errorf("marshal attestation: %w", err)
	}

	return s.db.Set(nil, s.objPrefix(highestAttPrefix), pubKey, data)
}

// RetrieveHighestAttestation fetches the stored highest attestation data.
// Returns attestation data, whether it was found, and error.
func (s *storage) RetrieveHighestAttestation(pubKey []byte) (*phase0.AttestationData, bool, error) {
	s.lock.RLock()
	defer s.lock.RUnlock()

	if pubKey == nil {
		return nil, false, errors.New("public key could not be nil")
	}

	obj, found, err := s.db.Get(nil, s.objPrefix(highestAttPrefix), pubKey)
	if err != nil {
		return nil, found, fmt.Errorf("could not get highest attestation from db: %w", err)
	}
	if !found {
		return nil, false, nil
	}
	if len(obj.Value) == 0 {
		return nil, found, errors.New("highest attestation value is empty")
	}

	// decode
	ret := &phase0.AttestationData{}
	if err := ret.UnmarshalSSZ(obj.Value); err != nil {
		return nil, found, fmt.Errorf("could not unmarshal attestation data: %w", err)
	}
	return ret, found, nil
}

// SaveHighestProposal stores the highest known proposal slot for the given
// public key to prevent slashable block proposals.
func (s *storage) SaveHighestProposal(pubKey []byte, slot phase0.Slot) error {
	s.lock.Lock()
	defer s.lock.Unlock()

	if pubKey == nil {
		return errors.New("pubKey must not be nil")
	}

	if slot == 0 {
		return errors.New("invalid proposal slot, slot could not be 0")
	}

	var data []byte
	data = ssz.MarshalUint64(data, uint64(slot))

	return s.db.Set(nil, s.objPrefix(highestProposalPrefix), pubKey, data)
}

// RetrieveHighestProposal loads the highest proposal slot from storage.
// Returns the slot, whether it was found, and error.
func (s *storage) RetrieveHighestProposal(pubKey []byte) (phase0.Slot, bool, error) {
	s.lock.RLock()
	defer s.lock.RUnlock()

	if pubKey == nil {
		return 0, false, errors.New("public key could not be nil")
	}

	obj, found, err := s.db.Get(nil, s.objPrefix(highestProposalPrefix), pubKey)
	if err != nil {
		return 0, found, fmt.Errorf("could not get highest proposal from db: %w", err)
	}
	if !found {
		return 0, found, nil
	}
	if len(obj.Value) == 0 {
		return 0, found, errors.New("highest proposal value is empty")
	}

	// decode
	slot := phase0.Slot(ssz.UnmarshallUint64(obj.Value))
	return slot, found, nil
}

func (s *storage) decryptData(objectValue []byte) ([]byte, error) {
	if len(s.encryptionKey) == 0 {
		return objectValue, nil
	}
	return keys.DecryptPayload(s.encryptionKey, objectValue)
}

func (s *storage) encryptData(objectValue []byte) ([]byte, error) {
	if len(s.encryptionKey) == 0 {
		return objectValue, nil
	}
	return keys.EncryptPayload(s.encryptionKey, objectValue)
}
