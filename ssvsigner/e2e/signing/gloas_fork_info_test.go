package signing

import (
	"context"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec/altair"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"github.com/stretchr/testify/suite"

	"github.com/ssvlabs/ssv/ssvsigner/e2e"
	"github.com/ssvlabs/ssv/ssvsigner/e2e/common"
	"github.com/ssvlabs/ssv/ssvsigner/e2e/testenv"
)

// deployedWeb3Signer is a Web3Signer setup as operators run it: a released image started with a named
// network and no Gloas configuration of its own. At Gloas slots it learns the fork only from the request's
// fork_info.
type deployedWeb3Signer struct {
	name         string
	image        string
	network      string
	beaconConfig *common.BeaconConfig
	gloasEpoch   phase0.Epoch
	gloasVersion phase0.Version
}

// deployedWeb3Signers lists the setups to check. Web3Signer builds every signing root here from the
// request's fork_info (fork version and genesis validators root); --network only picks Teku's milestone for
// the slot, which is Fulu at these epochs on any network. So the axis that matters is the image: add a row
// for another release operators may still run, not for another network.
var deployedWeb3Signers = []deployedWeb3Signer{
	{
		// An operator still on a pre-Gloas Web3Signer (v25.11.0, --network=hoodi). The ssvsigner README asks
		// for 26.12.0 or later from Gloas on; this row checks the requests that still work before the upgrade.
		name:         "hoodi",
		image:        "consensys/web3signer:25.11.0",
		network:      "hoodi",
		beaconConfig: common.HoodiBeaconConfig,
		gloasEpoch:   143616,
		gloasVersion: phase0.Version{0x80, 0x00, 0x09, 0x10},
	},
}

// GloasForkInfoTestSuite signs, at Gloas slots, the requests the node still sends to Web3Signer there
// (attestation, randao reveal, aggregation slot and the sync committee requests), against a deployed
// Web3Signer setup. Web3Signer rebuilds the signing root from the request and its fork_info and refuses a
// mismatch, so a remote signature equal to the local one shows it derived the Gloas domain from fork_info.
type GloasForkInfoTestSuite struct {
	e2e.E2ETestSuite
	deployed deployedWeb3Signer
}

func (s *GloasForkInfoTestSuite) TestGloasForkInfo() {
	d := s.deployed
	testCurrentEpoch := d.gloasEpoch + 2
	s.GetEnv().SetTestCurrentEpoch(testCurrentEpoch)

	ctx, cancel := context.WithTimeout(s.GetContext(), 60*time.Second)
	defer cancel()

	pubKey := s.AddValidator(ctx).BLSPubKey
	beaconConfig := s.GetEnv().GetBeaconConfig()

	// Past the slashing-protection bump AddValidator applies at the current slot.
	slot := beaconConfig.FirstSlotAtEpoch(testCurrentEpoch+1) + 5
	_, fork := beaconConfig.ForkAtEpoch(beaconConfig.EstimatedEpochAtSlot(slot))
	s.Require().Equal(d.gloasVersion, fork.CurrentVersion, "the signing slot must be a Gloas slot")

	// A Fulu slot as the control. Web3Signer takes this fork from fork_info too.
	fuluSlot := beaconConfig.FirstSlotAtEpoch(d.gloasEpoch-1) + 5

	// From Gloas on, a committee attestation's index carries the payload status (SIP #94 §2).
	attestation := common.NewTestAttestationData(testCurrentEpoch, testCurrentEpoch+1, slot)
	attestation.Index = 1
	syncCommitteeBlockRoot := phase0.Root{0x04}

	tests := []struct {
		name       string
		obj        spectypes.HashRoot
		domainType phase0.DomainType
		slot       phase0.Slot
	}{
		{"Fulu randao reveal", spectypes.SSZUint64(beaconConfig.EstimatedEpochAtSlot(fuluSlot)), spectypes.DomainRandao, fuluSlot},
		{"Fulu sync committee message", spectypes.SSZBytes(syncCommitteeBlockRoot[:]), spectypes.DomainSyncCommittee, fuluSlot},
		// Both sides of the fork epoch, for the requests that aren't slashing-protected.
		{"last Fulu slot randao", spectypes.SSZUint64(d.gloasEpoch - 1), spectypes.DomainRandao, beaconConfig.FirstSlotAtEpoch(d.gloasEpoch) - 1},
		{"first Gloas slot randao", spectypes.SSZUint64(d.gloasEpoch), spectypes.DomainRandao, beaconConfig.FirstSlotAtEpoch(d.gloasEpoch)},
		{"first Gloas slot sync committee message", spectypes.SSZBytes(syncCommitteeBlockRoot[:]), spectypes.DomainSyncCommittee, beaconConfig.FirstSlotAtEpoch(d.gloasEpoch)},
		{"attestation", attestation, spectypes.DomainAttester, slot},
		{"randao reveal", spectypes.SSZUint64(beaconConfig.EstimatedEpochAtSlot(slot)), spectypes.DomainRandao, slot},
		{"aggregation slot", spectypes.SSZUint64(slot), spectypes.DomainSelectionProof, slot},
		{"sync committee message", spectypes.SSZBytes(syncCommitteeBlockRoot[:]), spectypes.DomainSyncCommittee, slot},
		{"sync committee selection proof", &altair.SyncAggregatorSelectionData{Slot: slot, SubcommitteeIndex: 1}, spectypes.DomainSyncCommitteeSelectionProof, slot},
		{"sync committee contribution and proof", common.NewTestContributionAndProof(slot, 1, 0), spectypes.DomainContributionAndProof, slot},
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			domain, err := s.CalculateDomain(tt.domainType, beaconConfig.EstimatedEpochAtSlot(tt.slot))
			s.Require().NoError(err)

			localSig, localRoot, err := s.GetEnv().GetLocalKeyManager().SignBeaconObject(
				ctx, tt.obj, domain, pubKey, tt.slot, tt.domainType)
			s.Require().NoError(err, "Local key manager failed to sign")

			remoteSig, remoteRoot, err := s.GetEnv().GetRemoteKeyManager().SignBeaconObject(
				ctx, tt.obj, domain, pubKey, tt.slot, tt.domainType)
			s.Require().NoError(err, "Remote key manager failed to sign")

			s.Require().Equal(localRoot, remoteRoot, "local vs remote signing root should match")
			s.Require().Equal(localSig, remoteSig, "local vs remote signature should match")
		})
	}
}

// TestGloasForkInfo runs the suite once per deployed Web3Signer setup.
func TestGloasForkInfo(t *testing.T) {
	for _, d := range deployedWeb3Signers {
		t.Run(d.name, func(t *testing.T) {
			suite.Run(t, &GloasForkInfoTestSuite{
				E2ETestSuite: e2e.E2ETestSuite{
					NewEnvironment: func(ctx context.Context) (*testenv.TestEnvironment, error) {
						return testenv.NewTestEnvironmentFor(ctx, d.image, []string{"--network=" + d.network},
							testenv.WithGloasFork(d.beaconConfig, d.gloasEpoch, d.gloasVersion))
					},
				},
				deployed: d,
			})
		})
	}
}
