package signing

import (
	"context"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"github.com/stretchr/testify/suite"

	"github.com/ssvlabs/ssv/ssvsigner"
	"github.com/ssvlabs/ssv/ssvsigner/e2e"
	"github.com/ssvlabs/ssv/ssvsigner/e2e/common"
	"github.com/ssvlabs/ssv/ssvsigner/web3signer"
)

// ShareRemovalTestSuite covers the removal of shares from the remote signer.
type ShareRemovalTestSuite struct {
	e2e.E2ETestSuite
}

// TestRemoveShareTwice verifies that a removal can be repeated, whatever Web3Signer answers the second time:
// not_active for a share that has signed, not_found for one that hasn't.
func (s *ShareRemovalTestSuite) TestRemoveShareTwice() {
	testCurrentEpoch := phase0.Epoch(4200)
	s.GetEnv().SetTestCurrentEpoch(testCurrentEpoch)

	ctx, cancel := context.WithTimeout(s.GetContext(), 60*time.Second)
	defer cancel()

	signed := s.AddValidator(ctx)
	unused := s.AddValidator(ctx)

	testEpoch := testCurrentEpoch + 1
	testSlot := s.GetEnv().GetBeaconConfig().FirstSlotAtEpoch(testEpoch) + 5
	attestationData := common.NewTestAttestationData(testEpoch-1, testEpoch, testSlot)
	s.RequireValidSigning(ctx, attestationData, signed.BLSPubKey, testSlot, spectypes.DomainAttester)

	for pubKey, secondStatus := range map[phase0.BLSPubKey]web3signer.Status{
		signed.BLSPubKey: web3signer.StatusNotActive,
		unused.BLSPubKey: web3signer.StatusNotFound,
	} {
		s.Require().NoError(s.GetEnv().GetRemoteKeyManager().RemoveShare(ctx, pubKey))

		statuses, err := s.GetEnv().RemoveValidators(ctx, pubKey)
		s.Require().NoError(err)
		s.Require().Equal([]web3signer.Status{secondStatus}, statuses)

		s.Require().NoError(s.GetEnv().GetRemoteKeyManager().RemoveShare(ctx, pubKey))
	}
}

// TestRemoveLeftoverShares verifies that only the leftover share goes, that it can be added again later, and that
// Web3Signer then still refuses what conflicts with the signatures from before the removal.
func (s *ShareRemovalTestSuite) TestRemoveLeftoverShares() {
	testCurrentEpoch := phase0.Epoch(4200)
	s.GetEnv().SetTestCurrentEpoch(testCurrentEpoch)

	ctx, cancel := context.WithTimeout(s.GetContext(), 60*time.Second)
	defer cancel()

	remoteKeyManager := s.GetEnv().GetRemoteKeyManager()
	registered := s.AddValidator(ctx)
	leftover := s.AddValidator(ctx)

	// Another user of the signer added this share, so the key manager doesn't know it.
	foreign, err := common.GenerateValidatorShare(s.GetEnv().GetOperatorKey())
	s.Require().NoError(err)
	_, err = s.GetEnv().AddValidators(ctx, ssvsigner.ShareKeys{EncryptedPrivKey: foreign.EncryptedShare, PubKey: foreign.BLSPubKey})
	s.Require().NoError(err)

	s.T().Logf("✍️ Phase 1: Signing with the share that is left over later")
	testEpoch := testCurrentEpoch + 1
	testSlot := s.GetEnv().GetBeaconConfig().FirstSlotAtEpoch(testEpoch) + 5
	attestationData := common.NewTestAttestationData(testEpoch-1, testEpoch, testSlot)
	s.RequireValidSigning(ctx, attestationData, leftover.BLSPubKey, testSlot, spectypes.DomainAttester)

	s.T().Logf("🧹 Phase 2: Removing the leftover share")
	removed, err := remoteKeyManager.RemoveLeftoverShares(ctx, []phase0.BLSPubKey{registered.BLSPubKey})
	s.Require().NoError(err)
	s.Require().Equal([]phase0.BLSPubKey{leftover.BLSPubKey}, removed)

	validators, err := s.GetEnv().ListValidators(ctx)
	s.Require().NoError(err)
	s.Require().ElementsMatch([]phase0.BLSPubKey{registered.BLSPubKey, foreign.BLSPubKey}, validators)

	s.T().Logf("✅ Phase 3: Signing with the registered share")
	s.RequireValidSigning(ctx, attestationData, registered.BLSPubKey, testSlot, spectypes.DomainAttester)

	s.T().Logf("🔁 Phase 4: Adding the removed share again and signing with it")
	s.Require().NoError(remoteKeyManager.AddShare(ctx, leftover.EncryptedShare, leftover.BLSPubKey))
	laterSlot := testSlot + phase0.Slot(s.GetEnv().GetBeaconConfig().SlotsPerEpoch)
	laterAttestationData := common.NewTestAttestationData(testEpoch, testEpoch+1, laterSlot)
	s.RequireValidSigning(ctx, laterAttestationData, leftover.BLSPubKey, laterSlot, spectypes.DomainAttester)

	s.T().Logf("🛡️ Phase 5: Signing a double vote for an attestation from before the removal (should be rejected)")
	doubleVote := common.NewTestAttestationData(testEpoch-1, testEpoch, testSlot)
	doubleVote.BeaconBlockRoot = phase0.Root{0xAA}
	s.RequireFailedSigning(ctx, doubleVote, leftover.BLSPubKey, testSlot, spectypes.DomainAttester)
}

func TestShareRemoval(t *testing.T) {
	suite.Run(t, new(ShareRemovalTestSuite))
}
