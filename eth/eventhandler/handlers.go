package eventhandler

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"iter"
	"slices"
	"time"

	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/ssvsigner"

	"github.com/ssvlabs/ssv/eth/contract"
	"github.com/ssvlabs/ssv/eth/sharepop"
	"github.com/ssvlabs/ssv/observability/log/fields"
	"github.com/ssvlabs/ssv/operator/duties"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	registrystorage "github.com/ssvlabs/ssv/registry/storage"
	"github.com/ssvlabs/ssv/storage/basedb"
)

// encryptedKeyLength is the width of one share ciphertext (RSA-2048) in sharesData.
const encryptedKeyLength = sharepop.EncryptedKeyLength

// contractParticipationDelay is the number of epochs after contract registration or reactivation
// in which the validator can start participating.
const contractParticipationDelay phase0.Epoch = 1

var (
	ErrOperatorPubkeyAlreadyExists  = fmt.Errorf("operator public key already exists")
	ErrOperatorIDAlreadyExists      = fmt.Errorf("operator ID already exists")
	ErrOperatorDataNotFound         = fmt.Errorf("operator data not found")
	ErrIncorrectSharesLength        = fmt.Errorf("shares length is not correct")
	ErrSignatureVerification        = fmt.Errorf("signature verification failed")
	ErrShareBelongsToDifferentOwner = fmt.Errorf("share already exists and belongs to different owner")
	ErrValidatorShareNotFound       = fmt.Errorf("validator share not found")
	ErrSharePubKeyInUse             = fmt.Errorf("share public key is already used by another validator")
	ErrSharePoPRequired             = fmt.Errorf("share proof of possession is required")
	ErrSharePoPVerification         = fmt.Errorf("share proof of possession verification failed")
)

// TODO: make sure all handlers are tested properly:
// set up a mock DB where we test that after running the handler we check that the DB state is as expected

func (eh *EventHandler) handleOperatorAdded(txn basedb.Txn, event *contract.ContractOperatorAdded) error {
	logger := eh.logger.With(
		fields.EventName(OperatorAdded),
		fields.TxHash(event.Raw.TxHash),
		fields.OperatorID(event.OperatorId),
		fields.Owner(event.Owner),
		fields.OperatorPubKey(string(event.PublicKey)),
	)
	logger.Debug("processing event")

	od := &registrystorage.OperatorData{
		PublicKey:    string(event.PublicKey),
		OwnerAddress: event.Owner,
		ID:           event.OperatorId,
	}

	// throw an error if operator with the same operator id already exists
	existsById, err := eh.nodeStorage.OperatorsExist(txn, []spectypes.OperatorID{event.OperatorId})
	if err != nil {
		return fmt.Errorf("could not check if operator exists: %w", err)
	}
	if existsById {
		logger.Warn("malformed event: operator ID already exists")
		return &MalformedEventError{Err: ErrOperatorIDAlreadyExists}
	}

	// throw an error if there is an existing operator with the same public key
	operatorData, pubkeyExists, err := eh.nodeStorage.GetOperatorDataByPubKey(txn, string(event.PublicKey))
	if err != nil {
		return fmt.Errorf("could not get operator data by public key: %w", err)
	}
	if pubkeyExists {
		logger.Warn("malformed event: operator public key already exists",
			fields.OperatorPubKey(operatorData.PublicKey))
		return &MalformedEventError{Err: ErrOperatorPubkeyAlreadyExists}
	}

	exists, err := eh.nodeStorage.SaveOperatorData(txn, od)
	if err != nil {
		return fmt.Errorf("save operator data: %w", err)
	}
	if exists {
		logger.Debug("operator data already exists")
		return nil
	}

	if string(event.PublicKey) == eh.operatorDataStore.GetOperatorData().PublicKey {
		eh.operatorDataStore.SetOperatorData(od)
		logger = logger.With(zap.Bool("own_operator", true))
	}

	logger.Debug("processed event")

	return nil
}

func (eh *EventHandler) handleOperatorRemoved(txn basedb.Txn, event *contract.ContractOperatorRemoved) error {
	logger := eh.logger.With(
		fields.EventName(OperatorRemoved),
		fields.TxHash(event.Raw.TxHash),
		fields.OperatorID(event.OperatorId),
	)
	logger.Debug("processing event")

	od, found, err := eh.nodeStorage.GetOperatorData(txn, event.OperatorId)
	if err != nil {
		return fmt.Errorf("could not get operator data: %w", err)
	}
	if !found || od == nil {
		logger.Warn("malformed event: could not find operator data")
		return &MalformedEventError{Err: ErrOperatorDataNotFound}
	}

	logger = logger.With(
		fields.OperatorPubKey(od.PublicKey),
		fields.Owner(od.OwnerAddress),
	)

	// Permanently remove operator data to prevent further message validation.
	if err := eh.nodeStorage.DeleteOperatorData(txn, event.OperatorId); err != nil {
		return fmt.Errorf("could not delete operator data: %w", err)
	}

	logger.Debug("processed event")
	return nil
}

func (eh *EventHandler) handleValidatorAdded(
	ctx context.Context,
	txn basedb.Txn,
	event *contract.ContractValidatorAdded,
	popActive bool,
) (ownShare *ssvtypes.SSVShare, err error) {
	selfOperatorID := eh.operatorDataStore.GetOperatorID()
	logger := eh.logger.With(
		fields.EventName(ValidatorAdded),
		fields.TxHash(event.Raw.TxHash),
		fields.Owner(event.Owner),
		fields.OperatorIDs(event.OperatorIds),
		fields.Validator(event.PublicKey),
		zap.Bool("own_validator", selfOperatorID != 0 && slices.Contains(event.OperatorIds, selfOperatorID)),
	)

	// Get the expected nonce.
	nonce, nonceErr := eh.nodeStorage.GetNextNonce(txn, event.Owner)
	if nonceErr != nil {
		return nil, fmt.Errorf("failed to get next nonce: %w", nonceErr)
	}

	// Bump nonce. This transaction would be reverted later if the handling fails,
	// unless the failure is due to a malformed event.
	if err := eh.nodeStorage.BumpNonce(txn, event.Owner); err != nil {
		return nil, err
	}

	if err := validateOperators(event.OperatorIds); err != nil {
		logger.Warn("malformed event: invalid operators", zap.Error(err))
		return nil, &MalformedEventError{Err: err}
	}

	operatorsExist, err := eh.nodeStorage.OperatorsExist(txn, event.OperatorIds)
	if err != nil {
		return nil, fmt.Errorf("look up operators: %w", err)
	}
	if !operatorsExist {
		logger.Warn("malformed event: not all operators exist")
		return nil, &MalformedEventError{Err: ErrOperatorDataNotFound}
	}

	// The layout follows from the length. Which layout the event may use follows from the share PoP
	// fork rule at the event's block (popActive, resolved per block by processBlockEvents before it
	// opens txn), never from the wall clock.
	operatorCount := len(event.OperatorIds)
	sharesData, err := sharepop.Parse(event.Shares, operatorCount)
	if err != nil {
		logger.Warn("malformed event: event shares length is not correct",
			zap.Int("expected_legacy", sharepop.LegacyLength(operatorCount)),
			zap.Int("expected_pop", sharepop.PoPLength(operatorCount)),
			zap.Int("got", len(event.Shares)))
		return nil, &MalformedEventError{Err: ErrIncorrectSharesLength}
	}

	switch {
	case sharesData.Layout == sharepop.LayoutPoP && !popActive:
		// Before the fork the PoP layout has the wrong length, exactly as on a node without PoP.
		logger.Warn("malformed event: event shares length is not correct",
			zap.Int("expected", sharepop.LegacyLength(operatorCount)),
			zap.Int("got", len(event.Shares)),
			zap.Bool("share_pop_active", popActive))
		return nil, &MalformedEventError{Err: ErrIncorrectSharesLength}
	case sharesData.Layout == sharepop.LayoutLegacy && popActive:
		logger.Warn("malformed event: share proof of possession is required",
			zap.Int("expected", sharepop.PoPLength(operatorCount)),
			zap.Int("got", len(event.Shares)),
			zap.Bool("share_pop_active", popActive))
		return nil, &MalformedEventError{Err: ErrSharePoPRequired}
	}

	// The PoP layout gets encoding checks (canonical, not the identity, in the subgroup) before any
	// pairing. The legacy layout keeps today's checks unchanged.
	if sharesData.Layout == sharepop.LayoutPoP {
		if err := sharepop.CheckEncodings(event.PublicKey, sharesData); err != nil {
			logger.Warn("malformed event: invalid share PoP encoding", zap.Error(err))
			return nil, &MalformedEventError{Err: fmt.Errorf("%w: %w", ErrSharePoPVerification, err)}
		}
	}

	signature := sharesData.Signature
	sharePublicKeys := sharesData.SharePublicKeys
	encryptedKeys := sharesData.EncryptedKeys

	// verify sig
	if err := verifySignature(signature, event.Owner, event.PublicKey, nonce); err != nil {
		logger.Warn("malformed event: failed to verify signature",
			zap.String("signature", hex.EncodeToString(signature)),
			zap.String("owner", event.Owner.String()),
			zap.String("validator_public_key", hex.EncodeToString(event.PublicKey)),
			zap.Uint16("expected_nonce", uint16(nonce)),
			zap.Error(err))
		return nil, &MalformedEventError{Err: ErrSignatureVerification}
	}

	if err := ssvtypes.ValidateSharePublicKeys(event.PublicKey, event.OperatorIds, sharePublicKeys); err != nil {
		logger.Warn("malformed event: invalid share public keys", zap.Error(err))
		return nil, &MalformedEventError{Err: err}
	}

	// Every share key signed this registration. Checked before decryption and the key manager.
	if sharesData.Layout == sharepop.LayoutPoP {
		registration := sharepop.Registration{
			ChainID:         eh.networkConfig.ChainID,
			Contract:        eh.networkConfig.RegistryContractAddr,
			Owner:           event.Owner,
			Nonce:           uint16(nonce),
			ValidatorPubKey: event.PublicKey,
		}
		if err := sharepop.VerifyProofs(registration, event.OperatorIds, sharesData); err != nil {
			logger.Warn("malformed event: share proof of possession failed",
				zap.Uint16("expected_nonce", uint16(nonce)),
				zap.Error(err))
			return nil, &MalformedEventError{Err: fmt.Errorf("%w: %w", ErrSharePoPVerification, err)}
		}
		logger.Debug("share proof of possession verified")
	}

	validatorShare, exists := eh.nodeStorage.Shares().Get(txn, event.PublicKey)
	if !exists {
		// The key manager and its slashing protection data are keyed by share public key, so an operator's share
		// key may belong to one stored validator only. Every operator's key is checked, so that nodes with the
		// same registry skip the same events. The exception is an undecryptable share: only its operator's node
		// skips that registration, and may then accept a later one with the same key.
		for i, operatorID := range event.OperatorIds {
			if other, found := eh.validatorUsingShareKey(operatorID, sharePublicKeys[i]); found {
				logger.Warn("malformed event: share public key is already used by another validator",
					fields.OperatorID(operatorID),
					zap.String("share_pubkey", hex.EncodeToString(sharePublicKeys[i])),
					zap.String("other_validator_pubkey", hex.EncodeToString(other.ValidatorPubKey[:])))
				return nil, &MalformedEventError{Err: ErrSharePubKeyInUse}
			}
		}

		shareCreated, err := eh.handleShareCreation(ctx, txn, event, sharePublicKeys, encryptedKeys)
		if err != nil {
			var malformedEventError *MalformedEventError
			if errors.As(err, &malformedEventError) {
				logger.Warn("malformed event", zap.Error(err))
			}
			return nil, err
		}

		validatorShare = shareCreated

		logger.Debug("share not found, created a new one")
	} else if event.Owner != validatorShare.OwnerAddress {
		// Prevent multiple registration of the same validator with different owner address
		// owner A registers validator with public key X (OK)
		// owner B registers validator with public key X (NOT OK)
		logger.Warn("malformed event: validator share already exists with different owner address",
			zap.String("expected", validatorShare.OwnerAddress.String()),
			zap.String("got", event.Owner.String()))

		return nil, &MalformedEventError{Err: ErrShareBelongsToDifferentOwner}
	}

	if validatorShare.BelongsToOperator(selfOperatorID) {
		ownShare = validatorShare
	}

	logger.Debug("processed event")
	return ownShare, nil
}

// handleShareCreation is called when a validator was added/updated during registry sync
func (eh *EventHandler) handleShareCreation(
	ctx context.Context,
	txn basedb.Txn,
	validatorEvent *contract.ContractValidatorAdded,
	sharePublicKeys [][]byte,
	encryptedKeys [][]byte,
) (*ssvtypes.SSVShare, error) {
	share, encryptedKey, err := eh.validatorAddedEventToShare(
		txn,
		validatorEvent,
		sharePublicKeys,
		encryptedKeys,
	)
	if err != nil {
		return nil, fmt.Errorf("could not extract validator share from event: %w", err)
	}

	if share.BelongsToOperator(eh.operatorDataStore.GetOperatorID()) {
		sharePubKey := phase0.BLSPubKey(share.SharePubKey)
		ran, err := eh.ranSince(txn, validatorEvent.Raw, sharePubKey)
		if err != nil {
			return nil, err
		}

		addShare := eh.keyManager.AddShare
		if ran {
			addShare = eh.keyManager.RestoreShare
		}
		if err := addShare(ctx, encryptedKey, sharePubKey); err != nil {
			var shareDecryptionError ssvsigner.ShareDecryptionError
			if errors.As(err, &shareDecryptionError) {
				return nil, &MalformedEventError{Err: err}
			}
			return nil, fmt.Errorf("could not add share encrypted key: %w", err)
		}

		if !ran {
			share.SetMinParticipationEpoch(eh.minParticipationEpoch())
		}
	}

	// Save share to DB.
	if err := eh.nodeStorage.Shares().Save(txn, share); err != nil {
		return nil, fmt.Errorf("could not save validator share: %w", err)
	}

	return share, nil
}

// ranSince reports whether the node has run the validator since the event, and is only syncing the registry again. It
// can then go on from the share's slashing records, as after a restart. A bump and a delay would make the validator
// miss the current epoch.
//
// That takes two things:
//   - The node had processed the event's block when it dropped the registry. The records alone don't show this, as
//     a bump looks like an attestation in them.
//   - The records are for a later epoch than the event's. The block alone isn't enough either, as the node may
//     have skipped the event back then and accept it now.
//
// An event whose block time is unknown (see executionclient.BlockTimestampFillWindow) counts as new.
func (eh *EventHandler) ranSince(txn basedb.Txn, event ethtypes.Log, sharePubKey phase0.BLSPubKey) (bool, error) {
	droppedAt, found, err := eh.nodeStorage.RegistryDroppedAtBlock(txn)
	if err != nil {
		return false, fmt.Errorf("could not get the block the registry was dropped at: %w", err)
	}
	if !found || event.BlockNumber > droppedAt {
		return false, nil
	}

	blockTime := time.Unix(int64(event.BlockTimestamp), 0) // #nosec G115 -- an overflow lands before genesis
	// Without a block time, this is 1970. EstimatedEpochAtTime panics on times before genesis.
	if blockTime.Before(eh.networkConfig.GenesisTime) {
		return false, nil
	}

	attested, err := eh.keyManager.AttestedAfter(sharePubKey, eh.networkConfig.EstimatedEpochAtTime(blockTime))
	if err != nil {
		return false, fmt.Errorf("could not check if the share attested since the event: %w", err)
	}
	return attested, nil
}

// minParticipationEpoch returns the first epoch in which a validator can attest after its slashing protection was
// bumped. The bumped protection refuses to sign for the current one, because another instance of our operator may
// have attested with the share already.
func (eh *EventHandler) minParticipationEpoch() phase0.Epoch {
	return eh.networkConfig.EstimatedCurrentEpoch() + contractParticipationDelay
}

func (eh *EventHandler) validatorAddedEventToShare(
	txn basedb.Txn,
	event *contract.ContractValidatorAdded,
	sharePublicKeys [][]byte,
	encryptedKeys [][]byte,
) (*ssvtypes.SSVShare, []byte, error) {
	validatorShare := ssvtypes.SSVShare{}

	publicKey, err := ssvtypes.DeserializeBLSPublicKey(event.PublicKey)
	if err != nil {
		return nil, nil, &MalformedEventError{
			Err: fmt.Errorf("failed to deserialize validator public key: %w", err),
		}
	}

	var validatorPK spectypes.ValidatorPK
	copy(validatorPK[:], publicKey.Serialize())

	validatorShare.ValidatorPubKey = validatorPK
	validatorShare.OwnerAddress = event.Owner

	selfOperatorID := eh.operatorDataStore.GetOperatorID()
	var encryptedKey []byte

	shareMembers := make([]*spectypes.ShareMember, 0)

	for i := range event.OperatorIds {
		operatorID := event.OperatorIds[i]
		_, found, err := eh.nodeStorage.GetOperatorData(txn, operatorID)
		if err != nil {
			return nil, nil, fmt.Errorf("could not get operator data: %w", err)
		}
		if !found {
			return nil, nil, &MalformedEventError{Err: ErrOperatorDataNotFound}
		}

		shareMembers = append(shareMembers, &spectypes.ShareMember{
			Signer:      operatorID,
			SharePubKey: sharePublicKeys[i],
		})

		if operatorID != selfOperatorID {
			continue
		}

		//validatorShare.OperatorID = operatorID
		validatorShare.SharePubKey = sharePublicKeys[i]
		encryptedKey = encryptedKeys[i]
	}

	validatorShare.DomainType = eh.networkConfig.DomainType
	validatorShare.Committee = shareMembers

	return &validatorShare, encryptedKey, nil
}

var emptyPK = [48]byte{}

func (eh *EventHandler) handleValidatorRemoved(ctx context.Context, txn basedb.Txn, event *contract.ContractValidatorRemoved) (spectypes.ValidatorPK, error) {
	logger := eh.logger.With(
		fields.EventName(ValidatorRemoved),
		fields.TxHash(event.Raw.TxHash),
		fields.Owner(event.Owner),
		fields.OperatorIDs(event.OperatorIds),
		fields.PubKey(event.PublicKey),
	)
	logger.Debug("processing event")

	// TODO: handle metrics
	share, exists := eh.nodeStorage.Shares().Get(txn, event.PublicKey)
	if !exists {
		logger.Warn("malformed event: could not find validator share")
		return emptyPK, &MalformedEventError{Err: ErrValidatorShareNotFound}
	}

	// Prevent removal of the validator registered with different owner address
	// owner A registers validator with public key X (OK)
	// owner B registers validator with public key X (NOT OK)
	// owner A removes validator with public key X (OK)
	// owner B removes validator with public key X (NOT OK)
	if event.Owner != share.OwnerAddress {
		logger.Warn("malformed event: validator share already exists with different owner address",
			zap.String("expected", share.OwnerAddress.String()),
			zap.String("got", event.Owner.String()))

		return emptyPK, &MalformedEventError{Err: ErrShareBelongsToDifferentOwner}
	}

	if err := eh.nodeStorage.Shares().Delete(txn, share.ValidatorPubKey[:]); err != nil {
		return emptyPK, fmt.Errorf("could not remove validator share: %w", err)
	}

	operatorID := eh.operatorDataStore.GetOperatorID()
	isOperatorShare := share.BelongsToOperator(operatorID)
	if isOperatorShare || eh.fullNode {
		logger = logger.With(zap.String("validator_pubkey", hex.EncodeToString(share.ValidatorPubKey[:])))
	}
	if isOperatorShare {
		err := eh.keyManager.RemoveShare(ctx, phase0.BLSPubKey(share.SharePubKey))
		if err != nil {
			return emptyPK, fmt.Errorf("could not remove share from ekm storage: %w", err)
		}

		// A validator stored before handleValidatorAdded rejected reused share keys may still use this key. It's
		// removed anyway: the node doesn't store which of them registered first.
		if other, found := eh.validatorUsingShareKey(operatorID, share.SharePubKey); found {
			logger.Warn("share public key is still used by another validator, which can no longer sign with it",
				zap.String("share_pubkey", hex.EncodeToString(share.SharePubKey)),
				zap.String("other_validator_pubkey", hex.EncodeToString(other.ValidatorPubKey[:])))
		}

		// Remove validator from doppelganger service
		//
		// If txn gets rolled back, the validator state will remain removed, however, it's not an issue,
		// because the node will crash and attempt to sync events again fixing the state inconsistency.
		eh.doppelgangerHandler.RemoveValidatorState(share.ValidatorIndex)

		logger.Debug("processed event")
		return share.ValidatorPubKey, nil
	}

	logger.Debug("processed event")
	return emptyPK, nil
}

// validatorUsingShareKey returns a stored validator whose share public key for operatorID is sharePubKey.
// Liquidated validators count, as they keep their key for reactivation.
func (eh *EventHandler) validatorUsingShareKey(
	operatorID spectypes.OperatorID,
	sharePubKey []byte,
) (*ssvtypes.SSVShare, bool) {
	for share, key := range eh.operatorShareKeys(operatorID) {
		if bytes.Equal(key, sharePubKey) {
			return share, true
		}
	}
	return nil, false
}

// validatorsUsingShareKeys maps each of sharePubKeys to a stored validator that uses it for operatorID and passes
// filter, in one pass over the operator's committees. Keys that no such validator uses are left out.
func (eh *EventHandler) validatorsUsingShareKeys(
	operatorID spectypes.OperatorID,
	sharePubKeys map[string]struct{},
	filter registrystorage.SharesFilter,
) map[string]*ssvtypes.SSVShare {
	using := make(map[string]*ssvtypes.SSVShare)
	if len(sharePubKeys) == 0 {
		return using
	}
	for share, key := range eh.operatorShareKeys(operatorID) {
		if _, wanted := sharePubKeys[string(key)]; !wanted {
			continue
		}
		if _, found := using[string(key)]; found || !filter(share) {
			continue
		}
		using[string(key)] = share
		if len(using) == len(sharePubKeys) {
			return using
		}
	}
	return using
}

// operatorShareKeys yields each stored validator in operatorID's committees, with its share public key for
// operatorID. The store replaces committees instead of changing them, so reading them needs no lock.
func (eh *EventHandler) operatorShareKeys(operatorID spectypes.OperatorID) iter.Seq2[*ssvtypes.SSVShare, []byte] {
	return func(yield func(*ssvtypes.SSVShare, []byte) bool) {
		for _, committee := range eh.nodeStorage.ValidatorStore().OperatorCommittees(operatorID) {
			for _, share := range committee.Shares {
				for _, member := range share.Committee {
					if member.Signer == operatorID {
						if !yield(share, member.SharePubKey) {
							return
						}
						break
					}
				}
			}
		}
	}
}

func (eh *EventHandler) handleClusterLiquidated(txn basedb.Txn, event *contract.ContractClusterLiquidated) ([]*ssvtypes.SSVShare, error) {
	logger := eh.logger.With(
		fields.EventName(ClusterLiquidated),
		fields.TxHash(event.Raw.TxHash),
		fields.Owner(event.Owner),
		fields.OperatorIDs(event.OperatorIds),
	)
	logger.Debug("processing event")

	toLiquidate, liquidatedPubKeys, err := eh.processClusterEvent(txn, event.Owner, event.OperatorIds, true)
	if err != nil {
		return nil, fmt.Errorf("could not process cluster event: %w", err)
	}

	// Remove validator shares from doppelganger service
	for _, share := range toLiquidate {
		eh.doppelgangerHandler.RemoveValidatorState(share.ValidatorIndex)
	}

	if len(liquidatedPubKeys) > 0 {
		logger = logger.With(zap.Strings("liquidated_validators", liquidatedPubKeys))
	}

	logger.Debug("processed event")
	return toLiquidate, nil
}

func (eh *EventHandler) handleClusterReactivated(txn basedb.Txn, event *contract.ContractClusterReactivated) ([]*ssvtypes.SSVShare, error) {
	logger := eh.logger.With(
		fields.EventName(ClusterReactivated),
		fields.TxHash(event.Raw.TxHash),
		fields.Owner(event.Owner),
		fields.OperatorIDs(event.OperatorIds),
	)
	logger.Debug("processing event")

	toReactivate, enabledPubKeys, err := eh.processClusterEvent(txn, event.Owner, event.OperatorIds, false)
	if err != nil {
		return nil, fmt.Errorf("could not process cluster event: %w", err)
	}

	// A validator stored before handleValidatorAdded rejected reused share keys may sign with one of these keys. If
	// one outside this cluster attests, its signing keeps the key's slashing protection current, and a bump would
	// make it skip the current epoch. One that doesn't attest signs nothing that slashing protection covers, so a
	// bump costs it nothing.
	inCluster := registrystorage.ByClusterIDHash(ssvtypes.ComputeClusterIDHash(event.Owner, event.OperatorIds))
	currentEpoch := eh.networkConfig.EstimatedCurrentEpoch()
	attestingElsewhere := func(share *ssvtypes.SSVShare) bool {
		return share.IsAttesting(currentEpoch) && !inCluster(share)
	}
	sharePubKeys := make(map[string]struct{}, len(toReactivate))
	for _, share := range toReactivate {
		sharePubKeys[string(share.SharePubKey)] = struct{}{}
	}
	inUse := eh.validatorsUsingShareKeys(eh.operatorDataStore.GetOperatorID(), sharePubKeys, attestingElsewhere)

	// bump slashing protection for operator reactivated validators, unless the node has run them since
	for i, share := range toReactivate {
		sharePubKey := phase0.BLSPubKey(share.SharePubKey)
		if other, found := inUse[string(share.SharePubKey)]; found {
			logger.Warn("share public key is used by another attesting validator, not bumping its slashing protection",
				fields.Validator(share.ValidatorPubKey[:]),
				zap.String("share_pubkey", hex.EncodeToString(share.SharePubKey)),
				zap.String("other_validator_pubkey", hex.EncodeToString(other.ValidatorPubKey[:])))
		} else if ran, err := eh.ranSince(txn, event.Raw, sharePubKey); err != nil {
			return nil, err
		} else if ran {
			continue
		} else if err := eh.keyManager.BumpSlashingProtection(sharePubKey); err != nil {
			return nil, fmt.Errorf("could not bump slashing protection: %w", err)
		}

		toReactivate[i], err = eh.nodeStorage.Shares().SetMinParticipationEpoch(txn, share.ValidatorPubKey[:], eh.minParticipationEpoch())
		if err != nil {
			return nil, fmt.Errorf("could not set minimum participation epoch: %w", err)
		}
	}

	if len(enabledPubKeys) > 0 {
		logger = logger.With(zap.Strings("enabled_validators", enabledPubKeys))
	}

	logger.Debug("processed event")
	return toReactivate, nil
}

func (eh *EventHandler) handleFeeRecipientAddressUpdated(txn basedb.Txn, event *contract.ContractFeeRecipientAddressUpdated) (bool, error) {
	logger := eh.logger.With(
		fields.EventName(FeeRecipientAddressUpdated),
		fields.TxHash(event.Raw.TxHash),
		fields.Owner(event.Owner),
		fields.FeeRecipient(event.RecipientAddress.Bytes()),
	)

	logger.Debug("processing event")

	feeRecipient := bellatrix.ExecutionAddress(event.RecipientAddress)

	// The block's timestamp decides which proposer preferences the change applies to (SIP-94 §5), so operators
	// must agree on it. The execution client fills it in with the logs of recent blocks. An event that comes
	// without one (from an older block, or a local event) is recorded at the time of the owner's last recorded
	// change (see registrystorage.EventBlock), which gives the same answers for the cutoffs in use.
	block := registrystorage.EventBlock{Number: event.Raw.BlockNumber, Timestamp: event.Raw.BlockTimestamp}

	// Save or update fee recipient. Within the block's transaction the change is written once per owner, when
	// the block is done (see processBlockEvents).
	r, err := eh.nodeStorage.SaveRecipientData(txn, event.Owner, feeRecipient, block)
	if err != nil {
		return false, fmt.Errorf("could not save recipient data: %w", err)
	}

	logger.Debug("processed event")

	return r != nil, nil
}

func (eh *EventHandler) handleValidatorExited(txn basedb.Txn, event *contract.ContractValidatorExited) (*duties.ExitDescriptor, error) {
	logger := eh.logger.With(
		fields.EventName(ValidatorExited),
		fields.TxHash(event.Raw.TxHash),
		fields.PubKey(event.PublicKey),
		fields.OperatorIDs(event.OperatorIds),
	)
	logger.Debug("processing event")
	defer logger.Debug("processed event")

	share, exists := eh.nodeStorage.Shares().Get(txn, event.PublicKey)
	if !exists {
		logger.Warn("malformed event: could not find validator share")
		return nil, &MalformedEventError{Err: ErrValidatorShareNotFound}
	}

	if event.Owner != share.OwnerAddress {
		logger.Warn("malformed event: validator share already exists with different owner address",
			zap.String("expected", share.OwnerAddress.String()),
			zap.String("got", event.Owner.String()))

		return nil, &MalformedEventError{Err: ErrShareBelongsToDifferentOwner}
	}

	if !share.HasBeaconMetadata() {
		logger.Debug("share has no beacon metadata, voluntary exit duty won't be scheduled")
		return nil, nil
	}

	pk := phase0.BLSPubKey(share.ValidatorPubKey)

	ed := &duties.ExitDescriptor{
		OwnValidator:   false,
		PubKey:         pk,
		ValidatorIndex: share.ValidatorIndex,
		BlockNumber:    event.Raw.BlockNumber,
	}
	if share.BelongsToOperator(eh.operatorDataStore.GetOperatorID()) {
		ed.OwnValidator = true
	}

	return ed, nil
}

// processClusterEvent handles registry contract event for cluster
func (eh *EventHandler) processClusterEvent(
	txn basedb.Txn,
	owner ethcommon.Address,
	operatorIDs []uint64,
	toLiquidate bool,
) ([]*ssvtypes.SSVShare, []string, error) {
	clusterID := ssvtypes.ComputeClusterIDHash(owner, operatorIDs)
	shares, err := eh.nodeStorage.Shares().SetLiquidated(txn, toLiquidate, registrystorage.ByClusterIDHash(clusterID))
	if err != nil {
		return nil, nil, fmt.Errorf("could not save validator shares: %w", err)
	}

	var operatorShares []*ssvtypes.SSVShare
	var operatorValidatorPubKeys []string

	for _, share := range shares {
		if isOperatorShare := share.BelongsToOperator(eh.operatorDataStore.GetOperatorID()); isOperatorShare {
			operatorShares = append(operatorShares, share)
			operatorValidatorPubKeys = append(operatorValidatorPubKeys, hex.EncodeToString(share.ValidatorPubKey[:]))
		}
	}

	return operatorShares, operatorValidatorPubKeys, nil
}

// MalformedEventError marks an invalid event, which event sync skips for good. Any other error, such as a failed
// storage read, stops event sync at the event's block.
type MalformedEventError struct {
	Err error
}

func (e *MalformedEventError) Error() string {
	return e.Err.Error()
}

func (e *MalformedEventError) Unwrap() error {
	return e.Err
}
