package ekm

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	bitfield "github.com/OffchainLabs/go-bitfield"
	eth2apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec/altair"
	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	eth2gloas "github.com/attestantio/go-eth2-client/spec/gloas"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/herumi/bls-eth-go-binary/bls"
	"github.com/ssvlabs/eth2-key-manager/core"
	"github.com/ssvlabs/eth2-key-manager/wallets/hd"
	"github.com/stretchr/testify/require"

	spectypes "github.com/ssvlabs/ssv-spec/types"
	"github.com/ssvlabs/ssv-spec/types/testingutils"

	"github.com/ssvlabs/ssv/ssvsigner"
	"github.com/ssvlabs/ssv/ssvsigner/internal/ssvtestingutils"
	"github.com/ssvlabs/ssv/ssvsigner/keys"
)

const (
	sk1Str = "3548db63ab5701878daf25fa877638dc7809778815b9d9ecd5369da33ca9e64f"
	sk2Str = "66dd37ae71b35c81022cdde98370e881cff896b689fa9136917f45afce43fd3b"
)

func testKeyManager(t *testing.T, operatorPrivateKey keys.OperatorPrivateKey) KeyManager {
	initBLSTest()

	logger := testLogger(t)

	db, err := getBaseStorage(logger)
	require.NoError(t, err)

	network := testBeaconConfig()

	km, err := NewLocalKeyManager(logger, db, network, operatorPrivateKey)
	require.NoError(t, err)

	sk1 := &bls.SecretKey{}
	require.NoError(t, sk1.SetHexString(sk1Str))

	sk2 := &bls.SecretKey{}
	require.NoError(t, sk2.SetHexString(sk2Str))

	encryptedSK1, err := operatorPrivateKey.Public().Encrypt([]byte(sk1.SerializeToHexStr()))
	require.NoError(t, err)

	encryptedSK2, err := operatorPrivateKey.Public().Encrypt([]byte(sk2.SerializeToHexStr()))
	require.NoError(t, err)

	require.NoError(t, km.AddShare(t.Context(), encryptedSK1, phase0.BLSPubKey(sk1.GetPublicKey().Serialize())))
	require.NoError(t, km.AddShare(t.Context(), encryptedSK2, phase0.BLSPubKey(sk2.GetPublicKey().Serialize())))

	return km
}

func TestEncryptedKeyManager(t *testing.T) {
	// Generate key 1.
	privateKey, err := keys.GeneratePrivateKey()
	require.NoError(t, err)

	encryptionKey, err := privateKey.EKMEncryptionKey()
	require.NoError(t, err)

	// Create account with key 1.
	initBLSTest()

	sk := bls.SecretKey{}
	sk.SetByCSPRNG()

	index := 0
	logger := testLogger(t)
	db, err := getBaseStorage(logger)
	require.NoError(t, err)

	signerStorage := NewSignerStorage(db, testBeaconConfig().Name, logger)
	signerStorage.SetEncryptionKey(encryptionKey)

	defer func() {
		err := db.Close()
		if err != nil {
			t.Fatal(err)
		}
	}()

	hdwallet := hd.NewWallet(&core.WalletContext{Storage: signerStorage})
	require.NoError(t, signerStorage.SaveWallet(hdwallet))

	a, err := hdwallet.CreateValidatorAccountFromPrivateKey(sk.Serialize(), &index)
	require.NoError(t, err)

	// Load account with key 1 (should succeed).
	wallet, err := signerStorage.OpenWallet()
	require.NoError(t, err)

	_, err = wallet.AccountByPublicKey(hex.EncodeToString(a.ValidatorPublicKey()))
	require.NoError(t, err)

	// Generate key 2.
	privateKey2, err := keys.GeneratePrivateKey()
	require.NoError(t, err)

	encryptionKey2, err := privateKey2.EKMEncryptionKey()
	require.NoError(t, err)

	// Load account with key 2 (should fail).
	wallet2, err := signerStorage.OpenWallet()
	require.NoError(t, err)

	signerStorage.SetEncryptionKey(encryptionKey2)

	_, err = wallet2.AccountByPublicKey(hex.EncodeToString(a.ValidatorPublicKey()))
	require.ErrorContains(t, err, "decrypt stored account")

	// Retry with key 1 (should succeed).
	wallet3, err := signerStorage.OpenWallet()
	require.NoError(t, err)

	signerStorage.SetEncryptionKey(encryptionKey)

	_, err = wallet3.AccountByPublicKey(hex.EncodeToString(a.ValidatorPublicKey()))
	require.NoError(t, err)
}

func TestSignBeaconObject(t *testing.T) {
	ctx := t.Context()

	operatorPrivateKey, err := keys.GeneratePrivateKey()
	require.NoError(t, err)

	km := testKeyManager(t, operatorPrivateKey)

	sk1 := &bls.SecretKey{}
	require.NoError(t, sk1.SetHexString(sk1Str))

	encryptedSK1, err := operatorPrivateKey.Public().Encrypt([]byte(sk1.SerializeToHexStr()))
	require.NoError(t, err)

	require.NoError(t, km.AddShare(t.Context(), encryptedSK1, phase0.BLSPubKey(sk1.GetPublicKey().Serialize())))

	currentSlot := testBeaconConfig().EstimatedCurrentSlot()
	highestProposal := currentSlot + minSPProposalSlotGap + 1

	t.Run("Sign Deneb block", func(t *testing.T) {
		beaconBlock := ssvtestingutils.TestingBlockContentsDeneb.Block
		beaconBlock.Slot = highestProposal

		_, sig, err := km.(*LocalKeyManager).SignBeaconObject(
			ctx,
			beaconBlock,
			domainFor(spectypes.DomainProposer),
			phase0.BLSPubKey(sk1.GetPublicKey().Serialize()),
			currentSlot,
			spectypes.DomainProposer,
		)
		require.NoError(t, err)
		require.NotNil(t, sig)
		require.NotEqual(t, [32]byte{}, sig)
	})
	t.Run("DomainVoluntaryExit", func(t *testing.T) {
		voluntaryExit := testingutils.TestingVoluntaryExit

		_, sig, err := km.(*LocalKeyManager).SignBeaconObject(
			ctx,
			voluntaryExit,
			domainFor(spectypes.DomainVoluntaryExit),
			phase0.BLSPubKey(sk1.GetPublicKey().Serialize()),
			currentSlot,
			spectypes.DomainVoluntaryExit,
		)
		require.NoError(t, err)
		require.NotNil(t, sig)
		require.NotEqual(t, [32]byte{}, sig)
	})
	t.Run("DomainAggregateAndProof", func(t *testing.T) {
		aggregateAndProof := ssvtestingutils.TestingPhase0AggregateAndProof(testingutils.TestingValidatorIndex)

		_, sig, err := km.(*LocalKeyManager).SignBeaconObject(
			ctx,
			aggregateAndProof,
			domainFor(spectypes.DomainAggregateAndProof),
			phase0.BLSPubKey(sk1.GetPublicKey().Serialize()),
			currentSlot,
			spectypes.DomainAggregateAndProof,
		)
		require.NoError(t, err)
		require.NotNil(t, sig)
		require.NotEqual(t, [32]byte{}, sig)
	})
	t.Run("DomainSelectionProof", func(t *testing.T) {
		_, sig, err := km.(*LocalKeyManager).SignBeaconObject(
			ctx,
			spectypes.SSZUint64(1),
			domainFor(spectypes.DomainSelectionProof),
			phase0.BLSPubKey(sk1.GetPublicKey().Serialize()),
			currentSlot,
			spectypes.DomainSelectionProof,
		)
		require.NoError(t, err)
		require.NotNil(t, sig)
		require.NotEqual(t, [32]byte{}, sig)
	})
	t.Run("DomainRandao", func(t *testing.T) {
		_, sig, err := km.(*LocalKeyManager).SignBeaconObject(
			ctx,
			spectypes.SSZUint64(1),
			domainFor(spectypes.DomainRandao),
			phase0.BLSPubKey(sk1.GetPublicKey().Serialize()),
			currentSlot,
			spectypes.DomainRandao,
		)
		require.NoError(t, err)
		require.NotNil(t, sig)
		require.NotEqual(t, [32]byte{}, sig)
	})
	t.Run("DomainSyncCommittee", func(t *testing.T) {
		data := spectypes.SSZBytes{
			0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
			0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
		}
		_, sig, err := km.(*LocalKeyManager).SignBeaconObject(
			ctx,
			data,
			domainFor(spectypes.DomainSyncCommittee),
			phase0.BLSPubKey(sk1.GetPublicKey().Serialize()),
			currentSlot,
			spectypes.DomainSyncCommittee,
		)
		require.NoError(t, err)
		require.NotNil(t, sig)
		require.NotEqual(t, [32]byte{}, sig)
	})
	t.Run("DomainSyncCommitteeSelectionProof", func(t *testing.T) {
		data := &altair.SyncAggregatorSelectionData{
			Slot:              currentSlot,
			SubcommitteeIndex: 1,
		}
		_, sig, err := km.(*LocalKeyManager).SignBeaconObject(
			ctx,
			data,
			domainFor(spectypes.DomainSyncCommitteeSelectionProof),
			phase0.BLSPubKey(sk1.GetPublicKey().Serialize()),
			currentSlot,
			spectypes.DomainSyncCommitteeSelectionProof)
		require.NoError(t, err)
		require.NotNil(t, sig)
		require.NotEqual(t, [32]byte{}, sig)
	})
	t.Run("DomainContributionAndProof", func(t *testing.T) {
		data := &altair.ContributionAndProof{
			AggregatorIndex: 1,
			Contribution: &altair.SyncCommitteeContribution{
				Slot:              currentSlot,
				BeaconBlockRoot:   [32]byte{1, 2, 3, 4, 5, 6, 1, 2, 3, 4, 5, 6, 1, 2, 3, 4, 5, 6, 1, 2, 3, 4, 5, 6, 1, 2, 3, 4, 5, 6, 1, 2},
				SubcommitteeIndex: 1,
				AggregationBits:   bitfield.Bitvector128{0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 0xa, 0xb, 0xc, 0xd, 0xe},
				Signature: phase0.BLSSignature{
					0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
					0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
					0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
					0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
					0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
					0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
				},
			},
			SelectionProof: phase0.BLSSignature{
				0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
				0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
				0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
				0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
				0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
				0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
			},
		}
		_, sig, err := km.(*LocalKeyManager).SignBeaconObject(
			ctx,
			data,
			domainFor(spectypes.DomainContributionAndProof),
			phase0.BLSPubKey(sk1.GetPublicKey().Serialize()),
			currentSlot,
			spectypes.DomainContributionAndProof)
		require.NoError(t, err)
		require.NotNil(t, sig)
		require.NotEqual(t, [32]byte{}, sig)
	})
	t.Run("DomainApplicationBuilder", func(t *testing.T) {
		pk := &bls.SecretKey{}
		pk.SetByCSPRNG()

		data := &eth2apiv1.ValidatorRegistration{
			GasLimit:     123,
			FeeRecipient: bellatrix.ExecutionAddress{},
			Timestamp:    time.Unix(1231006505, 0),
			Pubkey: phase0.BLSPubKey{
				0x0a, 0x0d, 0x0e, 0xc0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
				0x0b, 0x0e, 0x0e, 0xc0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
				0x0c, 0x0f, 0x0e, 0xc0, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
			},
		}
		_, sig, err := km.(*LocalKeyManager).SignBeaconObject(
			ctx,
			data,
			domainFor(spectypes.DomainApplicationBuilder),
			phase0.BLSPubKey(sk1.GetPublicKey().Serialize()),
			currentSlot,
			spectypes.DomainApplicationBuilder)
		require.NoError(t, err)
		require.NotNil(t, sig)
		require.NotEqual(t, [32]byte{}, sig)
	})
	// The Gloas (ePBS) domains sign a generic SSZ root via signSSZRoot (no slashing protection); the obj
	// type is incidental — the point is each domain is handled, not falling through to "domain unknown".
	for _, tc := range []struct {
		name   string
		domain phase0.DomainType
	}{
		{"DomainBeaconBuilder", spectypes.DomainBeaconBuilder},
		{"DomainPTCAttester", spectypes.DomainPTCAttester},
		{"DomainProposerPreferences", spectypes.DomainProposerPreferences},
		{"DomainBuilderRequestAuth", spectypes.DomainBuilderRequestAuth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, sig, err := km.(*LocalKeyManager).SignBeaconObject(
				ctx,
				spectypes.SSZUint64(1),
				domainFor(tc.domain),
				phase0.BLSPubKey(sk1.GetPublicKey().Serialize()),
				currentSlot,
				tc.domain,
			)
			require.NoError(t, err)
			require.NotNil(t, sig)
			require.NotEqual(t, [32]byte{}, sig)
		})
	}
}

// gloasTestBlock builds a minimal HTR-able Gloas block for these tests. signBeaconObject now type-switches
// on go-eth2-client's spec/gloas block directly (the node aliases that type), so the tests exercise its
// Gloas arm with the real type. Only the fixed-size body pointers SSZ needs to merkleize are populated.
func gloasTestBlock(slot phase0.Slot) *eth2gloas.BeaconBlock {
	return &eth2gloas.BeaconBlock{
		Slot: slot,
		Body: &eth2gloas.BeaconBlockBody{
			ETH1Data:                  &phase0.ETH1Data{BlockHash: make([]byte, 32)},
			SyncAggregate:             &altair.SyncAggregate{SyncCommitteeBits: bitfield.NewBitvector512()},
			SignedExecutionPayloadBid: &eth2gloas.SignedExecutionPayloadBid{Message: &eth2gloas.ExecutionPayloadBid{}},
			ParentExecutionRequests:   &eth2gloas.ExecutionRequests{},
		},
	}
}

// newLocalKeyManagerWithShare returns a LocalKeyManager with sk1 added as a share, plus its public key.
func newLocalKeyManagerWithShare(t *testing.T) (*LocalKeyManager, phase0.BLSPubKey) {
	operatorPrivateKey, err := keys.GeneratePrivateKey()
	require.NoError(t, err)
	km := testKeyManager(t, operatorPrivateKey)

	sk1 := &bls.SecretKey{}
	require.NoError(t, sk1.SetHexString(sk1Str))
	encryptedSK1, err := operatorPrivateKey.Public().Encrypt([]byte(sk1.SerializeToHexStr()))
	require.NoError(t, err)
	pk := phase0.BLSPubKey(sk1.GetPublicKey().Serialize())
	require.NoError(t, km.AddShare(t.Context(), encryptedSK1, pk))

	return km.(*LocalKeyManager), pk
}

func TestSignBeaconObjectGloasBlockSlashingProtection(t *testing.T) {
	ctx := t.Context()
	lkm, pk := newLocalKeyManagerWithShare(t)

	// A Gloas block reaches signBeaconObject's *eth2gloas.BeaconBlock arm, which must key slashing
	// protection to the block's OWN slot, not the plumbed duty slot, so pass a different plumbed slot and
	// assert the recorded highest proposal is the block's.
	blockSlot := testBeaconConfig().EstimatedCurrentSlot() + minSPProposalSlotGap + 10
	block := gloasTestBlock(blockSlot)
	plumbedSlot := blockSlot - 5 // deliberately different; the Gloas arm must ignore it

	// First proposal signs and records the highest proposal keyed to the block's own slot.
	_, root, err := lkm.SignBeaconObject(ctx, block, domainFor(spectypes.DomainProposer), pk, plumbedSlot, spectypes.DomainProposer)
	require.NoError(t, err)
	require.NotEqual(t, phase0.Root{}, root)

	highest, found, err := lkm.RetrieveHighestProposal(pk)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, blockSlot, highest, "slashing protection must record the block's own slot, not the plumbed slot")

	// Re-proposing the same block slot is slashable → rejected (proves the highest-proposal record + the
	// IsBeaconBlockSlashable guard that the direct signSSZRoot path used to skip).
	_, _, err = lkm.SignBeaconObject(ctx, block, domainFor(spectypes.DomainProposer), pk, plumbedSlot, spectypes.DomainProposer)
	require.Error(t, err)
	require.Contains(t, err.Error(), "slashable")
}

func TestSignBeaconObjectGloasRejectsUnknownProposerObject(t *testing.T) {
	ctx := t.Context()
	lkm, pk := newLocalKeyManagerWithShare(t)

	// A proposer-domain object that is not one of the recognized go-eth2-client block types is a routing
	// bug: the signer must fail loud rather than sign an unrecognized object without slashing protection.
	// A bare header is not *eth2gloas.BeaconBlock, so it falls through to the default arm.
	slot := testBeaconConfig().EstimatedCurrentSlot() + minSPProposalSlotGap + 10
	_, _, err := lkm.SignBeaconObject(ctx, &phase0.BeaconBlockHeader{Slot: slot}, domainFor(spectypes.DomainProposer), pk, slot, spectypes.DomainProposer)
	require.ErrorContains(t, err, "unexpected object type")
}

func TestSignBeaconObjectGloasRejectsFarFutureSlot(t *testing.T) {
	ctx := t.Context()
	lkm, pk := newLocalKeyManagerWithShare(t)

	// Keying slashing protection to the block's own slot means the Gloas arm must guard the far-future
	// bound itself (the plumbed slot is no longer the bound). An absurd block slot is rejected before signing.
	block := gloasTestBlock(math.MaxUint64 / 2)
	_, _, err := lkm.SignBeaconObject(ctx, block, domainFor(spectypes.DomainProposer), pk, testBeaconConfig().EstimatedCurrentSlot(), spectypes.DomainProposer)
	require.ErrorContains(t, err, "too far into the future")
}

func TestRemoveShare(t *testing.T) {
	require.NoError(t, bls.Init(bls.BLS12_381))

	operatorPrivateKey, err := keys.GeneratePrivateKey()
	require.NoError(t, err)

	t.Run("key exists", func(t *testing.T) {
		km := testKeyManager(t, operatorPrivateKey)
		pk := &bls.SecretKey{}
		// generate random key
		pk.SetByCSPRNG()

		encryptedPrivKey, err := operatorPrivateKey.Public().Encrypt([]byte(pk.SerializeToHexStr()))
		require.NoError(t, err)

		require.NoError(t, km.AddShare(t.Context(), encryptedPrivKey, phase0.BLSPubKey(pk.GetPublicKey().Serialize())))
		require.NoError(t, km.RemoveShare(t.Context(), phase0.BLSPubKey(pk.GetPublicKey().Serialize())))

		// RemoveShare keeps the slashing records (see KeyManager.RemoveShare).
		_, found, err := km.(*LocalKeyManager).RetrieveHighestAttestation(phase0.BLSPubKey(pk.GetPublicKey().Serialize()))
		require.NoError(t, err)
		require.True(t, found, "highest attestation record must survive RemoveShare")
		_, found, err = km.(*LocalKeyManager).RetrieveHighestProposal(phase0.BLSPubKey(pk.GetPublicKey().Serialize()))
		require.NoError(t, err)
		require.True(t, found, "highest proposal record must survive RemoveShare")
	})

	t.Run("key doesn't exist", func(t *testing.T) {
		km := testKeyManager(t, operatorPrivateKey)

		pk := &bls.SecretKey{}
		pk.SetByCSPRNG()

		err := km.RemoveShare(t.Context(), phase0.BLSPubKey(pk.GetPublicKey().Serialize()))
		require.NoError(t, err)
	})
}

// TestRestoreShare checks that RestoreShare registers a share and rejects a malformed one like AddShare, but keeps
// the slashing records, so that the validator can still attest for the current epoch.
func TestRestoreShare(t *testing.T) {
	ctx := t.Context()
	km, store, pk, encShare := newGatedLocalKeyManager(t)

	// The validator last attested in the previous epoch. This undoes the bump of the AddShare above.
	currentSlot := testBeaconConfig().EstimatedCurrentSlot()
	currentEpoch := testBeaconConfig().EstimatedEpochAtSlot(currentSlot)
	attestation := &phase0.AttestationData{
		Source: &phase0.Checkpoint{Epoch: currentEpoch - 2},
		Target: &phase0.Checkpoint{Epoch: currentEpoch - 1},
	}
	proposal := currentSlot - 10
	require.NoError(t, store.SaveHighestAttestation(pk[:], attestation))
	require.NoError(t, store.SaveHighestProposal(pk[:], proposal))
	require.NoError(t, km.RemoveShare(ctx, pk))

	// The second time, the wallet already has the share.
	for range 2 {
		require.NoError(t, km.RestoreShare(ctx, encShare, pk))

		accounts, err := km.ListAccounts()
		require.NoError(t, err)
		require.Len(t, accounts, 1)

		gotAttestation, found, err := km.RetrieveHighestAttestation(pk)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, attestation, gotAttestation)
		gotProposal, found, err := km.RetrieveHighestProposal(pk)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, proposal, gotProposal)
	}

	currentVote := &phase0.AttestationData{
		Source: &phase0.Checkpoint{Epoch: currentEpoch - 1},
		Target: &phase0.Checkpoint{Epoch: currentEpoch},
	}
	_, _, err := km.SignBeaconObject(ctx, currentVote, domainFor(spectypes.DomainAttester), pk, currentSlot, spectypes.DomainAttester)
	require.NoError(t, err)

	err = km.RestoreShare(ctx, []byte("not an encrypted share"), pk)
	var decErr ssvsigner.ShareDecryptionError
	require.ErrorAs(t, err, &decErr, "a malformed share must be a ShareDecryptionError so the event is skipped")
}

// TestShareAccountLookup checks how AddShare and RemoveShare handle the wallet's account lookup.
// Whichever way the wallet reports a missing account (see isAccountNotFound), RemoveShare must
// succeed and AddShare must save the share. Any other lookup failure must fail both.
func TestShareAccountLookup(t *testing.T) {
	initBLSTest()
	logger := testLogger(t)
	cfg := testBeaconConfig()

	operatorPrivateKey, err := keys.GeneratePrivateKey()
	require.NoError(t, err)
	encryptionKey, err := operatorPrivateKey.EKMEncryptionKey()
	require.NoError(t, err)

	// newKeyManager returns a key manager and the store backing its wallet.
	newKeyManager := func(t *testing.T) (*LocalKeyManager, Storage) {
		store := NewSignerStorage(newTestMemoryDB(), cfg.NetworkName(), logger)
		store.SetEncryptionKey(encryptionKey)
		km, err := newLocalKeyManager(logger, store, cfg, operatorPrivateKey)
		require.NoError(t, err)
		return km, store
	}
	newShare := func(t *testing.T) ([]byte, phase0.BLSPubKey) {
		sk := &bls.SecretKey{}
		sk.SetByCSPRNG()
		encShare, err := operatorPrivateKey.Public().Encrypt([]byte(sk.SerializeToHexStr()))
		require.NoError(t, err)
		return encShare, phase0.BLSPubKey(sk.GetPublicKey().Serialize())
	}
	requireHandlesMissingAccount := func(t *testing.T, km *LocalKeyManager, encShare []byte, pk phase0.BLSPubKey, wantErr error) {
		t.Helper()
		pkHex := hex.EncodeToString(pk[:])
		_, err := km.wallet.AccountByPublicKey(pkHex)
		require.ErrorIs(t, err, wantErr)

		require.NoError(t, km.RemoveShare(t.Context(), pk))
		require.NoError(t, km.AddShare(t.Context(), encShare, pk))
		_, err = km.wallet.AccountByPublicKey(pkHex)
		require.NoError(t, err, "AddShare must save the share")
	}

	t.Run("key not in the wallet's index", func(t *testing.T) {
		km, _ := newKeyManager(t)
		encShare, pk := newShare(t)
		requireHandlesMissingAccount(t, km, encShare, pk, hd.ErrAccountNotFound)
	})

	t.Run("key in the index, account gone", func(t *testing.T) {
		km, store := newKeyManager(t)
		encShare, pk := newShare(t)
		require.NoError(t, km.AddShare(t.Context(), encShare, pk))
		acc, err := km.wallet.AccountByPublicKey(hex.EncodeToString(pk[:]))
		require.NoError(t, err)
		// Deletes the account but not its index entry, as DeleteAccountByPublicKey does if it
		// doesn't get to save the wallet.
		require.NoError(t, store.DeleteAccount(acc.ID()))
		requireHandlesMissingAccount(t, km, encShare, pk, errAccountNotFound)
	})

	t.Run("lookup fails", func(t *testing.T) {
		km, store := newKeyManager(t)
		encShare, pk := newShare(t)
		require.NoError(t, km.AddShare(t.Context(), encShare, pk))
		// The account doesn't decrypt with another key.
		store.SetEncryptionKey(bytes.Repeat([]byte{1}, 32))

		require.ErrorContains(t, km.RemoveShare(t.Context(), pk), "could not check share existence")
		require.ErrorContains(t, km.AddShare(t.Context(), encShare, pk), "could not check share existence")
	})
}

// TestIsAccountNotFound checks that isAccountNotFound matches the sentinels, even wrapped, and not
// another error with their message.
func TestIsAccountNotFound(t *testing.T) {
	require.True(t, isAccountNotFound(fmt.Errorf("wrapped: %w", hd.ErrAccountNotFound)))
	require.True(t, isAccountNotFound(fmt.Errorf("wrapped: %w", errAccountNotFound)))
	require.False(t, isAccountNotFound(errors.New("account not found")))
}

func TestEkmListAccounts(t *testing.T) {
	require.NoError(t, bls.Init(bls.BLS12_381))

	operatorPrivateKey, err := keys.GeneratePrivateKey()
	require.NoError(t, err)

	km := testKeyManager(t, operatorPrivateKey)
	accounts, err := km.(*LocalKeyManager).slashingProtector.ListAccounts()
	require.NoError(t, err)
	require.Len(t, accounts, 2)
}

// TestAddShareRejectsMismatchedPublicKey verifies that a share whose decrypted private key
// doesn't match the share public key supplied in the event is rejected as a malformed share
// and is never saved to the wallet.
func TestAddShareRejectsMismatchedPublicKey(t *testing.T) {
	initBLSTest()

	logger := testLogger(t)
	db, err := getBaseStorage(logger)
	require.NoError(t, err)

	operatorPrivateKey, err := keys.GeneratePrivateKey()
	require.NoError(t, err)

	km, err := NewLocalKeyManager(logger, db, testBeaconConfig(), operatorPrivateKey)
	require.NoError(t, err)

	sk1 := &bls.SecretKey{}
	require.NoError(t, sk1.SetHexString(sk1Str))
	sk2 := &bls.SecretKey{}
	require.NoError(t, sk2.SetHexString(sk2Str))

	// Encrypt sk1 but claim sk2's public key.
	encryptedSK1, err := operatorPrivateKey.Public().Encrypt([]byte(sk1.SerializeToHexStr()))
	require.NoError(t, err)

	err = km.AddShare(t.Context(), encryptedSK1, phase0.BLSPubKey(sk2.GetPublicKey().Serialize()))
	require.Error(t, err)
	var decErr ssvsigner.ShareDecryptionError
	require.ErrorAs(t, err, &decErr, "a public key mismatch must be a ShareDecryptionError so the event is skipped")
	require.ErrorContains(t, err, "share private key does not match public key")

	accounts, err := km.ListAccounts()
	require.NoError(t, err)
	require.Empty(t, accounts, "mismatched share must not be saved")
}

// TestAddShareRejectsZeroPrivateKey verifies that a zero share private key (whose public key is the
// identity point) is rejected as a malformed share before
// any slashing-protection record or wallet account is written.
func TestAddShareRejectsZeroPrivateKey(t *testing.T) {
	initBLSTest()

	logger := testLogger(t)
	db, err := getBaseStorage(logger)
	require.NoError(t, err)

	operatorPrivateKey, err := keys.GeneratePrivateKey()
	require.NoError(t, err)

	km, err := NewLocalKeyManager(logger, db, testBeaconConfig(), operatorPrivateKey)
	require.NoError(t, err)

	zero := &bls.SecretKey{}
	encryptedZero, err := operatorPrivateKey.Public().Encrypt([]byte(zero.SerializeToHexStr()))
	require.NoError(t, err)
	pubKey := phase0.BLSPubKey(zero.GetPublicKey().Serialize())

	err = km.AddShare(t.Context(), encryptedZero, pubKey)
	require.Error(t, err)
	var decErr ssvsigner.ShareDecryptionError
	require.ErrorAs(t, err, &decErr, "a zero share must be a ShareDecryptionError so the event is skipped")
	require.ErrorContains(t, err, "share private key is zero")

	accounts, err := km.ListAccounts()
	require.NoError(t, err)
	require.Empty(t, accounts, "zero share must not be saved")

	_, found, err := km.RetrieveHighestAttestation(pubKey)
	require.NoError(t, err)
	require.False(t, found, "zero share must not get slashing-protection records")
}
