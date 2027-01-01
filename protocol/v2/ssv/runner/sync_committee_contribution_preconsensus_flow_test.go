package runner

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/altair"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	ssz "github.com/ferranbt/fastssz"
	"github.com/herumi/bls-eth-go-binary/bls"
	specqbft "github.com/ssvlabs/ssv-spec/qbft"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	spectestingutils "github.com/ssvlabs/ssv-spec/types/testingutils"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/protocol/v2/blockchain/beacon"
	"github.com/ssvlabs/ssv/protocol/v2/qbft/roundtimer"
	"github.com/ssvlabs/ssv/protocol/v2/ssv"
	protocoltesting "github.com/ssvlabs/ssv/protocol/v2/testing"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/ssvtestingutils"
	"github.com/ssvlabs/ssv/ssvsigner/ekm"
)

// syncCommitteeContributionPreConsensusCaptureBeacon embeds the shared testing beacon node and
// captures the (selectionProofs, subnetIDs) actually handed to GetSyncCommitteeContribution, so a
// test can assert the runner passes them in canonical (ascending-subnet) order.
type syncCommitteeContributionPreConsensusCaptureBeacon struct {
	beacon.BeaconNode

	getContributionCalls    int
	capturedSubnets         []uint64
	capturedSelectionProofs []phase0.BLSSignature
}

func newSyncCommitteeContributionPreConsensusCaptureBeacon() *syncCommitteeContributionPreConsensusCaptureBeacon {
	return &syncCommitteeContributionPreConsensusCaptureBeacon{
		BeaconNode: protocoltesting.NewTestingBeaconNodeWrapped(),
	}
}

func (b *syncCommitteeContributionPreConsensusCaptureBeacon) GetSyncCommitteeContribution(
	_ context.Context,
	_ phase0.Slot,
	selectionProofs []phase0.BLSSignature,
	subnetIDs []uint64,
) (ssz.Marshaler, spec.DataVersion, error) {
	b.getContributionCalls++
	b.capturedSubnets = append([]uint64(nil), subnetIDs...)
	b.capturedSelectionProofs = append([]phase0.BLSSignature(nil), selectionProofs...)
	// Return a valid Contributions value so the runner can proceed into consensus;
	// the captured args above are what the test asserts on.
	return &spectestingutils.TestingContributionsData, spec.DataVersionAltair, nil
}

// syncCommitteeContributionValidatorSyncCommitteeIndices spans all 4 mainnet sync-committee
// subnets (subnetSize = 512/4 = 128, see ssv-spec TestingBeaconNode.SyncCommitteeSubnetID), so the
// pre-consensus quorum below produces 4 distinct (subnet, selection-proof) pairs. Using all 4
// subnets (rather than stage's original 3-subnet fixture) shrinks the odds that the
// non-deterministic map iteration in basePreConsensusMsgProcessing happens to already come out
// sorted (1/4! per draw instead of 1/3!), which matters because the test below also re-drives the
// quorum across several fresh runners to make an accidental false-negative in the mutation check
// vanishingly unlikely.
var syncCommitteeContributionValidatorSyncCommitteeIndices = []spectypes.ValidatorSyncCommitteeIndex{0, 128, 256, 384}

// TestSyncCommitteeAggregatorProcessPreConsensusSortsSubnetsForBeaconCall is the runner-flow-level
// regression guard for the determinism fix in sync_committee_contribution.go: it drives a full
// pre-consensus quorum through ProcessPreConsensus and asserts that the subnets actually passed to
// GetSyncCommitteeContribution are in ascending (spec-canonical) order, even though the upstream
// `roots` come from slices.Collect(maps.Keys(...)) (randomized per range) in
// basePreConsensusMsgProcessing.
//
// It complements the TestSortBySubnet helper-level unit test by pinning the fix at the wiring
// boundary where the non-determinism actually lives: a helper-only test can't catch a dropped or
// misplaced sortBySubnet call at the ProcessPreConsensus call site; this one can. Re-added per
// ssvlabs/ssv#2952 item 8 after the Boole convergence (#2941) deleted stage's runner test kit and
// the flow-level test that depended on it.
//
// Because Go's map-iteration randomization is per-range (not fixed for the process), a single
// draw could in principle land on already-sorted order and let a missing sortBySubnet call slip
// through undetected; the sub-test below re-drives the whole flow on fresh runners several times to
// make that false negative astronomically unlikely. Deleting the sortBySubnet call from
// ProcessPreConsensus empirically trips this guard (e.g. "got [2 3 0 1]").
func TestSyncCommitteeAggregatorProcessPreConsensusSortsSubnetsForBeaconCall(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	logger := zap.NewNop()

	// Selection proofs are signed over SyncAggregatorSelectionData{Slot, SubcommitteeIndex} with
	// the sync-committee selection-proof domain (see executeDuty); precompute the domain once for
	// the per-draw pairing check below.
	selectionProofDomain, err := spectestingutils.NewTestingBeaconNode().DomainData(1, spectypes.DomainSyncCommitteeSelectionProof)
	require.NoError(t, err)

	const draws = 25
	for i := range draws {
		testBeacon := newSyncCommitteeContributionPreConsensusCaptureBeacon()
		runner, keySet := newSyncCommitteeAggregatorRunnerForTest(t, testBeacon)

		duty := &spectypes.ValidatorDuty{
			Type:                          spectypes.BNRoleSyncCommitteeContribution,
			PubKey:                        spectestingutils.TestingValidatorPubKey,
			Slot:                          spectestingutils.TestingDutySlot,
			ValidatorIndex:                spectestingutils.TestingValidatorIndex,
			ValidatorSyncCommitteeIndices: syncCommitteeContributionValidatorSyncCommitteeIndices,
		}
		require.NoError(t, runner.StartNewDuty(ctx, logger, duty, keySet.Threshold))

		for operatorID := spectypes.OperatorID(1); operatorID <= keySet.Threshold; operatorID++ {
			msg := spectestingutils.PreConsensusContributionProofWithValidatorSyncCommitteeIndices(
				keySet.Shares[operatorID], keySet.Shares[operatorID], operatorID, operatorID,
				syncCommitteeContributionValidatorSyncCommitteeIndices,
			)
			require.NoError(t, runner.ProcessPreConsensus(ctx, logger, msg))
		}

		require.Equal(t, 1, testBeacon.getContributionCalls,
			"draw %d: GetSyncCommitteeContribution should be called exactly once, when pre-consensus quorum is reached", i)

		// Sortedness is the invariant the determinism fix guarantees: without the sort the runner
		// would hand the beacon node a random permutation of the upstream map-iteration order.
		require.Truef(t, slices.IsSorted(testBeacon.capturedSubnets),
			"draw %d: subnets passed to GetSyncCommitteeContribution must be ascending (spec-canonical), got %v",
			i, testBeacon.capturedSubnets)
		require.Equal(t, []uint64{0, 1, 2, 3}, testBeacon.capturedSubnets, "draw %d: exact-set sanity check", i)
		require.Len(t, testBeacon.capturedSelectionProofs, len(testBeacon.capturedSubnets), "draw %d", i)

		// The two slices are parallel: capturedSelectionProofs[j] must be the proof for
		// capturedSubnets[j]. Verify each reconstructed proof is the validator's BLS signature
		// over its paired subnet's SyncAggregatorSelectionData signing root, so a reordering that
		// didn't drag the proofs along with the subnets could not pass.
		for j, subnet := range testBeacon.capturedSubnets {
			root, err := spectypes.ComputeETHSigningRoot(&altair.SyncAggregatorSelectionData{
				Slot:              spectestingutils.TestingDutySlot,
				SubcommitteeIndex: subnet,
			}, selectionProofDomain)
			require.NoError(t, err)

			sig := &bls.Sign{}
			require.NoError(t, sig.Deserialize(testBeacon.capturedSelectionProofs[j][:]))
			require.Truef(t, sig.VerifyByte(keySet.ValidatorPK, root[:]),
				"draw %d: selection proof at index %d does not verify for its paired subnet %d", i, j, subnet)
		}

		// Sanity: the runner proceeded into consensus after the beacon call.
		require.NotNil(t, runner.State.RunningInstance, "draw %d", i)
	}
}

// Consensus runs once, on every subnet's contribution. A bad share in one subnet's selection-proof quorum
// doesn't fail the duty, and doesn't leave that subnet out: the fallback drops it, the decision waits, and once
// an honest share brings the root back to quorum the runner decides on all four subnets.
func TestSyncCommitteeAggregatorProcessPreConsensusWaitsForEverySubnet(t *testing.T) {
	t.Parallel()

	ctx, logger := t.Context(), zap.NewNop()
	testBeacon := newSyncCommitteeContributionPreConsensusCaptureBeacon()
	runner, keySet := newSyncCommitteeAggregatorRunnerForTest(t, testBeacon)
	duty := &spectypes.ValidatorDuty{
		Type:                          spectypes.BNRoleSyncCommitteeContribution,
		PubKey:                        spectestingutils.TestingValidatorPubKey,
		Slot:                          spectestingutils.TestingDutySlot,
		ValidatorIndex:                spectestingutils.TestingValidatorIndex,
		ValidatorSyncCommitteeIndices: syncCommitteeContributionValidatorSyncCommitteeIndices,
	}
	require.NoError(t, runner.StartNewDuty(ctx, logger, duty, keySet.Threshold))
	concluded := observeDutyConclusion(runner.BaseRunner)
	msg := func(op spectypes.OperatorID) *spectypes.PartialSignatureMessages {
		return spectestingutils.PreConsensusContributionProofWithValidatorSyncCommitteeIndices(
			keySet.Shares[op], keySet.Shares[op], op, op, syncCommitteeContributionValidatorSyncCommitteeIndices,
		)
	}

	// Operator 1's share for subnet 2 carries operator 2's signature, so it fails verification.
	bad := msg(1)
	bad.Messages[2].PartialSignature = msg(2).Messages[2].PartialSignature
	require.NoError(t, runner.ProcessPreConsensus(ctx, logger, bad))
	require.NoError(t, runner.ProcessPreConsensus(ctx, logger, msg(2)))
	err := runner.ProcessPreConsensus(ctx, logger, msg(3))
	require.ErrorContains(t, err, "invalid signatures")
	require.True(t, isRecoverableReconstructError(err))
	require.Zero(t, testBeacon.getContributionCalls, "the other subnets don't go to consensus without subnet 2")
	require.Nil(t, runner.State.RunningInstance)
	require.Empty(t, concluded, "the failed reconstruct is recoverable, so the duty is not concluded failed")

	require.NoError(t, runner.ProcessPreConsensus(ctx, logger, msg(4)))
	require.Equal(t, 1, testBeacon.getContributionCalls)
	require.Equal(t, []uint64{0, 1, 2, 3}, testBeacon.capturedSubnets)
	require.NotNil(t, runner.State.RunningInstance)
}

func newSyncCommitteeAggregatorRunnerForTest(
	t *testing.T,
	testBeacon beacon.BeaconNode,
) (*SyncCommitteeAggregatorRunner, *spectestingutils.TestKeySet) {
	t.Helper()

	logger := zap.NewNop()
	keySet := spectestingutils.Testing4SharesSet()
	share := spectestingutils.TestingShare(keySet, spectestingutils.TestingValidatorIndex)
	identifier := ssvtestingutils.NewMsgID(spectypes.JatoTestnet, spectestingutils.TestingValidatorPubKey[:], ssvtypes.RoleSyncCommitteeContribution)
	network := protocoltesting.NewTestingNetwork(1, keySet.OperatorKeys[1])
	km := ekm.NewTestingKeyManagerAdapter(spectestingutils.NewTestingKeyManager())
	operator := spectestingutils.TestingCommitteeMember(keySet)
	operatorSigner := spectestingutils.NewOperatorSigner(keySet, 1)
	valCheck := ssv.NewSyncCommitteeContributionChecker(
		networkconfig.TestNetwork.Beacon,
		spectypes.ValidatorPK(spectestingutils.TestingValidatorPubKey),
		spectestingutils.TestingValidatorIndex,
	)

	qbftConfig := protocoltesting.TestingConfig(logger, keySet)
	qbftConfig.ProposerF = func(state *specqbft.State, round specqbft.Round) spectypes.OperatorID {
		return 1
	}
	qbftConfig.Network = network
	controller := protocoltesting.NewTestingQBFTController(keySet, identifier[:], operator, qbftConfig, false)

	shareMap := map[phase0.ValidatorIndex]*spectypes.Share{
		share.ValidatorIndex: share,
	}

	runnerIface, err := NewSyncCommitteeAggregatorRunner(SyncCommitteeAggregatorRunnerOptions{
		BaseRunnerOptions: BaseRunnerOptions{
			NetworkConfig:  networkconfig.TestNetwork,
			Share:          shareMap,
			Beacon:         testBeacon,
			Network:        network,
			Signer:         km,
			OperatorSigner: operatorSigner,
		},
		QBFTController:     controller,
		ValCheck:           valCheck,
		HighestDecidedSlot: 0,
	})
	require.NoError(t, err)

	runner := runnerIface.(*SyncCommitteeAggregatorRunner)
	runner.SetQBFTRoundTimerF(func(_ context.Context, _ *zap.Logger, _ phase0.Slot) ssv.QBFTRoundTimer {
		return roundtimer.NewTestingTimer()
	})
	return runner, keySet
}

// syncCommitteeContributionFlakyBeacon fails the first failFirst contribution fetches so a
// test can show that the runner retries a transient beacon error instead of failing the duty.
type syncCommitteeContributionFlakyBeacon struct {
	beacon.BeaconNode
	calls     int
	failFirst int
	err       error
	onCall    func()
}

func (b *syncCommitteeContributionFlakyBeacon) GetSyncCommitteeContribution(
	ctx context.Context,
	_ phase0.Slot,
	_ []phase0.BLSSignature,
	_ []uint64,
) (ssz.Marshaler, spec.DataVersion, error) {
	b.calls++
	if b.onCall != nil {
		b.onCall()
	}
	if err := ctx.Err(); err != nil {
		return nil, spec.DataVersionAltair, err
	}
	if b.calls <= b.failFirst {
		return nil, spec.DataVersionAltair, b.err
	}
	return &spectestingutils.TestingContributionsData, spec.DataVersionAltair, nil
}

// startContributionDuty starts a sync-committee-contribution duty on runner.
func startContributionDuty(
	t *testing.T,
	runner *SyncCommitteeAggregatorRunner,
	keySet *spectestingutils.TestKeySet,
) {
	t.Helper()

	duty := &spectypes.ValidatorDuty{
		Type:                          spectypes.BNRoleSyncCommitteeContribution,
		PubKey:                        spectestingutils.TestingValidatorPubKey,
		Slot:                          spectestingutils.TestingDutySlot,
		ValidatorIndex:                spectestingutils.TestingValidatorIndex,
		ValidatorSyncCommitteeIndices: syncCommitteeContributionValidatorSyncCommitteeIndices,
	}
	require.NoError(t, runner.StartNewDuty(t.Context(), zap.NewNop(), duty, keySet.Threshold))
}

// driveContributionPreConsensusQuorum feeds the selection proofs of every operator up to quorum,
// returning the last ProcessPreConsensus result.
func driveContributionPreConsensusQuorum(
	ctx context.Context,
	t *testing.T,
	runner *SyncCommitteeAggregatorRunner,
	keySet *spectestingutils.TestKeySet,
) error {
	t.Helper()

	logger := zap.NewNop()
	for operatorID := spectypes.OperatorID(1); operatorID <= keySet.Threshold; operatorID++ {
		msg := spectestingutils.PreConsensusContributionProofWithValidatorSyncCommitteeIndices(
			keySet.Shares[operatorID], keySet.Shares[operatorID], operatorID, operatorID,
			syncCommitteeContributionValidatorSyncCommitteeIndices,
		)
		if err := runner.ProcessPreConsensus(ctx, logger, msg); err != nil {
			return err
		}
	}
	return nil
}

// TestSyncCommitteeAggregatorProcessPreConsensusRetriesContributionFetch is the regression guard
// for ssvlabs/ssv#3275: a single transient beacon error used to fail the duty, because the fetch
// was made once. The runner now retries it through retryBeaconFetch and proceeds to consensus.
func TestSyncCommitteeAggregatorProcessPreConsensusRetriesContributionFetch(t *testing.T) {
	t.Parallel()

	testBeacon := &syncCommitteeContributionFlakyBeacon{
		BeaconNode: protocoltesting.NewTestingBeaconNodeWrapped(),
		failFirst:  1,
		err:        errors.New("404 NOT_FOUND: no matching sync contribution found"),
	}
	runner, keySet := newSyncCommitteeAggregatorRunnerForTest(t, testBeacon)

	startContributionDuty(t, runner, keySet)
	require.NoError(t, driveContributionPreConsensusQuorum(t.Context(), t, runner, keySet))
	require.Equal(t, 2, testBeacon.calls, "the failed fetch is retried once")
	require.NotNil(t, runner.State.RunningInstance, "the duty reaches consensus after the retry")
}

// TestSyncCommitteeAggregatorProcessPreConsensusFailsAfterContributionRetries pins the bound:
// the runner gives up after three attempts and fails the duty with the last beacon error.
func TestSyncCommitteeAggregatorProcessPreConsensusFailsAfterContributionRetries(t *testing.T) {
	t.Parallel()

	testBeacon := &syncCommitteeContributionFlakyBeacon{
		BeaconNode: protocoltesting.NewTestingBeaconNodeWrapped(),
		failFirst:  100,
		err:        errors.New("404 NOT_FOUND: no matching sync contribution found"),
	}
	runner, keySet := newSyncCommitteeAggregatorRunnerForTest(t, testBeacon)
	startContributionDuty(t, runner, keySet)
	concluded := observeDutyConclusion(runner.BaseRunner)

	err := driveContributionPreConsensusQuorum(t.Context(), t, runner, keySet)
	require.ErrorContains(t, err, "could not get sync committee contribution")
	require.ErrorContains(t, err, "404 NOT_FOUND")
	require.Equal(t, 3, testBeacon.calls, "three attempts before giving up")
	require.Nil(t, runner.State.RunningInstance)
	select {
	case c := <-concluded:
		require.Equal(t, dutyOutcomeFailed, c.outcome)
		require.ErrorContains(t, c.reason, "could not get sync committee contribution")
	default:
		t.Fatal("the duty should conclude failed after the last attempt")
	}
}

// TestSyncCommitteeAggregatorProcessPreConsensusStopsContributionRetriesOnContextCancel checks
// that a canceled context ends the retry loop at once and leaves the duty open: markDutyFailed
// drops a context cancellation, so it does not conclude the duty as failed.
func TestSyncCommitteeAggregatorProcessPreConsensusStopsContributionRetriesOnContextCancel(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	testBeacon := &syncCommitteeContributionFlakyBeacon{
		BeaconNode: protocoltesting.NewTestingBeaconNodeWrapped(),
		failFirst:  100,
		err:        errors.New("404 NOT_FOUND: no matching sync contribution found"),
		onCall:     cancel,
	}
	runner, keySet := newSyncCommitteeAggregatorRunnerForTest(t, testBeacon)
	startContributionDuty(t, runner, keySet)
	concluded := observeDutyConclusion(runner.BaseRunner)

	err := driveContributionPreConsensusQuorum(ctx, t, runner, keySet)
	require.ErrorContains(t, err, "could not get sync committee contribution")
	require.ErrorContains(t, err, "context canceled")
	require.Equal(t, 1, testBeacon.calls, "a canceled context stops the retries")
	select {
	case c := <-concluded:
		t.Fatalf("a canceled duty should not conclude, got %s (reason: %v)", c.outcome, c.reason)
	default:
	}
}
