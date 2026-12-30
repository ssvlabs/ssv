package ekm

import (
	"context"
	"errors"
	"fmt"
	"sync"

	eth2apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/altair"
	"github.com/attestantio/go-eth2-client/spec/electra"
	eth2gloas "github.com/attestantio/go-eth2-client/spec/gloas"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ssvlabs/eth2-key-manager/signer"
	slashingprotection "github.com/ssvlabs/eth2-key-manager/slashing_protection"
	"go.uber.org/zap"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/ssvsigner"
	"github.com/ssvlabs/ssv/ssvsigner/keys"
	"github.com/ssvlabs/ssv/ssvsigner/web3signer"
)

// ErrEnvelopeSigningUnsupported is the remote signer's refusal to sign a self-built execution-payload
// envelope, which it never can (see prepareSignRequest).
var ErrEnvelopeSigningUnsupported = errors.New("execution payload envelope signing is not supported by the remote signer: operators sign the blinded envelope, while Web3Signer needs the full execution payload, which only the operator that built it holds")

// RemoteKeyManager implements KeyManager by delegating signing operations to
// a remote signing service (via signerClient). Validator shares are
// registered or removed on the remote side, while minimal slashing protection
// data is still maintained locally to prevent slashable requests.
//
// RemoteKeyManager doesn't use operator private key as it's stored externally in the remote signer.
type RemoteKeyManager struct {
	logger       *zap.Logger
	beaconConfig BeaconNetwork
	genesisRoot  phase0.Root
	signerClient signerClient

	getOperatorId     func() spectypes.OperatorID
	operatorPubKey    keys.OperatorPublicKey
	signLocksMu       sync.RWMutex
	signLocks         map[signKey]*sync.RWMutex
	slashingProtector slashingProtector
}

type signerClient interface {
	ListValidators(ctx context.Context) ([]phase0.BLSPubKey, error)
	AddValidators(ctx context.Context, shares ...ssvsigner.ShareKeys) ([]web3signer.Status, error)
	RemoveValidators(ctx context.Context, pubKeys ...phase0.BLSPubKey) (statuses []web3signer.Status, err error)
	Sign(ctx context.Context, sharePubKey phase0.BLSPubKey, payload web3signer.SignRequest) (phase0.BLSSignature, error)
	OperatorIdentity(ctx context.Context) (string, error)
	OperatorSign(ctx context.Context, payload []byte) ([]byte, error)
}

// NewRemoteKeyManager returns a RemoteKeyManager that fetches the operator's public
// identity from the signerClient, sets up local slashing protection, and uses
// the provided consensusClient to get the current fork/genesis for sign requests.
func NewRemoteKeyManager(
	ctx context.Context,
	logger *zap.Logger,
	beacon BeaconNetwork,
	signerClient signerClient,
	db Database,
	getOperatorId func() spectypes.OperatorID,
) (*RemoteKeyManager, error) {
	signerStore := NewSignerStorage(db, beacon.NetworkName(), logger)
	protection := slashingprotection.NewNormalProtection(signerStore)

	operatorPubKeyString, err := signerClient.OperatorIdentity(ctx)
	if err != nil {
		return nil, fmt.Errorf("get operator identity: %w", err)
	}

	operatorPubKey, err := keys.PublicKeyFromString(operatorPubKeyString)
	if err != nil {
		return nil, fmt.Errorf("extract operator public key: %w", err)
	}

	return &RemoteKeyManager{
		logger:            logger,
		beaconConfig:      beacon,
		genesisRoot:       beacon.GenesisRoot(),
		signerClient:      signerClient,
		slashingProtector: NewSlashingProtector(logger, beacon, signerStore, protection),
		getOperatorId:     getOperatorId,
		operatorPubKey:    operatorPubKey,
		signLocks:         map[signKey]*sync.RWMutex{},
	}, nil
}

// AddShare registers a validator share with the remote service via signerClient.AddValidators
// and then bumps the share's local slashing records (BumpSlashingProtection). If remote or local
// operations fail, returns an error.
func (km *RemoteKeyManager) AddShare(
	ctx context.Context,
	encryptedPrivKey []byte,
	pubKey phase0.BLSPubKey,
) error {
	shareKeys := ssvsigner.ShareKeys{
		EncryptedPrivKey: hexutil.Bytes(encryptedPrivKey),
		PubKey:           pubKey,
	}

	// Add the share to the signer before bumping its slashing records (below): a malformed share fails
	// here and leaves no records, as in LocalKeyManager, which validates first.
	statuses, err := km.signerClient.AddValidators(ctx, shareKeys)
	if err != nil {
		return fmt.Errorf("add validator: %w", err)
	}

	for _, status := range statuses {
		switch status {
		case web3signer.StatusImported:

		case web3signer.StatusDuplicated:
			// Not a failure: the signer already has the key. The node adds a share again when it repeats a
			// block (the response or the event handler's transaction was lost) or syncs the registry from
			// scratch.
			km.logger.Debug("the remote signer already has the share key", zap.Stringer("share_pubkey", pubKey))

		default:
			return fmt.Errorf("unexpected status %s", status)
		}
	}

	if err := km.BumpSlashingProtection(pubKey); err != nil {
		return fmt.Errorf("could not bump slashing protection: %w", err)
	}

	return nil
}

// RemoveShare unregisters a validator share with the remote service. If the remote operation
// fails, returns an error. The share's local slashing records are kept on purpose
// (see KeyManager.RemoveShare).
func (km *RemoteKeyManager) RemoveShare(ctx context.Context, pubKey phase0.BLSPubKey) error {
	statuses, err := km.signerClient.RemoveValidators(ctx, pubKey)
	if err != nil {
		return fmt.Errorf("remove validator: %w", err)
	}

	for _, status := range statuses {
		switch status {
		case web3signer.StatusDeleted:

		case web3signer.StatusNotFound, web3signer.StatusNotActive:
			// Not a failure: the signer doesn't have the key any more. The node removes a share again when it
			// repeats a block (see AddShare). Web3Signer answers not_active instead of not_found if it holds
			// slashing protection data for the key, as it does for every key that has signed.
			km.logger.Debug("the remote signer doesn't have the share key to remove", zap.Stringer("share_pubkey", pubKey))

		default:
			return fmt.Errorf("unexpected status %s", status)
		}
	}

	return nil
}

// RemoveLeftoverShares removes the share keys that this key manager added to the remote signer, except those
// in registered: the operator's shares in the registry, including the ones of liquidated validators. It
// returns the removed keys, even along with an error.
//
// A key is left over when the registry is dropped and the next sync refuses its validator: no event removes
// the share then.
//
// Local slashing records tell which keys this key manager added: AddShare writes them, and RemoveShare keeps
// them. Keys without them belong to other users of the signer and stay. Nodes that run the same operator on
// one signer can't be told apart this way: if one drops a validator, it removes the key for all of them.
//
// Call it only while no registry event is handled: a share added after registered was read would lose its
// key.
func (km *RemoteKeyManager) RemoveLeftoverShares(ctx context.Context, registered []phase0.BLSPubKey) ([]phase0.BLSPubKey, error) {
	remoteKeys, err := km.signerClient.ListValidators(ctx)
	if err != nil {
		return nil, fmt.Errorf("list validators: %w", err)
	}

	isRegistered := make(map[phase0.BLSPubKey]bool, len(registered))
	for _, pubKey := range registered {
		isRegistered[pubKey] = true
	}

	var leftover []phase0.BLSPubKey
	for _, pubKey := range remoteKeys {
		if isRegistered[pubKey] {
			continue
		}
		_, added, err := km.slashingProtector.RetrieveHighestAttestation(pubKey)
		if err != nil {
			return nil, fmt.Errorf("retrieve highest attestation of share %s: %w", pubKey, err)
		}
		if added {
			leftover = append(leftover, pubKey)
		}
	}

	// A key that can't be removed doesn't stop the rest: Web3Signer, for example, refuses to delete a key that
	// it didn't get through its key manager API. One request for all keys wouldn't be faster, as Web3Signer takes
	// the same time per key, and could run into the request timeout.
	var removed []phase0.BLSPubKey
	var firstErr error
	for _, pubKey := range leftover {
		if err := km.RemoveShare(ctx, pubKey); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("share %s: %w", pubKey, err)
			}
			if ctx.Err() != nil {
				break
			}
			continue
		}
		km.logger.Debug("removed a leftover share key from the remote signer", zap.Stringer("share_pubkey", pubKey))
		removed = append(removed, pubKey)
	}

	if firstErr != nil {
		return removed, fmt.Errorf("removed %d of %d leftover shares, first error: %w", len(removed), len(leftover), firstErr)
	}
	return removed, nil
}

func (km *RemoteKeyManager) IsAttestationSlashable(pubKey phase0.BLSPubKey, attData *phase0.AttestationData) error {
	attLock := km.lock(pubKey, lockAttestation)
	attLock.Lock()
	defer attLock.Unlock()

	return km.slashingProtector.IsAttestationSlashable(pubKey, attData)
}

func (km *RemoteKeyManager) IsBeaconBlockSlashable(pubKey phase0.BLSPubKey, slot phase0.Slot) error {
	propLock := km.lock(pubKey, lockProposal)
	propLock.Lock()
	defer propLock.Unlock()

	return km.slashingProtector.IsBeaconBlockSlashable(pubKey, slot)
}

// BumpSlashingProtection implements KeyManager. It holds the share's attestation and proposal
// locks, which signing holds for its check→record.
func (km *RemoteKeyManager) BumpSlashingProtection(pubKey phase0.BLSPubKey) error {
	attLock := km.lock(pubKey, lockAttestation)
	attLock.Lock()
	defer attLock.Unlock()

	propLock := km.lock(pubKey, lockProposal)
	propLock.Lock()
	defer propLock.Unlock()

	return km.slashingProtector.BumpSlashingProtection(pubKey)
}

// SignBeaconObject checks the domain type and, for attestations and blocks, checks and records them
// against the local slashing protection, then has the remote service sign. It returns the signature
// and the computed signing root.
func (km *RemoteKeyManager) SignBeaconObject(
	ctx context.Context,
	obj spectypes.HashRoot,
	domain phase0.Domain,
	sharePubkey phase0.BLSPubKey,
	slot phase0.Slot,
	signatureDomain phase0.DomainType,
) (spectypes.Signature, phase0.Root, error) {
	req, root, err := km.prepareSignRequest(obj, domain, sharePubkey, slot, signatureDomain)
	if err != nil {
		return nil, phase0.Root{}, err
	}

	sig, err := km.signerClient.Sign(ctx, sharePubkey, req)
	if err != nil {
		return nil, phase0.Root{}, fmt.Errorf("remote signer: %w", err)
	}

	return sig[:], root, nil
}

func (km *RemoteKeyManager) prepareSignRequest(
	obj spectypes.HashRoot,
	domain phase0.Domain,
	sharePubkey phase0.BLSPubKey,
	slot phase0.Slot,
	signatureDomain phase0.DomainType,
) (web3signer.SignRequest, phase0.Root, error) {
	// The request type (and so the remote slashing check) is picked by signatureDomain while the
	// signing root is computed under domain; refuse a pair that disagrees.
	if err := checkDomainType(domain, signatureDomain); err != nil {
		return web3signer.SignRequest{}, phase0.Root{}, err
	}

	epoch := km.beaconConfig.EstimatedEpochAtSlot(slot)
	// fork_info and the fork-versioned request bodies (BLOCK_V2 and the Gloas ones) carry the fork at the
	// slot (see GetForkInfo).
	version, fork := km.beaconConfig.ForkAtEpoch(epoch)

	req := web3signer.SignRequest{
		ForkInfo: web3signer.ForkInfo{
			Fork:                  fork,
			GenesisValidatorsRoot: km.genesisRoot,
		},
	}

	switch signatureDomain {
	case spectypes.DomainAttester:
		val := km.lock(sharePubkey, lockAttestation)
		val.Lock()
		defer val.Unlock()

		data, err := km.handleDomainAttester(obj, sharePubkey)
		if err != nil {
			return web3signer.SignRequest{}, phase0.Root{}, err
		}

		req.Type = web3signer.TypeAttestation
		req.Attestation = data

	case spectypes.DomainProposer:
		val := km.lock(sharePubkey, lockProposal)
		val.Lock()
		defer val.Unlock()

		block, err := km.handleDomainProposer(obj, version, sharePubkey)
		if err != nil {
			return web3signer.SignRequest{}, phase0.Root{}, err
		}

		req.Type = web3signer.TypeBlockV2
		req.BeaconBlock = block

	case spectypes.DomainVoluntaryExit:
		data, ok := obj.(*phase0.VoluntaryExit)
		if !ok {
			return web3signer.SignRequest{}, phase0.Root{}, errors.New("could not cast obj to VoluntaryExit")
		}

		// EIP-7044 pins voluntary exits to the Capella domain. Override the current fork
		// (from GetForkInfo) with Capella to match the signing_root computed below; else a
		// signer that doesn't apply EIP-7044 (e.g. a wrong Web3Signer --network) rejects it.
		forkInfo, err := km.voluntaryExitForkInfo()
		if err != nil {
			return web3signer.SignRequest{}, phase0.Root{}, err
		}
		req.ForkInfo = forkInfo

		req.Type = web3signer.TypeVoluntaryExit
		req.VoluntaryExit = data

	case spectypes.DomainAggregateAndProof:
		switch v := obj.(type) {
		case *phase0.AggregateAndProof:
			req.AggregateAndProof = &web3signer.AggregateAndProof{
				Phase0: v,
			}
		case *electra.AggregateAndProof:
			req.AggregateAndProof = &web3signer.AggregateAndProof{
				Electra: v,
			}
		case *eth2gloas.AggregateAndProof:
			req.AggregateAndProof = &web3signer.AggregateAndProof{
				Gloas: v,
			}
		default:
			return web3signer.SignRequest{}, phase0.Root{}, fmt.Errorf("obj type is unknown: %T", obj)
		}
		req.Type = req.AggregateAndProof.RequestType()

	case spectypes.DomainSelectionProof:
		data, ok := obj.(spectypes.SSZUint64)
		if !ok {
			return web3signer.SignRequest{}, phase0.Root{}, errors.New("could not cast obj to SSZUint64")
		}

		req.Type = web3signer.TypeAggregationSlot
		req.AggregationSlot = &web3signer.AggregationSlot{Slot: phase0.Slot(data)}

	case spectypes.DomainRandao:
		data, ok := obj.(spectypes.SSZUint64)
		if !ok {
			return web3signer.SignRequest{}, phase0.Root{}, errors.New("could not cast obj to SSZUint64")
		}

		req.Type = web3signer.TypeRandaoReveal
		req.RandaoReveal = &web3signer.RandaoReveal{Epoch: phase0.Epoch(data)}

	case spectypes.DomainSyncCommittee:
		val := km.lock(sharePubkey, lockSyncCommittee)
		val.Lock()
		defer val.Unlock()

		data, ok := obj.(spectypes.SSZBytes)
		if !ok {
			return web3signer.SignRequest{}, phase0.Root{}, errors.New("could not cast obj to SSZBytes")
		}

		req.Type = web3signer.TypeSyncCommitteeMessage
		req.SyncCommitteeMessage = &web3signer.SyncCommitteeMessage{
			BeaconBlockRoot: phase0.Root(data),
			Slot:            slot,
		}

	case spectypes.DomainSyncCommitteeSelectionProof:
		val := km.lock(sharePubkey, lockSyncCommitteeSelectionData)
		val.Lock()
		defer val.Unlock()

		data, ok := obj.(*altair.SyncAggregatorSelectionData)
		if !ok {
			return web3signer.SignRequest{}, phase0.Root{}, errors.New("could not cast obj to SyncAggregatorSelectionData")
		}

		req.Type = web3signer.TypeSyncCommitteeSelectionProof
		req.SyncAggregatorSelectionData = &web3signer.SyncCommitteeAggregatorSelection{
			Slot:              data.Slot,
			SubcommitteeIndex: phase0.CommitteeIndex(data.SubcommitteeIndex),
		}

	case spectypes.DomainContributionAndProof:
		val := km.lock(sharePubkey, lockSyncCommitteeSelectionAndProof)
		val.Lock()
		defer val.Unlock()

		data, ok := obj.(*altair.ContributionAndProof)
		if !ok {
			return web3signer.SignRequest{}, phase0.Root{}, errors.New("could not cast obj to ContributionAndProof")
		}

		req.Type = web3signer.TypeSyncCommitteeContributionAndProof
		req.ContributionAndProof = data

	case spectypes.DomainApplicationBuilder:
		data, ok := obj.(*eth2apiv1.ValidatorRegistration)
		if !ok {
			return web3signer.SignRequest{}, phase0.Root{}, errors.New("could not cast obj to ValidatorRegistration")
		}

		// The application-builder domain is fixed to the genesis fork, independent of the
		// current fork. Pin it to match the signing_root computed below, mirroring the
		// voluntary-exit case (a no-op for a correct signer, which derives the domain itself).
		forkInfo, err := km.genesisDomainForkInfo()
		if err != nil {
			return web3signer.SignRequest{}, phase0.Root{}, err
		}
		req.ForkInfo = forkInfo

		req.Type = web3signer.TypeValidatorRegistration
		req.ValidatorRegistration = data

	case spectypes.DomainPTCAttester:
		data, ok := obj.(*eth2gloas.PayloadAttestationData)
		if !ok {
			return web3signer.SignRequest{}, phase0.Root{}, errors.New("could not cast obj to PayloadAttestationData")
		}

		req.Type = web3signer.TypePayloadAttestationMessage
		req.PayloadAttestationMessage = &web3signer.VersionedRequest[*eth2gloas.PayloadAttestationData]{
			Version: web3signer.DataVersion(version),
			Data:    data,
		}

	case spectypes.DomainProposerPreferences:
		data, ok := obj.(*eth2gloas.ProposerPreferences)
		if !ok {
			return web3signer.SignRequest{}, phase0.Root{}, errors.New("could not cast obj to ProposerPreferences")
		}

		req.Type = web3signer.TypeProposerPreferences
		req.ProposerPreferences = &web3signer.VersionedRequest[*eth2gloas.ProposerPreferences]{
			Version: web3signer.DataVersion(version),
			Data:    data,
		}

	case spectypes.DomainBeaconBuilder:
		// Web3Signer's EXECUTION_PAYLOAD_ENVELOPE request takes the full execution payload, but operators sign
		// the blinded envelope, and only the one that built the payload holds it (SIP #94 §6). So a remote
		// signer counts against f like an offline operator: the cluster reveals a self-built payload only while
		// at most f of its operators sign remotely or are offline.
		// TODO(gloas): sign it once the remote-signing API takes the blinded envelope (#3000).
		return web3signer.SignRequest{}, phase0.Root{}, ErrEnvelopeSigningUnsupported

	case spectypes.DomainBuilderRequestAuth:
		data, ok := obj.(*eth2gloas.BuilderRequestAuth)
		if !ok {
			return web3signer.SignRequest{}, phase0.Root{}, errors.New("could not cast obj to BuilderRequestAuth")
		}

		// Genesis-style like the application-builder domain (genesis fork version, zero genesis validators
		// root), so Web3Signer needs no fork_info; pin it anyway to match the signing_root computed below.
		forkInfo, err := km.genesisDomainForkInfo()
		if err != nil {
			return web3signer.SignRequest{}, phase0.Root{}, err
		}
		req.ForkInfo = forkInfo

		req.Type = web3signer.TypeBuilderRequestAuth
		req.BuilderRequestAuth = &web3signer.VersionedRequest[*eth2gloas.BuilderRequestAuth]{
			Version: web3signer.DataVersion(version),
			Data:    data,
		}

	default:
		return web3signer.SignRequest{}, phase0.Root{}, errors.New("domain unknown")
	}

	root, err := spectypes.ComputeETHSigningRoot(obj, domain)
	if err != nil {
		return web3signer.SignRequest{}, phase0.Root{}, fmt.Errorf("compute root: %w", err)
	}
	req.SigningRoot = root

	return req, root, nil
}

func (km *RemoteKeyManager) handleDomainAttester(
	obj spectypes.HashRoot,
	sharePubkey phase0.BLSPubKey,
) (*phase0.AttestationData, error) {
	data, ok := obj.(*phase0.AttestationData)
	if !ok {
		return nil, errors.New("could not cast obj to AttestationData")
	}

	if !signer.IsValidFarFutureEpoch(km.beaconConfig, data.Target.Epoch) {
		return nil, fmt.Errorf("target epoch too far into the future")
	}
	if !signer.IsValidFarFutureEpoch(km.beaconConfig, data.Source.Epoch) {
		return nil, fmt.Errorf("source epoch too far into the future")
	}

	if err := km.slashingProtector.IsAttestationSlashable(sharePubkey, data); err != nil {
		return nil, err
	}

	if err := km.slashingProtector.UpdateHighestAttestation(sharePubkey, data); err != nil {
		return nil, err
	}

	return data, nil
}

func (km *RemoteKeyManager) handleDomainProposer(
	obj spectypes.HashRoot,
	version spec.DataVersion,
	sharePubkey phase0.BLSPubKey,
) (*web3signer.BeaconBlockData, error) {
	ret, err := web3signer.ConvertBlockToBeaconBlockData(obj, version)
	if err != nil {
		return nil, err
	}

	blockSlot := ret.BlockHeader.Slot

	if !signer.IsValidFarFutureSlot(km.beaconConfig, blockSlot) {
		return nil, fmt.Errorf("proposed block slot too far into the future")
	}

	if err := km.slashingProtector.IsBeaconBlockSlashable(sharePubkey, blockSlot); err != nil {
		return nil, err
	}

	if err := km.slashingProtector.UpdateHighestProposal(sharePubkey, blockSlot); err != nil {
		return nil, err
	}

	return ret, nil
}

// GetForkInfo returns the ForkInfo for the epoch's active fork, Gloas included. Web3Signer derives the
// signing domain from it, so a Gloas epoch must carry the Gloas fork.
//
// The Gloas requests (block, aggregate, PTC, proposer preferences, request auth) need Web3Signer 26.9.0+
// with the network's Gloas fork in its schedule. Per the Web3Signer and Teku sources, the older request
// types keep working on Gloas even with an older Web3Signer: it only hashes the fork version into the
// domain, and its AttestationData schema keeps the §2 payload-status index.
func (km *RemoteKeyManager) GetForkInfo(epoch phase0.Epoch) web3signer.ForkInfo {
	_, currentFork := km.beaconConfig.ForkAtEpoch(epoch)

	return web3signer.ForkInfo{
		Fork:                  currentFork,
		GenesisValidatorsRoot: km.genesisRoot,
	}
}

// voluntaryExitForkInfo returns ForkInfo pinned to the Capella fork, as EIP-7044 requires for
// voluntary exits. See the DomainVoluntaryExit case in prepareSignRequest.
func (km *RemoteKeyManager) voluntaryExitForkInfo() (web3signer.ForkInfo, error) {
	capellaFork, ok := km.beaconConfig.ForkAtVersion(spec.DataVersionCapella)
	if !ok {
		return web3signer.ForkInfo{}, errors.New("capella fork not configured")
	}

	return web3signer.ForkInfo{
		Fork:                  &capellaFork,
		GenesisValidatorsRoot: km.genesisRoot,
	}, nil
}

// genesisDomainForkInfo returns ForkInfo pinned to the genesis fork and an empty genesis validators root,
// matching the genesis-style builder domains (application builder, builder request auth).
func (km *RemoteKeyManager) genesisDomainForkInfo() (web3signer.ForkInfo, error) {
	genesisFork, ok := km.beaconConfig.ForkAtVersion(spec.DataVersionPhase0)
	if !ok {
		return web3signer.ForkInfo{}, errors.New("genesis fork not configured")
	}

	return web3signer.ForkInfo{
		Fork:                  &genesisFork,
		GenesisValidatorsRoot: phase0.Root{},
	}, nil
}

func (km *RemoteKeyManager) Sign(payload []byte) ([]byte, error) {
	return km.signerClient.OperatorSign(context.Background(), payload) // TODO: use context
}

func (km *RemoteKeyManager) Public() keys.OperatorPublicKey {
	return km.operatorPubKey
}

func (km *RemoteKeyManager) SignSSVMessage(ssvMsg *spectypes.SSVMessage) ([]byte, error) {
	encodedMsg, err := ssvMsg.Encode()
	if err != nil {
		return nil, err
	}

	return km.signerClient.OperatorSign(context.Background(), encodedMsg) // TODO: use context
}

func (km *RemoteKeyManager) GetOperatorID() spectypes.OperatorID {
	return km.getOperatorId()
}

type lockOperation int

const (
	lockAttestation lockOperation = iota
	lockProposal
	lockSyncCommittee
	lockSyncCommitteeSelectionData
	lockSyncCommitteeSelectionAndProof
)

type signKey struct {
	pubkey    phase0.BLSPubKey
	operation lockOperation
}

func (km *RemoteKeyManager) lock(sharePubkey phase0.BLSPubKey, operation lockOperation) *sync.RWMutex {
	km.signLocksMu.Lock()
	defer km.signLocksMu.Unlock()

	key := signKey{
		pubkey:    sharePubkey,
		operation: operation,
	}
	if val, ok := km.signLocks[key]; ok {
		return val
	}

	km.signLocks[key] = &sync.RWMutex{}
	return km.signLocks[key]
}
