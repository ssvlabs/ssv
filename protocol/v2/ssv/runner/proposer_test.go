package runner

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/api"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	"github.com/attestantio/go-eth2-client/spec/deneb"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	ssz "github.com/ferranbt/fastssz"
	specqbft "github.com/ssvlabs/ssv-spec/qbft"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	spectestingutils "github.com/ssvlabs/ssv-spec/types/testingutils"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/protocol/v2/blockchain/beacon"
	blindutil "github.com/ssvlabs/ssv/protocol/v2/blockchain/beacon/blind"
	"github.com/ssvlabs/ssv/protocol/v2/qbft/instance"
	"github.com/ssvlabs/ssv/protocol/v2/qbft/roundtimer"
	"github.com/ssvlabs/ssv/protocol/v2/ssv"
	protocoltesting "github.com/ssvlabs/ssv/protocol/v2/testing"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
	"github.com/ssvlabs/ssv/protocol/v2/types/ssvtestingutils"
	"github.com/ssvlabs/ssv/ssvsigner/ekm"
)

type proposerTestBeacon struct {
	beacon.BeaconNode

	getProposal *api.VersionedProposal

	getCalls        int
	lastGetSlot     phase0.Slot
	lastGetGraffiti []byte
	lastGetRandao   []byte
	submittedBlocks []*api.VersionedProposal
	submittedSig    []phase0.BLSSignature
	submitErr       error

	getGloasBlock        *gloas.BeaconBlock
	getGloasBuilderURL   string                  // the Eth-Builder-Url the produce returns; empty = self-build / p2p win
	getGloasEnvelope     *gloas.ProducedEnvelope // the reveal data a self-build produce returns; nil = external build
	submittedGloasBlocks []*gloas.SignedBeaconBlock
	submittedEnvelopes   []*gloas.SignedExecutionPayloadEnvelopeContents
	submitOrder          []string // "block" / "envelope", in submission order

	// selfBuildBlock and selfBuildEnvelope, when set, answer a produce that asks for a self-build (boost factor 0);
	// selfBuildErr, when set, fails it.
	selfBuildBlock      *gloas.BeaconBlock
	selfBuildEnvelope   *gloas.ProducedEnvelope
	selfBuildErr        error
	gloasProduceConfigs []*gloas.ProduceBuilderConfig // each Gloas produce's builder config, in call order
	// gloasProduceFeeRecipients is the fee recipient each Gloas produce names, in call order; nil = none
	gloasProduceFeeRecipients []*bellatrix.ExecutionAddress
}

func newProposerTestBeacon(proposal *api.VersionedProposal) *proposerTestBeacon {
	return &proposerTestBeacon{
		BeaconNode:  protocoltesting.NewTestingBeaconNodeWrapped(),
		getProposal: proposal,
	}
}

func (b *proposerTestBeacon) GetBeaconBlock(_ context.Context, slot phase0.Slot, graffiti, randao []byte) (*api.VersionedProposal, ssz.Marshaler, error) {
	b.getCalls++
	b.lastGetSlot = slot
	b.lastGetGraffiti = append([]byte(nil), graffiti...)
	b.lastGetRandao = append([]byte(nil), randao...)
	return b.getProposal, nil, nil
}

func (b *proposerTestBeacon) SubmitBeaconBlock(_ context.Context, block *api.VersionedProposal, sig phase0.BLSSignature) error {
	b.submittedBlocks = append(b.submittedBlocks, block)
	b.submittedSig = append(b.submittedSig, sig)
	return b.submitErr
}

func (b *proposerTestBeacon) GetGloasBeaconBlock(_ context.Context, slot phase0.Slot, graffiti, randao []byte, builderConfig *gloas.ProduceBuilderConfig, feeRecipient *bellatrix.ExecutionAddress) (*gloas.ProducedBlock, error) {
	b.getCalls++
	b.lastGetSlot = slot
	b.lastGetGraffiti = append([]byte(nil), graffiti...)
	b.lastGetRandao = append([]byte(nil), randao...)
	b.gloasProduceConfigs = append(b.gloasProduceConfigs, builderConfig)
	b.gloasProduceFeeRecipients = append(b.gloasProduceFeeRecipients, feeRecipient)
	if builderConfig != nil && builderConfig.BuilderBoostFactor == 0 {
		if b.selfBuildErr != nil {
			return nil, b.selfBuildErr
		}
		if b.selfBuildBlock != nil {
			return &gloas.ProducedBlock{Block: b.selfBuildBlock, Envelope: b.selfBuildEnvelope}, nil
		}
	}
	return &gloas.ProducedBlock{Block: b.getGloasBlock, BuilderURL: b.getGloasBuilderURL, Envelope: b.getGloasEnvelope}, nil
}

func (b *proposerTestBeacon) SubmitGloasBeaconBlock(_ context.Context, block *gloas.SignedBeaconBlock, _ string) error {
	b.submittedGloasBlocks = append(b.submittedGloasBlocks, block)
	b.submitOrder = append(b.submitOrder, "block")
	return b.submitErr
}

func (b *proposerTestBeacon) SubmitExecutionPayloadEnvelope(_ context.Context, contents *gloas.SignedExecutionPayloadEnvelopeContents, _ time.Time) error {
	b.submittedEnvelopes = append(b.submittedEnvelopes, contents)
	b.submitOrder = append(b.submitOrder, "envelope")
	return nil
}

// decidedBuilderURL echoes this operator's produce Eth-Builder-Url on publish only when the decided block
// is the one this operator produced (owner-match) and a builder bid actually won.
func TestProposerRunner_decidedBuilderURL(t *testing.T) {
	block := gloas.TestingBeaconBlock(7)
	root, err := block.HashTreeRoot()
	require.NoError(t, err)

	// This operator produced the decided block and its BN returned a builder URL -> echo it.
	owner := &ProposerRunner{gloasDuty: gloasDutyState{builderURL: "https://b.example", producedRoot: root}}
	require.Equal(t, "https://b.example", owner.decidedBuilderURL(block))

	// Another operator's block won QBFT (root mismatch) -> no echo; this BN never solicited that bid.
	mismatch := &ProposerRunner{gloasDuty: gloasDutyState{builderURL: "https://b.example", producedRoot: [32]byte{0xff}}}
	require.Empty(t, mismatch.decidedBuilderURL(block))

	// Self-build / p2p win (no builder URL) -> no echo even on an owner match.
	noURL := &ProposerRunner{gloasDuty: gloasDutyState{builderURL: "", producedRoot: root}}
	require.Empty(t, noURL.decidedBuilderURL(block))
}

type stubDoppelganger struct {
	canSign      bool
	reportQuorum []phase0.ValidatorIndex
}

func (d *stubDoppelganger) CanSign(phase0.ValidatorIndex) bool {
	return d.canSign
}

func (d *stubDoppelganger) ReportQuorum(validatorIndex phase0.ValidatorIndex) {
	d.reportQuorum = append(d.reportQuorum, validatorIndex)
}

type fixedOperatorSigner struct {
	id spectypes.OperatorID
}

func (s fixedOperatorSigner) SignSSVMessage(*spectypes.SSVMessage) ([]byte, error) {
	return []byte("test-signature"), nil
}

func (s fixedOperatorSigner) GetOperatorID() spectypes.OperatorID { return s.id }

func TestProposerRunnerProcessPreConsensusCachesFullBlockAndFetchesWithReconstructedRandao(t *testing.T) {
	t.Parallel()

	version := spec.DataVersionDeneb
	duty := ssvtestingutils.TestingProposerDutyV(version)
	fullBlock := ssvtestingutils.TestingBeaconBlockV(version)
	beacon := newProposerTestBeacon(fullBlock)
	runner, keySet, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: true}, 0, nil)

	err := runner.StartNewDuty(context.Background(), zap.NewNop(), duty, keySet.Threshold)
	require.NoError(t, err)

	var expectedRoot [32]byte
	ctx := context.Background()
	logger := zap.NewNop()
	for operatorID := spectypes.OperatorID(1); operatorID <= keySet.Threshold; operatorID++ {
		msg := ssvtestingutils.PreConsensusRandaoMsgV(keySet.Shares[operatorID], operatorID, version)
		if operatorID == 1 {
			expectedRoot = msg.Messages[0].SigningRoot
		} else {
			require.Equal(t, expectedRoot, msg.Messages[0].SigningRoot)
		}
		require.NoError(t, runner.ProcessPreConsensus(ctx, logger, msg))
	}

	expectedRandao, err := runner.State.ReconstructBeaconSig(
		runner.State.PreConsensusContainer,
		expectedRoot,
		runner.GetShare().ValidatorPubKey[:],
		runner.GetShare().ValidatorIndex,
	)
	require.NoError(t, err)

	_, blindedMarshaler, err := blindutil.EnsureBlinded(fullBlock)
	require.NoError(t, err)
	expectedBlindedSSZ, err := blindedMarshaler.MarshalSSZ()
	require.NoError(t, err)

	require.Equal(t, 1, beacon.getCalls)
	require.Equal(t, duty.Slot, beacon.lastGetSlot)
	require.Equal(t, []byte("graffiti"), beacon.lastGetGraffiti)
	require.Equal(t, expectedRandao, beacon.lastGetRandao)
	require.Same(t, fullBlock, runner.cachedFullBlock)
	require.Equal(t, expectedBlindedSSZ, runner.cachedBlindedBlockSSZ)
	require.NotNil(t, runner.State.RunningInstance)
}

// A fetched blinded block has no full block to keep, but its SSZ is kept to recognize it once decided.
func TestProposerRunnerProcessPreConsensusCachesOnlyBlindedBlockSSZ(t *testing.T) {
	t.Parallel()

	version := spec.DataVersionDeneb
	duty := ssvtestingutils.TestingProposerDutyV(version)
	blindedBlock := ssvtestingutils.TestingBlindedBeaconBlockV(version)
	beacon := newProposerTestBeacon(blindedBlock)
	runner, keySet, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: true}, 0, nil)

	err := runner.StartNewDuty(context.Background(), zap.NewNop(), duty, keySet.Threshold)
	require.NoError(t, err)

	processPreConsensusQuorum(t, runner, keySet, version)

	_, blindedMarshaler, err := blindutil.EnsureBlinded(blindedBlock)
	require.NoError(t, err)
	expectedBlindedSSZ, err := blindedMarshaler.MarshalSSZ()
	require.NoError(t, err)

	require.Equal(t, 1, beacon.getCalls)
	require.Nil(t, runner.cachedFullBlock)
	require.Equal(t, expectedBlindedSSZ, runner.cachedBlindedBlockSSZ)
}

func TestProposerRunnerProcessPreConsensusReturnsContextCanceledDuringProposerDelay(t *testing.T) {
	t.Parallel()

	version := spec.DataVersionDeneb
	duty := ssvtestingutils.TestingProposerDutyV(version)
	cfg := cloneTestNetworkConfig()
	cfg.GenesisTime = time.Now().Add(-time.Duration(duty.Slot)*cfg.SlotDuration + time.Second)

	beacon := newProposerTestBeacon(ssvtestingutils.TestingBeaconBlockV(version))
	runner, keySet, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: true}, 3*time.Second, cfg)

	err := runner.StartNewDuty(context.Background(), zap.NewNop(), duty, keySet.Threshold)
	require.NoError(t, err)

	logger := zap.NewNop()
	for operatorID := spectypes.OperatorID(1); operatorID < keySet.Threshold; operatorID++ {
		msg := ssvtestingutils.PreConsensusRandaoMsgV(keySet.Shares[operatorID], operatorID, version)
		require.NoError(t, runner.ProcessPreConsensus(context.Background(), logger, msg))
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	finalMsg := ssvtestingutils.PreConsensusRandaoMsgV(keySet.Shares[keySet.Threshold], keySet.Threshold, version)
	err = runner.ProcessPreConsensus(ctx, logger, finalMsg)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 0, beacon.getCalls)
	require.Nil(t, runner.cachedFullBlock)
	require.Nil(t, runner.State.RunningInstance)
}

func TestRemainingProposerDelay(t *testing.T) {
	t.Parallel()

	now := time.Unix(1_700_000_000, 0)
	slot := phase0.Slot(7)

	tests := []struct {
		name          string
		slotTime      time.Time
		proposerDelay time.Duration
		now           time.Time
		want          time.Duration
	}{
		{
			name:          "waits remaining delay when slot already started",
			slotTime:      now.Add(-30 * time.Millisecond),
			proposerDelay: 80 * time.Millisecond,
			now:           now,
			want:          50 * time.Millisecond,
		},
		{
			name:          "returns zero when already past proposer delay",
			slotTime:      now.Add(-120 * time.Millisecond),
			proposerDelay: 80 * time.Millisecond,
			now:           now,
			want:          0,
		},
		{
			name:          "handles future slot start",
			slotTime:      now.Add(20 * time.Millisecond),
			proposerDelay: 80 * time.Millisecond,
			now:           now,
			want:          100 * time.Millisecond,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			cfg := cloneTestNetworkConfig()
			cfg.GenesisTime = tt.slotTime.Add(-time.Duration(slot) * cfg.SlotDuration)
			runner := &ProposerRunner{
				BaseRunner:    &BaseRunner{NetworkConfig: cfg},
				proposerDelay: tt.proposerDelay,
			}

			require.Equal(t, tt.want, runner.remainingProposerDelay(slot, tt.now))
		})
	}
}

// proposerDelayForSlot is fork-gated: pre-Gloas uses ProposerDelay, Gloas-on uses ProposerDelayEPBS.
func TestProposerDelayForSlot(t *testing.T) {
	const gloasEpoch = 5
	netCfg := networkconfig.TestNetworkWithGloas(gloasEpoch)
	r := &ProposerRunner{
		BaseRunner:        &BaseRunner{NetworkConfig: netCfg},
		proposerDelay:     300 * time.Millisecond,
		proposerDelayEPBS: 100 * time.Millisecond,
	}

	preGloasSlot := phase0.Slot(uint64(gloasEpoch-1) * netCfg.SlotsPerEpoch)
	gloasSlot := phase0.Slot(uint64(gloasEpoch) * netCfg.SlotsPerEpoch)

	require.Equal(t, 300*time.Millisecond, r.proposerDelayForSlot(preGloasSlot))
	require.Equal(t, 100*time.Millisecond, r.proposerDelayForSlot(gloasSlot))
}

func TestProposerRunnerStartNewDutySkipsRandaoSigningWhenDoppelgangerBlocks(t *testing.T) {
	t.Parallel()

	version := spec.DataVersionDeneb
	duty := ssvtestingutils.TestingProposerDutyV(version)
	dg := &stubDoppelganger{canSign: false}
	beacon := newProposerTestBeacon(ssvtestingutils.TestingBeaconBlockV(version))
	runner, _, network := newProposerRunnerForTest(t, beacon, dg, 0, nil)

	err := runner.StartNewDuty(context.Background(), zap.NewNop(), duty, 3)
	require.NoError(t, err)

	require.Equal(t, 0, countPartialSignatureBroadcastsByType(t, network, spectypes.RandaoPartialSig))
	require.Equal(t, 0, beacon.getCalls)
	require.Nil(t, runner.cachedFullBlock)
	require.Nil(t, runner.State.RunningInstance)
	require.False(t, runner.State.Succeeded)
	require.Empty(t, dg.reportQuorum)
}

func TestProposerRunnerProcessConsensusSkipsPostConsensusSigningWhenDoppelgangerBlocks(t *testing.T) {
	t.Parallel()

	version := spec.DataVersionDeneb
	duty := ssvtestingutils.TestingProposerDutyV(version)
	dg := &stubDoppelganger{canSign: true}
	beacon := newProposerTestBeacon(ssvtestingutils.TestingBeaconBlockV(version))
	runner, keySet, network := newProposerRunnerForTest(t, beacon, dg, 0, nil)

	err := runner.StartNewDuty(context.Background(), zap.NewNop(), duty, keySet.Threshold)
	require.NoError(t, err)
	concluded := observeDutyConclusion(runner.BaseRunner)

	dg.canSign = false

	consensusData := ssvtestingutils.TestProposerBlindedBlockConsensusDataV(version)
	require.NoError(t, decideProposerDuty(t, runner, keySet, duty.Slot, consensusData))

	require.NotNil(t, runner.State.DecidedValue)
	require.Equal(t, 0, countPartialSignatureBroadcastsByType(t, network, spectypes.PostConsensusPartialSig))
	require.Equal(t, 1, countPartialSignatureBroadcastsByType(t, network, spectypes.RandaoPartialSig))
	require.False(t, runner.State.Succeeded)
	require.Empty(t, concluded, "the duty stays open for the other operators' partials")
}

func TestProposerRunnerProcessPostConsensusLeaderUsesCachedFullBlockWhenDecisionMatches(t *testing.T) {
	t.Parallel()

	version := spec.DataVersionDeneb
	fullBlock := ssvtestingutils.TestingBeaconBlockV(version)
	consensusData := ssvtestingutils.TestProposerBlindedBlockConsensusDataV(version)
	beacon := newProposerTestBeacon(nil)
	dg := &stubDoppelganger{canSign: true}
	runner, keySet, _ := newProposerRunnerForTest(t, beacon, dg, 0, nil)

	setupRunnerForPostConsensus(t, runner, keySet, ssvtestingutils.TestingProposerDutyV(version), consensusData, 1)
	runner.cachedFullBlock = fullBlock
	runner.cachedBlindedBlockSSZ = append([]byte(nil), consensusData.DataSSZ...)

	processPostConsensusQuorum(t, runner, keySet, version)

	require.Len(t, beacon.submittedBlocks, 1)
	require.Same(t, fullBlock, beacon.submittedBlocks[0])
	require.False(t, beacon.submittedBlocks[0].Blinded)
	require.NotEqual(t, phase0.BLSSignature{}, beacon.submittedSig[0])
	require.Equal(t, []phase0.ValidatorIndex{runner.GetShare().ValidatorIndex}, dg.reportQuorum)
	require.True(t, runner.State.Succeeded)
}

func TestProposerRunnerProcessPostConsensusLeaderFallsBackToDecidedBlindedBlockOnCacheMismatch(t *testing.T) {
	t.Parallel()

	version := spec.DataVersionDeneb
	consensusData := ssvtestingutils.TestProposerBlindedBlockConsensusDataV(version)
	beacon := newProposerTestBeacon(nil)
	dg := &stubDoppelganger{canSign: true}
	runner, keySet, _ := newProposerRunnerForTest(t, beacon, dg, 0, nil)

	setupRunnerForPostConsensus(t, runner, keySet, ssvtestingutils.TestingProposerDutyV(version), consensusData, 1)
	runner.cachedFullBlock = ssvtestingutils.TestingBeaconBlockV(version)
	runner.cachedBlindedBlockSSZ = []byte("different-blinded-block")

	processPostConsensusQuorum(t, runner, keySet, version)

	require.Len(t, beacon.submittedBlocks, 1)
	require.True(t, beacon.submittedBlocks[0].Blinded)
	require.Equal(t, []phase0.ValidatorIndex{runner.GetShare().ValidatorIndex}, dg.reportQuorum)
	require.True(t, runner.State.Succeeded)
}

// blockRootField logs the same root for a block and its blinded form, and a root it can't compute as an error.
func TestBlockRootField(t *testing.T) {
	t.Parallel()

	full := ssvtestingutils.TestingBeaconBlockV(spec.DataVersionDeneb)
	blinded, _, err := blindutil.EnsureBlinded(full)
	require.NoError(t, err)
	root, err := full.Root()
	require.NoError(t, err)

	want := zap.String("block_root", hex.EncodeToString(root[:]))
	require.Equal(t, want, blockRootField("block_root", full))
	require.Equal(t, want, blockRootField("block_root", blinded))

	field := blockRootField("block_root", &api.VersionedProposal{})
	require.Equal(t, "block_root_err", field.Key)
	require.Error(t, field.Interface.(error))
}

func TestProposerRunnerProcessPostConsensusNonLeaderKeepsDecidedBlindedBlock(t *testing.T) {
	t.Parallel()

	version := spec.DataVersionDeneb
	consensusData := ssvtestingutils.TestProposerBlindedBlockConsensusDataV(version)
	beacon := newProposerTestBeacon(nil)
	dg := &stubDoppelganger{canSign: true}
	runner, keySet, _ := newProposerRunnerForTest(t, beacon, dg, 0, nil)

	setupRunnerForPostConsensus(t, runner, keySet, ssvtestingutils.TestingProposerDutyV(version), consensusData, 1)
	runner.operatorSigner = fixedOperatorSigner{id: 2}
	runner.cachedFullBlock = ssvtestingutils.TestingBeaconBlockV(version)
	runner.cachedBlindedBlockSSZ = append([]byte(nil), consensusData.DataSSZ...)

	processPostConsensusQuorum(t, runner, keySet, version)

	require.Len(t, beacon.submittedBlocks, 1)
	require.True(t, beacon.submittedBlocks[0].Blinded)
	require.Equal(t, []phase0.ValidatorIndex{runner.GetShare().ValidatorIndex}, dg.reportQuorum)
	require.True(t, runner.State.Succeeded)
}

// Before Gloas, a failed submit of a block another operator's beacon node produced is expected (this beacon node
// may lack its payload): the duty concludes not_published rather than failed, and the message is handled without
// error.
func TestProposerRunnerProcessPostConsensusSubmitFailureOfAnotherOperatorsBlockIsNotPublished(t *testing.T) {
	t.Parallel()

	version := spec.DataVersionDeneb
	consensusData := ssvtestingutils.TestProposerBlindedBlockConsensusDataV(version)
	beacon := newProposerTestBeacon(nil)
	beacon.submitErr = errors.New("no successful relay response")
	runner, keySet, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: true}, 0, nil)

	setupRunnerForPostConsensus(t, runner, keySet, ssvtestingutils.TestingProposerDutyV(version), consensusData, 1)
	runner.operatorSigner = fixedOperatorSigner{id: 2}
	runner.cachedBlindedBlockSSZ = []byte("this-operators-own-block")
	concluded := observeDutyConclusion(runner.BaseRunner)

	processPostConsensusQuorum(t, runner, keySet, version)

	require.Len(t, beacon.submittedBlocks, 1)
	require.True(t, beacon.submittedBlocks[0].Blinded)
	require.False(t, runner.State.Succeeded)
	requireConcluded(t, concluded, dutyOutcomeNotPublished)
}

// A failed submit of this operator's own decided block, full or blinded, is still a failure: its beacon node holds
// the payload.
func TestProposerRunnerProcessPostConsensusSubmitFailureOfOwnBlockFailsDuty(t *testing.T) {
	t.Parallel()

	for _, full := range []bool{false, true} {
		t.Run(fmt.Sprintf("full=%v", full), func(t *testing.T) {
			t.Parallel()

			version := spec.DataVersionDeneb
			consensusData := ssvtestingutils.TestProposerBlindedBlockConsensusDataV(version)
			beacon := newProposerTestBeacon(nil)
			beacon.submitErr = errors.New("beacon node down")
			runner, keySet, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: true}, 0, nil)

			setupRunnerForPostConsensus(t, runner, keySet, ssvtestingutils.TestingProposerDutyV(version), consensusData, 1)
			runner.cachedBlindedBlockSSZ = append([]byte(nil), consensusData.DataSSZ...)
			if full {
				runner.cachedFullBlock = ssvtestingutils.TestingBeaconBlockV(version)
			}
			concluded := observeDutyConclusion(runner.BaseRunner)

			ctx, logger := context.Background(), zap.NewNop()
			for operatorID := spectypes.OperatorID(1); operatorID < keySet.Threshold; operatorID++ {
				msg := ssvtestingutils.PostConsensusProposerMsgV(keySet.Shares[operatorID], operatorID, version)
				require.NoError(t, runner.ProcessPostConsensus(ctx, logger, msg))
			}
			msg := ssvtestingutils.PostConsensusProposerMsgV(keySet.Shares[keySet.Threshold], keySet.Threshold, version)
			require.ErrorContains(t, runner.ProcessPostConsensus(ctx, logger, msg), "could not submit beacon block")

			require.Len(t, beacon.submittedBlocks, 1)
			require.Equal(t, !full, beacon.submittedBlocks[0].Blinded)
			require.False(t, runner.State.Succeeded)
			requireConcluded(t, concluded, dutyOutcomeFailed)
		})
	}
}

func gloasProposerDuty(slot phase0.Slot) *spectypes.ValidatorDuty {
	return &spectypes.ValidatorDuty{
		Type:                    spectypes.BNRoleProposer,
		PubKey:                  spectestingutils.TestingValidatorPubKey,
		Slot:                    slot,
		ValidatorIndex:          spectestingutils.TestingValidatorIndex,
		CommitteeIndex:          3,
		CommitteesAtSlot:        36,
		CommitteeLength:         128,
		ValidatorCommitteeIndex: 11,
	}
}

// gloasTestConfig schedules Gloas from genesis and puts the wall clock inside slot, so a duty at that slot
// runs on the Gloas path with its awaiting-envelope window (bounded to the slot) open.
func gloasTestConfig(slot phase0.Slot) *networkconfig.Network {
	cfg := networkconfig.TestNetworkWithGloas(0)
	cfg.GenesisTime = time.Now().Add(-time.Duration(slot)*cfg.SlotDuration - time.Second)
	return cfg
}

// gloasTestEnvelope is the reveal data the builder operator's produce response carried for block: an
// envelope whose empty requests hash to the bid's requests root, with its blobs and KZG proofs. The payload pays the
// testing fee recipient, the one newProposerRunnerForTest's runner expects.
func gloasTestEnvelope(t *testing.T, block *gloas.BeaconBlock) *gloas.ProducedEnvelope {
	t.Helper()
	blockRoot, err := block.HashTreeRoot()
	require.NoError(t, err)
	return &gloas.ProducedEnvelope{
		Envelope: &gloas.ExecutionPayloadEnvelope{
			Payload:               &gloas.ExecutionPayload{BlockNumber: 42, FeeRecipient: spectestingutils.TestingFeeRecipient},
			ExecutionRequests:     &gloas.ExecutionRequests{},
			BuilderIndex:          gloas.BuilderIndexSelfBuild,
			BeaconBlockRoot:       blockRoot,
			ParentBeaconBlockRoot: block.ParentRoot,
		},
		KZGProofs: []deneb.KZGProof{{0x01}},
		Blobs:     []deneb.Blob{{0x02}},
	}
}

// gloasSelfBuildProposal is the §4 value for a self-build block at slot — the block plus its envelope's
// payload_root — together with the reveal data the builder operator holds for it.
func gloasSelfBuildProposal(t *testing.T, slot phase0.Slot) (*gloas.GloasProposalData, *gloas.ProducedEnvelope) {
	t.Helper()
	block := gloas.TestingBeaconBlock(slot)
	produced := gloasTestEnvelope(t, block)
	payloadRoot, err := produced.Envelope.Payload.HashTreeRoot()
	require.NoError(t, err)
	return &gloas.GloasProposalData{Block: block, PayloadRoot: payloadRoot}, produced
}

// gloasExternalBuildProposal is the §4 value for a block won by an external builder: zero payload_root. The bid pays
// the testing fee recipient, the one newProposerRunnerForTest's value check expects.
func gloasExternalBuildProposal(slot phase0.Slot) *gloas.GloasProposalData {
	block := gloas.TestingBeaconBlock(slot)
	bid := block.Body.SignedExecutionPayloadBid.Message
	bid.BuilderIndex = 5 // an external builder, not self-build
	bid.FeeRecipient = spectestingutils.TestingFeeRecipient
	return &gloas.GloasProposalData{Block: block}
}

func gloasConsensusData(t *testing.T, proposal *gloas.GloasProposalData) *spectypes.ProposerConsensusData {
	t.Helper()
	dataSSZ, err := proposal.Encode()
	require.NoError(t, err)
	return &spectypes.ProposerConsensusData{
		Duty:    *gloasProposerDuty(proposal.Block.Slot),
		Version: networkconfig.DataVersionGloas,
		DataSSZ: dataSSZ,
	}
}

// gloasPartialSig is operator opID's partial signature over obj under domainType with its share key. The
// testing beacon's domain is epoch-invariant, so it matches the domain the runner derives at the duty's epoch.
func gloasPartialSig(t *testing.T, keySet *spectestingutils.TestKeySet, opID spectypes.OperatorID, obj spectypes.HashRoot, domainType phase0.DomainType) *spectypes.PartialSignatureMessage {
	t.Helper()
	domain, err := spectestingutils.NewTestingBeaconNode().DomainData(1, domainType)
	require.NoError(t, err)
	sig, signingRoot, err := spectestingutils.NewTestingKeyManager().SignBeaconObject(obj, domain, keySet.Shares[opID].GetPublicKey().Serialize(), domainType)
	require.NoError(t, err)
	return &spectypes.PartialSignatureMessage{
		PartialSignature: sig,
		SigningRoot:      signingRoot,
		Signer:           opID,
		ValidatorIndex:   spectestingutils.TestingValidatorIndex,
	}
}

// gloasPostConsensusMsg is operator opID's post-consensus packet for the decided Gloas value: the block root
// under DomainProposer and, when withEnvelope, the derived §6 envelope root under DomainBeaconBuilder.
func gloasPostConsensusMsg(t *testing.T, keySet *spectestingutils.TestKeySet, opID spectypes.OperatorID, proposal *gloas.GloasProposalData, withEnvelope bool) *spectypes.PartialSignatureMessages {
	t.Helper()
	entries := []*spectypes.PartialSignatureMessage{gloasPartialSig(t, keySet, opID, proposal.Block, spectypes.DomainProposer)}
	if withEnvelope {
		envelope, err := proposal.DeriveBlindedEnvelope()
		require.NoError(t, err)
		entries = append(entries, gloasPartialSig(t, keySet, opID, envelope, phase0.DomainType(spectypes.DomainBeaconBuilder)))
	}
	return &spectypes.PartialSignatureMessages{Type: spectypes.PostConsensusPartialSig, Slot: proposal.Block.Slot, Messages: entries}
}

// requireSameRoot compares two SSZ objects by hash tree root: an SSZ-decoded block carries empty lists where
// the constructed fixture has nil ones, so struct equality does not hold even for identical values.
func requireSameRoot(t *testing.T, want, got spectypes.HashRoot) {
	t.Helper()
	wantRoot, err := want.HashTreeRoot()
	require.NoError(t, err)
	gotRoot, err := got.HashTreeRoot()
	require.NoError(t, err)
	require.Equal(t, wantRoot, gotRoot)
}

// newGloasProposerForPostConsensus is a proposer runner whose Gloas duty at the value's slot has decided
// on it, ready to process post-consensus packets.
func newGloasProposerForPostConsensus(t *testing.T, beacon *proposerTestBeacon, dg *stubDoppelganger, proposal *gloas.GloasProposalData) (*ProposerRunner, *spectestingutils.TestKeySet) {
	t.Helper()
	slot := proposal.Block.Slot
	runner, keySet, _ := newProposerRunnerForTest(t, beacon, dg, 0, gloasTestConfig(slot))
	setupRunnerForPostConsensus(t, runner, keySet, gloasProposerDuty(slot), gloasConsensusData(t, proposal), 1)
	return runner, keySet
}

// At a Gloas self-build slot the packet carries the block root and the §6 envelope root. When both reach
// quorum, every operator submits the block (it is bid-only, so all hold it and the BN dedupes), and the
// builder operator — whose produced envelope is the one the decided value commits to — publishes the
// reveal with its blobs and KZG proofs. The duty is finished, with no envelope left to wait for.
func TestProposerRunnerGloasPostConsensusSubmitsBlockAndPublishesEnvelope(t *testing.T) {
	t.Parallel()

	ctx, logger := context.Background(), zap.NewNop()
	proposal, produced := gloasSelfBuildProposal(t, 8)
	beacon := newProposerTestBeacon(nil)
	dg := &stubDoppelganger{canSign: true}
	runner, keySet := newGloasProposerForPostConsensus(t, beacon, dg, proposal)
	runner.gloasDuty.producedEnvelope = produced // the builder operator

	for opID := spectypes.OperatorID(1); opID <= keySet.Threshold; opID++ {
		require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, opID, proposal, true)))
	}

	require.Len(t, beacon.submittedGloasBlocks, 1)
	requireSameRoot(t, proposal.Block, beacon.submittedGloasBlocks[0].Message)
	require.NotEqual(t, phase0.BLSSignature{}, beacon.submittedGloasBlocks[0].Signature)
	require.Len(t, beacon.submittedEnvelopes, 1)
	published := beacon.submittedEnvelopes[0]
	require.Equal(t, produced.Envelope, published.SignedExecutionPayloadEnvelope.Message)
	require.NotEqual(t, phase0.BLSSignature{}, published.SignedExecutionPayloadEnvelope.Signature)
	require.NotEqual(t, beacon.submittedGloasBlocks[0].Signature, published.SignedExecutionPayloadEnvelope.Signature)
	require.Equal(t, produced.KZGProofs, published.KZGProofs)
	require.Equal(t, produced.Blobs, published.Blobs)
	require.Equal(t, []phase0.ValidatorIndex{runner.GetShare().ValidatorIndex}, dg.reportQuorum)
	require.True(t, runner.State.Succeeded)
	requireNotAwaitingPostConsensus(t, runner)
	require.Nil(t, runner.gloasDuty.producedEnvelope, "the reveal data is released once published")
}

// An operator whose own produce is not the decided block reconstructs the envelope signature like everyone
// else but holds no payload behind it, so it publishes nothing.
func TestProposerRunnerGloasPostConsensusNonBuilderDoesNotPublish(t *testing.T) {
	t.Parallel()

	ctx, logger := context.Background(), zap.NewNop()
	proposal, _ := gloasSelfBuildProposal(t, 8)
	beacon := newProposerTestBeacon(nil)
	runner, keySet := newGloasProposerForPostConsensus(t, beacon, &stubDoppelganger{canSign: true}, proposal)
	// This operator produced another block: its envelope blinds to a different root.
	other, _ := gloasSelfBuildProposal(t, 8)
	other.Block.ProposerIndex = 99
	runner.gloasDuty.producedEnvelope = gloasTestEnvelope(t, other.Block)

	for opID := spectypes.OperatorID(1); opID <= keySet.Threshold; opID++ {
		require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, opID, proposal, true)))
	}

	require.Len(t, beacon.submittedGloasBlocks, 1)
	require.Empty(t, beacon.submittedEnvelopes)
	require.True(t, runner.State.Succeeded)
	requireNotAwaitingPostConsensus(t, runner)
	require.Nil(t, runner.gloasDuty.producedEnvelope, "a non-builder has nothing to publish, so it releases the reveal data")
}

// The envelope root is optional per packet and reconstructs independently: when the block reaches quorum
// first (a peer signed the block alone), the duty finishes but keeps accepting post-consensus packets until
// the envelope reconstructs, so the reveal is not lost (SIP #94 §4). The builder operator's reveal watch
// stays quiet: the window is still open while the envelope is a share short, and the reveal stops the watch
// before the window closes.
func TestProposerRunnerGloasPostConsensusLateEnvelope(t *testing.T) {
	t.Parallel()

	const slot = phase0.Slot(8)
	ctx := context.Background()
	logger, unrevealed := revealMissLogger()
	windowEnd := time.Now().Add(2 * time.Second) // so the test outlasts the window
	proposal, produced := gloasSelfBuildProposal(t, slot)
	beacon := newProposerTestBeacon(nil)
	runner, keySet, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: true}, 0, gloasRevealWindowConfig(slot, windowEnd))
	setupRunnerForPostConsensus(t, runner, keySet, gloasProposerDuty(slot), gloasConsensusData(t, proposal), 1)
	runner.gloasDuty.producedEnvelope = produced

	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 1, proposal, true)))
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 2, proposal, true)))
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 3, proposal, false))) // block alone

	// Block quorum: submitted and finished, envelope still one short — the duty keeps that slot's
	// post-consensus packets flowing from the queue.
	require.Len(t, beacon.submittedGloasBlocks, 1)
	require.Empty(t, beacon.submittedEnvelopes)
	require.True(t, runner.State.Succeeded)
	require.False(t, runner.HasRunningDuty())
	awaitingSlot, awaiting := runner.AwaitingPostConsensus()
	require.True(t, awaiting)
	require.Equal(t, slot, awaitingSlot)
	require.NotNil(t, runner.gloasDuty.producedEnvelope, "the reveal data is kept while its quorum is pending")
	require.NotNil(t, runner.gloasDuty.revealWatch, "the builder operator watches for the reveal")
	require.Never(t, unrevealed, 50*time.Millisecond, 5*time.Millisecond, "the window is still open")

	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 4, proposal, true)))

	require.Len(t, beacon.submittedGloasBlocks, 1, "the block quorum fires once")
	require.Len(t, beacon.submittedEnvelopes, 1)
	require.Equal(t, produced.Envelope, beacon.submittedEnvelopes[0].SignedExecutionPayloadEnvelope.Message)
	requireNotAwaitingPostConsensus(t, runner)
	require.Nil(t, runner.gloasDuty.producedEnvelope)
	require.Never(t, unrevealed, time.Until(windowEnd)+200*time.Millisecond, 10*time.Millisecond,
		"the reveal stopped the watch before the window closed")
}

// An envelope signature that reaches quorum but fails to reconstruct for good loses the reveal, so the builder
// operator's reveal watch counts the miss when the window closes.
func TestProposerRunnerGloasPostConsensusLostRevealIsMissed(t *testing.T) {
	t.Parallel()

	const slot = phase0.Slot(8)
	ctx := context.Background()
	logger, unrevealed := revealMissLogger()
	windowEnd := time.Now().Add(2 * time.Second) // so the test outlasts the window
	proposal, produced := gloasSelfBuildProposal(t, slot)
	beacon := newProposerTestBeacon(nil)
	runner, keySet, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: true}, 0, gloasRevealWindowConfig(slot, windowEnd))
	setupRunnerForPostConsensus(t, runner, keySet, gloasProposerDuty(slot), gloasConsensusData(t, proposal), 1)
	runner.gloasDuty.producedEnvelope = produced

	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 1, proposal, true)))
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 2, proposal, true)))
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 3, proposal, false))) // block alone
	require.Len(t, beacon.submittedGloasBlocks, 1)

	// The envelope shares still verify one by one but no longer combine to the validator's key, so its
	// reconstruct fails with no bad share to drop.
	share := runner.GetShare()
	runner.Share[share.ValidatorIndex] = withUnrelatedValidatorKey(share)
	err := runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 4, proposal, true))
	require.ErrorContains(t, err, "invalid signatures")
	require.False(t, isRecoverableReconstructError(err))

	require.Empty(t, beacon.submittedEnvelopes)
	require.True(t, runner.gloasDuty.envelopeHandled, "the reveal is over")
	require.Nil(t, runner.gloasDuty.producedEnvelope)
	require.False(t, unrevealed(), "the window is still open")
	require.Eventually(t, unrevealed, time.Until(windowEnd)+time.Second, 10*time.Millisecond,
		"the watch counts the lost reveal when the window closes")
}

// gloasRevealWindowConfig schedules Gloas from genesis and sets the clock so that slot's reveal window, which
// closes as the next slot starts, closes at windowEnd, less than a slot from now.
func gloasRevealWindowConfig(slot phase0.Slot, windowEnd time.Time) *networkconfig.Network {
	cfg := networkconfig.TestNetworkWithGloas(0)
	cfg.GenesisTime = windowEnd.Add(-time.Duration(slot+1) * cfg.SlotDuration)
	return cfg
}

// revealMissLogger is a logger whose reveal-miss warnings unrevealed reports.
func revealMissLogger() (logger *zap.Logger, unrevealed func() bool) {
	core, logs := observer.New(zapcore.WarnLevel)
	return zap.New(core), func() bool { return logs.FilterMessageSnippet("self-built payload not revealed").Len() > 0 }
}

// A bad block share next to a good envelope share makes the block's reconstruction fail in a packet where the
// envelope's succeeds. The reveal must not go out first, since a beacon node ignores an envelope whose block
// it hasn't seen (SIP #94 §6). It waits, and follows the block as soon as an honest share brings the block
// back to quorum.
func TestProposerRunnerGloasPostConsensusEnvelopeWaitsForBlock(t *testing.T) {
	t.Parallel()

	ctx, logger := context.Background(), zap.NewNop()
	proposal, produced := gloasSelfBuildProposal(t, 8)
	beacon := newProposerTestBeacon(nil)
	runner, keySet := newGloasProposerForPostConsensus(t, beacon, &stubDoppelganger{canSign: true}, proposal)
	runner.gloasDuty.producedEnvelope = produced // the builder operator

	concluded := observeDutyConclusion(runner.BaseRunner)

	// Operator 1's block share carries operator 2's signature, so it fails verification; its envelope share is valid.
	bad := gloasPostConsensusMsg(t, keySet, 1, proposal, true)
	bad.Messages[0].PartialSignature = gloasPartialSig(t, keySet, 2, proposal.Block, spectypes.DomainProposer).PartialSignature

	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, bad))
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 2, proposal, true)))
	require.ErrorContains(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 3, proposal, true)),
		"invalid signatures", "the block's reconstruction fails on operator 1's share")
	require.Empty(t, beacon.submitOrder, "neither the block nor, ahead of it, the envelope")
	require.NotNil(t, runner.gloasDuty.producedEnvelope, "the reveal data is kept for the envelope that is still to come")
	require.Empty(t, concluded, "the failed reconstruct is recoverable, so the duty is not concluded failed")

	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 4, proposal, true)))
	require.Equal(t, []string{"block", "envelope"}, beacon.submitOrder)
	requireConcluded(t, concluded, dutyOutcomeSucceeded)
	require.Equal(t, produced.Envelope, beacon.submittedEnvelopes[0].SignedExecutionPayloadEnvelope.Message)
	require.True(t, runner.State.Succeeded)
	requireNotAwaitingPostConsensus(t, runner)
	require.Nil(t, runner.gloasDuty.producedEnvelope)
}

// A failed block submit does not end the reveal: other operators submit the block too, so the builder
// operator keeps its reveal data for the envelope quorum, and publishes on it.
func TestProposerRunnerGloasPostConsensusBlockSubmitFailureKeepsReveal(t *testing.T) {
	t.Parallel()

	ctx, logger := context.Background(), zap.NewNop()
	proposal, produced := gloasSelfBuildProposal(t, 8)
	beacon := newProposerTestBeacon(nil)
	beacon.submitErr = errors.New("beacon node down")
	runner, keySet := newGloasProposerForPostConsensus(t, beacon, &stubDoppelganger{canSign: true}, proposal)
	runner.gloasDuty.producedEnvelope = produced

	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 1, proposal, true)))
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 2, proposal, true)))
	err := runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 3, proposal, false)) // block alone
	require.ErrorContains(t, err, "could not submit gloas beacon block")
	require.False(t, runner.State.Succeeded)
	require.NotNil(t, runner.gloasDuty.producedEnvelope, "the envelope quorum can still publish")

	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 4, proposal, true)))

	require.Len(t, beacon.submittedEnvelopes, 1)
	require.Equal(t, produced.Envelope, beacon.submittedEnvelopes[0].SignedExecutionPayloadEnvelope.Message)
	require.Nil(t, runner.gloasDuty.producedEnvelope)
}

// The envelope root can hold more shares than its quorum by the time the reveal runs. A bad one among them fails
// the reconstruct and is dropped; the root stays at quorum, so no later share would cross it again, and the
// reconstruct is retried on the remaining shares right away.
func TestProposerRunnerGloasPostConsensusEnvelopeRetriesOnRemainingShares(t *testing.T) {
	t.Parallel()

	ctx, logger := context.Background(), zap.NewNop()
	proposal, produced := gloasSelfBuildProposal(t, 8)
	beacon := newProposerTestBeacon(nil)
	runner, keySet := newGloasProposerForPostConsensus(t, beacon, &stubDoppelganger{canSign: true}, proposal)
	runner.gloasDuty.producedEnvelope = produced // the builder operator
	envelope, err := proposal.DeriveBlindedEnvelope()
	require.NoError(t, err)

	// Both of operator 1's shares carry operator 2's signatures, so neither verifies.
	bad := gloasPostConsensusMsg(t, keySet, 1, proposal, true)
	bad.Messages[0].PartialSignature = gloasPartialSig(t, keySet, 2, proposal.Block, spectypes.DomainProposer).PartialSignature
	bad.Messages[1].PartialSignature = gloasPartialSig(t, keySet, 2, envelope, phase0.DomainType(spectypes.DomainBeaconBuilder)).PartialSignature

	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, bad))
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 2, proposal, true)))
	require.ErrorContains(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 3, proposal, true)), "invalid signatures")

	// Operator 4 brings the block back to quorum, and the reveal then runs on four envelope shares, one bad.
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 4, proposal, true)))
	require.Equal(t, []string{"block", "envelope"}, beacon.submitOrder)
}

// Before Gloas too, a bad share in the block's quorum doesn't fail the duty: the fallback drops it, an honest
// share brings the block back to quorum, and the duty concludes succeeded.
func TestProposerRunnerProcessPostConsensusRecoversFromBadShare(t *testing.T) {
	t.Parallel()

	ctx, logger := context.Background(), zap.NewNop()
	version := spec.DataVersionDeneb
	beacon := newProposerTestBeacon(nil)
	runner, keySet, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: true}, 0, nil)
	setupRunnerForPostConsensus(t, runner, keySet, ssvtestingutils.TestingProposerDutyV(version),
		ssvtestingutils.TestProposerBlindedBlockConsensusDataV(version), 1)
	concluded := observeDutyConclusion(runner.BaseRunner)

	bad := ssvtestingutils.PostConsensusProposerMsgV(keySet.Shares[1], 1, version)
	bad.Messages[0].PartialSignature = ssvtestingutils.PostConsensusProposerMsgV(keySet.Shares[2], 2, version).Messages[0].PartialSignature
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, bad))
	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, ssvtestingutils.PostConsensusProposerMsgV(keySet.Shares[2], 2, version)))
	err := runner.ProcessPostConsensus(ctx, logger, ssvtestingutils.PostConsensusProposerMsgV(keySet.Shares[3], 3, version))
	require.ErrorContains(t, err, "invalid signatures")
	require.Empty(t, concluded, "the failed reconstruct is recoverable, so the duty is not concluded failed")

	require.NoError(t, runner.ProcessPostConsensus(ctx, logger, ssvtestingutils.PostConsensusProposerMsgV(keySet.Shares[4], 4, version)))
	require.Len(t, beacon.submittedBlocks, 1)
	requireConcluded(t, concluded, dutyOutcomeSucceeded)
}

// requireNotAwaitingPostConsensus checks the runner expects no further post-consensus packets.
func requireNotAwaitingPostConsensus(t *testing.T, runner *ProposerRunner) {
	t.Helper()
	require.False(t, runner.awaitingEnvelope())
	_, awaiting := runner.AwaitingPostConsensus()
	require.False(t, awaiting)
}

// The awaiting-envelope window closes with the duty's slot: a reveal after it is useless, so the finished
// duty goes back to rejecting post-consensus packets.
func TestProposerRunnerGloasAwaitingEnvelopeClosesWithSlot(t *testing.T) {
	t.Parallel()

	ctx, logger := context.Background(), zap.NewNop()
	proposal, produced := gloasSelfBuildProposal(t, 8)
	runner, keySet := newGloasProposerForPostConsensus(t, newProposerTestBeacon(nil), &stubDoppelganger{canSign: true}, proposal)
	runner.gloasDuty.producedEnvelope = produced

	for opID := spectypes.OperatorID(1); opID <= keySet.Threshold; opID++ {
		require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, opID, proposal, false)))
	}
	require.True(t, runner.State.Succeeded)
	require.True(t, runner.awaitingEnvelope())

	// The clock moves into the next slot.
	runner.NetworkConfig.GenesisTime = runner.NetworkConfig.GenesisTime.Add(-runner.NetworkConfig.SlotDuration)
	requireNotAwaitingPostConsensus(t, runner)

	err := runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, 4, proposal, true))
	require.ErrorContains(t, err, ErrRunningDutySucceeded.Error())
}

// An external bid expects the block root alone: no envelope is awaited once the block is submitted, and a
// packet carrying a second entry is rejected.
func TestProposerRunnerGloasPostConsensusExternalBuild(t *testing.T) {
	t.Parallel()

	ctx, logger := context.Background(), zap.NewNop()
	proposal := gloasExternalBuildProposal(8)
	beacon := newProposerTestBeacon(nil)
	runner, keySet := newGloasProposerForPostConsensus(t, beacon, &stubDoppelganger{canSign: true}, proposal)

	twoEntries := gloasPostConsensusMsg(t, keySet, 1, proposal, false)
	twoEntries.Messages = append(twoEntries.Messages, gloasPartialSig(t, keySet, 1, spectypes.SSZ32Bytes{0xee}, phase0.DomainType(spectypes.DomainBeaconBuilder)))
	require.ErrorContains(t, runner.ProcessPostConsensus(ctx, logger, twoEntries), "wrong expected roots count")

	for opID := spectypes.OperatorID(1); opID <= keySet.Threshold; opID++ {
		require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, opID, proposal, false)))
	}

	require.Len(t, beacon.submittedGloasBlocks, 1)
	require.Empty(t, beacon.submittedEnvelopes)
	require.True(t, runner.State.Succeeded)
	requireNotAwaitingPostConsensus(t, runner)
}

// A self-build packet must carry the block root, may carry the envelope root, and nothing else (SIP #94 §4/§7).
func TestProposerRunnerGloasPostConsensusRejectsMalformedPackets(t *testing.T) {
	t.Parallel()

	ctx, logger := context.Background(), zap.NewNop()
	proposal, _ := gloasSelfBuildProposal(t, 8)
	runner, keySet := newGloasProposerForPostConsensus(t, newProposerTestBeacon(nil), &stubDoppelganger{canSign: true}, proposal)
	envelope, err := proposal.DeriveBlindedEnvelope()
	require.NoError(t, err)
	builderDomain := phase0.DomainType(spectypes.DomainBeaconBuilder)

	envelopeOnly := &spectypes.PartialSignatureMessages{
		Type:     spectypes.PostConsensusPartialSig,
		Slot:     8,
		Messages: []*spectypes.PartialSignatureMessage{gloasPartialSig(t, keySet, 1, envelope, builderDomain)},
	}
	require.ErrorContains(t, runner.ProcessPostConsensus(ctx, logger, envelopeOnly), "missing required signing root")

	threeEntries := gloasPostConsensusMsg(t, keySet, 1, proposal, true)
	threeEntries.Messages = append(threeEntries.Messages, gloasPartialSig(t, keySet, 1, spectypes.SSZ32Bytes{0xee}, builderDomain))
	require.ErrorContains(t, runner.ProcessPostConsensus(ctx, logger, threeEntries), "wrong expected roots count")

	unexpectedRoot := gloasPostConsensusMsg(t, keySet, 1, proposal, false)
	unexpectedRoot.Messages = append(unexpectedRoot.Messages, gloasPartialSig(t, keySet, 1, spectypes.SSZ32Bytes{0xee}, builderDomain))
	require.ErrorContains(t, runner.ProcessPostConsensus(ctx, logger, unexpectedRoot), "unexpected signing root")

	// Two entries for the block root fit the self-build packet's two-entry bound, but each expected root is
	// matched at most once.
	blockTwice := gloasPostConsensusMsg(t, keySet, 1, proposal, false)
	blockTwice.Messages = append(blockTwice.Messages, gloasPartialSig(t, keySet, 1, proposal.Block, spectypes.DomainProposer))
	require.ErrorContains(t, runner.ProcessPostConsensus(ctx, logger, blockTwice), "duplicate expected signing root")
}

// On a Gloas self-build decision the proposer signs the block root under DomainProposer and the derived §6
// envelope root under DomainBeaconBuilder, in one post-consensus packet (SIP #94 §4/§6).
func TestProposerRunnerProcessConsensusGloasSignsBlockAndEnvelope(t *testing.T) {
	t.Parallel()

	const slot = phase0.Slot(8)
	ctx, logger := context.Background(), zap.NewNop()
	runner, keySet, network := newProposerRunnerForTest(t, newProposerTestBeacon(nil), &stubDoppelganger{canSign: true}, 0, gloasTestConfig(slot))
	require.NoError(t, runner.StartNewDuty(ctx, logger, gloasProposerDuty(slot), keySet.Threshold))

	proposal, _ := gloasSelfBuildProposal(t, slot)
	consensusData := gloasConsensusData(t, proposal)
	require.NoError(t, decideProposerDuty(t, runner, keySet, slot, consensusData))

	var packet *spectypes.PartialSignatureMessages
	for _, msg := range network.BroadcastedMsgs {
		if msg.SSVMessage == nil || msg.SSVMessage.MsgType != spectypes.SSVPartialSignatureMsgType {
			continue
		}
		decoded := &spectypes.PartialSignatureMessages{}
		require.NoError(t, decoded.Decode(msg.SSVMessage.Data))
		if decoded.Type == spectypes.PostConsensusPartialSig {
			packet = decoded
		}
	}
	require.NotNil(t, packet)
	require.Len(t, packet.Messages, 2)
	blockRoot, envelopeRoot, err := runner.gloasPostConsensusSigningRoots(ctx, proposal)
	require.NoError(t, err)
	require.Equal(t, blockRoot, packet.Messages[0].SigningRoot)
	require.Equal(t, envelopeRoot, packet.Messages[1].SigningRoot)
	require.NotEqual(t, blockRoot, envelopeRoot)
}

// The builder operator's reveal watch warns when the reveal window closes, unless the envelope signature
// reconstructed and stopped it first, or the node is shutting down.
func TestProposerRunnerWatchEnvelopeReveal(t *testing.T) {
	t.Parallel()

	const slot = phase0.Slot(8)
	watch := func(t *testing.T, ctx context.Context) (*ProposerRunner, func() bool) {
		t.Helper()
		runner, _, _ := newProposerRunnerForTest(t, newProposerTestBeacon(nil), &stubDoppelganger{canSign: true}, 0, gloasTestConfig(slot))
		logger, unrevealed := revealMissLogger()
		runner.watchEnvelopeReveal(ctx, logger, slot, time.Now().Add(10*time.Millisecond))
		return runner, unrevealed
	}

	t.Run("window closes", func(t *testing.T) {
		t.Parallel()
		_, unrevealed := watch(t, t.Context())
		require.Eventually(t, unrevealed, time.Second, 5*time.Millisecond)
	})

	t.Run("stopped", func(t *testing.T) {
		t.Parallel()
		runner, unrevealed := watch(t, t.Context())
		runner.stopRevealWatch()
		require.Never(t, unrevealed, 100*time.Millisecond, 5*time.Millisecond)
	})

	t.Run("shutting down", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(t.Context())
		_, unrevealed := watch(t, ctx)
		cancel()
		require.Never(t, unrevealed, 100*time.Millisecond, 5*time.Millisecond)
	})
}

// An operator whose signer can't sign the §6 envelope still broadcasts its block partial: the envelope entry is
// optional, so its failure must not cost the block's (SIP #94 §4/§6). Once the block partial is out, the failure
// is returned with ssv-spec's ProposerEnvelopeSignFailedErrorCode. The remote signer's refusal is expected, so it
// is logged at debug, any other failure at warn.
func TestProposerRunnerProcessConsensusGloasEnvelopeSigningFailureKeepsBlockPartial(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		err   error
		level zapcore.Level
	}{
		{name: "remote signer refusal", err: ekm.ErrEnvelopeSigningUnsupported, level: zapcore.DebugLevel},
		{name: "other failure", err: errors.New("signing failed"), level: zapcore.WarnLevel},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			const slot = phase0.Slot(8)
			ctx := context.Background()
			runner, keySet, network := newProposerRunnerForTest(t, newProposerTestBeacon(nil), &stubDoppelganger{canSign: true}, 0, gloasTestConfig(slot))
			runner.signer = failingDomainSigner{BeaconSigner: runner.signer, domain: phase0.DomainType(spectypes.DomainBeaconBuilder), err: tt.err}
			require.NoError(t, runner.StartNewDuty(ctx, zap.NewNop(), gloasProposerDuty(slot), keySet.Threshold))

			core, logs := observer.New(zapcore.DebugLevel)
			proposal, _ := gloasSelfBuildProposal(t, slot)
			err := decideProposerDutyLogging(t, zap.New(core), runner, keySet, slot, gloasConsensusData(t, proposal))
			requireSpecCode(t, err, spectypes.ProposerEnvelopeSignFailedErrorCode)
			require.ErrorIs(t, err, tt.err)

			var packets []*spectypes.PartialSignatureMessages
			for _, msg := range network.BroadcastedMsgs {
				if msg.SSVMessage == nil || msg.SSVMessage.MsgType != spectypes.SSVPartialSignatureMsgType {
					continue
				}
				decoded := &spectypes.PartialSignatureMessages{}
				require.NoError(t, decoded.Decode(msg.SSVMessage.Data))
				if decoded.Type == spectypes.PostConsensusPartialSig {
					packets = append(packets, decoded)
				}
			}
			require.Len(t, packets, 1)
			require.Len(t, packets[0].Messages, 1, "the block partial alone")
			blockRoot, _, err := runner.gloasPostConsensusSigningRoots(ctx, proposal)
			require.NoError(t, err)
			require.Equal(t, blockRoot, packets[0].Messages[0].SigningRoot)

			logged := logs.FilterMessageSnippet("sending the block partial alone").All()
			require.Len(t, logged, 1)
			require.Equal(t, tt.level, logged[0].Level)
		})
	}
}

// Post-consensus partials are validated against the running duty's slot, not the decided value's own
// Duty.Slot (SIP #94 §4): should a value for another slot be decided, its partials are rejected, so no quorum
// forms on it.
func TestProposerRunnerPostConsensusValidatesRunningSlot(t *testing.T) {
	t.Parallel()

	const slot = phase0.Slot(8)
	proposal, _ := gloasSelfBuildProposal(t, slot-1) // decided, but for the previous slot
	runner, keySet, _ := newProposerRunnerForTest(t, newProposerTestBeacon(nil), &stubDoppelganger{canSign: true}, 0, gloasTestConfig(slot))
	setupRunnerForPostConsensus(t, runner, keySet, gloasProposerDuty(slot), gloasConsensusData(t, proposal), 1)

	err := runner.ProcessPostConsensus(context.Background(), zap.NewNop(), gloasPostConsensusMsg(t, keySet, 1, proposal, true))
	require.ErrorContains(t, err, "invalid partial sig slot: 7, expected slot: 8")
}

// A value decided for another slot anyway (more than f Byzantine operators, or an injected decided message) is
// refused before anything is signed: the runner re-runs its value check on the decided value, and that check's
// running-slot bind (SIP #94 §4) is its only guard on the value's slot, as in ssv-spec.
func TestProposerRunnerProcessConsensusRejectsDecidedValueForAnotherSlot(t *testing.T) {
	t.Parallel()

	const slot = phase0.Slot(8)
	ctx, logger := context.Background(), zap.NewNop()
	runner, keySet, network := newProposerRunnerForTest(t, newProposerTestBeacon(nil), &stubDoppelganger{canSign: true}, 0, gloasTestConfig(slot))
	setControllerValCheck(runner, fixedFeeRecipientProvider{addr: spectestingutils.TestingFeeRecipient})
	require.NoError(t, runner.StartNewDuty(ctx, logger, gloasProposerDuty(slot), keySet.Threshold))
	concluded := observeDutyConclusion(runner.BaseRunner)

	proposal, _ := gloasSelfBuildProposal(t, slot+1) // a valid Gloas value, but for the next slot
	err := decideProposerDuty(t, runner, keySet, slot, gloasConsensusData(t, proposal))
	var specErr *spectypes.Error
	require.ErrorAs(t, err, &specErr)
	require.Equal(t, spectypes.ProposerDutySlotMismatchErrorCode, specErr.Code)
	require.Zero(t, countPartialSignatureBroadcastsByType(t, network, spectypes.PostConsensusPartialSig), "nothing signed")
	requireConcluded(t, concluded, dutyOutcomeFailed)
}

// rejectingValueChecker rejects every value.
type rejectingValueChecker struct{}

func (rejectingValueChecker) CheckValue([]byte) error { return errors.New("value rejected") }

// A decided value the runner can't take up — its own value check rejects it — concludes the duty failed: the
// instance never decides again. No post-consensus quorum can follow either, so the reveal data is released.
func TestProposerRunnerProcessConsensusRejectedDecidedValueFailsDuty(t *testing.T) {
	t.Parallel()

	const slot = phase0.Slot(8)
	ctx, logger := context.Background(), zap.NewNop()
	runner, keySet, _ := newProposerRunnerForTest(t, newProposerTestBeacon(nil), &stubDoppelganger{canSign: true}, 0, gloasTestConfig(slot))
	require.NoError(t, runner.StartNewDuty(ctx, logger, gloasProposerDuty(slot), keySet.Threshold))
	concluded := observeDutyConclusion(runner.BaseRunner)

	proposal, produced := gloasSelfBuildProposal(t, slot)
	runner.gloasDuty.producedEnvelope = produced // the builder operator
	consensusData := gloasConsensusData(t, proposal)
	runner.ValCheck = rejectingValueChecker{} // the instance takes the proposal; the decided value's check fails
	require.ErrorContains(t, decideProposerDuty(t, runner, keySet, slot, consensusData), "decided ValidatorConsensusData invalid")
	requireConcluded(t, concluded, dutyOutcomeFailed)
	require.Nil(t, runner.gloasDuty.producedEnvelope)
}

// A consensus message that lands after the instance decided is skipped, and leaves the builder operator's reveal
// data alone: the post-consensus quorum still submits the block and publishes the reveal. The skip also comes
// back decided with an error, and was once taken for a decided value the runner can't take up: that released the
// data under a cached builder match, and the publish dereferenced nil.
func TestProposerRunnerGloasLateConsensusMessageKeepsReveal(t *testing.T) {
	t.Parallel()

	const slot = phase0.Slot(8)
	ctx, logger := context.Background(), zap.NewNop()
	beacon := newProposerTestBeacon(nil)
	runner, keySet, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: true}, 0, gloasTestConfig(slot))
	require.NoError(t, runner.StartNewDuty(ctx, logger, gloasProposerDuty(slot), keySet.Threshold))

	proposal, produced := gloasSelfBuildProposal(t, slot)
	runner.gloasDuty.producedEnvelope = produced // the builder operator
	consensusData := gloasConsensusData(t, proposal)
	require.NoError(t, decideProposerDuty(t, runner, keySet, slot, consensusData))

	// The instance decided on the first Threshold commits; the last operator's commit comes in after.
	encoded, err := consensusData.Encode()
	require.NoError(t, err)
	root, err := specqbft.HashDataRoot(encoded)
	require.NoError(t, err)
	lateOperator := spectypes.OperatorID(len(keySet.OperatorKeys))
	late := spectestingutils.SignQBFTMsg(keySet.OperatorKeys[lateOperator], lateOperator, &specqbft.Message{
		MsgType:    specqbft.CommitMsgType,
		Height:     specqbft.Height(slot),
		Round:      specqbft.FirstRound,
		Identifier: runner.QBFTController.GetIdentifier(),
		Root:       root,
	})
	var specErr *spectypes.Error
	require.ErrorAs(t, runner.ProcessConsensus(ctx, logger, late), &specErr)
	require.Equal(t, spectypes.SkipConsensusMessageAsConsensusHasFinishedErrorCode, specErr.Code)
	require.Same(t, produced, runner.gloasDuty.producedEnvelope)

	for opID := spectypes.OperatorID(1); opID <= keySet.Threshold; opID++ {
		require.NoError(t, runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, opID, proposal, true)))
	}
	require.Len(t, beacon.submittedGloasBlocks, 1)
	require.Len(t, beacon.submittedEnvelopes, 1)
}

// RunningDutySlot is the slot of the last started duty, finished or not, and 0 before the first duty or on a
// nil runner.
func TestProposerRunnerRunningDutySlot(t *testing.T) {
	t.Parallel()

	var nilRunner *ProposerRunner
	require.Zero(t, nilRunner.RunningDutySlot())

	const slot = phase0.Slot(8)
	runner, keySet, _ := newProposerRunnerForTest(t, newProposerTestBeacon(nil), &stubDoppelganger{canSign: true}, 0, gloasTestConfig(slot))
	require.Zero(t, runner.RunningDutySlot())

	require.NoError(t, runner.StartNewDuty(context.Background(), zap.NewNop(), gloasProposerDuty(slot), keySet.Threshold))
	require.Equal(t, slot, runner.RunningDutySlot())

	runner.State.Succeeded = true
	require.Equal(t, slot, runner.RunningDutySlot(), "a finished duty keeps its slot")
}

// A quorum whose roots cannot be resolved is lost, since a quorum fires once, and every packet carries the block
// root, so the block's quorum is lost with it: the duty fails, and the builder operator releases its reveal
// data, as the reveal waits for a block submit that can no longer happen.
func TestProposerRunnerGloasPostConsensusLostQuorum(t *testing.T) {
	t.Parallel()

	ctx, logger := context.Background(), zap.NewNop()
	proposal, produced := gloasSelfBuildProposal(t, 8)
	undecodable := gloasConsensusData(t, proposal)
	undecodable.DataSSZ = []byte{0xff}

	runner, _ := newGloasProposerForPostConsensus(t, newProposerTestBeacon(nil), &stubDoppelganger{canSign: true}, proposal)
	runner.gloasDuty.producedEnvelope = produced
	concluded := observeDutyConclusion(runner.BaseRunner)

	err := runner.processGloasPostConsensusQuorum(ctx, logger, trace.SpanFromContext(ctx), undecodable, nil)
	require.ErrorContains(t, err, "could not decode decided gloas proposal data")
	requireConcluded(t, concluded, dutyOutcomeFailed)
	require.Nil(t, runner.gloasDuty.producedEnvelope)
}

// A block signature that fails to reconstruct with no bad share to drop is terminal: the block's quorum won't
// fire again, so the block is never submitted and the reveal, which waits for that submit, can't follow. The
// duty fails and the builder operator releases its reveal data.
func TestProposerRunnerGloasPostConsensusTerminalBlockReconstruct(t *testing.T) {
	t.Parallel()

	ctx, logger := context.Background(), zap.NewNop()
	proposal, produced := gloasSelfBuildProposal(t, 8)
	beacon := newProposerTestBeacon(nil)
	runner, keySet := newGloasProposerForPostConsensus(t, beacon, &stubDoppelganger{canSign: true}, proposal)
	runner.gloasDuty.producedEnvelope = produced // the builder operator
	share := runner.GetShare()
	runner.Share[share.ValidatorIndex] = withUnrelatedValidatorKey(share)
	concluded := observeDutyConclusion(runner.BaseRunner)

	var err error
	for opID := spectypes.OperatorID(1); opID <= keySet.Threshold; opID++ {
		if msgErr := runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, opID, proposal, true)); msgErr != nil {
			err = msgErr
		}
	}
	require.ErrorContains(t, err, "invalid signatures")
	require.False(t, isRecoverableReconstructError(err))
	requireConcluded(t, concluded, dutyOutcomeFailed)
	require.Empty(t, beacon.submittedGloasBlocks)
	require.Nil(t, runner.gloasDuty.producedEnvelope)
}

// Reveal data released while the cached match still makes this operator the builder is a bug elsewhere; the
// publish fails with an error rather than dereferencing nil, which would take the whole node down.
func TestProposerRunnerGloasPublishWithReleasedRevealDataFails(t *testing.T) {
	t.Parallel()

	ctx, logger := context.Background(), zap.NewNop()
	proposal, _ := gloasSelfBuildProposal(t, 8)
	beacon := newProposerTestBeacon(nil)
	runner, keySet := newGloasProposerForPostConsensus(t, beacon, &stubDoppelganger{canSign: true}, proposal)
	runner.gloasDuty.envelopeMatch = envelopeMatchBuilder // matched at the decision, and the data released since

	var err error
	for opID := spectypes.OperatorID(1); opID <= keySet.Threshold; opID++ {
		if msgErr := runner.ProcessPostConsensus(ctx, logger, gloasPostConsensusMsg(t, keySet, opID, proposal, true)); msgErr != nil {
			err = msgErr
		}
	}
	require.ErrorContains(t, err, "reveal data released")
	require.Len(t, beacon.submittedGloasBlocks, 1, "the block is still submitted")
	require.Empty(t, beacon.submittedEnvelopes)
}

// On a Gloas decision the reveal data stays only on the builder operator, whose produced envelope is the one
// the decided value commits to; every other operator releases its own produce's payload and blobs at once
// rather than holding them until its next proposal.
func TestProposerRunnerProcessConsensusGloasReleasesReveal(t *testing.T) {
	t.Parallel()

	const slot = phase0.Slot(8)
	ctx, logger := context.Background(), zap.NewNop()
	proposal, produced := gloasSelfBuildProposal(t, slot)
	other, _ := gloasSelfBuildProposal(t, slot)
	other.Block.ProposerIndex = 99

	tests := []struct {
		name     string
		produced *gloas.ProducedEnvelope
		kept     bool
	}{
		{name: "builder operator keeps the reveal data", produced: produced, kept: true},
		{name: "other operator releases its own produce", produced: gloasTestEnvelope(t, other.Block), kept: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			runner, keySet, _ := newProposerRunnerForTest(t, newProposerTestBeacon(nil), &stubDoppelganger{canSign: true}, 0, gloasTestConfig(slot))
			require.NoError(t, runner.StartNewDuty(ctx, logger, gloasProposerDuty(slot), keySet.Threshold))
			runner.gloasDuty.producedEnvelope = tt.produced

			require.NoError(t, decideProposerDuty(t, runner, keySet, slot, gloasConsensusData(t, proposal)))

			if tt.kept {
				require.Same(t, tt.produced, runner.gloasDuty.producedEnvelope)
				require.Equal(t, envelopeMatchBuilder, runner.gloasDuty.envelopeMatch)
			} else {
				require.Nil(t, runner.gloasDuty.producedEnvelope)
				require.Equal(t, envelopeMatchOther, runner.gloasDuty.envelopeMatch)
			}
		})
	}
}

// The expected post-consensus roots: the block under DomainProposer always; on a self-build value also the
// derived §6 envelope under DomainBeaconBuilder, optional; a single required root pre-Gloas.
func TestProposerRunnerExpectedPostConsensusRootsAndDomains(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	proposal, _ := gloasSelfBuildProposal(t, 8)
	runner, _ := newGloasProposerForPostConsensus(t, newProposerTestBeacon(nil), &stubDoppelganger{canSign: true}, proposal)

	roots, err := runner.expectedPostConsensusRootsAndDomains(ctx)
	require.NoError(t, err)
	require.Len(t, roots, 2)
	requireSameRoot(t, proposal.Block, roots[0].Root)
	require.Equal(t, phase0.DomainType(spectypes.DomainProposer), roots[0].Domain)
	require.False(t, roots[0].Optional)
	envelope, err := proposal.DeriveBlindedEnvelope()
	require.NoError(t, err)
	requireSameRoot(t, envelope, roots[1].Root)
	require.Equal(t, phase0.DomainType(spectypes.DomainBeaconBuilder), roots[1].Domain)
	require.True(t, roots[1].Optional)

	external := gloasExternalBuildProposal(8)
	runner, _ = newGloasProposerForPostConsensus(t, newProposerTestBeacon(nil), &stubDoppelganger{canSign: true}, external)
	roots, err = runner.expectedPostConsensusRootsAndDomains(ctx)
	require.NoError(t, err)
	require.Len(t, roots, 1)
	requireSameRoot(t, external.Block, roots[0].Root)
	require.Equal(t, phase0.DomainType(spectypes.DomainProposer), roots[0].Domain)
	require.False(t, roots[0].Optional)

	version := spec.DataVersionDeneb
	preGloas, keySet, _ := newProposerRunnerForTest(t, newProposerTestBeacon(ssvtestingutils.TestingBeaconBlockV(version)), &stubDoppelganger{canSign: true}, 0, nil)
	setupRunnerForPostConsensus(t, preGloas, keySet, ssvtestingutils.TestingProposerDutyV(version), ssvtestingutils.TestProposerBlindedBlockConsensusDataV(version), 1)
	roots, err = preGloas.expectedPostConsensusRootsAndDomains(ctx)
	require.NoError(t, err)
	require.Len(t, roots, 1)
	require.Equal(t, phase0.DomainType(spectypes.DomainProposer), roots[0].Domain)
	require.False(t, roots[0].Optional)
}

// gloasProposalInput wraps the produced block as the §4 value: on a self-build produce the payload_root is
// the envelope payload's root and the reveal data is kept for publishEnvelope; on an external bid the
// payload_root is zero and only the builder URL is kept (for decidedBuilderURL).
func TestProposerRunnerGloasProposalInput(t *testing.T) {
	t.Parallel()

	const slot = phase0.Slot(8)
	ctx, logger := context.Background(), zap.NewNop()

	t.Run("self-build", func(t *testing.T) {
		beacon := newProposerTestBeacon(nil)
		beacon.getGloasBlock = gloas.TestingBeaconBlock(slot)
		beacon.getGloasEnvelope = gloasTestEnvelope(t, beacon.getGloasBlock)
		runner, _, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: true}, 0, nil)

		input, err := runner.gloasProposalInput(ctx, logger, gloasProposerDuty(slot), []byte("randao"), nil)
		require.NoError(t, err)
		require.Equal(t, networkconfig.DataVersionGloas, input.Version)
		require.Equal(t, slot, beacon.lastGetSlot)
		require.Equal(t, []byte("graffiti"), beacon.lastGetGraffiti)
		require.Equal(t, []byte("randao"), beacon.lastGetRandao)

		decoded, err := gloas.DecodeGloasProposalData(input.DataSSZ)
		require.NoError(t, err)
		requireSameRoot(t, beacon.getGloasBlock, decoded.Block)
		payloadRoot, err := beacon.getGloasEnvelope.Envelope.Payload.HashTreeRoot()
		require.NoError(t, err)
		require.Equal(t, phase0.Root(payloadRoot), decoded.PayloadRoot)

		expectedRoot, err := beacon.getGloasBlock.HashTreeRoot()
		require.NoError(t, err)
		require.Equal(t, expectedRoot, runner.gloasDuty.producedRoot)
		require.Empty(t, runner.gloasDuty.builderURL)
		require.Same(t, beacon.getGloasEnvelope, runner.gloasDuty.producedEnvelope)
	})

	t.Run("external bid", func(t *testing.T) {
		beacon := newProposerTestBeacon(nil)
		beacon.getGloasBlock = gloasExternalBuildProposal(slot).Block
		beacon.getGloasBuilderURL = "https://b.example"
		runner, _, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: true}, 0, nil)

		input, err := runner.gloasProposalInput(ctx, logger, gloasProposerDuty(slot), []byte("randao"), nil)
		require.NoError(t, err)
		decoded, err := gloas.DecodeGloasProposalData(input.DataSSZ)
		require.NoError(t, err)
		require.Equal(t, phase0.Root{}, decoded.PayloadRoot)
		require.Equal(t, "https://b.example", runner.gloasDuty.builderURL)
		require.Nil(t, runner.gloasDuty.producedEnvelope)
	})

	// A beacon node answering an external bid with an envelope contradicts itself. The envelope is ignored, so
	// the value keeps a zero payload_root and can still be proposed (ssv-spec takes the envelope's root instead,
	// and its own value check then rejects the value).
	t.Run("external bid with a stray envelope", func(t *testing.T) {
		beacon := newProposerTestBeacon(nil)
		beacon.getGloasBlock = gloasExternalBuildProposal(slot).Block
		beacon.getGloasEnvelope = gloasTestEnvelope(t, beacon.getGloasBlock)
		runner, _, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: true}, 0, nil)

		input, err := runner.gloasProposalInput(ctx, logger, gloasProposerDuty(slot), []byte("randao"), nil)
		require.NoError(t, err)
		decoded, err := gloas.DecodeGloasProposalData(input.DataSSZ)
		require.NoError(t, err)
		require.Equal(t, phase0.Root{}, decoded.PayloadRoot)
		require.Nil(t, runner.gloasDuty.producedEnvelope)
	})

	// A self-build produce without its payload has no payload_root to decide on; the value check would
	// reject such a value, so the produce fails instead.
	t.Run("self-build without payload", func(t *testing.T) {
		beacon := newProposerTestBeacon(nil)
		beacon.getGloasBlock = gloas.TestingBeaconBlock(slot)
		runner, _, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: true}, 0, nil)

		_, err := runner.gloasProposalInput(ctx, logger, gloasProposerDuty(slot), []byte("randao"), nil)
		require.ErrorContains(t, err, "without its payload")
	})
}

// currentFeeRecipients answers GetFeeRecipient for the validators it holds.
type currentFeeRecipients map[spectypes.ValidatorPK]bellatrix.ExecutionAddress

func (r currentFeeRecipients) GetFeeRecipient(validatorPK spectypes.ValidatorPK) (bellatrix.ExecutionAddress, error) {
	addr, ok := r[validatorPK]
	if !ok {
		return bellatrix.ExecutionAddress{}, errors.New("validator not found")
	}
	return addr, nil
}

const (
	missingFeeRecipientLog    = "gloas self-build proposal missing fee recipient - fees will be burned"
	wrongFeeRecipientLog      = "gloas self-build proposal pays its fees to an address other than the validator's fee recipient"
	uncheckedFeeRecipientLog  = "could not check the fee recipient of a gloas self-build proposal"
	gotGloasBlockProposalLog  = "🧊 got gloas beacon block proposal"
	bidFallbackToSelfBuildLog = "gloas bid fails the fee recipient check, falling back to a self-build"
)

// An operator checks whom its self-built payload pays. The zero address is logged as an Error, whatever the owner set.
// Any other is logged as a Warn unless it is the validator's fee recipient, as of the slot's cutoff or now. The block
// is proposed either way. The bid's fee recipient doesn't count, so here it contradicts the payload's: zero, as
// Lighthouse sends it, when the payload pays the right address, and the right one when the payload doesn't.
func TestProposerRunnerGloasSelfBuildFeeRecipient(t *testing.T) {
	t.Parallel()

	const epoch = phase0.Epoch(3)
	cfg := cloneTestNetworkConfig()
	slot := cfg.FirstSlotAtEpoch(epoch) + 5
	zero, atCutoff, current, other := bellatrix.ExecutionAddress{}, bellatrix.ExecutionAddress{0xa1}, bellatrix.ExecutionAddress{0xb2}, bellatrix.ExecutionAddress{0xc3}
	cutoffAnswers := func(addr bellatrix.ExecutionAddress) ssv.CutoffFeeRecipientProvider {
		return &cutoffRecordingFeeRecipientProvider{byCutoff: map[uint64]bellatrix.ExecutionAddress{cfg.ProposerPreferencesFeeRecipientCutoff(epoch): addr}}
	}
	currentAnswers := func(addr bellatrix.ExecutionAddress) feeRecipientProvider {
		return currentFeeRecipients{spectypes.ValidatorPK(spectestingutils.TestingValidatorPubKey): addr}
	}
	tests := []struct {
		name         string
		feeRecipient bellatrix.ExecutionAddress // the payload's
		cutoff       ssv.CutoffFeeRecipientProvider
		current      feeRecipientProvider
		wantLog      string                       // the only one at Warn or above; empty: none
		wantExpected []bellatrix.ExecutionAddress // the addresses that log gives as the right ones
		wantLookup   string                       // the lookup error that log gives; empty: none
	}{
		{name: "pays the one as of the cutoff", feeRecipient: atCutoff, cutoff: cutoffAnswers(atCutoff), current: currentAnswers(current)},
		{name: "pays the current one", feeRecipient: current, cutoff: cutoffAnswers(atCutoff), current: currentAnswers(current)},
		{name: "pays another address", feeRecipient: other, cutoff: cutoffAnswers(atCutoff), current: currentAnswers(current),
			wantLog: atWarn(wrongFeeRecipientLog), wantExpected: []bellatrix.ExecutionAddress{atCutoff, current}},
		{name: "pays another address, the owner's didn't change", feeRecipient: other, cutoff: cutoffAnswers(current), current: currentAnswers(current),
			wantLog: atWarn(wrongFeeRecipientLog), wantExpected: []bellatrix.ExecutionAddress{current}},
		{name: "pays the zero address", feeRecipient: zero, cutoff: cutoffAnswers(atCutoff), current: currentAnswers(current),
			wantLog: atError(missingFeeRecipientLog), wantExpected: []bellatrix.ExecutionAddress{atCutoff, current}},
		{name: "pays the zero address, as the owner set it", feeRecipient: zero, cutoff: cutoffAnswers(zero), current: currentAnswers(zero),
			wantLog: atError(missingFeeRecipientLog), wantExpected: []bellatrix.ExecutionAddress{zero}},
		{name: "cutoff's unknown, pays the current one", feeRecipient: current, cutoff: errFeeRecipientProvider{}, current: currentAnswers(current)},
		{name: "cutoff's unknown, pays another address", feeRecipient: other, cutoff: errFeeRecipientProvider{}, current: currentAnswers(current),
			wantLog: atWarn(uncheckedFeeRecipientLog), wantExpected: []bellatrix.ExecutionAddress{current}, wantLookup: "no fee recipient"},
		{name: "current unknown, pays the one as of the cutoff", feeRecipient: atCutoff, cutoff: cutoffAnswers(atCutoff), current: currentFeeRecipients{}},
		{name: "current unknown, pays another address", feeRecipient: other, cutoff: cutoffAnswers(atCutoff), current: currentFeeRecipients{},
			wantLog: atWarn(uncheckedFeeRecipientLog), wantExpected: []bellatrix.ExecutionAddress{atCutoff}, wantLookup: "validator not found"},
		{name: "both unknown", feeRecipient: other, cutoff: errFeeRecipientProvider{}, current: currentFeeRecipients{},
			wantLog: atWarn(uncheckedFeeRecipientLog), wantLookup: "no fee recipient\nvalidator not found"},
		{name: "both unknown, pays the zero address", feeRecipient: zero, cutoff: errFeeRecipientProvider{}, current: currentFeeRecipients{},
			wantLog: atError(missingFeeRecipientLog), wantLookup: "no fee recipient\nvalidator not found"},
		{name: "no providers", feeRecipient: other, wantLog: atWarn(uncheckedFeeRecipientLog), wantLookup: "no fee recipient provider"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			block := gloas.TestingBeaconBlock(slot)
			if tc.wantLog != "" {
				block.Body.SignedExecutionPayloadBid.Message.FeeRecipient = current
			}
			beacon := newProposerTestBeacon(nil)
			beacon.getGloasBlock, beacon.getGloasEnvelope = block, gloasTestEnvelope(t, block)
			beacon.getGloasEnvelope.Envelope.Payload.FeeRecipient = tc.feeRecipient
			runner, _, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: true}, 0, cfg)
			runner.cutoffFeeRecipientProvider, runner.feeRecipientProvider = tc.cutoff, tc.current

			core, logs := observer.New(zapcore.InfoLevel)
			input, err := runner.gloasProposalInput(t.Context(), zap.New(core), gloasProposerDuty(slot), []byte("randao"), nil)
			require.NoError(t, err, "the block is proposed whomever it pays")
			proposal, err := gloas.DecodeGloasProposalData(input.DataSSZ)
			require.NoError(t, err)
			requireSameRoot(t, block, proposal.Block)

			got := logs.FilterLevelExact(zapcore.InfoLevel).FilterMessage(gotGloasBlockProposalLog).All()
			require.Len(t, got, 1)
			require.Equal(t, fmt.Sprintf("%x", tc.feeRecipient), got[0].ContextMap()["fee_recipient"], "the info line gives the payload's, not the bid's")

			problems := logs.Filter(func(e observer.LoggedEntry) bool { return e.Level >= zapcore.WarnLevel }).All()
			if tc.wantLog == "" {
				require.Empty(t, problems)
				return
			}
			require.Len(t, problems, 1)
			require.Equal(t, tc.wantLog, problems[0].Level.String()+" "+problems[0].Message)
			logged := problems[0].ContextMap()
			require.Equal(t, fmt.Sprintf("%x", tc.feeRecipient), logged["fee_recipient"])
			require.Equal(t, fmt.Sprintf("%x", tc.wantExpected), logged["expected_fee_recipients"])
			if tc.wantLookup == "" {
				require.NotContains(t, logged, "error")
			} else {
				require.Equal(t, tc.wantLookup, logged["error"])
			}
		})
	}
}

// Both of an operator's block requests, the first one and the self-build fallback, name the owner's fee recipient as of
// the slot's cutoff, or the current one if that can't be read, or none. The zero address is named like any other, as
// the proposer preferences carry it too.
func TestProposerRunnerGloasRequestedFeeRecipient(t *testing.T) {
	t.Parallel()

	version := networkconfig.DataVersionGloas
	duty := ssvtestingutils.TestingProposerDutyV(version)
	cfg := gloasTestConfig(duty.Slot)
	cutoff := cfg.ProposerPreferencesFeeRecipientCutoff(cfg.EstimatedEpochAtSlot(duty.Slot))
	zero, atCutoff, current := bellatrix.ExecutionAddress{}, bellatrix.ExecutionAddress{0xa1}, bellatrix.ExecutionAddress{0xb2}
	for _, tc := range []struct {
		name              string
		atCutoff, current *bellatrix.ExecutionAddress // the owner's; nil: can't be read
		want              *bellatrix.ExecutionAddress // the one named; nil: none
	}{
		{name: "both known", atCutoff: &atCutoff, current: &current, want: &atCutoff},
		{name: "cutoff's unknown", current: &current, want: &current},
		{name: "current unknown", atCutoff: &atCutoff, want: &atCutoff},
		{name: "both unknown"},
		{name: "zero address as of the cutoff", atCutoff: &zero, current: &current, want: &zero},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			selfBuild, selfBuildEnvelope := gloasSelfBuildProposal(t, duty.Slot)
			beacon := newProposerTestBeacon(nil)
			beacon.getGloasBlock = gloasExternalBuildProposal(duty.Slot).Block
			beacon.selfBuildBlock, beacon.selfBuildEnvelope = selfBuild.Block, selfBuildEnvelope
			runner, keySet, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: true}, 0, cfg)
			runner.cutoffFeeRecipientProvider, runner.feeRecipientProvider = errFeeRecipientProvider{}, currentFeeRecipients{}
			if tc.atCutoff != nil {
				runner.cutoffFeeRecipientProvider = &cutoffRecordingFeeRecipientProvider{byCutoff: map[uint64]bellatrix.ExecutionAddress{cutoff: *tc.atCutoff}}
			}
			if tc.current != nil {
				runner.feeRecipientProvider = currentFeeRecipients{spectypes.ValidatorPK(spectestingutils.TestingValidatorPubKey): *tc.current}
			}
			// The external bid pays another address than this one, so the operator falls back to a self-build.
			setControllerValCheck(runner, fixedFeeRecipientProvider{addr: bellatrix.ExecutionAddress{0xc3}})

			require.NoError(t, runner.StartNewDuty(t.Context(), zap.NewNop(), duty, keySet.Threshold))
			processPreConsensusQuorum(t, runner, keySet, version)

			require.Equal(t, []*gloas.ProduceBuilderConfig{nil, gloas.SelfBuildProduceConfig()}, beacon.gloasProduceConfigs)
			require.Equal(t, []*bellatrix.ExecutionAddress{tc.want, tc.want}, beacon.gloasProduceFeeRecipients)
		})
	}
}

// An operator whose own block fails the value check starts no instance for the slot, so it can't vote on any
// proposal. When the block's external bid fails the fee recipient check, paying another address than the proposer
// preferences carry or with that address unknown, the operator falls back to a self-build and starts the instance
// with it. A bid paying the preferences' address is proposed as is. The self-build request carries no builders, even
// when the cluster has some, and is sent once: if it fails, or gets an external bid failing the check too, the
// operator starts no instance.
func TestProposerRunnerGloasBidFeeRecipientFallback(t *testing.T) {
	t.Parallel()

	version := networkconfig.DataVersionGloas
	duty := ssvtestingutils.TestingProposerDutyV(version)
	otherAddress := fixedFeeRecipientProvider{addr: bellatrix.ExecutionAddress{0xc3}}
	tests := []struct {
		name      string
		provider  ssv.CutoffFeeRecipientProvider
		builders  bool // a builder is configured, with its auth for the slot, so the first produce carries it
		selfBuild bool // whether the operator falls back to a self-build
	}{
		{name: "bid pays the preferences' fee recipient", provider: fixedFeeRecipientProvider{addr: spectestingutils.TestingFeeRecipient}},
		{name: "bid pays another address", provider: otherAddress, selfBuild: true},
		{name: "fee recipient lookup fails", provider: errFeeRecipientProvider{}, selfBuild: true},
		{name: "bid pays another address, with builders configured", provider: otherAddress, builders: true, selfBuild: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			external := gloasExternalBuildProposal(duty.Slot)
			selfBuild, selfBuildEnvelope := gloasSelfBuildProposal(t, duty.Slot)
			beacon := newProposerTestBeacon(nil)
			beacon.getGloasBlock, beacon.getGloasBuilderURL = external.Block, "https://b.example"
			beacon.selfBuildBlock, beacon.selfBuildEnvelope = selfBuild.Block, selfBuildEnvelope
			runner, keySet, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: true}, 0, gloasTestConfig(duty.Slot))
			setControllerValCheck(runner, tc.provider)
			var produceConfig *gloas.ProduceBuilderConfig // the first produce's builder config
			if tc.builders {
				builders, err := gloas.ResolveBuilderConfig(gloas.BuilderConfig{Entries: []gloas.BuilderEntry{{URL: "https://b.example"}}})
				require.NoError(t, err)
				runner.builders = builders
				runner.requestAuthCache = ssv.NewRequestAuthCache(runner.NetworkConfig.EstimatedCurrentSlot)
				runner.requestAuthCache.Store(duty.Slot, builders.Entries[0].Identity, &gloas.SignedBuilderRequestAuth{})
				produceConfig = runner.gloasBuilderConfig(t.Context(), duty.Slot)
				require.Len(t, produceConfig.Builders, 1)
			}

			require.NoError(t, runner.StartNewDuty(t.Context(), zap.NewNop(), duty, keySet.Threshold))
			processPreConsensusQuorum(t, runner, keySet, version)

			require.NotNil(t, runner.State.RunningInstance, "no instance started")
			startValue := &spectypes.ProposerConsensusData{}
			require.NoError(t, startValue.Decode(runner.State.RunningInstance.StartValue))
			proposal, err := gloas.DecodeGloasProposalData(startValue.DataSSZ)
			require.NoError(t, err)
			if !tc.selfBuild {
				requireSameRoot(t, external.Block, proposal.Block)
				require.Equal(t, []*gloas.ProduceBuilderConfig{produceConfig}, beacon.gloasProduceConfigs)
				require.Equal(t, "https://b.example", runner.gloasDuty.builderURL)
				return
			}
			requireSameRoot(t, selfBuild.Block, proposal.Block)
			require.Equal(t, selfBuild.PayloadRoot, proposal.PayloadRoot)
			require.Equal(t, []*gloas.ProduceBuilderConfig{produceConfig, gloas.SelfBuildProduceConfig()}, beacon.gloasProduceConfigs)
			require.Empty(t, runner.gloasDuty.builderURL)
			require.Same(t, selfBuildEnvelope, runner.gloasDuty.producedEnvelope)
		})
	}

	errRequest := errors.New("beacon node unavailable")
	for _, tc := range []struct {
		name         string
		selfBuildErr error // nil: every produce gets the external bid
		wantErr      error
	}{
		{name: "beacon node answers the self-build request with an external bid", wantErr: ssv.ErrBidFeeRecipient},
		{name: "self-build request fails", selfBuildErr: errRequest, wantErr: errRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			beacon := newProposerTestBeacon(nil)
			beacon.getGloasBlock, beacon.selfBuildErr = gloasExternalBuildProposal(duty.Slot).Block, tc.selfBuildErr
			runner, keySet, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: true}, 0, gloasTestConfig(duty.Slot))
			setControllerValCheck(runner, otherAddress)

			require.NoError(t, runner.StartNewDuty(t.Context(), zap.NewNop(), duty, keySet.Threshold))
			logger := zap.NewNop()
			for operatorID := spectypes.OperatorID(1); operatorID < keySet.Threshold; operatorID++ {
				msg := ssvtestingutils.PreConsensusRandaoMsgV(keySet.Shares[operatorID], operatorID, version)
				require.NoError(t, runner.ProcessPreConsensus(t.Context(), logger, msg))
			}
			finalMsg := ssvtestingutils.PreConsensusRandaoMsgV(keySet.Shares[keySet.Threshold], keySet.Threshold, version)
			err := runner.ProcessPreConsensus(t.Context(), logger, finalMsg)

			require.ErrorIs(t, err, tc.wantErr)
			require.Nil(t, runner.State.RunningInstance, "an instance started")
			require.Equal(t, []*gloas.ProduceBuilderConfig{nil, gloas.SelfBuildProduceConfig()}, beacon.gloasProduceConfigs)
		})
	}

	// The fallback's self-build is checked too, and proposed all the same.
	t.Run("self-build pays the zero address", func(t *testing.T) {
		t.Parallel()

		selfBuild, selfBuildEnvelope := gloasSelfBuildProposal(t, duty.Slot)
		selfBuildEnvelope.Envelope.Payload.FeeRecipient = bellatrix.ExecutionAddress{}
		beacon := newProposerTestBeacon(nil)
		beacon.getGloasBlock = gloasExternalBuildProposal(duty.Slot).Block
		beacon.selfBuildBlock, beacon.selfBuildEnvelope = selfBuild.Block, selfBuildEnvelope
		runner, keySet, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: true}, 0, gloasTestConfig(duty.Slot))
		setControllerValCheck(runner, otherAddress)

		core, logs := observer.New(zapcore.WarnLevel)
		logger := zap.New(core)
		require.NoError(t, runner.StartNewDuty(t.Context(), logger, duty, keySet.Threshold))
		for operatorID := spectypes.OperatorID(1); operatorID <= keySet.Threshold; operatorID++ {
			msg := ssvtestingutils.PreConsensusRandaoMsgV(keySet.Shares[operatorID], operatorID, version)
			require.NoError(t, runner.ProcessPreConsensus(t.Context(), logger, msg))
		}

		require.NotNil(t, runner.State.RunningInstance, "no instance started")
		require.Same(t, selfBuildEnvelope, runner.gloasDuty.producedEnvelope)
		require.Equal(t, []string{atWarn(bidFallbackToSelfBuildLog), atError(missingFeeRecipientLog)}, problemLogs(logs))
	})
}

// StartNewDuty clears the previous duty's state, including when doppelganger protection keeps the new duty
// from signing, so a stale owner-match can't echo an old Eth-Builder-Url, a stale envelope root can't hold the
// new duty open, and the old reveal data isn't kept.
func TestProposerRunnerStartNewDutyResetsGloasDutyState(t *testing.T) {
	t.Parallel()

	for _, canSign := range []bool{true, false} {
		version := spec.DataVersionDeneb
		beacon := newProposerTestBeacon(ssvtestingutils.TestingBeaconBlockV(version))
		runner, _, _ := newProposerRunnerForTest(t, beacon, &stubDoppelganger{canSign: canSign}, 0, nil)
		runner.cachedFullBlock, runner.cachedBlindedBlockSSZ = &api.VersionedProposal{}, []byte{0x01}
		runner.gloasDuty = gloasDutyState{
			producedRoot:         [32]byte{0xaa},
			builderURL:           "https://stale.example",
			producedEnvelope:     &gloas.ProducedEnvelope{},
			envelopeMatch:        envelopeMatchBuilder,
			envelopeSigningRoot:  [32]byte{0xbb},
			blockSubmitAttempted: true,
			envelopeHandled:      true,
		}

		require.NoError(t, runner.StartNewDuty(context.Background(), zap.NewNop(), ssvtestingutils.TestingProposerDutyV(version), 3))

		require.Zero(t, runner.gloasDuty, "can sign: %v", canSign)
		require.Nil(t, runner.cachedFullBlock, "can sign: %v", canSign)
		require.Nil(t, runner.cachedBlindedBlockSSZ, "can sign: %v", canSign)
	}
}

// decideProposerDuty decides consensusData at height on runner's started duty, feeding it the consensus messages
// that decide it, and returns the first error ProcessConsensus returns. The instance takes the proposal as is;
// the decided value then goes through the runner's ValCheck, as every decided value does.
func decideProposerDuty(t *testing.T, runner *ProposerRunner, keySet *spectestingutils.TestKeySet, height phase0.Slot, consensusData *spectypes.ProposerConsensusData) error {
	t.Helper()
	return decideProposerDutyLogging(t, zap.NewNop(), runner, keySet, height, consensusData)
}

// decideProposerDutyLogging is decideProposerDuty, logging to logger.
func decideProposerDutyLogging(t *testing.T, logger *zap.Logger, runner *ProposerRunner, keySet *spectestingutils.TestKeySet, height phase0.Slot, consensusData *spectypes.ProposerConsensusData) error {
	t.Helper()

	ctx := t.Context()
	runner.measurements.StartConsensus()
	require.NoError(t, runner.decide(ctx, logger, height, consensusData, dummyValueChecker{}))
	for _, msg := range spectestingutils.SSVDecidingMsgsForHeight(consensusData, runner.QBFTController.GetIdentifier(), specqbft.Height(height), keySet) {
		if err := runner.ProcessConsensus(ctx, logger, msg); err != nil {
			return err
		}
	}
	return nil
}

func newProposerRunnerForTest(
	t *testing.T,
	beacon *proposerTestBeacon,
	dg *stubDoppelganger,
	proposerDelay time.Duration,
	cfg *networkconfig.Network,
) (*ProposerRunner, *spectestingutils.TestKeySet, *protocoltesting.TestingNetwork) {
	t.Helper()

	if cfg == nil {
		cfg = cloneTestNetworkConfig()
	}

	logger := zap.NewNop()
	keySet := spectestingutils.Testing4SharesSet()
	share := spectestingutils.TestingShare(keySet, spectestingutils.TestingValidatorIndex)
	identifier := ssvtestingutils.NewMsgID(spectypes.JatoTestnet, spectestingutils.TestingValidatorPubKey[:], spectypes.RoleProposer)
	network := protocoltesting.NewTestingNetwork(1, keySet.OperatorKeys[1])
	km := ekm.NewTestingKeyManagerAdapter(spectestingutils.NewTestingKeyManager())
	operator := spectestingutils.TestingCommitteeMember(keySet)
	operatorSigner := spectestingutils.NewOperatorSigner(keySet, 1)
	feeRecipients := fixedFeeRecipientProvider{addr: spectestingutils.TestingFeeRecipient}
	valCheck := ssv.NewProposerChecker(
		km,
		cfg.Beacon,
		spectypes.ValidatorPK(spectestingutils.TestingValidatorPubKey),
		spectestingutils.TestingValidatorIndex,
		phase0.BLSPubKey(share.SharePubKey),
		nil,
		feeRecipients,
	)

	qbftConfig := protocoltesting.TestingConfig(logger, keySet)
	qbftConfig.ProposerF = func(state *specqbft.State, round specqbft.Round) spectypes.OperatorID {
		return 1
	}
	qbftConfig.Network = network
	controller := protocoltesting.NewTestingQBFTController(
		keySet,
		identifier[:],
		operator,
		qbftConfig,
		false,
	)

	shareMap := map[phase0.ValidatorIndex]*spectypes.Share{
		share.ValidatorIndex: share,
	}

	runnerIface, err := NewProposerRunner(ProposerRunnerOptions{
		BaseRunnerOptions: BaseRunnerOptions{
			NetworkConfig:  cfg,
			Share:          shareMap,
			Beacon:         beacon,
			Network:        network,
			Signer:         km,
			OperatorSigner: operatorSigner,
		},
		QBFTController:      controller,
		DoppelgangerHandler: dg,
		ValCheck:            valCheck,
		HighestDecidedSlot:  0,
		Graffiti:            []byte("graffiti"),
		ProposerDelay:       proposerDelay,

		CutoffFeeRecipientProvider: feeRecipients,
		FeeRecipientProvider:       feeRecipients,
	})
	require.NoError(t, err)

	proposerRunner := runnerIface.(*ProposerRunner)
	proposerRunner.SetQBFTRoundTimerF(func(_ context.Context, _ *zap.Logger, _ phase0.Slot) ssv.QBFTRoundTimer {
		return roundtimer.NewTestingTimer()
	})
	return proposerRunner, keySet, network
}

// setControllerValCheck gives runner the value check the validator controller wires: tied to the running duty's
// slot, with feeRecipients for the fee recipient an external Gloas bid must pay.
func setControllerValCheck(runner *ProposerRunner, feeRecipients ssv.CutoffFeeRecipientProvider) {
	share := runner.GetShare()
	runner.ValCheck = ssv.NewProposerChecker(runner.signer, runner.NetworkConfig.Beacon, share.ValidatorPubKey, share.ValidatorIndex,
		phase0.BLSPubKey(share.SharePubKey), runner.RunningDutySlot, feeRecipients)
}

func setupRunnerForPostConsensus(
	t *testing.T,
	runner *ProposerRunner,
	keySet *spectestingutils.TestKeySet,
	duty *spectypes.ValidatorDuty,
	consensusData *spectypes.ProposerConsensusData,
	leaderID spectypes.OperatorID,
) {
	t.Helper()

	runner.State = NewRunnerState(keySet.Threshold, duty)
	runner.measurements.StartDutyFlow()
	runner.measurements.StartConsensus()
	runner.measurements.EndConsensus()
	runner.measurements.StartPostConsensus()

	encodedDecidedValue, err := consensusData.Encode()
	require.NoError(t, err)
	runner.State.DecidedValue = encodedDecidedValue

	msgID := ssvtestingutils.NewMsgID(runner.NetworkConfig.DomainType, runner.GetShare().ValidatorPubKey[:], runner.RunnerRoleType)
	qbftConfig := protocoltesting.TestingConfig(zap.NewNop(), keySet)
	qbftConfig.ProposerF = func(state *specqbft.State, round specqbft.Round) spectypes.OperatorID {
		return leaderID
	}
	qbftConfig.Network = runner.network
	runner.State.RunningInstance = instance.NewInstance(
		t.Context(),
		zap.NewNop(),
		qbftConfig,
		spectestingutils.TestingCommitteeMember(keySet),
		msgID[:],
		specqbft.Height(duty.Slot),
		runner.operatorSigner,
		func(ctx context.Context, logger *zap.Logger, slot phase0.Slot) ssv.QBFTRoundTimer {
			return roundtimer.NewTestingTimer()
		},
	)
	runner.State.RunningInstance.State.Decided = true
	runner.State.RunningInstance.State.DecidedValue = encodedDecidedValue
}

func processPreConsensusQuorum(t *testing.T, runner *ProposerRunner, keySet *spectestingutils.TestKeySet, version spec.DataVersion) {
	t.Helper()

	ctx := context.Background()
	logger := zap.NewNop()
	for operatorID := spectypes.OperatorID(1); operatorID <= keySet.Threshold; operatorID++ {
		msg := ssvtestingutils.PreConsensusRandaoMsgV(keySet.Shares[operatorID], operatorID, version)
		require.NoError(t, runner.ProcessPreConsensus(ctx, logger, msg))
	}
}

func processPostConsensusQuorum(t *testing.T, runner *ProposerRunner, keySet *spectestingutils.TestKeySet, version spec.DataVersion) {
	t.Helper()

	ctx := context.Background()
	logger := zap.NewNop()
	for operatorID := spectypes.OperatorID(1); operatorID <= keySet.Threshold; operatorID++ {
		msg := ssvtestingutils.PostConsensusProposerMsgV(keySet.Shares[operatorID], operatorID, version)
		require.NoError(t, runner.ProcessPostConsensus(ctx, logger, msg))
	}
}

func countPartialSignatureBroadcastsByType(
	t *testing.T,
	network *protocoltesting.TestingNetwork,
	msgType spectypes.PartialSigMsgType,
) int {
	t.Helper()

	count := 0
	for _, msg := range network.BroadcastedMsgs {
		if msg.SSVMessage == nil || msg.SSVMessage.MsgType != spectypes.SSVPartialSignatureMsgType {
			continue
		}

		partialSigMsg := &spectypes.PartialSignatureMessages{}
		require.NoError(t, partialSigMsg.Decode(msg.SSVMessage.Data))
		if partialSigMsg.Type == msgType {
			count++
		}
	}

	return count
}

func cloneTestNetworkConfig() *networkconfig.Network {
	cfg := *networkconfig.TestNetwork
	beaconCfg := *networkconfig.TestNetwork.Beacon
	// Tests only mutate beacon timing fields; the rest of TestNetwork can remain shared.
	if beaconCfg.Forks != nil {
		beaconCfg.Forks = maps.Clone(beaconCfg.Forks)
	}
	cfg.Beacon = &beaconCfg
	// Clone SSV so tests can mutate Forks.Boole (or other SSV fields) without writing
	// through to the package-level TestNetwork global. SSVForks is a value type, so a
	// shallow *SSV copy fully isolates it.
	ssvCfg := *networkconfig.TestNetwork.SSV
	cfg.SSV = &ssvCfg
	return &cfg
}
