package ssv

import (
	"fmt"
	"testing"

	"github.com/OffchainLabs/go-bitfield"
	"github.com/attestantio/go-eth2-client/spec"
	eth2gloas "github.com/attestantio/go-eth2-client/spec/gloas"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	spectestingutils "github.com/ssvlabs/ssv-spec/types/testingutils"
	"github.com/stretchr/testify/require"

	"github.com/ssvlabs/ssv/networkconfig"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
	"github.com/ssvlabs/ssv/protocol/v2/types/ssvtestingutils"
	"github.com/ssvlabs/ssv/ssvsigner/ekm"
)

// TestVoteCheckerSourceTargetEpoch pins the behavior of the source/target epoch check in
// PreGloasBeaconVote.Validate, which the voteChecker applies.
//
// The current implementation uses `source.Epoch >= target.Epoch` to reject the BeaconVote,
// which is stricter than the Ethereum consensus-specs validity rule for attestations. Per
// `process_attestation` in https://github.com/ethereum/consensus-specs/blob/master/specs/phase0/beacon-chain.md
// the only attestation-data validity constraints are:
//   - data.target.epoch ∈ {get_previous_epoch(state), get_current_epoch(state)}
//   - data.source == state.{current,previous}_justified_checkpoint (per target.epoch)
//
// There is no `source.epoch < target.epoch` rule at validity time; that inequality is the
// Casper FFG surround-vote *slashing* rule (consensus-specs phase0/beacon-chain.md, the
// "Attester Slashing" section), and SSV's slashing protection covers it independently a few
// lines below.
//
// The over-strict `>=` rejects the genesis-epoch case where both source and target legitimately
// equal 0 (because state.{current,previous}_justified_checkpoint == Checkpoint(0, ⊥) at genesis).
// This causes every fresh-genesis cross-client test to fail on every committee duty throughout
// epoch 0 — observed in the v2.4.3 ↔ Anchor v1.2.3 interop logs.
//
// The corresponding ssv-spec rule with the same bug is at ssv-spec v1.2.2 ssv/value_check.go:53;
// filed upstream at ssvlabs/ssv-spec#631. SSV-Go's one-character mirror fix (`>=` → `>`) is held
// back until spec-maintainer direction is confirmed on #631, to avoid SSV drifting from the
// canonical spec unilaterally.
//
// When the spec fix lands, the genesis sub-test's assertion needs to flip: the source/target
// gate should no longer fire on `(0, 0)`. The source-greater-than-target sub-test is unaffected
// by the fix.
func TestVoteCheckerSourceTargetEpoch(t *testing.T) {
	t.Run("genesis: source.Epoch == target.Epoch == 0 currently rejected (B1 bug)", func(t *testing.T) {
		checker := NewVoteChecker(nil, 0, []phase0.BLSPubKey{}, &ssvtypes.PreGloasBeaconVote{})
		err := checker.CheckValue(encodeBeaconVote(t, 0, 0))
		require.ErrorContains(t, err, "source >= target")
		// TODO(B1 fix): once the fix lands, this assertion should flip — at minimum
		// the source/target gate should no longer fire on (0, 0).
	})

	t.Run("source.Epoch > target.Epoch is rejected (unchanged by the B1 fix)", func(t *testing.T) {
		checker := NewVoteChecker(nil, 0, []phase0.BLSPubKey{}, &ssvtypes.PreGloasBeaconVote{})
		err := checker.CheckValue(encodeBeaconVote(t, 1, 0))
		require.ErrorContains(t, err, "source >= target")
	})
}

// encodeBeaconVote returns SSZ bytes for a pre-Gloas BeaconVote with the requested source/target epochs
// and zero block root. Suitable for tests that exercise the source/target gate, which fires
// before any downstream check (slashing or expected-vote) so a nil signer/expectedVote on the
// voteChecker is fine.
func encodeBeaconVote(t *testing.T, sourceEpoch, targetEpoch phase0.Epoch) []byte {
	t.Helper()
	bv := &ssvtypes.PreGloasBeaconVote{
		BlockRoot: phase0.Root{},
		Source:    &phase0.Checkpoint{Epoch: sourceEpoch},
		Target:    &phase0.Checkpoint{Epoch: targetEpoch},
	}
	data, err := bv.Encode()
	require.NoError(t, err)
	return data
}

// The value's Version must be the running duty slot's fork: Gloas and Electra attestations encode alike, so the
// same value validates under either, and only the slot tells which roots the aggregators must sign. A value naming
// another fork is rejected; with no running duty (nil, or 0 before one starts) the pin is skipped.
func TestAggregatorCommitteeChecker_VersionPinnedToSlotFork(t *testing.T) {
	const gloasEpoch = 10 // past the test network's Fulu fork
	cfg := networkconfig.TestNetworkWithGloas(gloasEpoch).Beacon
	gloasSlot := cfg.FirstSlotAtEpoch(gloasEpoch)
	fuluSlot := gloasSlot - 1

	duty := ssvtestingutils.TestingAggregatorCommitteeDuty([]int{spectestingutils.TestingValidatorIndex}, nil, spec.DataVersionFulu)
	cd := ssvtestingutils.TestAggregatorCommitteeConsensusDataForDuty(duty, spec.DataVersionFulu, nil)
	value := func(version spec.DataVersion) []byte {
		cd.Version = version
		encoded, err := cd.Encode()
		require.NoError(t, err)
		return encoded
	}
	check := func(running phase0.Slot, version spec.DataVersion) error {
		return NewAggregatorCommitteeChecker(cfg, func() phase0.Slot { return running }).CheckValue(value(version))
	}

	require.NoError(t, check(gloasSlot, spec.DataVersionGloas))
	require.NoError(t, check(fuluSlot, spec.DataVersionFulu))
	for _, tc := range []struct {
		running phase0.Slot
		version spec.DataVersion
	}{
		{gloasSlot, spec.DataVersionFulu},
		{gloasSlot, spec.DataVersionElectra},
		{fuluSlot, spec.DataVersionGloas},
	} {
		var specErr *spectypes.Error
		require.ErrorAs(t, check(tc.running, tc.version), &specErr, "running slot %d, version %s", tc.running, tc.version)
		require.Equal(t, spectypes.QBFTValueInvalidErrorCode, specErr.Code)
	}

	require.NoError(t, check(0, spec.DataVersionElectra))
	require.NoError(t, NewAggregatorCommitteeChecker(cfg, nil).CheckValue(value(spec.DataVersionElectra)))
}

// TestValidateNoDuplicateAggregatorCommittee covers the duplicate-rejection that closes the
// per-index partial-signature cap gap: a validator index may repeat across the two sets (an
// aggregator and a contributor for the same numeric index are distinct), but not within a set.
func TestValidateNoDuplicateAggregatorCommittee(t *testing.T) {
	agg := func(vi phase0.ValidatorIndex, ci uint64) spectypes.AssignedAggregator {
		return spectypes.AssignedAggregator{ValidatorIndex: vi, CommitteeIndex: ci}
	}

	t.Run("clean data passes", func(t *testing.T) {
		cd := &spectypes.AggregatorCommitteeConsensusData{
			Aggregators:  []spectypes.AssignedAggregator{agg(1, 0), agg(2, 0), agg(1, 3)},
			Contributors: []spectypes.AssignedAggregator{agg(1, 0), agg(1, 1), agg(2, 0)},
		}
		require.NoError(t, validateNoDuplicateAggregatorCommittee(cd))
	})

	t.Run("same (validator, index) across the two sets is allowed", func(t *testing.T) {
		cd := &spectypes.AggregatorCommitteeConsensusData{
			Aggregators:  []spectypes.AssignedAggregator{agg(7, 0)},
			Contributors: []spectypes.AssignedAggregator{agg(7, 0)},
		}
		require.NoError(t, validateNoDuplicateAggregatorCommittee(cd))
	})

	t.Run("duplicate aggregator rejected", func(t *testing.T) {
		cd := &spectypes.AggregatorCommitteeConsensusData{
			Aggregators: []spectypes.AssignedAggregator{agg(5, 2), agg(5, 2)},
		}
		require.ErrorContains(t, validateNoDuplicateAggregatorCommittee(cd), "duplicate aggregator")
	})

	t.Run("duplicate contributor rejected", func(t *testing.T) {
		cd := &spectypes.AggregatorCommitteeConsensusData{
			Contributors: []spectypes.AssignedAggregator{agg(9, 1), agg(9, 1)},
		}
		require.ErrorContains(t, validateNoDuplicateAggregatorCommittee(cd), "duplicate contributor")
	})
}

// fakeSlashingSigner implements ekm.BeaconSigner for value-check tests. Only IsAttestationSlashable is
// exercised; the embedded nil interface panics if any other method is called, which surfaces an
// unexpected dependency rather than hiding it.
type fakeSlashingSigner struct {
	ekm.BeaconSigner
	slashable error
}

func (f fakeSlashingSigner) IsAttestationSlashable(phase0.BLSPubKey, *phase0.AttestationData) error {
	return f.slashable
}

func (f fakeSlashingSigner) IsBeaconBlockSlashable(phase0.BLSPubKey, phase0.Slot) error {
	return f.slashable
}

func gloasVote(source, target phase0.Epoch, index phase0.CommitteeIndex) *gloas.GloasBeaconVote {
	return &gloas.GloasBeaconVote{
		BlockRoot:            phase0.Root{0x01},
		Source:               &phase0.Checkpoint{Epoch: source},
		Target:               &phase0.Checkpoint{Epoch: target},
		AttestationDataIndex: index,
	}
}

func encodeGloasVote(t *testing.T, v *gloas.GloasBeaconVote) []byte {
	t.Helper()
	b, err := v.Encode()
	require.NoError(t, err)
	return b
}

func newGloasChecker(signer ekm.BeaconSigner, expected *gloas.GloasBeaconVote) ValueChecker {
	return NewGloasVoteChecker(signer, 64, []phase0.BLSPubKey{{}}, expected, nil)
}

// SIP #94 §2 same-slot check: with the operator's own view naming the value's block root as this slot's
// block, index 1 is rejected — the network would reject that attestation outright — while index 0, index 1
// for another block, and index 1 without any view all pass.
func TestGloasVoteChecker_SameSlotIndex(t *testing.T) {
	expected := gloasVote(1, 2, 0)
	sameSlot := expected.BlockRoot
	checker := NewGloasVoteChecker(fakeSlashingSigner{}, 64, []phase0.BLSPubKey{{}}, expected, &sameSlot)

	var specErr *spectypes.Error
	require.ErrorAs(t, checker.CheckValue(encodeGloasVote(t, gloasVote(1, 2, 1))), &specErr)
	require.Equal(t, spectypes.BeaconVoteSameSlotIndexErrorCode, specErr.Code)
	require.NoError(t, checker.CheckValue(encodeGloasVote(t, gloasVote(1, 2, 0))))

	otherBlock := gloasVote(1, 2, 1)
	otherBlock.BlockRoot = phase0.Root{0x02}
	require.NoError(t, checker.CheckValue(encodeGloasVote(t, otherBlock)))

	require.NoError(t, newGloasChecker(fakeSlashingSigner{}, expected).CheckValue(encodeGloasVote(t, gloasVote(1, 2, 1))))
}

// Both payload-status indices (0 = EMPTY, 1 = FULL) pass when source < target, the epochs match the
// expected vote, and the attestation is not slashable.
func TestGloasVoteChecker_Valid(t *testing.T) {
	for _, index := range []phase0.CommitteeIndex{0, 1} {
		expected := gloasVote(1, 2, index)
		checker := newGloasChecker(fakeSlashingSigner{}, expected)
		require.NoError(t, checker.CheckValue(encodeGloasVote(t, gloasVote(1, 2, index))))
	}
}

// AttestationDataIndex outside {0, 1} is rejected.
func TestGloasVoteChecker_IndexOutOfRange(t *testing.T) {
	expected := gloasVote(1, 2, 0)
	checker := newGloasChecker(fakeSlashingSigner{}, expected)
	var specErr *spectypes.Error
	require.ErrorAs(t, checker.CheckValue(encodeGloasVote(t, gloasVote(1, 2, 2))), &specErr)
	require.Equal(t, spectypes.BeaconVoteInvalidIndexErrorCode, specErr.Code)
}

func TestGloasVoteChecker_SourceNotBeforeTarget(t *testing.T) {
	expected := gloasVote(2, 2, 0)
	checker := newGloasChecker(fakeSlashingSigner{}, expected)
	var specErr *spectypes.Error
	require.ErrorAs(t, checker.CheckValue(encodeGloasVote(t, gloasVote(2, 2, 0))), &specErr)
	require.Equal(t, spectypes.AttestationSourceNotLessThanTargetErrorCode, specErr.Code)
}

// Epoch-only majority-fork protection: a vote whose target epoch differs from the operator's expected
// vote is rejected (the index, by contrast, is trusted from the leader and not compared).
func TestGloasVoteChecker_EpochMismatch(t *testing.T) {
	expected := gloasVote(1, 2, 0)
	checker := newGloasChecker(fakeSlashingSigner{}, expected)
	require.Error(t, checker.CheckValue(encodeGloasVote(t, gloasVote(1, 3, 0))))
}

func TestGloasVoteChecker_Slashable(t *testing.T) {
	expected := gloasVote(1, 2, 0)
	checker := newGloasChecker(fakeSlashingSigner{slashable: fmt.Errorf("slashable")}, expected)
	require.Error(t, checker.CheckValue(encodeGloasVote(t, gloasVote(1, 2, 0))))
}

func TestGloasVoteChecker_DecodeError(t *testing.T) {
	expected := gloasVote(1, 2, 0)
	checker := newGloasChecker(fakeSlashingSigner{}, expected)
	require.Error(t, checker.CheckValue([]byte{0x00, 0x01, 0x02})) // too short for a 120-byte vote
}

// --- proposer checker, Gloas (ePBS) ---

const (
	gloasProposerSlot  = phase0.Slot(8)
	gloasProposerIndex = phase0.ValidatorIndex(7)
)

var gloasProposerPK = phase0.BLSPubKey{0x42}

// gloasProposerBlock is the test block for the slot, proposed by the duty's validator.
func gloasProposerBlock(slot phase0.Slot) *gloas.BeaconBlock {
	block := gloas.TestingBeaconBlock(slot)
	block.ProposerIndex = gloasProposerIndex
	return block
}

func gloasProposerConsensusData(t *testing.T, dataSSZ []byte) []byte {
	t.Helper()
	cd := &spectypes.ProposerConsensusData{
		Duty: spectypes.ValidatorDuty{
			Type:           spectypes.BNRoleProposer,
			PubKey:         gloasProposerPK,
			ValidatorIndex: gloasProposerIndex,
			Slot:           gloasProposerSlot,
		},
		Version: networkconfig.DataVersionGloas,
		DataSSZ: dataSSZ,
	}
	out, err := cd.Encode()
	require.NoError(t, err)
	return out
}

// gloasProposalSSZ is a self-build §4 value for the slot: the test block plus a payload_root.
func gloasProposalSSZ(t *testing.T, slot phase0.Slot) []byte {
	t.Helper()
	return encodeGloasProposal(t, &gloas.GloasProposalData{Block: gloasProposerBlock(slot), PayloadRoot: phase0.Root{0x50, 0x51, 0x52}})
}

func encodeGloasProposal(t *testing.T, proposal *gloas.GloasProposalData) []byte {
	t.Helper()
	dataSSZ, err := proposal.Encode()
	require.NoError(t, err)
	return dataSSZ
}

func newGloasProposerChecker(signer ekm.BeaconSigner) ValueChecker {
	cfg := networkconfig.TestNetworkWithGloas(0)
	return NewProposerChecker(signer, cfg.Beacon, spectypes.ValidatorPK(gloasProposerPK), gloasProposerIndex, phase0.BLSPubKey{}, nil)
}

// A Gloas proposer value validates via the node-side decode of the §4 wrapper (there is no spectypes
// Gloas block version); the decoded block's slot drives the slashing check.
func TestProposerChecker_GloasValid(t *testing.T) {
	checker := newGloasProposerChecker(fakeSlashingSigner{})
	require.NoError(t, checker.CheckValue(gloasProposerConsensusData(t, gloasProposalSSZ(t, gloasProposerSlot))))
}

func TestProposerChecker_GloasSlashable(t *testing.T) {
	checker := newGloasProposerChecker(fakeSlashingSigner{slashable: fmt.Errorf("slashable")})
	require.Error(t, checker.CheckValue(gloasProposerConsensusData(t, gloasProposalSSZ(t, gloasProposerSlot))))
}

// The value must be for the duty the runner is running (SIP #94 §4): another slot's value is rejected with
// ProposerDutySlotMismatchErrorCode before anything else is checked, the running slot passes, and 0 (no duty
// started yet) skips the check.
func TestProposerChecker_RunningDutySlot(t *testing.T) {
	cfg := networkconfig.TestNetworkWithGloas(0)
	value := gloasProposerConsensusData(t, gloasProposalSSZ(t, gloasProposerSlot))
	check := func(running phase0.Slot) error {
		checker := NewProposerChecker(fakeSlashingSigner{}, cfg.Beacon, spectypes.ValidatorPK(gloasProposerPK), gloasProposerIndex,
			phase0.BLSPubKey{}, func() phase0.Slot { return running })
		return checker.CheckValue(value)
	}

	require.NoError(t, check(gloasProposerSlot))
	require.NoError(t, check(0))

	for _, running := range []phase0.Slot{gloasProposerSlot - 1, gloasProposerSlot + 1} {
		err := check(running)
		var specErr *spectypes.Error
		require.ErrorAs(t, err, &specErr, "running slot %d", running)
		require.Equal(t, spectypes.ProposerDutySlotMismatchErrorCode, specErr.Code, "running slot %d", running)
	}
}

// DataSSZ that is not a valid Gloas proposal value fails the node-side validity check.
func TestProposerChecker_GloasDecodeError(t *testing.T) {
	checker := newGloasProposerChecker(fakeSlashingSigner{})
	require.Error(t, checker.CheckValue(gloasProposerConsensusData(t, []byte{0x00, 0x01, 0x02})))
}

// A block whose own slot differs from the duty slot is rejected: the anti-harvest guard in
// checkValidatorConsensusData (SIP #94 §4).
func TestProposerChecker_GloasBlockSlotMismatch(t *testing.T) {
	checker := newGloasProposerChecker(fakeSlashingSigner{})
	err := checker.CheckValue(gloasProposerConsensusData(t, gloasProposalSSZ(t, gloasProposerSlot+1)))
	require.ErrorContains(t, err, "does not match duty slot")
}

// The block's proposer must be the duty's validator (SIP #94 §4): a block stamped with another index is rejected.
func TestProposerChecker_GloasProposerIndexMismatch(t *testing.T) {
	checker := newGloasProposerChecker(fakeSlashingSigner{})
	block := gloasProposerBlock(gloasProposerSlot)
	block.ProposerIndex++
	value := encodeGloasProposal(t, &gloas.GloasProposalData{Block: block, PayloadRoot: phase0.Root{0x50}})

	var specErr *spectypes.Error
	require.ErrorAs(t, checker.CheckValue(gloasProposerConsensusData(t, value)), &specErr)
	require.Equal(t, spectypes.ProposerBlockProposerIndexMismatchErrorCode, specErr.Code)
}

// The bid must be the block's, for its slot and on its parent (SIP #94 §4): the beacon chain rejects a block whose
// bid names another, so such a value is rejected.
func TestProposerChecker_GloasBidMismatch(t *testing.T) {
	checker := newGloasProposerChecker(fakeSlashingSigner{})
	for name, tc := range map[string]struct {
		edit func(bid *gloas.ExecutionPayloadBid)
		code int
	}{
		"slot":        {func(bid *gloas.ExecutionPayloadBid) { bid.Slot++ }, spectypes.ProposerBidSlotMismatchErrorCode},
		"parent root": {func(bid *gloas.ExecutionPayloadBid) { bid.ParentBlockRoot = phase0.Root{0x01} }, spectypes.ProposerBidParentRootMismatchErrorCode},
	} {
		t.Run(name, func(t *testing.T) {
			block := gloasProposerBlock(gloasProposerSlot)
			tc.edit(block.Body.SignedExecutionPayloadBid.Message)
			value := encodeGloasProposal(t, &gloas.GloasProposalData{Block: block, PayloadRoot: phase0.Root{0x50}})

			var specErr *spectypes.Error
			require.ErrorAs(t, checker.CheckValue(gloasProposerConsensusData(t, value)), &specErr)
			require.Equal(t, tc.code, specErr.Code)
		})
	}
}

// A block over one of its list limits is rejected (SIP #94 §4): the beacon chain would reject it.
func TestProposerChecker_GloasListLimit(t *testing.T) {
	checker := newGloasProposerChecker(fakeSlashingSigner{})
	block := gloasProposerBlock(gloasProposerSlot)
	block.Body.VoluntaryExits = make([]*phase0.SignedVoluntaryExit, 17) // MAX_VOLUNTARY_EXITS + 1
	for i := range block.Body.VoluntaryExits {
		block.Body.VoluntaryExits[i] = &phase0.SignedVoluntaryExit{Message: &phase0.VoluntaryExit{}}
	}
	value := encodeGloasProposal(t, &gloas.GloasProposalData{Block: block, PayloadRoot: phase0.Root{0x50}})

	var specErr *spectypes.Error
	require.ErrorAs(t, checker.CheckValue(gloasProposerConsensusData(t, value)), &specErr)
	require.Equal(t, spectypes.QBFTValueInvalidErrorCode, specErr.Code)
	require.ErrorContains(t, specErr, "voluntary exits")
}

// payload_root MUST be zero iff the bid is not self-build (SIP #94 §4): a self-build value without one
// cannot be revealed, an external bid with one is malformed. Both directions are rejected; both honest
// shapes pass.
func TestProposerChecker_GloasPayloadRootPresence(t *testing.T) {
	checker := newGloasProposerChecker(fakeSlashingSigner{})

	selfBuildZero := encodeGloasProposal(t, &gloas.GloasProposalData{Block: gloasProposerBlock(gloasProposerSlot)})
	require.ErrorContains(t, checker.CheckValue(gloasProposerConsensusData(t, selfBuildZero)), "payload_root presence")

	external := gloasProposerBlock(gloasProposerSlot)
	external.Body.SignedExecutionPayloadBid.Message.BuilderIndex = 3
	externalZero := encodeGloasProposal(t, &gloas.GloasProposalData{Block: external})
	require.NoError(t, checker.CheckValue(gloasProposerConsensusData(t, externalZero)))
	externalNonZero := encodeGloasProposal(t, &gloas.GloasProposalData{Block: external, PayloadRoot: phase0.Root{0x01}})
	require.ErrorContains(t, checker.CheckValue(gloasProposerConsensusData(t, externalNonZero)), "payload_root presence")
}

// A value on a Gloas slot carrying any other Version is rejected: our slot-based branch and ssv-spec's
// version-based ProposerValueCheckF must agree on the fork, so a Byzantine leader can't split the value
// check across a mixed cluster. Honest proposers always stamp Version == the slot's fork; here only the
// Version is wrong (the value itself is a valid Gloas value for the duty slot).
func TestProposerChecker_GloasVersionMismatch(t *testing.T) {
	checker := newGloasProposerChecker(fakeSlashingSigner{})
	for _, version := range []spec.DataVersion{networkconfig.DataVersionGloas - 1, networkconfig.DataVersionGloas + 1} {
		cd := &spectypes.ProposerConsensusData{
			Duty: spectypes.ValidatorDuty{
				Type:           spectypes.BNRoleProposer,
				PubKey:         gloasProposerPK,
				ValidatorIndex: gloasProposerIndex,
				Slot:           gloasProposerSlot,
			},
			Version: version,
			DataSSZ: gloasProposalSSZ(t, gloasProposerSlot),
		}
		value, err := cd.Encode()
		require.NoError(t, err)
		require.ErrorContains(t, checker.CheckValue(value), "does not match slot fork", "version %d", version)
	}
}

// ekm.GloasDataVersion is a hand-kept mirror of networkconfig.DataVersionGloas (the ssvsigner module has
// its own go.mod and can't import networkconfig). If they drift, the remote signer resolves the wrong
// fork/domain on Gloas slots, so guard the mirror here on the node side, where both are importable.
func TestGloasDataVersionMirror(t *testing.T) {
	require.Equal(t, networkconfig.DataVersionGloas, ekm.GloasDataVersion)
}

// --- aggregator checker, Gloas (ePBS) ---

// aggregatorConsensusData is a single-validator aggregator value for gloasProposerIndex's duty at slot, whose
// aggregate names aggregatorIndex.
func aggregatorConsensusData(t *testing.T, slot phase0.Slot, version spec.DataVersion, aggregatorIndex phase0.ValidatorIndex) []byte {
	t.Helper()
	attestation := &eth2gloas.Attestation{
		AggregationBits: bitfield.NewBitlist(8),
		Data: &phase0.AttestationData{
			Slot:   slot,
			Source: &phase0.Checkpoint{},
			Target: &phase0.Checkpoint{},
		},
		CommitteeBits: bitfield.NewBitvector64(),
	}
	// Gloas and Electra aggregates share their SSZ bytes, so one encoding serves both versions.
	dataSSZ, err := (&eth2gloas.AggregateAndProof{AggregatorIndex: aggregatorIndex, Aggregate: attestation}).MarshalSSZ()
	require.NoError(t, err)

	cd := &spectypes.ProposerConsensusData{
		Duty: spectypes.ValidatorDuty{
			Type:           spectypes.BNRoleAggregator,
			PubKey:         gloasProposerPK,
			ValidatorIndex: gloasProposerIndex,
			Slot:           slot,
		},
		Version: version,
		DataSSZ: dataSSZ,
	}
	out, err := cd.Encode()
	require.NoError(t, err)
	return out
}

// At Gloas slots the aggregate must name the duty's validator as its aggregator (SIP #94 §2): another index
// fails the value check, so the round changes instead of the cluster signing an aggregate the beacon node
// rejects.
func TestAggregatorChecker_GloasAggregatorIndex(t *testing.T) {
	cfg := networkconfig.TestNetworkWithGloas(0)
	checker := NewAggregatorChecker(cfg.Beacon, spectypes.ValidatorPK(gloasProposerPK), gloasProposerIndex, nil)

	require.NoError(t, checker.CheckValue(aggregatorConsensusData(t, gloasProposerSlot, networkconfig.DataVersionGloas, gloasProposerIndex)))

	err := checker.CheckValue(aggregatorConsensusData(t, gloasProposerSlot, networkconfig.DataVersionGloas, gloasProposerIndex+1))
	require.ErrorContains(t, err, "aggregator index does not match duty validator index")
	var specErr *spectypes.Error
	require.ErrorAs(t, err, &specErr)
	require.Equal(t, spectypes.QBFTValueInvalidErrorCode, specErr.Code)
}

// Before Gloas the aggregator value check is unchanged: the aggregate's index is not compared with the duty.
func TestAggregatorChecker_PreGloasAggregatorIndexUnchecked(t *testing.T) {
	// The fork is far in the future, so the slot is pre-Gloas.
	cfg := networkconfig.TestNetworkWithGloas(1_000_000_000)
	checker := NewAggregatorChecker(cfg.Beacon, spectypes.ValidatorPK(gloasProposerPK), gloasProposerIndex, nil)

	require.NoError(t, checker.CheckValue(aggregatorConsensusData(t, gloasProposerSlot, spec.DataVersionFulu, gloasProposerIndex+1)))
}

// The leader stamps the value's duty slot, and that slot picks the fork's rules. The value is therefore tied
// to the slot of the duty the runner is running, on both sides of the fork boundary: a Gloas duty's value
// can't name a pre-Gloas slot to skip the aggregator index check, and a pre-Gloas duty's value can't name a
// Gloas slot.
func TestAggregatorChecker_DutySlotPinnedToRunningDuty(t *testing.T) {
	const forkEpoch = 1
	cfg := networkconfig.TestNetworkWithGloas(forkEpoch)
	firstGloasSlot := cfg.FirstSlotAtEpoch(forkEpoch)
	lastPreGloasSlot := firstGloasSlot - 1
	require.False(t, cfg.IsGloasAtSlot(lastPreGloasSlot))
	require.True(t, cfg.IsGloasAtSlot(firstGloasSlot))

	var running phase0.Slot
	checker := NewAggregatorChecker(cfg.Beacon, spectypes.ValidatorPK(gloasProposerPK), gloasProposerIndex,
		func() phase0.Slot { return running })
	requireSlotMismatch := func(t *testing.T, err error) {
		t.Helper()
		require.ErrorContains(t, err, "duty slot does not match running duty slot")
		var specErr *spectypes.Error
		require.ErrorAs(t, err, &specErr)
		require.Equal(t, spectypes.QBFTValueInvalidErrorCode, specErr.Code)
	}

	// A Gloas duty: a value that names a pre-Gloas slot, with another validator as the aggregator.
	running = firstGloasSlot
	requireSlotMismatch(t, checker.CheckValue(aggregatorConsensusData(t, lastPreGloasSlot, spec.DataVersionFulu, gloasProposerIndex+1)))
	require.NoError(t, checker.CheckValue(aggregatorConsensusData(t, firstGloasSlot, networkconfig.DataVersionGloas, gloasProposerIndex)))
	require.ErrorContains(t,
		checker.CheckValue(aggregatorConsensusData(t, firstGloasSlot, networkconfig.DataVersionGloas, gloasProposerIndex+1)),
		"aggregator index does not match duty validator index")

	// A pre-Gloas duty: a value that names the first Gloas slot.
	running = lastPreGloasSlot
	requireSlotMismatch(t, checker.CheckValue(aggregatorConsensusData(t, firstGloasSlot, networkconfig.DataVersionGloas, gloasProposerIndex)))
	require.NoError(t, checker.CheckValue(aggregatorConsensusData(t, lastPreGloasSlot, spec.DataVersionFulu, gloasProposerIndex+1)))

	// No duty started yet: the slot check is skipped, as for the proposer.
	running = 0
	require.NoError(t, checker.CheckValue(aggregatorConsensusData(t, lastPreGloasSlot, spec.DataVersionFulu, gloasProposerIndex+1)))
}

// At a Gloas slot the value's Version must be Gloas (SIP #94 §2): the aggregate decodes by Version, so under
// Electra or Fulu the cluster would sign a root the beacon node rejects at Gloas, even with the right index.
func TestAggregatorChecker_GloasVersionPinned(t *testing.T) {
	cfg := networkconfig.TestNetworkWithGloas(0)
	checker := NewAggregatorChecker(cfg.Beacon, spectypes.ValidatorPK(gloasProposerPK), gloasProposerIndex, nil)

	for _, version := range []spec.DataVersion{spec.DataVersionElectra, spec.DataVersionFulu} {
		err := checker.CheckValue(aggregatorConsensusData(t, gloasProposerSlot, version, gloasProposerIndex))
		require.ErrorContains(t, err, "value version does not match slot fork", "version %d", version)
		var specErr *spectypes.Error
		require.ErrorAs(t, err, &specErr)
		require.Equal(t, spectypes.QBFTValueInvalidErrorCode, specErr.Code)
	}
	require.NoError(t, checker.CheckValue(aggregatorConsensusData(t, gloasProposerSlot, networkconfig.DataVersionGloas, gloasProposerIndex)))
}
