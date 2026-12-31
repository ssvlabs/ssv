package ekm

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"

	"github.com/attestantio/go-eth2-client/api"
	eth2apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	apiv1capella "github.com/attestantio/go-eth2-client/api/v1/capella"
	apiv1deneb "github.com/attestantio/go-eth2-client/api/v1/deneb"
	apiv1electra "github.com/attestantio/go-eth2-client/api/v1/electra"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/altair"
	"github.com/attestantio/go-eth2-client/spec/capella"
	"github.com/attestantio/go-eth2-client/spec/deneb"
	"github.com/attestantio/go-eth2-client/spec/electra"
	eth2gloas "github.com/attestantio/go-eth2-client/spec/gloas"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/herumi/bls-eth-go-binary/bls"
	eth2keymanager "github.com/ssvlabs/eth2-key-manager"
	"github.com/ssvlabs/eth2-key-manager/core"
	"github.com/ssvlabs/eth2-key-manager/signer"
	slashingprotection "github.com/ssvlabs/eth2-key-manager/slashing_protection"
	"github.com/ssvlabs/eth2-key-manager/wallets"
	"github.com/ssvlabs/eth2-key-manager/wallets/hd"
	"go.uber.org/zap"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/ssvsigner"
	"github.com/ssvlabs/ssv/ssvsigner/keys"
)

// LocalKeyManager implements KeyManager by storing and operating on BLS keys locally.
// It relies on eth2-key-manager for signing and performing slashing checks before signing.
//
// It uses the operator's private key to decrypt incoming shares.
//
// The underlying wallet data is stored in the provided db.
// Signing along with slashing protection are managed with eth2-key-manager's slashingprotection.NewNormalProtection.
//
// There are two wrappers for slashingprotection.NewNormalProtection:
//   - signer.SimpleSigner for internal checks and updates
//     (we cannot use SlashingProtector because slashing protection is embedded to signing methods)
//   - SlashingProtector for external checks and updates
//
// All slashing checks are performed prior to any signing attempt. If a slashable
// condition is detected, the signing method will return an error.
type LocalKeyManager struct {
	logger            *zap.Logger
	wallet            core.Wallet
	walletLock        *sync.RWMutex
	signer            blockSigner
	operatorDecrypter keys.OperatorDecrypter
	slashingProtector slashingProtector
	beaconConfig      BeaconNetwork
}

// blockSigner is signer.ValidatorSigner plus SimpleSigner's generic, slashing-protected SignBlock,
// which signs the Gloas block that the typed SignBeaconBlock has no arm for.
type blockSigner interface {
	signer.ValidatorSigner
	SignBlock(block signer.HashRoot, slot phase0.Slot, domain phase0.Domain, pubKey []byte) ([]byte, []byte, error)
}

// NewLocalKeyManager returns a new LocalKeyManager.
func NewLocalKeyManager(
	logger *zap.Logger,
	db Database,
	beacon BeaconNetwork,
	operatorPrivKey keys.OperatorPrivateKey,
) (*LocalKeyManager, error) {
	encryptionKey, err := operatorPrivKey.EKMEncryptionKey()
	if err != nil {
		return nil, fmt.Errorf("get encryption key: %w", err)
	}

	signerStore := NewSignerStorage(db, beacon.NetworkName(), logger)
	signerStore.SetEncryptionKey(encryptionKey)

	return newLocalKeyManager(logger, signerStore, beacon, operatorPrivKey)
}

// newLocalKeyManager returns a LocalKeyManager whose wallet and slashing protection are both backed
// by signerStore, so that tests can wrap the store.
func newLocalKeyManager(
	logger *zap.Logger,
	signerStore Storage,
	beacon BeaconNetwork,
	operatorPrivKey keys.OperatorPrivateKey,
) (*LocalKeyManager, error) {
	protection := slashingprotection.NewNormalProtection(signerStore)

	options := &eth2keymanager.KeyVaultOptions{}
	options.SetStorage(signerStore)
	options.SetWalletType(core.NDWallet)

	wallet, err := signerStore.OpenWallet()
	if err != nil && !errors.Is(err, errWalletNotFound) {
		return nil, err
	}
	if wallet == nil {
		vault, err := eth2keymanager.NewKeyVault(options)
		if err != nil {
			return nil, err
		}
		wallet, err = vault.Wallet()
		if err != nil {
			return nil, err
		}
	}

	beaconSigner := signer.NewSimpleSigner(wallet, protection, beacon)

	return &LocalKeyManager{
		logger:            logger,
		wallet:            wallet,
		walletLock:        &sync.RWMutex{},
		signer:            beaconSigner,
		slashingProtector: NewSlashingProtector(logger, beacon, signerStore, protection),
		operatorDecrypter: operatorPrivKey,
		beaconConfig:      beacon,
	}, nil
}

// SignBeaconObject implements BeaconSigner. It checks the domain type, locks
// the wallet, casts obj to the type signatureDomain expects, and signs it with
// eth2-key-manager's signer, which checks and records attestations and blocks
// against slashing protection first.
//
// It returns the signature and the computed root on success.
func (km *LocalKeyManager) SignBeaconObject(
	_ context.Context,
	obj spectypes.HashRoot,
	domain phase0.Domain,
	pubKey phase0.BLSPubKey,
	_ phase0.Slot,
	signatureDomain phase0.DomainType,
) (spectypes.Signature, phase0.Root, error) {
	// slot is unused: the local signer derives the proposal slot it protects from the block object itself
	// (see signBeaconObject's Gloas case); the other domains don't need it.
	sig, rootSlice, err := km.signBeaconObject(obj, domain, pubKey, signatureDomain)
	if err != nil {
		return nil, phase0.Root{}, err
	}
	var root phase0.Root
	copy(root[:], rootSlice)
	return sig, root, nil
}

func (km *LocalKeyManager) signBeaconObject(
	obj spectypes.HashRoot,
	domain phase0.Domain,
	pubKey phase0.BLSPubKey,
	signatureDomain phase0.DomainType,
) (spectypes.Signature, []byte, error) {
	if err := checkDomainType(domain, signatureDomain); err != nil {
		return nil, nil, err
	}

	km.walletLock.RLock()
	defer km.walletLock.RUnlock()

	switch signatureDomain {
	case spectypes.DomainAttester:
		data, ok := obj.(*phase0.AttestationData)
		if !ok {
			return nil, nil, errors.New("could not cast obj to AttestationData")
		}
		return km.signer.SignBeaconAttestation(data, domain, pubKey[:])
	case spectypes.DomainProposer:
		// Every arm signs through eth2-key-manager's SignBlock (the typed ones via SignBeaconBlock /
		// SignBlindedBeaconBlock), which runs far-future check → slashing check → record → sign under
		// one per-account proposal lock, so two blocks of different types for the same share and slot
		// can't both pass the check.
		switch v := obj.(type) {
		case *capella.BeaconBlock:
			vBlock := &spec.VersionedBeaconBlock{
				Version: spec.DataVersionCapella,
				Capella: v,
			}
			return km.signer.SignBeaconBlock(vBlock, domain, pubKey[:])
		case *deneb.BeaconBlock:
			vBlock := &spec.VersionedBeaconBlock{
				Version: spec.DataVersionDeneb,
				Deneb:   v,
			}
			return km.signer.SignBeaconBlock(vBlock, domain, pubKey[:])
		case *electra.BeaconBlock:
			// Note: Fulu fork reuses electra.BeaconBlock type without structural changes.
			// We always use DataVersionElectra here, while RemoteKeyManager determines
			// version from slot for Web3Signer compatibility. This difference is acceptable
			// because eth2-key-manager uses the domain parameter (not Version field) for
			// signature computation, and the domain already contains fork-specific information.
			vBlock := &spec.VersionedBeaconBlock{
				Version: spec.DataVersionElectra,
				Electra: v,
			}
			return km.signer.SignBeaconBlock(vBlock, domain, pubKey[:])
		case *apiv1capella.BlindedBeaconBlock:
			vBlindedBlock := &api.VersionedBlindedBeaconBlock{
				Version: spec.DataVersionCapella,
				Capella: v,
			}
			return km.signer.SignBlindedBeaconBlock(vBlindedBlock, domain, pubKey[:])
		case *apiv1deneb.BlindedBeaconBlock:
			vBlindedBlock := &api.VersionedBlindedBeaconBlock{
				Version: spec.DataVersionDeneb,
				Deneb:   v,
			}
			return km.signer.SignBlindedBeaconBlock(vBlindedBlock, domain, pubKey[:])
		case *apiv1electra.BlindedBeaconBlock:
			// Note: Same as regular blocks - Fulu reuses Electra blinded block types
			vBlindedBlock := &api.VersionedBlindedBeaconBlock{
				Version: spec.DataVersionElectra,
				Electra: v,
			}
			return km.signer.SignBlindedBeaconBlock(vBlindedBlock, domain, pubKey[:])
		case *eth2gloas.BeaconBlock:
			// Gloas (ePBS) block: SignBeaconBlock has no Gloas arm, so call the generic SignBlock it
			// wraps. Key it to the block's own slot (what we sign), not the plumbed duty slot, so the
			// slashing DB reflects the signed content and the far-future bound applies to it.
			return km.signer.SignBlock(v, v.Slot, domain, pubKey[:])
		default:
			return nil, nil, fmt.Errorf("unexpected object type for proposer domain: %T", obj)
		}

	case spectypes.DomainVoluntaryExit:
		data, ok := obj.(*phase0.VoluntaryExit)
		if !ok {
			return nil, nil, errors.New("could not cast obj to VoluntaryExit")
		}
		return km.signer.SignVoluntaryExit(data, domain, pubKey[:])
	case spectypes.DomainAggregateAndProof:
		return km.signer.SignAggregateAndProof(obj, domain, pubKey[:])
	case spectypes.DomainSelectionProof:
		data, ok := obj.(spectypes.SSZUint64)
		if !ok {
			return nil, nil, errors.New("could not cast obj to SSZUint64")
		}

		return km.signer.SignSlot(phase0.Slot(data), domain, pubKey[:])
	case spectypes.DomainRandao:
		data, ok := obj.(spectypes.SSZUint64)
		if !ok {
			return nil, nil, errors.New("could not cast obj to SSZUint64")
		}

		return km.signer.SignEpoch(phase0.Epoch(data), domain, pubKey[:])
	case spectypes.DomainSyncCommittee:
		data, ok := obj.(spectypes.SSZBytes)
		if !ok {
			return nil, nil, errors.New("could not cast obj to SSZBytes")
		}
		return km.signer.SignSyncCommittee(data, domain, pubKey[:])
	case spectypes.DomainSyncCommitteeSelectionProof:
		data, ok := obj.(*altair.SyncAggregatorSelectionData)
		if !ok {
			return nil, nil, errors.New("could not cast obj to SyncAggregatorSelectionData")
		}
		return km.signer.SignSyncCommitteeSelectionData(data, domain, pubKey[:])
	case spectypes.DomainContributionAndProof:
		data, ok := obj.(*altair.ContributionAndProof)
		if !ok {
			return nil, nil, errors.New("could not cast obj to ContributionAndProof")
		}
		return km.signer.SignSyncCommitteeContributionAndProof(data, domain, pubKey[:])
	case spectypes.DomainApplicationBuilder:
		var data *api.VersionedValidatorRegistration
		switch v := obj.(type) {
		case *eth2apiv1.ValidatorRegistration:
			data = &api.VersionedValidatorRegistration{
				Version: spec.BuilderVersionV1,
				V1:      v,
			}
		default:
			return nil, nil, fmt.Errorf("obj type is unknown: %T", obj)
		}
		return km.signer.SignRegistration(data, domain, pubKey[:])
	case spectypes.DomainPTCAttester, spectypes.DomainProposerPreferences, spectypes.DomainBeaconBuilder, spectypes.DomainBuilderRequestAuth:
		// Gloas (ePBS) domains — a plain BLS signature over the SSZ root, no slashing protection (none is
		// in the slashing predicate): DomainPTCAttester (PTC payload attestation), DomainProposerPreferences
		// (proposer preferences), DomainBeaconBuilder (§6 blinded execution-payload envelope), and
		// DomainBuilderRequestAuth (builder-specs BuilderRequestAuth, the direct-builder request auth).
		return signSSZRoot(km.signer, obj, domain, pubKey[:])
	default:
		return nil, nil, errors.New("domain unknown")
	}
}

// signSSZRoot BLS-signs obj's SSZ signing root under domain, with no slashing protection. The
// underlying signer exposes only typed methods; SignAggregateAndProof is its generic HashRoot
// signer (it hashes any object), so it backs this until eth2-key-manager grows a dedicated root
// signer.
// TODO(gloas): swap to a purpose-named eth2-key-manager root signer once one exists.
func signSSZRoot(s signer.ValidatorSigner, obj spectypes.HashRoot, domain phase0.Domain, pubKey []byte) ([]byte, []byte, error) {
	return s.SignAggregateAndProof(obj, domain, pubKey)
}

func (km *LocalKeyManager) IsAttestationSlashable(pubKey phase0.BLSPubKey, attData *phase0.AttestationData) error {
	return km.slashingProtector.IsAttestationSlashable(pubKey, attData)
}

func (km *LocalKeyManager) IsBeaconBlockSlashable(pubKey phase0.BLSPubKey, slot phase0.Slot) error {
	return km.slashingProtector.IsBeaconBlockSlashable(pubKey, slot)
}

// BumpSlashingProtection implements KeyManager. It holds walletLock exclusively, since signing holds
// it shared for its whole check→record→sign. walletLock is node-wide, so a bump briefly blocks
// signing for every share, as AddShare does; bumps are short and rare (a cluster
// reactivation bumps each of its shares once).
func (km *LocalKeyManager) BumpSlashingProtection(pubKey phase0.BLSPubKey) error {
	km.walletLock.Lock()
	defer km.walletLock.Unlock()

	return km.slashingProtector.BumpSlashingProtection(pubKey)
}

func (km *LocalKeyManager) AttestedAfter(pubKey phase0.BLSPubKey, epoch phase0.Epoch) (bool, error) {
	return km.slashingProtector.AttestedAfter(pubKey, epoch)
}

func (km *LocalKeyManager) RetrieveHighestAttestation(pubKey phase0.BLSPubKey) (*phase0.AttestationData, bool, error) {
	return km.slashingProtector.RetrieveHighestAttestation(pubKey)
}

func (km *LocalKeyManager) RetrieveHighestProposal(pubKey phase0.BLSPubKey) (phase0.Slot, bool, error) {
	return km.slashingProtector.RetrieveHighestProposal(pubKey)
}

func (km *LocalKeyManager) ListAccounts() ([]core.ValidatorAccount, error) {
	return km.slashingProtector.ListAccounts()
}

// AddShare decrypts encryptedPrivKey with the operatorDecrypter, verifies that
// it matches pubKey, bumps the share's slashing records, and saves the share to
// the local wallet.
func (km *LocalKeyManager) AddShare(
	_ context.Context,
	encryptedPrivKey []byte,
	pubKey phase0.BLSPubKey,
) error {
	return km.addShare(encryptedPrivKey, pubKey, true)
}

// RestoreShare is AddShare without the bump (see KeyManager.RestoreShare).
func (km *LocalKeyManager) RestoreShare(
	_ context.Context,
	encryptedPrivKey []byte,
	pubKey phase0.BLSPubKey,
) error {
	return km.addShare(encryptedPrivKey, pubKey, false)
}

func (km *LocalKeyManager) addShare(encryptedPrivKey []byte, pubKey phase0.BLSPubKey, bump bool) error {
	km.walletLock.Lock()
	defer km.walletLock.Unlock()

	sharePrivKeyHex, err := km.operatorDecrypter.Decrypt(encryptedPrivKey)
	if err != nil {
		return ssvsigner.ShareDecryptionError{Err: fmt.Errorf("decrypt: %w", err)}
	}

	sharePrivKey := &bls.SecretKey{}
	if err := sharePrivKey.SetHexString(string(sharePrivKeyHex)); err != nil {
		return ssvsigner.ShareDecryptionError{Err: fmt.Errorf("decode hex: %w", err)}
	}

	if sharePrivKey.IsZero() {
		return ssvsigner.ShareDecryptionError{Err: errors.New("share private key is zero")}
	}

	if !bytes.Equal(sharePrivKey.GetPublicKey().Serialize(), pubKey[:]) {
		return ssvsigner.ShareDecryptionError{Err: errors.New("share private key does not match public key")}
	}

	if bump {
		// Bump through the protector: the walletLock held here already excludes signing, and
		// km.BumpSlashingProtection would take it again and deadlock.
		if err := km.slashingProtector.BumpSlashingProtection(pubKey); err != nil {
			return fmt.Errorf("could not bump slashing protection: %w", err)
		}
	}

	acc, err := km.wallet.AccountByPublicKey(hex.EncodeToString(pubKey[:]))
	if err != nil && !isAccountNotFound(err) {
		return fmt.Errorf("could not check share existence: %w", err)
	}

	if acc == nil {
		// The wallet can't join the event handler's transaction, so the account is saved right
		// away. If that transaction rolls back, the node crashes and reprocesses the event, finding
		// the account already saved.
		if err := km.saveAccount(sharePrivKey); err != nil {
			return fmt.Errorf("save account: %w", err)
		}
	}

	return nil
}

// RemoveShare removes the share from the local wallet and returns an error on any storage issue.
// The share's slashing records are kept on purpose (see KeyManager.RemoveShare).
func (km *LocalKeyManager) RemoveShare(_ context.Context, pubKey phase0.BLSPubKey) error {
	km.walletLock.Lock()
	defer km.walletLock.Unlock()

	pubKeyHex := hex.EncodeToString(pubKey[:]) // pubKey.String() would add the "0x" prefix so we cannot use it
	acc, err := km.wallet.AccountByPublicKey(pubKeyHex)
	if err != nil && !isAccountNotFound(err) {
		return fmt.Errorf("could not check share existence: %w", err)
	}
	if acc != nil {
		// The wallet can't join the event handler's transaction, so the account is deleted right
		// away. If that transaction rolls back, the node crashes and reprocesses the event, finding
		// the account already gone.
		if err := km.wallet.DeleteAccountByPublicKey(pubKeyHex); err != nil {
			return fmt.Errorf("could not delete share: %w", err)
		}
	}
	return nil
}

// isAccountNotFound reports whether an AccountByPublicKey error means a missing account rather than
// a failed lookup: hd.ErrAccountNotFound if the wallet's index lacks the key, or errAccountNotFound
// if the index has it but the account is gone (e.g. DeleteAccountByPublicKey deleted the account
// but didn't get to save the wallet). The wallet is always an hd.Wallet: OpenWallet decodes any
// stored wallet as one, even the ND wallet that the key vault creates.
func isAccountNotFound(err error) bool {
	return errors.Is(err, hd.ErrAccountNotFound) || errors.Is(err, errAccountNotFound)
}

func (km *LocalKeyManager) saveAccount(privKey *bls.SecretKey) error {
	key, err := core.NewHDKeyFromPrivateKey(privKey.Serialize(), "")
	if err != nil {
		// Not exposing the internal error to prevent leaking private key details.
		return fmt.Errorf("could not generate HDKey")
	}
	account := wallets.NewValidatorAccount("", key, nil, "", nil)
	if err := km.wallet.AddValidatorAccount(account); err != nil {
		return fmt.Errorf("add validator account to wallet: %w", err)
	}
	return nil
}
