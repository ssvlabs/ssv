package signing

import (
	"context"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"github.com/stretchr/testify/suite"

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

func TestShareRemoval(t *testing.T) {
	suite.Run(t, new(ShareRemovalTestSuite))
}
