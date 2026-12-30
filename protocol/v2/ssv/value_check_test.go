package ssv

import (
	"fmt"
	"slices"
	"testing"

	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/bellatrix"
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

// Majority-fork protection: a vote whose source or target epoch differs from the operator's expected vote is
// rejected with CheckpointMismatch. The votes here are slashable too: the epochs are checked first, as in ssv-spec's
// BeaconVoteValueCheckF.
func TestVoteChecker_EpochMismatch(t *testing.T) {
	expected := &ssvtypes.PreGloasBeaconVote{Source: &phase0.Checkpoint{Epoch: 1}, Target: &phase0.Checkpoint{Epoch: 3}}
	checker := NewVoteChecker(fakeSlashingSigner{slashable: fmt.Errorf("slashable")}, 64, []phase0.BLSPubKey{{}}, expected)
	for _, epochs := range [][2]phase0.Epoch{{0, 3}, {1, 2}} {
		var specErr *spectypes.Error
		require.ErrorAs(t, checker.CheckValue(encodeBeaconVote(t, epochs[0], epochs[1])), &specErr)
		require.Equal(t, spectypes.CheckpointMismatch, specErr.Code)
	}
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

// --- legacy (per-validator) aggregator checker ---

const aggregatorValidatorIndex = phase0.ValidatorIndex(7)

var aggregatorValidatorPK = phase0.BLSPubKey{0x42}

// aggregatorTestNetwork schedules Gloas at epoch 10 on the test network, and returns it with the last Deneb slot, the
// last Fulu slot and the first Gloas slot: the edges of the forks that change the aggregate-and-proof container.
func aggregatorTestNetwork() (cfg *networkconfig.Beacon, denebSlot, fuluSlot, gloasSlot phase0.Slot) {
	const gloasEpoch = 10
	cfg = networkconfig.TestNetworkWithGloas(gloasEpoch).Beacon
	electra, _ := cfg.ForkAtVersion(spec.DataVersionElectra)
	gloasSlot = cfg.FirstSlotAtEpoch(gloasEpoch)
	return cfg, cfg.FirstSlotAtEpoch(electra.Epoch) - 1, gloasSlot - 1, gloasSlot
}

// aggregatorValue is an aggregator value for the validator's duty at slot, labeled version, whose aggregate-and-proof
// names aggregatorIndex and aggregates an attestation of attestationSlot.
func aggregatorValue(t *testing.T, slot phase0.Slot, version spec.DataVersion, aggregatorIndex phase0.ValidatorIndex, attestationSlot phase0.Slot) []byte {
	t.Helper()
	var dataSSZ []byte
	var err error
	switch {
	case version >= spec.DataVersionGloas:
		aggregateAndProof := ssvtestingutils.TestingGloasAggregateAndProofV(aggregatorIndex, version)
		aggregateAndProof.Aggregate.Data.Slot = attestationSlot
		dataSSZ, err = aggregateAndProof.MarshalSSZ()
	case version >= spec.DataVersionElectra:
		aggregateAndProof := ssvtestingutils.TestingElectraAggregateAndProofV(aggregatorIndex, version)
		aggregateAndProof.Aggregate.Data.Slot = attestationSlot
		dataSSZ, err = aggregateAndProof.MarshalSSZ()
	default:
		aggregateAndProof := ssvtestingutils.TestingPhase0AggregateAndProof(aggregatorIndex)
		aggregateAndProof.Aggregate.Data.Slot = attestationSlot
		dataSSZ, err = aggregateAndProof.MarshalSSZ()
	}
	require.NoError(t, err)
	cd := &spectypes.ProposerConsensusData{
		Duty: spectypes.ValidatorDuty{
			Type:           spectypes.BNRoleAggregator,
			PubKey:         aggregatorValidatorPK,
			ValidatorIndex: aggregatorValidatorIndex,
			Slot:           slot,
		},
		Version: version,
		DataSSZ: dataSSZ,
	}
	value, err := cd.Encode()
	require.NoError(t, err)
	return value
}

// honestAggregatorValue is aggregatorValue naming the duty's validator and slot, as an honest leader's value does.
func honestAggregatorValue(t *testing.T, slot phase0.Slot, version spec.DataVersion) []byte {
	t.Helper()
	return aggregatorValue(t, slot, version, aggregatorValidatorIndex, slot)
}

func newAggregatorChecker(cfg *networkconfig.Beacon, runningDutySlot func() phase0.Slot) ValueChecker {
	return NewAggregatorChecker(cfg, spectypes.ValidatorPK(aggregatorValidatorPK), aggregatorValidatorIndex, runningDutySlot)
}

func requireValueInvalid(t *testing.T, err error, contains string, msgAndArgs ...any) {
	t.Helper()
	var specErr *spectypes.Error
	require.ErrorAs(t, err, &specErr, msgAndArgs...)
	require.Equal(t, spectypes.QBFTValueInvalidErrorCode, specErr.Code, msgAndArgs...)
	require.ErrorContains(t, specErr, contains, msgAndArgs...)
}

// The value must be for the duty the runner is running, at any fork: another slot's value is rejected, and an
// unknown running slot (nil, or 0 before the first duty) skips the check.
func TestAggregatorChecker_RunningDutySlot(t *testing.T) {
	cfg, denebSlot, fuluSlot, gloasSlot := aggregatorTestNetwork()
	for _, tc := range []struct {
		slot    phase0.Slot
		version spec.DataVersion
	}{
		{denebSlot, spec.DataVersionDeneb},
		{fuluSlot, spec.DataVersionFulu},
		{gloasSlot, spec.DataVersionGloas},
	} {
		value := honestAggregatorValue(t, tc.slot, tc.version)
		check := func(running func() phase0.Slot) error {
			return newAggregatorChecker(cfg, running).CheckValue(value)
		}

		require.NoError(t, check(func() phase0.Slot { return tc.slot }), "slot %d", tc.slot)
		require.NoError(t, check(func() phase0.Slot { return 0 }), "slot %d", tc.slot)
		require.NoError(t, check(nil), "slot %d", tc.slot)
		for _, running := range []phase0.Slot{tc.slot - 1, tc.slot + 1} {
			requireValueInvalid(t, check(func() phase0.Slot { return running }), "does not match running duty slot",
				"slot %d, running slot %d", tc.slot, running)
		}
	}
}

// The value's Version must decode the aggregate-and-proof as the container of the slot's fork (the Gloas one at Gloas
// slots, SIP #94 §2), as under any other the operators would sign a root the chain rejects. Versions sharing it pass.
func TestAggregatorChecker_Version(t *testing.T) {
	cfg, denebSlot, fuluSlot, gloasSlot := aggregatorTestNetwork()
	checker := newAggregatorChecker(cfg, nil)
	for _, tc := range []struct {
		slot   phase0.Slot
		passes []spec.DataVersion
	}{
		{denebSlot, []spec.DataVersion{spec.DataVersionDeneb}},
		{denebSlot + 1, []spec.DataVersion{spec.DataVersionElectra, spec.DataVersionFulu}},
		{fuluSlot, []spec.DataVersion{spec.DataVersionElectra, spec.DataVersionFulu}},
		{gloasSlot, []spec.DataVersion{spec.DataVersionGloas}},
		{gloasSlot + 1, []spec.DataVersion{spec.DataVersionGloas}},
	} {
		for _, version := range []spec.DataVersion{spec.DataVersionDeneb, spec.DataVersionElectra, spec.DataVersionFulu, spec.DataVersionGloas} {
			err := checker.CheckValue(honestAggregatorValue(t, tc.slot, version))
			if slices.Contains(tc.passes, version) {
				require.NoError(t, err, "slot %d, version %s", tc.slot, version)
			} else {
				requireValueInvalid(t, err, "does not match slot fork", "slot %d, version %s", tc.slot, version)
			}
		}
	}
}

// At any fork, the aggregate-and-proof's aggregator must be the duty's validator (SIP #94 §2), and its attestation
// must be of the duty's slot.
func TestAggregatorChecker_AggregateAndProofDuty(t *testing.T) {
	cfg, denebSlot, fuluSlot, gloasSlot := aggregatorTestNetwork()
	checker := newAggregatorChecker(cfg, nil)
	for _, tc := range []struct {
		slot    phase0.Slot
		version spec.DataVersion
	}{
		{denebSlot, spec.DataVersionDeneb},
		{fuluSlot, spec.DataVersionFulu},
		{gloasSlot, spec.DataVersionGloas},
	} {
		require.NoError(t, checker.CheckValue(honestAggregatorValue(t, tc.slot, tc.version)), "slot %d", tc.slot)
		for _, index := range []phase0.ValidatorIndex{aggregatorValidatorIndex - 1, aggregatorValidatorIndex + 1} {
			requireValueInvalid(t, checker.CheckValue(aggregatorValue(t, tc.slot, tc.version, index, tc.slot)),
				"aggregator index does not match", "slot %d, aggregator index %d", tc.slot, index)
		}
		for _, attestationSlot := range []phase0.Slot{tc.slot - 1, tc.slot + 1} {
			requireValueInvalid(t, checker.CheckValue(aggregatorValue(t, tc.slot, tc.version, aggregatorValidatorIndex, attestationSlot)),
				"aggregate slot does not match", "slot %d, attestation slot %d", tc.slot, attestationSlot)
		}
	}
}

// --- legacy (per-validator) sync committee contribution checker ---

// contributionValue is a sync committee contribution value for the validator's duty at slot, labeled version, that
// holds contributions.
func contributionValue(t *testing.T, slot phase0.Slot, version spec.DataVersion, contributions spectypes.Contributions) []byte {
	t.Helper()
	dataSSZ, err := contributions.MarshalSSZ()
	require.NoError(t, err)
	cd := &spectypes.ProposerConsensusData{
		Duty: spectypes.ValidatorDuty{
			Type:           spectypes.BNRoleSyncCommitteeContribution,
			PubKey:         aggregatorValidatorPK,
			ValidatorIndex: aggregatorValidatorIndex,
			Slot:           slot,
		},
		Version: version,
		DataSSZ: dataSSZ,
	}
	value, err := cd.Encode()
	require.NoError(t, err)
	return value
}

func newContributionChecker(cfg *networkconfig.Beacon, runningDutySlot func() phase0.Slot) ValueChecker {
	return NewSyncCommitteeContributionChecker(cfg, spectypes.ValidatorPK(aggregatorValidatorPK), aggregatorValidatorIndex, runningDutySlot)
}

// contributionTestSlots returns aggregatorTestNetwork's config with its last pre-Gloas slot and its first Gloas slot,
// each with the Version an honest leader stamps there: the beacon node's Altair, and Gloas (SIP #94 §2).
func contributionTestSlots() (*networkconfig.Beacon, map[phase0.Slot]spec.DataVersion) {
	cfg, _, fuluSlot, gloasSlot := aggregatorTestNetwork()
	return cfg, map[phase0.Slot]spec.DataVersion{fuluSlot: spec.DataVersionAltair, gloasSlot: spec.DataVersionGloas}
}

// A duty of another role is rejected for its role, and for its epoch when that is in the far future too: the epoch is
// checked first, as in ssv-spec's dutyValueCheck.
func TestSyncCommitteeContributionChecker_DutyEpochBeforeRole(t *testing.T) {
	cfg := networkconfig.TestNetwork.Beacon
	checker := newContributionChecker(cfg, nil)
	for slot, code := range map[phase0.Slot]int{
		cfg.EstimatedCurrentSlot():                             spectypes.WrongBeaconRoleTypeErrorCode,
		cfg.FirstSlotAtEpoch(cfg.EstimatedCurrentEpoch() + 10): spectypes.DutyEpochTooFarFutureErrorCode,
	} {
		var specErr *spectypes.Error
		require.ErrorAs(t, checker.CheckValue(honestAggregatorValue(t, slot, spec.DataVersionElectra)), &specErr, "slot %d", slot)
		require.Equal(t, code, specErr.Code, "slot %d", slot)
	}
}

// The value must be for the duty the runner is running, at any fork: another slot's value is rejected, and an unknown
// running slot (nil, or 0 before the first duty) skips the check.
func TestSyncCommitteeContributionChecker_RunningDutySlot(t *testing.T) {
	cfg, slots := contributionTestSlots()
	for slot, version := range slots {
		value := contributionValue(t, slot, version, ssvtestingutils.TestingContributionsAt(slot))
		check := func(running func() phase0.Slot) error {
			return newContributionChecker(cfg, running).CheckValue(value)
		}

		require.NoError(t, check(func() phase0.Slot { return slot }), "slot %d", slot)
		require.NoError(t, check(func() phase0.Slot { return 0 }), "slot %d", slot)
		require.NoError(t, check(nil), "slot %d", slot)
		for _, running := range []phase0.Slot{slot - 1, slot + 1} {
			requireValueInvalid(t, check(func() phase0.Slot { return running }), "duty slot does not match running duty slot",
				"slot %d, running slot %d", slot, running)
		}
	}
}

// At any fork, the contributions must be ones the operators can sign and submit: at least one, each of the duty's slot,
// and none twice. Entries are compared whole, so two that differ are not a repeat, be they of one subcommittee or with
// one selection proof.
func TestSyncCommitteeContributionChecker_Contributions(t *testing.T) {
	cfg, slots := contributionTestSlots()
	for slot, version := range slots {
		// The running slot is the duty's, so each rejection below comes from the contributions.
		checker := newContributionChecker(cfg, func() phase0.Slot { return slot })
		check := func(contributions spectypes.Contributions) error {
			return checker.CheckValue(contributionValue(t, slot, version, contributions))
		}

		require.NoError(t, check(ssvtestingutils.TestingContributionsAt(slot)), "slot %d", slot)

		// One is enough: most validators hold one sync committee index.
		require.NoError(t, check(ssvtestingutils.TestingContributionsAt(slot)[:1]), "slot %d", slot)
		requireValueInvalid(t, check(spectypes.Contributions{}), "no contributions", "slot %d", slot)

		// An entry of another slot, be it the first or the last: every entry is checked.
		for _, place := range []int{0, len(ssvtestingutils.TestingContributionsAt(slot)) - 1} {
			for _, contributionSlot := range []phase0.Slot{slot - 1, slot + 1} {
				otherSlot := ssvtestingutils.TestingContributionsAt(slot)
				otherSlot[place].Contribution.Slot = contributionSlot
				requireValueInvalid(t, check(otherSlot), "contribution slot does not match duty slot",
					"slot %d, contribution %d of slot %d", slot, place, contributionSlot)
			}
		}

		// A repeat of any entry, not only of the first.
		for place := range 2 {
			repeated := ssvtestingutils.TestingContributionsAt(slot)
			repeated = append(repeated, ssvtestingutils.TestingContributionsAt(slot)[place])
			requireValueInvalid(t, check(repeated), "contribution is repeated", "slot %d, contribution %d repeated", slot, place)
		}

		sameSubcommittee := ssvtestingutils.TestingContributionsAt(slot)
		sameSubcommittee[2].Contribution.SubcommitteeIndex = sameSubcommittee[1].Contribution.SubcommitteeIndex
		require.NoError(t, check(sameSubcommittee), "slot %d", slot)

		// One selection proof, and no repeat: the second is the first, for another block root.
		sameSelectionProof := ssvtestingutils.TestingContributionsAt(slot)
		sameSelectionProof[1] = ssvtestingutils.TestingContributionsAt(slot)[0]
		sameSelectionProof[1].Contribution.BeaconBlockRoot = spectestingutils.TestingSyncCommitteeWrongBlockRoot
		require.NoError(t, check(sameSelectionProof), "slot %d", slot)

		// The list is checked in one pass, as in ssv-spec: a repeat is reported before a later entry's slot.
		repeatedBeforeOtherSlot := ssvtestingutils.TestingContributionsAt(slot)
		repeatedBeforeOtherSlot[1] = ssvtestingutils.TestingContributionsAt(slot)[0]
		repeatedBeforeOtherSlot[2].Contribution.Slot++
		requireValueInvalid(t, check(repeatedBeforeOtherSlot), "contribution is repeated", "slot %d", slot)
	}
}

// fakeSlashingSigner implements ekm.BeaconSigner for value-check tests. Only the two slashability checks are
// exercised; the embedded nil interface panics if any other method is called, which surfaces an unexpected
// dependency rather than hiding it.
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

// Epoch-only majority-fork protection: a vote whose source or target epoch differs from the operator's expected
// vote is rejected with CheckpointMismatch (the index, by contrast, is trusted from the leader and not compared).
// The votes here break the same-slot rule and are slashable too: the epochs are checked first, as in ssv-spec's
// BeaconVoteValueCheckF.
func TestGloasVoteChecker_EpochMismatch(t *testing.T) {
	expected := gloasVote(1, 3, 0)
	sameSlot := expected.BlockRoot
	checker := NewGloasVoteChecker(fakeSlashingSigner{slashable: fmt.Errorf("slashable")}, 64, []phase0.BLSPubKey{{}}, expected, &sameSlot)
	for _, vote := range []*gloas.GloasBeaconVote{gloasVote(0, 3, 1), gloasVote(1, 2, 1)} {
		var specErr *spectypes.Error
		require.ErrorAs(t, checker.CheckValue(encodeGloasVote(t, vote)), &specErr)
		require.Equal(t, spectypes.CheckpointMismatch, specErr.Code)
	}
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
	return gloasProposerConsensusDataAt(t, gloasProposerSlot, dataSSZ)
}

func gloasProposerConsensusDataAt(t *testing.T, slot phase0.Slot, dataSSZ []byte) []byte {
	t.Helper()
	cd := &spectypes.ProposerConsensusData{
		Duty: spectypes.ValidatorDuty{
			Type:           spectypes.BNRoleProposer,
			PubKey:         gloasProposerPK,
			ValidatorIndex: gloasProposerIndex,
			Slot:           slot,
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

// fixedFeeRecipient answers GetFeeRecipientAt with the same address at every cutoff.
type fixedFeeRecipient bellatrix.ExecutionAddress

func (f fixedFeeRecipient) GetFeeRecipientAt(uint64) (bellatrix.ExecutionAddress, error) {
	return bellatrix.ExecutionAddress(f), nil
}

// newGloasProposerChecker expects external bids to pay the zero address, as the test blocks' bids do.
func newGloasProposerChecker(signer ekm.BeaconSigner) ValueChecker {
	cfg := networkconfig.TestNetworkWithGloas(0)
	return NewProposerChecker(signer, cfg.Beacon, spectypes.ValidatorPK(gloasProposerPK), gloasProposerIndex, phase0.BLSPubKey{}, nil,
		fixedFeeRecipient{})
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
			phase0.BLSPubKey{}, func() phase0.Slot { return running }, fixedFeeRecipient{})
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

// A value that does not decode is rejected with the proposer's decode error code.
func TestProposerChecker_DecodeError(t *testing.T) {
	checker := newGloasProposerChecker(fakeSlashingSigner{})
	var specErr *spectypes.Error
	require.ErrorAs(t, checker.CheckValue([]byte{0x00, 0x01, 0x02}), &specErr)
	require.Equal(t, spectypes.ProposerConsensusDataDecodeErrorCode, specErr.Code)
}

// DataSSZ that is not a valid Gloas proposal value is an invalid value.
func TestProposerChecker_GloasDecodeError(t *testing.T) {
	checker := newGloasProposerChecker(fakeSlashingSigner{})
	requireValueInvalid(t, checker.CheckValue(gloasProposerConsensusData(t, []byte{0x00, 0x01, 0x02})),
		"failed decoding gloas proposal data")
}

// The duty is checked before the block, as in ssv-spec's ProposerValueCheckF: a value whose duty and block both fail
// reports the duty's error.
func TestProposerChecker_GloasDutyBeforeBlock(t *testing.T) {
	cfg := networkconfig.TestNetworkWithGloas(0).Beacon
	checker := newGloasProposerChecker(fakeSlashingSigner{})
	for name, tc := range map[string]struct {
		slot  phase0.Slot
		index phase0.ValidatorIndex
		code  int
	}{
		"far-future slot": {cfg.FirstSlotAtEpoch(cfg.EstimatedCurrentEpoch() + 10), gloasProposerIndex, spectypes.DutyEpochTooFarFutureErrorCode},
		"validator index": {gloasProposerSlot, gloasProposerIndex + 1, spectypes.WrongValidatorIndexErrorCode},
	} {
		t.Run(name, func(t *testing.T) {
			// The block is of gloasProposerSlot and gloasProposerIndex, so it is not this duty's.
			cd := &spectypes.ProposerConsensusData{
				Duty:    spectypes.ValidatorDuty{Type: spectypes.BNRoleProposer, PubKey: gloasProposerPK, ValidatorIndex: tc.index, Slot: tc.slot},
				Version: networkconfig.DataVersionGloas,
				DataSSZ: gloasProposalSSZ(t, gloasProposerSlot),
			}
			value, err := cd.Encode()
			require.NoError(t, err)

			var specErr *spectypes.Error
			require.ErrorAs(t, checker.CheckValue(value), &specErr)
			require.Equal(t, tc.code, specErr.Code)
		})
	}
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

// fakeCutoffFeeRecipients answers GetFeeRecipientAt for the cutoffs it knows and fails for any other, so a check
// that reads the wrong cutoff fails.
type fakeCutoffFeeRecipients struct {
	byCutoff map[uint64]bellatrix.ExecutionAddress
	err      error
}

func (p fakeCutoffFeeRecipients) GetFeeRecipientAt(cutoff uint64) (bellatrix.ExecutionAddress, error) {
	if p.err != nil {
		return bellatrix.ExecutionAddress{}, p.err
	}
	addr, ok := p.byCutoff[cutoff]
	if !ok {
		return bellatrix.ExecutionAddress{}, fmt.Errorf("unexpected cutoff %d", cutoff)
	}
	return addr, nil
}

// An external bid must pay the fee recipient the slot's proposer preferences carry: the owner's as of the start
// of the epoch before the slot's (SIP #94 §5), not a later one. Without that address, from a failed lookup or no
// provider at all, an external bid is rejected. Every rejection wraps ErrBidFeeRecipient. A self-build bid is not
// checked.
func TestProposerChecker_GloasBidFeeRecipient(t *testing.T) {
	cfg := networkconfig.TestNetworkWithGloas(0)
	const epoch = phase0.Epoch(3)
	slot := cfg.FirstSlotAtEpoch(epoch) + 5
	cutoff := uint64(cfg.EpochStartTime(epoch - 1).Unix()) // #nosec G115 -- genesis is after the Unix epoch
	nextCutoff := uint64(cfg.EpochStartTime(epoch).Unix()) // #nosec G115 -- genesis is after the Unix epoch
	announced := bellatrix.ExecutionAddress{0xa1}          // the owner's fee recipient at the slot's cutoff
	newer := bellatrix.ExecutionAddress{0xb2}              // set by the owner after that cutoff
	other := bellatrix.ExecutionAddress{0xc3}
	history := fakeCutoffFeeRecipients{byCutoff: map[uint64]bellatrix.ExecutionAddress{cutoff: announced, nextCutoff: newer}}

	value := func(builderIndex gloas.BuilderIndex, feeRecipient bellatrix.ExecutionAddress) []byte {
		block := gloasProposerBlock(slot)
		bid := block.Body.SignedExecutionPayloadBid.Message
		bid.BuilderIndex, bid.FeeRecipient = builderIndex, feeRecipient
		proposal := &gloas.GloasProposalData{Block: block}
		if proposal.SelfBuild() {
			proposal.PayloadRoot = phase0.Root{0x50}
		}
		return gloasProposerConsensusDataAt(t, slot, encodeGloasProposal(t, proposal))
	}
	const external = gloas.BuilderIndex(3)

	tests := []struct {
		name     string
		provider CutoffFeeRecipientProvider
		value    []byte
		wantErr  string
		wantCode int
	}{
		{name: "external bid paying the slot's fee recipient", provider: history, value: value(external, announced)},
		{
			name:     "external bid paying another address",
			provider: history,
			value:    value(external, other),
			wantErr:  fmt.Sprintf("bid pays %s, not the proposer preferences' %s", other, announced),
			wantCode: spectypes.QBFTValueInvalidErrorCode,
		},
		{
			name:     "external bid paying a fee recipient set after the cutoff",
			provider: history,
			value:    value(external, newer),
			wantErr:  fmt.Sprintf("bid pays %s, not the proposer preferences' %s", newer, announced),
			wantCode: spectypes.QBFTValueInvalidErrorCode,
		},
		{
			// Its value must be 0, so it pays nothing; the lookup isn't made.
			name:     "self-build bid is not checked",
			provider: fakeCutoffFeeRecipients{err: fmt.Errorf("not asked")},
			value:    value(gloas.BuilderIndexSelfBuild, other),
		},
		{
			name:     "failed lookup rejects an external bid",
			provider: fakeCutoffFeeRecipients{err: fmt.Errorf("events not processed")},
			value:    value(external, announced),
			wantErr:  "could not get the fee recipient as of the cutoff: events not processed",
		},
		{
			name:     "no fee recipient provider rejects an external bid",
			provider: nil,
			value:    value(external, announced),
			wantErr:  "no fee recipient provider",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			checker := NewProposerChecker(fakeSlashingSigner{}, cfg.Beacon, spectypes.ValidatorPK(gloasProposerPK), gloasProposerIndex,
				phase0.BLSPubKey{}, nil, tc.provider)
			err := checker.CheckValue(tc.value)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrBidFeeRecipient)
			require.ErrorContains(t, err, tc.wantErr)
			if tc.wantCode != 0 {
				var specErr *spectypes.Error
				require.ErrorAs(t, err, &specErr)
				require.Equal(t, tc.wantCode, specErr.Code)
			}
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

// So is a block whose attester slashing has an attestation with more attesting indices than Gloas
// is_valid_indexed_attestation accepts. Up to that many, in both attestations, the block passes.
func TestProposerChecker_GloasAttestingIndicesLimit(t *testing.T) {
	const limit = 131072 // MAX_VALIDATORS_PER_COMMITTEE * MAX_COMMITTEES_PER_SLOT
	checker := newGloasProposerChecker(fakeSlashingSigner{})
	attestation := func(attestingIndices int) *eth2gloas.IndexedAttestation {
		return &eth2gloas.IndexedAttestation{
			AttestingIndices: make([]uint64, attestingIndices),
			Data:             &phase0.AttestationData{Source: &phase0.Checkpoint{}, Target: &phase0.Checkpoint{}},
		}
	}
	value := func(attestingIndices1, attestingIndices2 int) []byte {
		block := gloasProposerBlock(gloasProposerSlot)
		block.Body.AttesterSlashings = []*eth2gloas.AttesterSlashing{{
			Attestation1: attestation(attestingIndices1),
			Attestation2: attestation(attestingIndices2),
		}}
		return gloasProposerConsensusData(t, encodeGloasProposal(t, &gloas.GloasProposalData{Block: block, PayloadRoot: phase0.Root{0x50}}))
	}

	require.NoError(t, checker.CheckValue(value(limit, limit)))

	for _, over := range [][]byte{value(limit+1, 0), value(0, limit+1)} {
		var specErr *spectypes.Error
		require.ErrorAs(t, checker.CheckValue(over), &specErr)
		require.Equal(t, spectypes.QBFTValueInvalidErrorCode, specErr.Code)
		require.ErrorContains(t, specErr, "131073 attesting indices")
	}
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

// A sync committee contribution value is accepted under either Version. SIP #94 §2 has it stamped Gloas at Gloas
// slots, but an operator on an earlier release, or another client, may still stamp Altair, and rejecting that could
// keep its rounds from reaching quorum while the cluster is partly upgraded. The contributions decode the same under
// both.
func TestSyncCommitteeContributionChecker_AcceptsEitherVersion(t *testing.T) {
	cfg := networkconfig.TestNetworkWithGloas(0).Beacon
	checker := NewSyncCommitteeContributionChecker(cfg, spectypes.ValidatorPK(spectestingutils.TestingValidatorPubKey),
		spectestingutils.TestingValidatorIndex, nil)
	for _, version := range []spec.DataVersion{spec.DataVersionAltair, networkconfig.DataVersionGloas} {
		cd := &spectypes.ProposerConsensusData{
			Duty: spectypes.ValidatorDuty{
				Type:           spectypes.BNRoleSyncCommitteeContribution,
				PubKey:         spectestingutils.TestingValidatorPubKey,
				ValidatorIndex: spectestingutils.TestingValidatorIndex,
				Slot:           spectestingutils.TestingDutySlot,
			},
			Version: version,
			DataSSZ: spectestingutils.TestingContributionsDataBytes,
		}
		value, err := cd.Encode()
		require.NoError(t, err)
		require.NoError(t, checker.CheckValue(value), "version %s", version)
	}
}
