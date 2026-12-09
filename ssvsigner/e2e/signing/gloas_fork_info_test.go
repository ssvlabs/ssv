package signing

import (
	"context"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec/altair"
	"github.com/attestantio/go-eth2-client/spec/gloas"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"github.com/stretchr/testify/suite"

	"github.com/ssvlabs/ssv/ssvsigner/e2e"
	"github.com/ssvlabs/ssv/ssvsigner/e2e/common"
	"github.com/ssvlabs/ssv/ssvsigner/e2e/testenv"
	"github.com/ssvlabs/ssv/ssvsigner/internal/beacontest"
)

// deployedWeb3Signer is a Web3Signer setup as operators run it: a released image started with a named
// network and no Gloas flags of its own.
type deployedWeb3Signer struct {
	name         string
	image        string
	network      string
	beaconConfig *common.BeaconConfig
	gloasEpoch   phase0.Epoch
	gloasVersion phase0.Version
	// scheduled: Web3Signer's own schedule for this network has Gloas at gloasEpoch, so the requests that
	// depend on that schedule (aggregates on both sides of the fork, the Gloas-only request types) are signed;
	// otherwise the Gloas aggregates and the Gloas-only requests must be refused.
	scheduled bool
}

// deployedWeb3Signers lists the setups to check. For most requests signed here, Web3Signer takes the fork
// version and genesis validators root from fork_info, and --network only has to put the slot at Altair or
// later. The aggregates differ: Web3Signer picks their container from its own schedule, so they sign only
// when its Gloas epoch equals the node's, and the Gloas-only requests need Gloas in that schedule.
var deployedWeb3Signers = []deployedWeb3Signer{
	{
		// An operator still on a pre-Gloas Web3Signer. On this image the Gloas aggregates and the Gloas-only
		// requests come back as errors, which the suite requires.
		name:         "hoodi 25.11.0",
		image:        "consensys/web3signer:25.11.0",
		network:      "hoodi",
		beaconConfig: common.HoodiBeaconConfig,
		gloasEpoch:   143616,
		gloasVersion: phase0.Version{0x80, 0x00, 0x09, 0x10},
	},
	{
		// The setup the ssvsigner README asks for on Hoodi from Gloas on: its own Hoodi schedule has Gloas.
		name:         "hoodi 26.12.0",
		image:        "consensys/web3signer:26.12.0",
		network:      "hoodi",
		beaconConfig: common.HoodiBeaconConfig,
		gloasEpoch:   143616,
		gloasVersion: phase0.Version{0x80, 0x00, 0x09, 0x10},
		scheduled:    true,
	},
}

// GloasForkInfoTestSuite signs, at Gloas slots, the block and the older requests the node still sends to
// Web3Signer there (attestation, randao reveal, aggregation slot and the sync committee requests), against a
// deployed Web3Signer setup; on a setup whose schedule has Gloas, also aggregates on both sides of the fork
// and a payload attestation. Web3Signer rebuilds the signing root from the request and its fork_info and
// refuses a mismatch, so a remote signature equal to the local one shows it derived the Gloas domain from
// fork_info. Both sides take the fork schedule from the same beacon config, so the suite shows Web3Signer
// agrees with what the node sends, not that the config matches Hoodi (common.HoodiBeaconConfig is checked
// against eth-clients/hoodi by hand).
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

	// From Gloas on, a committee attestation's index carries the payload status (SIP #94 §2): sign both
	// values, the second for a later target so it isn't a double vote.
	attestation := common.NewTestAttestationData(testCurrentEpoch, testCurrentEpoch+1, slot)
	attestation.Index = 1
	laterSlot := beaconConfig.FirstSlotAtEpoch(testCurrentEpoch+2) + 5
	attestationIndex0 := common.NewTestAttestationData(testCurrentEpoch, testCurrentEpoch+2, laterSlot)
	attestationIndex0.Index = 0
	firstGloasSlot := beaconConfig.FirstSlotAtEpoch(d.gloasEpoch)
	syncCommitteeBlockRoot := phase0.Root{0x04}

	tests := []struct {
		name       string
		obj        spectypes.HashRoot
		domainType phase0.DomainType
		slot       phase0.Slot
	}{
		{"Fulu randao reveal", spectypes.SSZUint64(beaconConfig.EstimatedEpochAtSlot(fuluSlot)), spectypes.DomainRandao, fuluSlot},
		{"Fulu sync committee message", spectypes.SSZBytes(syncCommitteeBlockRoot[:]), spectypes.DomainSyncCommittee, fuluSlot},
		// Both sides of the fork epoch, for the requests that aren't slashing-protected; the attestation is in
		// TestGloasForkBoundaryAttestation.
		{"last Fulu slot randao", spectypes.SSZUint64(d.gloasEpoch - 1), spectypes.DomainRandao, firstGloasSlot - 1},
		{"last Fulu slot sync committee message", spectypes.SSZBytes(syncCommitteeBlockRoot[:]), spectypes.DomainSyncCommittee, firstGloasSlot - 1},
		{"first Gloas slot randao", spectypes.SSZUint64(d.gloasEpoch), spectypes.DomainRandao, firstGloasSlot},
		{"first Gloas slot sync committee message", spectypes.SSZBytes(syncCommitteeBlockRoot[:]), spectypes.DomainSyncCommittee, firstGloasSlot},
		{"first Gloas slot aggregation slot", spectypes.SSZUint64(firstGloasSlot), spectypes.DomainSelectionProof, firstGloasSlot},
		{"beacon block", beacontest.GloasBlock(slot, 0), spectypes.DomainProposer, slot},
		{"attestation", attestation, spectypes.DomainAttester, slot},
		{"attestation with index 0", attestationIndex0, spectypes.DomainAttester, laterSlot},
		{"randao reveal", spectypes.SSZUint64(beaconConfig.EstimatedEpochAtSlot(slot)), spectypes.DomainRandao, slot},
		{"aggregation slot", spectypes.SSZUint64(slot), spectypes.DomainSelectionProof, slot},
		{"sync committee message", spectypes.SSZBytes(syncCommitteeBlockRoot[:]), spectypes.DomainSyncCommittee, slot},
		{"sync committee selection proof", &altair.SyncAggregatorSelectionData{Slot: slot, SubcommitteeIndex: 1}, spectypes.DomainSyncCommitteeSelectionProof, slot},
		{"sync committee contribution and proof", common.NewTestContributionAndProof(slot, 1, 0), spectypes.DomainContributionAndProof, slot},
	}
	// Web3Signer picks the aggregate's container from its own schedule and accepts the Gloas-only types only
	// once Gloas is in it. Aggregates on both sides of the fork epoch catch a schedule whose Gloas epoch is
	// earlier or later than the node's.
	schedule := []struct {
		name       string
		obj        spectypes.HashRoot
		domainType phase0.DomainType
		slot       phase0.Slot
	}{
		{"Gloas aggregate and proof", common.NewTestGloasAggregateAndProof(common.NewTestAttestationData(testCurrentEpoch, testCurrentEpoch+1, slot), 0), spectypes.DomainAggregateAndProof, slot},
		{"first Gloas slot aggregate and proof", common.NewTestGloasAggregateAndProof(common.NewTestAttestationData(d.gloasEpoch-1, d.gloasEpoch, firstGloasSlot), 0), spectypes.DomainAggregateAndProof, firstGloasSlot},
		{"payload attestation", &gloas.PayloadAttestationData{BeaconBlockRoot: phase0.Root{0x01}, Slot: slot, PayloadPresent: true}, spectypes.DomainPTCAttester, slot},
	}
	if d.scheduled {
		tests = append(tests, schedule...)
		tests = append(tests, struct {
			name       string
			obj        spectypes.HashRoot
			domainType phase0.DomainType
			slot       phase0.Slot
		}{"last Fulu slot aggregate and proof", common.NewTestElectraAggregateAndProof(common.NewTestAttestationData(d.gloasEpoch-2, d.gloasEpoch-1, firstGloasSlot-1), 0), spectypes.DomainAggregateAndProof, firstGloasSlot - 1})
	} else {
		// Without Gloas in its schedule, Web3Signer refuses these: an error, never a signature.
		for _, tt := range schedule {
			s.Run(tt.name+" is refused", func() {
				domain, err := s.CalculateDomain(tt.domainType, s.GetEnv().GetBeaconConfig().EstimatedEpochAtSlot(tt.slot))
				s.Require().NoError(err)
				_, _, err = s.GetEnv().GetRemoteKeyManager().SignBeaconObject(ctx, tt.obj, domain, pubKey, tt.slot, tt.domainType)
				s.Require().ErrorContains(err, "error status")
			})
		}
	}

	for _, tt := range tests {
		s.Run(tt.name, func() {
			s.requireSameSignature(ctx, pubKey, tt.obj, tt.domainType, tt.slot)
		})
	}
}

// TestGloasForkBoundaryAttestation signs an attestation at the first Gloas slot, targeting the fork epoch.
// It needs its own clock: the slashing-protection bump sits at the last Fulu epoch.
func (s *GloasForkInfoTestSuite) TestGloasForkBoundaryAttestation() {
	d := s.deployed
	s.GetEnv().SetTestCurrentEpoch(d.gloasEpoch - 1)

	ctx, cancel := context.WithTimeout(s.GetContext(), 60*time.Second)
	defer cancel()

	pubKey := s.AddValidator(ctx).BLSPubKey
	slot := s.GetEnv().GetBeaconConfig().FirstSlotAtEpoch(d.gloasEpoch)
	attestation := common.NewTestAttestationData(d.gloasEpoch-1, d.gloasEpoch, slot)
	attestation.Index = 1
	s.requireSameSignature(ctx, pubKey, attestation, spectypes.DomainAttester, slot)
}

// requireSameSignature signs obj at slot with the local and the remote key manager and requires the same
// signature. The roots are compared too, though both sides compute them from the same domain; the
// signature is the real check, since Web3Signer refuses a root it doesn't derive itself.
func (s *GloasForkInfoTestSuite) requireSameSignature(ctx context.Context, pubKey phase0.BLSPubKey, obj spectypes.HashRoot, domainType phase0.DomainType, slot phase0.Slot) {
	domain, err := s.CalculateDomain(domainType, s.GetEnv().GetBeaconConfig().EstimatedEpochAtSlot(slot))
	s.Require().NoError(err)

	localSig, localRoot, err := s.GetEnv().GetLocalKeyManager().SignBeaconObject(ctx, obj, domain, pubKey, slot, domainType)
	s.Require().NoError(err, "Local key manager failed to sign")

	remoteSig, remoteRoot, err := s.GetEnv().GetRemoteKeyManager().SignBeaconObject(ctx, obj, domain, pubKey, slot, domainType)
	s.Require().NoError(err, "Remote key manager failed to sign")

	s.Require().Equal(localRoot, remoteRoot, "local vs remote signing root should match")
	s.Require().Equal(localSig, remoteSig, "local vs remote signature should match")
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
