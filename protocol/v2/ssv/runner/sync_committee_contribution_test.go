package runner

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/altair"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	spectestingutils "github.com/ssvlabs/ssv-spec/types/testingutils"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/protocol/v2/blockchain/beacon"
	protocoltesting "github.com/ssvlabs/ssv/protocol/v2/testing"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/ssvtestingutils"
)

// TestSortBySubnet pins the deterministic, cross-node canonical ordering that
// sortBySubnet provides for sync-committee contributions. Two nodes building
// contributions from the same logical set must agree on the resulting SSZ root,
// which requires an identical (subnet-ascending) order before
// GetSyncCommitteeContribution — otherwise the contribution roots diverge and the
// duty silently fails. This is a standalone unit test with no dependency on the
// runner test-kit (per PR #2899 review); the broader end-to-end regression test
// lands with the rest of upstream #2859.
func TestSortBySubnet(t *testing.T) {
	// mk builds a pair whose proof encodes its subnet in the first byte, so we can
	// assert the (subnet, proof) pairing stays intact across the sort.
	mk := func(subnet uint64) subnetSelectionProof {
		var p phase0.BLSSignature
		p[0] = byte(subnet)
		return subnetSelectionProof{subnet: subnet, selectionProof: p}
	}

	t.Run("orders ascending and preserves pairing", func(t *testing.T) {
		pairs := []subnetSelectionProof{mk(7), mk(0), mk(3), mk(12), mk(1)}

		sortBySubnet(pairs)

		got := make([]uint64, len(pairs))
		for i, p := range pairs {
			got[i] = p.subnet
			require.Equal(t, byte(p.subnet), p.selectionProof[0], "proof must stay paired with its subnet")
		}
		require.Equal(t, []uint64{0, 1, 3, 7, 12}, got)
	})

	t.Run("already sorted stays in order", func(t *testing.T) {
		pairs := []subnetSelectionProof{mk(0), mk(1), mk(2)}
		sortBySubnet(pairs)
		require.Equal(t, []uint64{0, 1, 2}, []uint64{pairs[0].subnet, pairs[1].subnet, pairs[2].subnet})
	})

	t.Run("empty and nil do not panic", func(t *testing.T) {
		require.NotPanics(t, func() { sortBySubnet(nil) })
		require.NotPanics(t, func() { sortBySubnet([]subnetSelectionProof{}) })
	})
}

// syncCommitteeContributionSubmitCaptureBeacon embeds the shared testing beacon node and captures the subnet
// of each submitted contribution, rejecting those of rejectedSubnets.
type syncCommitteeContributionSubmitCaptureBeacon struct {
	beacon.BeaconNode

	rejectedSubnets  []uint64
	submittedSubnets []uint64
}

func (b *syncCommitteeContributionSubmitCaptureBeacon) SubmitSignedContributionAndProof(_ context.Context, contribution *altair.SignedContributionAndProof) error {
	subnet := contribution.Message.Contribution.SubcommitteeIndex
	if slices.Contains(b.rejectedSubnets, subnet) {
		return errors.New("contribution rejected")
	}
	b.submittedSubnets = append(b.submittedSubnets, subnet)
	return nil
}

// testingSyncCommitteeContributionDuty is the testing validator's sync committee contribution duty at the testing
// slot, for the given sync committee indices.
func testingSyncCommitteeContributionDuty(indices []spectypes.ValidatorSyncCommitteeIndex) *spectypes.ValidatorDuty {
	return &spectypes.ValidatorDuty{
		Type:                          spectypes.BNRoleSyncCommitteeContribution,
		PubKey:                        spectestingutils.TestingValidatorPubKey,
		Slot:                          spectestingutils.TestingDutySlot,
		ValidatorIndex:                spectestingutils.TestingValidatorIndex,
		ValidatorSyncCommitteeIndices: indices,
	}
}

// decideSyncCommitteeContributions starts a duty on runner and decides the three contributions the
// post-consensus fixtures sign, in a value of the given version, skipping pre-consensus. It returns a channel that
// observes the duty's conclusion and the first error ProcessConsensus returns.
func decideSyncCommitteeContributions(
	t *testing.T,
	runner *SyncCommitteeAggregatorRunner,
	keySet *spectestingutils.TestKeySet,
	version spec.DataVersion,
) (chan dutyConclusion, error) {
	t.Helper()

	ctx, logger := t.Context(), zap.NewNop()
	duty := testingSyncCommitteeContributionDuty(spectestingutils.TestingContributionProofIndexes)
	require.NoError(t, runner.StartNewDuty(ctx, logger, duty, keySet.Threshold))
	concluded := observeDutyConclusion(runner.BaseRunner)

	consensusData := &spectypes.ProposerConsensusData{
		Duty:    *duty,
		Version: version,
		DataSSZ: spectestingutils.TestingContributionsDataBytes,
	}
	require.NoError(t, runner.decide(ctx, logger, duty.Slot, consensusData, runner.ValCheck))
	for _, msg := range ssvtestingutils.SSVDecidingMsgsV(consensusData, keySet, ssvtypes.RoleSyncCommitteeContribution) {
		if err := runner.ProcessConsensus(ctx, logger, msg); err != nil {
			return concluded, err
		}
	}
	return concluded, nil
}

// An error after the instance decides — here a contribution can't be signed — leaves the duty open with the failure
// noted: the other operators' partials can still complete it, and the watcher reports the failure only if not.
func TestSyncCommitteeAggregatorProcessConsensusNotesFailureAfterDecision(t *testing.T) {
	t.Parallel()

	runner, keySet := newSyncCommitteeAggregatorRunnerForTest(t, networkconfig.TestNetwork, protocoltesting.NewTestingBeaconNodeWrapped())
	runner.signer = failingDomainSigner{BeaconSigner: runner.signer, domain: spectypes.DomainContributionAndProof}

	concluded, err := decideSyncCommitteeContributions(t, runner, keySet, spec.DataVersionAltair)
	require.ErrorContains(t, err, "signing failed")
	requireNotedFailure(t, runner.BaseRunner, concluded, "signing failed")
}

// Each root's contribution is submitted once the root reconstructs. A bad share in one root's quorum doesn't hold
// the other contributions back, and doesn't fail the duty: the fallback drops it, and an honest share bringing
// the root back to quorum submits its contribution and completes the duty.
func TestSyncCommitteeAggregatorProcessPostConsensusSubmitsEachRoot(t *testing.T) {
	t.Parallel()

	ctx, logger := t.Context(), zap.NewNop()
	testBeacon := &syncCommitteeContributionSubmitCaptureBeacon{BeaconNode: protocoltesting.NewTestingBeaconNodeWrapped()}
	runner, keySet := newSyncCommitteeAggregatorRunnerForTest(t, networkconfig.TestNetwork, testBeacon)
	concluded, err := decideSyncCommitteeContributions(t, runner, keySet, spec.DataVersionAltair)
	require.NoError(t, err)
	msg := func(op spectypes.OperatorID) *spectypes.PartialSignatureMessages {
		return spectestingutils.PostConsensusSyncCommitteeContributionMsg(keySet.Shares[op], op, keySet)
	}

	// Operator 1's share for subnet 2's contribution carries operator 2's signature, so it fails verification.
	bad := msg(1)
	bad.Messages[2].PartialSignature = msg(2).Messages[2].PartialSignature
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, bad))
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, msg(2)))
	err = runner.ProcessPostConsensus(ctx, logger, msg(3))
	require.ErrorContains(t, err, "invalid signatures")
	require.True(t, isRecoverableReconstructError(err))
	requireSpecCode(t, err, spectypes.ReconstructSignatureErrorCode)
	require.Equal(t, []uint64{0, 1}, testBeacon.submittedSubnets, "subnet 2 doesn't hold back the others")
	require.Empty(t, concluded, "the failed reconstruct is recoverable, so the duty is not concluded failed")

	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, msg(4)))
	require.Equal(t, []uint64{0, 1, 2}, testBeacon.submittedSubnets)
	requireConcluded(t, concluded, dutyOutcomeSucceeded)
}

// The contributions one message brings to quorum are submitted in the order of that message's partial signatures, as
// in ssv-spec, not in the decided value's order or an earlier message's.
func TestSyncCommitteeAggregatorProcessPostConsensusSubmitsInMessageOrder(t *testing.T) {
	t.Parallel()

	ctx, logger := t.Context(), zap.NewNop()
	testBeacon := &syncCommitteeContributionSubmitCaptureBeacon{BeaconNode: protocoltesting.NewTestingBeaconNodeWrapped()}
	runner, keySet := newSyncCommitteeAggregatorRunnerForTest(t, networkconfig.TestNetwork, testBeacon)
	concluded, err := decideSyncCommitteeContributions(t, runner, keySet, spec.DataVersionAltair)
	require.NoError(t, err)
	msg := func(op spectypes.OperatorID) *spectypes.PartialSignatureMessages {
		return spectestingutils.PostConsensusSyncCommitteeContributionMsg(keySet.Shares[op], op, keySet)
	}

	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, msg(1)))
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, msg(2)))
	// Operator 3's message completes the three quorums, with its partial signatures in reverse.
	reversed := msg(3)
	slices.Reverse(reversed.Messages)
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, reversed))
	require.Equal(t, []uint64{2, 1, 0}, testBeacon.submittedSubnets)
	requireConcluded(t, concluded, dutyOutcomeSucceeded)
}

// What the operators sign comes from the contributions, not from the decided value's Version: the same partial
// signatures complete the duty under the Version an earlier release stamps and under the one SIP #94 §2 has at Gloas
// slots.
func TestSyncCommitteeAggregatorProcessPostConsensusIgnoresVersion(t *testing.T) {
	t.Parallel()

	for _, version := range []spec.DataVersion{spec.DataVersionAltair, networkconfig.DataVersionGloas} {
		t.Run(version.String(), func(t *testing.T) {
			t.Parallel()

			ctx, logger := t.Context(), zap.NewNop()
			testBeacon := &syncCommitteeContributionSubmitCaptureBeacon{BeaconNode: protocoltesting.NewTestingBeaconNodeWrapped()}
			runner, keySet := newSyncCommitteeAggregatorRunnerForTest(t, networkconfig.TestNetwork, testBeacon)
			concluded, err := decideSyncCommitteeContributions(t, runner, keySet, version)
			require.NoError(t, err)
			for op := spectypes.OperatorID(1); op <= keySet.Threshold; op++ {
				msg := spectestingutils.PostConsensusSyncCommitteeContributionMsg(keySet.Shares[op], op, keySet)
				require.NoError(t, runner.ProcessPostConsensus(ctx, logger, msg))
			}
			require.Equal(t, []uint64{0, 1, 2}, testBeacon.submittedSubnets)
			requireConcluded(t, concluded, dutyOutcomeSucceeded)
		})
	}
}

// A contribution the beacon node rejects doesn't hold the other subnets' contributions back, and fails the duty.
func TestSyncCommitteeAggregatorProcessPostConsensusSubmitsPastARejection(t *testing.T) {
	t.Parallel()

	ctx, logger := t.Context(), zap.NewNop()
	testBeacon := &syncCommitteeContributionSubmitCaptureBeacon{
		BeaconNode:      protocoltesting.NewTestingBeaconNodeWrapped(),
		rejectedSubnets: []uint64{1},
	}
	runner, keySet := newSyncCommitteeAggregatorRunnerForTest(t, networkconfig.TestNetwork, testBeacon)
	concluded, err := decideSyncCommitteeContributions(t, runner, keySet, spec.DataVersionAltair)
	require.NoError(t, err)
	msg := func(op spectypes.OperatorID) *spectypes.PartialSignatureMessages {
		return spectestingutils.PostConsensusSyncCommitteeContributionMsg(keySet.Shares[op], op, keySet)
	}

	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, msg(1)))
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, msg(2)))
	err = runner.ProcessPostConsensus(ctx, logger, msg(3))
	require.ErrorContains(t, err, "contribution rejected")
	require.Equal(t, []uint64{0, 2}, testBeacon.submittedSubnets)
	requireConcluded(t, concluded, dutyOutcomeFailed)
}

// The duty succeeds once every contribution is submitted, not on the first call that ends without an error. Of seven
// operators five are a quorum, so bad shares can leave two roots short of it by different numbers, and the roots then
// return to it on different messages.
func TestSyncCommitteeAggregatorProcessPostConsensusSucceedsOnceAllSubmitted(t *testing.T) {
	t.Parallel()

	ctx, logger := t.Context(), zap.NewNop()
	testBeacon := &syncCommitteeContributionSubmitCaptureBeacon{BeaconNode: protocoltesting.NewTestingBeaconNodeWrapped()}
	keySet := spectestingutils.Testing7SharesSet()
	runner := newSyncCommitteeAggregatorRunnerOfKeySet(t, networkconfig.TestNetwork, testBeacon, keySet)
	concluded, err := decideSyncCommitteeContributions(t, runner, keySet, spec.DataVersionAltair)
	require.NoError(t, err)
	// msg is op's message. Its shares for the contributions of badSubnets carry operator 1's signatures, so they fail
	// verification.
	msg := func(op spectypes.OperatorID, badSubnets ...int) *spectypes.PartialSignatureMessages {
		shares := spectestingutils.PostConsensusSyncCommitteeContributionMsg(keySet.Shares[op], op, keySet)
		others := spectestingutils.PostConsensusSyncCommitteeContributionMsg(keySet.Shares[1], 1, keySet)
		for _, subnet := range badSubnets {
			shares.Messages[subnet].PartialSignature = others.Messages[subnet].PartialSignature
		}
		return shares
	}

	for op := spectypes.OperatorID(1); op <= 3; op++ {
		require.NoError(t, runner.ProcessPostConsensus(ctx, logger, msg(op)))
	}
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, msg(4, 0)))
	require.Empty(t, testBeacon.submittedSubnets)

	// Operator 5's shares complete the three quorums. Subnet 2's contribution is submitted. Dropping the bad shares
	// leaves subnet 1's root one share short of a quorum, and subnet 0's two.
	err = runner.ProcessPostConsensus(ctx, logger, msg(5, 0, 1))
	require.True(t, isRecoverableReconstructError(err))
	requireSpecCode(t, err, spectypes.ReconstructSignatureErrorCode)
	require.Equal(t, []uint64{2}, testBeacon.submittedSubnets)
	require.Empty(t, concluded)

	// Operator 6's shares bring subnet 1's root back to quorum, with no error, and leave subnet 0's still short.
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, msg(6)))
	require.Equal(t, []uint64{2, 1}, testBeacon.submittedSubnets)
	require.Empty(t, concluded, "subnet 0's contribution is not submitted yet")

	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, msg(7)))
	require.Equal(t, []uint64{2, 1, 0}, testBeacon.submittedSubnets)
	requireConcluded(t, concluded, dutyOutcomeSucceeded)

	// The next duty starts with nothing submitted.
	next := testingSyncCommitteeContributionDuty(spectestingutils.TestingContributionProofIndexes)
	next.Slot++
	require.NoError(t, runner.StartNewDuty(ctx, logger, next, keySet.Threshold))
	require.Empty(t, runner.submittedContributions)
}

// A contribution the beacon node rejects is never submitted, so its duty stays failed: the contributions a later
// message submits don't make it a success.
func TestSyncCommitteeAggregatorProcessPostConsensusStaysFailedPastARejection(t *testing.T) {
	t.Parallel()

	ctx, logger := t.Context(), zap.NewNop()
	testBeacon := &syncCommitteeContributionSubmitCaptureBeacon{
		BeaconNode:      protocoltesting.NewTestingBeaconNodeWrapped(),
		rejectedSubnets: []uint64{1},
	}
	runner, keySet := newSyncCommitteeAggregatorRunnerForTest(t, networkconfig.TestNetwork, testBeacon)
	concluded, err := decideSyncCommitteeContributions(t, runner, keySet, spec.DataVersionAltair)
	require.NoError(t, err)
	msg := func(op spectypes.OperatorID) *spectypes.PartialSignatureMessages {
		return spectestingutils.PostConsensusSyncCommitteeContributionMsg(keySet.Shares[op], op, keySet)
	}

	// Operator 1's share for subnet 2's contribution carries operator 2's signature, so subnet 2's root is still to
	// return to quorum when subnet 1's contribution is rejected.
	bad := msg(1)
	bad.Messages[2].PartialSignature = msg(2).Messages[2].PartialSignature
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, bad))
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, msg(2)))
	err = runner.ProcessPostConsensus(ctx, logger, msg(3))
	require.ErrorContains(t, err, "contribution rejected")
	require.Equal(t, []uint64{0}, testBeacon.submittedSubnets)
	requireConcluded(t, concluded, dutyOutcomeFailed)

	// Operator 4's share brings subnet 2's root back to quorum.
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, msg(4)))
	require.Equal(t, []uint64{0, 2}, testBeacon.submittedSubnets)
	require.False(t, runner.State.Succeeded, "subnet 1's contribution is not submitted")
}

// RunningDutySlot is the slot of the last started duty, finished or not, and 0 before the first duty or on a nil
// runner.
func TestSyncCommitteeAggregatorRunnerRunningDutySlot(t *testing.T) {
	t.Parallel()

	var nilRunner *SyncCommitteeAggregatorRunner
	require.Zero(t, nilRunner.RunningDutySlot())
	require.Zero(t, (&SyncCommitteeAggregatorRunner{}).RunningDutySlot(), "a nil BaseRunner")

	runner, keySet := newSyncCommitteeAggregatorRunnerForTest(t, networkconfig.TestNetwork, protocoltesting.NewTestingBeaconNodeWrapped())
	require.Zero(t, runner.RunningDutySlot())

	duty := testingSyncCommitteeContributionDuty(spectestingutils.TestingContributionProofIndexes)
	require.NoError(t, runner.StartNewDuty(t.Context(), zap.NewNop(), duty, keySet.Threshold))
	require.Equal(t, duty.Slot, runner.RunningDutySlot())

	runner.State.Succeeded = true
	require.Equal(t, duty.Slot, runner.RunningDutySlot(), "a finished duty keeps its slot")
}
