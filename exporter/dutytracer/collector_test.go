package dutytracer

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	specqbft "github.com/ssvlabs/ssv-spec/qbft"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/exporter/rolemask"
	"github.com/ssvlabs/ssv/exporter/store"
	"github.com/ssvlabs/ssv/exporter/traces"
	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/operator/slotticker"
	mockslotticker "github.com/ssvlabs/ssv/operator/slotticker/mocks"
	"github.com/ssvlabs/ssv/protocol/v2/ssv/queue"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
	"github.com/ssvlabs/ssv/protocol/v2/types/ssvtestingutils"
	"github.com/ssvlabs/ssv/registry/storage"
	registrystoragemocks "github.com/ssvlabs/ssv/registry/storage/mocks"
	kv "github.com/ssvlabs/ssv/storage/badger"
	"github.com/ssvlabs/ssv/storage/basedb"
	"github.com/ssvlabs/ssv/utils/hashmap"
)

// These tests are deliberately written in a progressive manner to ensure that only the expected values are
// changing at any given iteration.

func TestValidatorDuty(t *testing.T) {
	logger := zap.NewNop()
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)

	const (
		slot         = phase0.Slot(1)
		role, bnRole = ssvtypes.RoleAggregator, spectypes.BNRoleAggregator
		vIndex       = phase0.ValidatorIndex(55)
	)

	identifier := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), role)

	var committeeID spectypes.CommitteeID
	copy(committeeID[:], identifier.GetDutyExecutorID()[16:])

	validators := registrystoragemocks.NewMockValidatorStore(ctrl)

	collector := New(logger, validators, nil, nil, networkconfig.TestNetwork.Beacon, nil, nil)

	var wantBeaconRoot phase0.Root
	bnVal := [32]byte{1, 2, 3}
	copy(wantBeaconRoot[:], bnVal[:])

	var validatorPK spectypes.ValidatorPK
	copy(validatorPK[:], identifier.GetDutyExecutorID()[:])
	validators.EXPECT().ValidatorIndex(gomock.Any()).Return(vIndex, true).AnyTimes()

	fakeSig := [96]byte{}

	partialSigType := spectypes.VoluntaryExitPartialSig
	var partSigMessages = spectypes.PartialSignatureMessages{
		Type: partialSigType,
		Slot: 1,
		Messages: []*spectypes.PartialSignatureMessage{
			{
				ValidatorIndex:   vIndex,
				Signer:           99,
				PartialSignature: fakeSig[:],
				SigningRoot:      [32]byte{1, 2, 3},
			},
		},
	}

	partSigMessagesData, err := partSigMessages.Encode()
	require.NoError(t, err)

	{ // TC 1 - PartialSig - Aggregator - pre-consensus
		partSigMsg := buildPartialSigMessage(identifier, partSigMessagesData)
		err := collector.Collect(t.Context(), partSigMsg, dummyVerify)
		require.NoError(t, err)

		duty, err := collector.GetValidatorDuty(bnRole, slot, vIndex)
		require.NoError(t, err)
		require.NotNil(t, duty)

		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, bnRole, duty.Role)
		assert.Equal(t, vIndex, duty.Validator)
		assert.Len(t, duty.Pre, 1)

		pre := duty.Pre[0]
		assert.Equal(t, partialSigType, pre.Type)
		assert.Equal(t, wantBeaconRoot, pre.BeaconRoot)
		assert.Equal(t, uint64(99), pre.Signer)
		assert.NotNil(t, pre.ReceivedTime)
	}

	partialSigType = spectypes.PostConsensusPartialSig
	partSigMessages.Type = partialSigType
	partSigMessagesData, err = partSigMessages.Encode()
	require.NoError(t, err)

	{ // TC 2 - PartialSig - Aggregator - post-consensus
		partSigMsg := buildPartialSigMessage(identifier, partSigMessagesData)
		err := collector.Collect(t.Context(), partSigMsg, dummyVerify)
		require.NoError(t, err)

		duty, err := collector.GetValidatorDuty(bnRole, slot, vIndex)
		require.NoError(t, err)
		require.NotNil(t, duty)

		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, bnRole, duty.Role)
		assert.Equal(t, vIndex, duty.Validator)
		assert.Len(t, duty.Post, 1)

		post := duty.Post[0]
		assert.Equal(t, partialSigType, post.Type)
		assert.Equal(t, wantBeaconRoot, post.BeaconRoot)
		assert.Equal(t, uint64(99), post.Signer)
		assert.NotNil(t, post.ReceivedTime)

		require.NotNil(t, duty.ConsensusTrace)
		require.Empty(t, duty.Decideds)
		require.Empty(t, duty.Rounds)
	}

	// consensus

	{ // TC - 3 - Proposal
		proposalMsg := buildConsensusMsg(identifier, specqbft.ProposalMsgType, slot, nil)
		err := collector.Collect(t.Context(), proposalMsg, dummyVerify)
		require.NoError(t, err)

		duty, err := collector.GetValidatorDuty(bnRole, slot, vIndex)
		require.NoError(t, err)
		require.NotNil(t, duty)

		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, bnRole, duty.Role)
		assert.Equal(t, vIndex, duty.Validator)

		require.NotNil(t, duty.ConsensusTrace)
		assert.Len(t, duty.Rounds, 1)

		round := duty.Rounds[0]
		require.NotNil(t, round)
		require.Len(t, duty.Rounds, 1)

		require.NotNil(t, round.ProposalTrace)
		require.NotNil(t, round.ProposalTrace.QBFTTrace)

		qbtf := round.ProposalTrace.QBFTTrace
		assert.Equal(t, uint64(1), qbtf.Round)
		assert.Equal(t, wantBeaconRoot, qbtf.BeaconRoot)
		assert.Equal(t, uint64(1), qbtf.Signer)
		require.NotNil(t, qbtf.ReceivedTime)

		require.Len(t, round.ProposalTrace.RoundChanges, 1)
		rc := round.ProposalTrace.RoundChanges[0]
		assert.Equal(t, uint64(1), rc.Round)
		assert.Equal(t, wantBeaconRoot, rc.BeaconRoot)
		assert.Equal(t, uint64(1), rc.Signer)
		assert.Equal(t, uint64(1), rc.PreparedRound)

		assert.Len(t, rc.PrepareMessages, 1)
		pm := rc.PrepareMessages[0]
		assert.Equal(t, uint64(1), pm.Round)
		assert.Equal(t, wantBeaconRoot, pm.BeaconRoot)
		assert.Equal(t, uint64(1), pm.Signer)
		require.NotNil(t, pm.ReceivedTime)

		require.NotNil(t, rc.ReceivedTime)

		require.Empty(t, duty.Decideds)
	}

	{ // TC - 4 - Prepare
		prepareMsg := buildConsensusMsg(identifier, specqbft.PrepareMsgType, slot, nil)
		err := collector.Collect(t.Context(), prepareMsg, dummyVerify)
		require.NoError(t, err)

		duty, err := collector.GetValidatorDuty(bnRole, slot, vIndex)
		require.NoError(t, err)
		require.NotNil(t, duty)

		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, bnRole, duty.Role)
		assert.Equal(t, vIndex, duty.Validator)

		require.NotNil(t, duty.ConsensusTrace)
		assert.Len(t, duty.Rounds, 1)

		round := duty.Rounds[0]
		require.NotNil(t, round)
		require.Len(t, round.Prepares, 1)

		prepare := round.Prepares[0]
		require.NotNil(t, prepare)
		assert.Equal(t, uint64(1), prepare.Round)
		assert.Equal(t, wantBeaconRoot, prepare.BeaconRoot)
		assert.Equal(t, uint64(1), prepare.Signer)
		require.NotNil(t, prepare.ReceivedTime)
	}

	{ // TC - 5 - Decided
		decidedMsg := buildConsensusMsg(identifier, specqbft.CommitMsgType, slot, nil)
		err := collector.Collect(t.Context(), decidedMsg, dummyVerify)
		require.NoError(t, err)

		duty, err := collector.GetValidatorDuty(bnRole, slot, vIndex)
		require.NoError(t, err)
		require.NotNil(t, duty)

		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, bnRole, duty.Role)
		assert.Equal(t, vIndex, duty.Validator)

		require.NotNil(t, duty.ConsensusTrace)
		assert.Len(t, duty.Rounds, 1)

		round := duty.Rounds[0]
		require.NotNil(t, round)

		require.Len(t, duty.Decideds, 1)

		decided := duty.Decideds[0]
		require.NotNil(t, decided)
		assert.Equal(t, uint64(1), decided.Round)
		assert.Equal(t, wantBeaconRoot, decided.BeaconRoot)
		require.NotNil(t, decided.ReceivedTime)

		require.Empty(t, round.Commits)
		require.Empty(t, round.RoundChanges)
	}

	{ // TC - 6 - Commit
		commitMsg := buildConsensusMsg(identifier, specqbft.CommitMsgType, slot, nil)
		commitMsg.SignedSSVMessage.OperatorIDs = []spectypes.OperatorID{1}
		err := collector.Collect(t.Context(), commitMsg, dummyVerify)
		require.NoError(t, err)

		duty, err := collector.GetValidatorDuty(bnRole, slot, vIndex)
		require.NoError(t, err)
		require.NotNil(t, duty)

		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, bnRole, duty.Role)
		assert.Equal(t, vIndex, duty.Validator)

		require.NotNil(t, duty.ConsensusTrace)
		assert.Len(t, duty.Rounds, 1)

		round := duty.Rounds[0]
		require.NotNil(t, round)

		require.Len(t, round.Commits, 1)

		commit := round.Commits[0]
		require.NotNil(t, commit)
		assert.Equal(t, uint64(1), commit.Round)
		assert.Equal(t, wantBeaconRoot, commit.BeaconRoot)
		require.NotNil(t, commit.ReceivedTime)
	}

	{ // TC - 7 - RoundChange
		roundChangeMsg := buildConsensusMsg(identifier, specqbft.RoundChangeMsgType, slot, nil)
		err := collector.Collect(t.Context(), roundChangeMsg, dummyVerify)
		require.NoError(t, err)

		duty, err := collector.GetValidatorDuty(bnRole, slot, vIndex)
		require.NoError(t, err)
		require.NotNil(t, duty)

		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, bnRole, duty.Role)
		assert.Equal(t, vIndex, duty.Validator)

		require.NotNil(t, duty.ConsensusTrace)
		assert.Len(t, duty.Rounds, 1)

		round := duty.Rounds[0]
		require.NotNil(t, round)
		require.NotNil(t, round.RoundChanges)
		require.Len(t, round.RoundChanges, 1)

		roundChange := round.RoundChanges[0]
		require.NotNil(t, roundChange)
		assert.Equal(t, uint64(1), roundChange.Round)
		assert.Equal(t, wantBeaconRoot, roundChange.BeaconRoot)
		assert.Equal(t, uint64(1), roundChange.Signer)
		require.NotNil(t, roundChange.ReceivedTime)
	}

	{ // TC - 8 - Second RoundChange
		roundChangeMsg := buildConsensusMsg(identifier, specqbft.RoundChangeMsgType, slot, nil)
		roundChangeMsg.Body.(*specqbft.Message).Round = 2
		err := collector.Collect(t.Context(), roundChangeMsg, dummyVerify)
		require.NoError(t, err)

		duty, err := collector.GetValidatorDuty(bnRole, slot, vIndex)
		require.NoError(t, err)
		require.NotNil(t, duty)

		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, bnRole, duty.Role)
		assert.Equal(t, vIndex, duty.Validator)

		require.NotNil(t, duty.ConsensusTrace)
		assert.Len(t, duty.Rounds, 2)

		round := duty.Rounds[0]
		require.NotNil(t, round)
		require.NotNil(t, round.RoundChanges)
		require.Len(t, round.RoundChanges, 1)

		roundChange := round.RoundChanges[0]
		require.NotNil(t, roundChange)
		assert.Equal(t, uint64(1), roundChange.Round)
		assert.Equal(t, wantBeaconRoot, roundChange.BeaconRoot)
		assert.Equal(t, uint64(1), roundChange.Signer)
		require.NotNil(t, roundChange.ReceivedTime)
	}

	{ // TC - 9 Proposal with proposal data
		proposalMsg := buildConsensusMsg(identifier, specqbft.ProposalMsgType, slot, nil)
		data, err := new(specqbft.Message).Encode()
		require.NoError(t, err)

		proposalMsg.Data = data

		pData, err := new(spectypes.ProposerConsensusData).Encode()
		require.NoError(t, err)

		proposalMsg.SignedSSVMessage.FullData = pData

		err = collector.Collect(t.Context(), proposalMsg, dummyVerify)
		require.NoError(t, err)

		duty, err := collector.GetValidatorDuty(bnRole, slot, vIndex)
		require.NoError(t, err)
		require.NotNil(t, duty)

		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, bnRole, duty.Role)
		assert.Equal(t, vIndex, duty.Validator)

		require.NotNil(t, duty.ConsensusTrace)
		assert.Len(t, duty.Rounds, 2)

		round := duty.Rounds[0]
		require.NotNil(t, round)
		require.NotNil(t, round.RoundChanges)
		require.Len(t, round.RoundChanges, 1)

		roundChange := round.RoundChanges[0]
		require.NotNil(t, roundChange)
		assert.Equal(t, uint64(1), roundChange.Round)
		assert.Equal(t, wantBeaconRoot, roundChange.BeaconRoot)
		assert.Equal(t, uint64(1), roundChange.Signer)
		require.NotNil(t, roundChange.ReceivedTime)
	}
}

func TestValidatorDuties(t *testing.T) {
	logger := zap.NewNop()
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)

	const (
		slot         = phase0.Slot(1)
		role, bnRole = ssvtypes.RoleAggregator, spectypes.BNRoleAggregator
		vIndex       = phase0.ValidatorIndex(55)
	)

	identifier := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), role)

	var committeeID spectypes.CommitteeID
	copy(committeeID[:], identifier.GetDutyExecutorID()[16:])

	validators := registrystoragemocks.NewMockValidatorStore(ctrl)
	dutyStore := new(mockDutyTraceStore)

	collector := New(logger, validators, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)

	var wantBeaconRoot phase0.Root
	bnVal := [32]byte{1, 2, 3}
	copy(wantBeaconRoot[:], bnVal[:])

	var validatorPK spectypes.ValidatorPK
	copy(validatorPK[:], identifier.GetDutyExecutorID()[:])

	fakeSig := [96]byte{}

	partialSigType := spectypes.VoluntaryExitPartialSig
	var partSigMessages = spectypes.PartialSignatureMessages{
		Type: partialSigType,
		Slot: 1,
		Messages: []*spectypes.PartialSignatureMessage{
			{
				ValidatorIndex:   vIndex,
				Signer:           99,
				PartialSignature: fakeSig[:],
				SigningRoot:      [32]byte{1, 2, 3},
			},
		},
	}

	partSigMessagesData, err := partSigMessages.Encode()
	require.NoError(t, err)

	{ // TC 1 - PartialSig - Aggregator - pre-consensus
		partSigMsg := buildPartialSigMessage(identifier, partSigMessagesData)
		err := collector.Collect(t.Context(), partSigMsg, dummyVerify)
		require.NoError(t, err)

		duties, err := collector.GetValidatorDuties(bnRole, slot)
		require.NoError(t, err)
		require.NotNil(t, duties)
		require.Len(t, duties, 1)

		duty := duties[0]

		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, bnRole, duty.Role)
		assert.Equal(t, vIndex, duty.Validator)
		assert.Len(t, duty.Pre, 1)

		pre := duty.Pre[0]
		assert.Equal(t, partialSigType, pre.Type)
		assert.Equal(t, wantBeaconRoot, pre.BeaconRoot)
		assert.Equal(t, uint64(99), pre.Signer)
		assert.NotNil(t, pre.ReceivedTime)
	}
}

func TestCommitteeDuty(t *testing.T) {
	logger := zap.NewNop()
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)

	const (
		slot   = phase0.Slot(1)
		vIndex = phase0.ValidatorIndex(55)
	)

	identifier := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), spectypes.RoleCommittee)

	var committeeID spectypes.CommitteeID
	copy(committeeID[:], identifier.GetDutyExecutorID()[16:])

	committee := &storage.Committee{
		ID:        committeeID,
		Operators: []spectypes.OperatorID{1, 2, 3, 4},
	}
	validators := registrystoragemocks.NewMockValidatorStore(ctrl)
	validators.EXPECT().Committee(committeeID).Return(committee, true).AnyTimes()

	dutyStore := new(mockDutyTraceStore)
	// Use a mock client so role roots can be computed from proposal FullData
	tracer := New(logger, validators, mockclient{}, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)

	var wantBeaconRoot phase0.Root
	bnVal := [32]byte{1, 2, 3}
	copy(wantBeaconRoot[:], bnVal[:])
	var (
		testBVData []byte
		syncRoot   phase0.Root
		attRoot    phase0.Root
	)

	{ // TC 1 - process partial sig messages (no roots yet => pending, no classification)
		// Build deterministic signing roots from a BeaconVote; use them in partial sigs
		var blockRoot = phase0.Root([32]byte{1, 2, 3})
		syncRoot, attRoot, testBVData = buildRoleRoots(t, tracer, slot, blockRoot)

		partSigMessagesData := encodePartialSigMessages(slot, vIndex, 99, syncRoot, attRoot)
		partSigMsg := buildPartialSigMessage(identifier, partSigMessagesData)
		tracer.Collect(t.Context(), partSigMsg, dummyVerify)

		duty, err := tracer.GetCommitteeDuty(slot, committeeID, spectypes.RoleCommittee)
		require.NoError(t, err)
		require.NotNil(t, duty)
		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, duty.CommitteeID, committeeID)

		// No roots were derived on the trace yet, so nothing is classified.
		require.Empty(t, duty.Attester)
		require.Empty(t, duty.SyncCommittee)
		require.NotNil(t, duty.ConsensusTrace)
		require.Empty(t, duty.Decideds)
		require.Empty(t, duty.Rounds)
		require.Equal(t, committee.Operators, duty.OperatorIDs)
		assert.Equal(t, committeeID, committeeID)
	}

	{ // TC 1b - push proposal with BeaconVote to compute roots and flush pending
		proposal := buildCommitteeProposalWithBeaconVote(identifier, slot, testBVData)
		tracer.Collect(t.Context(), proposal, dummyVerify)

		duty, err := tracer.GetCommitteeDuty(slot, committeeID, spectypes.RoleCommittee)
		require.NoError(t, err)
		require.NotNil(t, duty)
		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, duty.CommitteeID, committeeID)

		// Pending partial sigs should now be classified into both roles
		require.NotNil(t, duty.SyncCommittee)
		require.NotEmpty(t, duty.SyncCommittee)
		require.NotNil(t, duty.Attester)
		require.NotEmpty(t, duty.Attester)

		require.NotNil(t, duty.ConsensusTrace)
		require.Equal(t, committee.Operators, duty.OperatorIDs)
		assert.Equal(t, committeeID, committeeID)
	}

	{ // TC 2 - Proposal
		proposalMsg := buildConsensusMsg(identifier, specqbft.ProposalMsgType, slot, nil)
		tracer.Collect(t.Context(), proposalMsg, dummyVerify)

		duty, err := tracer.GetCommitteeDuty(slot, committeeID, spectypes.RoleCommittee)
		require.NoError(t, err)
		require.NotNil(t, duty)
		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, duty.CommitteeID, committeeID)

		require.Len(t, duty.Rounds, 1)
		round0 := duty.Rounds[0]
		require.NotNil(t, round0)
		require.NotNil(t, round0.ProposalTrace)
		require.NotNil(t, round0.ProposalTrace.QBFTTrace)
		assert.Equal(t, uint64(1), round0.ProposalTrace.Round)

		assert.Equal(t, wantBeaconRoot, round0.ProposalTrace.BeaconRoot)
		assert.Equal(t, uint64(1), round0.ProposalTrace.Signer)
		require.NotNil(t, round0.ProposalTrace.ReceivedTime)

		require.Empty(t, round0.Prepares)
		require.Empty(t, round0.Commits)
		require.Empty(t, round0.RoundChanges)
	}

	{ // TC 3 - Prepare
		prepareMsg := buildConsensusMsg(identifier, specqbft.PrepareMsgType, slot, nil)
		tracer.Collect(t.Context(), prepareMsg, dummyVerify)

		duty, err := tracer.GetCommitteeDuty(slot, committeeID, spectypes.RoleCommittee)
		require.NoError(t, err)
		require.NotNil(t, duty)
		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, duty.CommitteeID, committeeID)

		require.Len(t, duty.Rounds, 1)
		round0 := duty.Rounds[0]
		require.NotNil(t, round0)
		require.Len(t, round0.Prepares, 1)

		prepare0 := round0.Prepares[0]
		require.NotNil(t, prepare0)
		assert.Equal(t, uint64(1), prepare0.Round)
		assert.Equal(t, wantBeaconRoot, prepare0.BeaconRoot)
		assert.Equal(t, uint64(1), prepare0.Signer)
		require.NotNil(t, prepare0.ReceivedTime)

		require.Empty(t, round0.Commits)
		require.Empty(t, round0.RoundChanges)
	}

	{ // TC 4 - Decided
		decided := buildConsensusMsg(identifier, specqbft.CommitMsgType, slot, generateDecidedMessage(t, identifier))
		tracer.Collect(t.Context(), decided, dummyVerify)

		duty, err := tracer.GetCommitteeDuty(slot, committeeID, spectypes.RoleCommittee)
		require.NoError(t, err)
		require.NotNil(t, duty)
		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, duty.CommitteeID, committeeID)

		require.NotNil(t, duty.Attester)
		require.NotEmpty(t, duty.Attester)

		attester := duty.Attester[0]
		require.NotEmpty(t, attester.Signer)
		assert.Equal(t, uint64(99), attester.Signer)

		require.NotNil(t, duty.ConsensusTrace)
		require.NotEmpty(t, duty.SyncCommittee)
		require.Equal(t, committee.Operators, duty.OperatorIDs)

		require.Len(t, duty.Rounds, 1)

		round := duty.Rounds[0]
		require.NotNil(t, round)
		// assert.Equal(t, uint64(2), round.Proposer)

		require.Empty(t, round.Commits)
		require.Empty(t, round.RoundChanges)

		decideds := duty.Decideds
		require.Len(t, decideds, 1)

		decided0 := decideds[0]
		assert.Equal(t, wantBeaconRoot, decided0.BeaconRoot)
		assert.Equal(t, decided0.Signers, committee.Operators)
		assert.Equal(t, decided0.Round, uint64(1))
	}

	{ // TC 5 - Commit
		commitMsg := buildConsensusMsg(identifier, specqbft.CommitMsgType, slot, nil)
		commitMsg.SignedSSVMessage.OperatorIDs = []spectypes.OperatorID{1}

		tracer.Collect(t.Context(), commitMsg, dummyVerify)

		duty, err := tracer.GetCommitteeDuty(slot, committeeID, spectypes.RoleCommittee)
		require.NoError(t, err)
		require.NotNil(t, duty)
		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, duty.CommitteeID, committeeID)

		require.Len(t, duty.Rounds, 1)
		round0 := duty.Rounds[0]
		require.NotNil(t, round0)
		require.Len(t, round0.Commits, 1)

		commit0 := round0.Commits[0]
		require.NotNil(t, commit0)
		assert.Equal(t, uint64(1), commit0.Round)
		assert.Equal(t, wantBeaconRoot, commit0.BeaconRoot)
		assert.Equal(t, uint64(1), commit0.Signer)
		require.NotNil(t, commit0.ReceivedTime)
	}

	{ // TC 6 - RoundChange
		roundChangeMsg1 := buildConsensusMsg(identifier, specqbft.RoundChangeMsgType, slot, nil)
		tracer.Collect(t.Context(), roundChangeMsg1, dummyVerify)

		duty, err := tracer.GetCommitteeDuty(slot, committeeID, spectypes.RoleCommittee)
		require.NoError(t, err)
		require.NotNil(t, duty)
		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, duty.CommitteeID, committeeID)

		require.Len(t, duty.Rounds, 1)
		round0 := duty.Rounds[0]
		require.NotNil(t, round0)
		require.Len(t, round0.RoundChanges, 1)

		roundChange0 := round0.RoundChanges[0]
		require.NotNil(t, roundChange0)
		assert.Equal(t, uint64(1), roundChange0.Round)
		assert.Equal(t, wantBeaconRoot, roundChange0.BeaconRoot)
		assert.Equal(t, uint64(1), roundChange0.Signer)
		require.NotNil(t, roundChange0.ReceivedTime)

		require.Len(t, round0.Prepares, 1)
		require.Len(t, round0.Commits, 1)
	}

	{ // TC 7 - Second RoundChange
		roundChangeMsg2 := buildConsensusMsg(identifier, specqbft.RoundChangeMsgType, slot, nil)
		roundChangeMsg2.Body.(*specqbft.Message).Round = 2

		tracer.Collect(t.Context(), roundChangeMsg2, dummyVerify)

		duty, err := tracer.GetCommitteeDuty(slot, committeeID, spectypes.RoleCommittee)
		require.NoError(t, err)
		require.NotNil(t, duty)
		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, duty.CommitteeID, committeeID)
		require.Len(t, duty.Rounds, 2)
		round1 := duty.Rounds[1]
		require.NotNil(t, round1)
		// assert.Equal(t, uint64(3), round1.Proposer)
		require.Len(t, round1.RoundChanges, 1)

		roundChange := round1.RoundChanges[0]
		require.NotNil(t, roundChange)
		assert.Equal(t, uint64(2), roundChange.Round)
		assert.Equal(t, wantBeaconRoot, roundChange.BeaconRoot)
		assert.Equal(t, uint64(1), roundChange.Signer)
		require.NotNil(t, roundChange.ReceivedTime)

		require.Nil(t, round1.ProposalTrace)
		require.Empty(t, round1.Prepares)
		require.Empty(t, round1.Commits)
	}

	{ // TC 8 - Proposal with proposal data
		proposalMsg := buildConsensusMsg(identifier, specqbft.ProposalMsgType, slot, nil)
		proposalMsg.SignedSSVMessage.FullData = []byte{1, 2, 3, 4}

		tracer.Collect(t.Context(), proposalMsg, dummyVerify)

		duty, err := tracer.GetCommitteeDuty(slot, committeeID, spectypes.RoleCommittee)
		require.NoError(t, err)
		require.NotNil(t, duty)
		assert.Equal(t, slot, duty.Slot)
		assert.Equal(t, duty.CommitteeID, committeeID)
		require.Len(t, duty.Rounds, 2)
		round1 := duty.Rounds[1]
		require.NotNil(t, round1)
		// assert.Equal(t, uint64(3), round1.Proposer)
		require.Len(t, round1.RoundChanges, 1)

		roundChange := round1.RoundChanges[0]
		require.NotNil(t, roundChange)
		assert.Equal(t, uint64(2), roundChange.Round)
		assert.Equal(t, wantBeaconRoot, roundChange.BeaconRoot)
		assert.Equal(t, uint64(1), roundChange.Signer)
		require.NotNil(t, roundChange.ReceivedTime)

		require.Nil(t, round1.ProposalTrace)
		require.Empty(t, round1.Prepares)
		require.Empty(t, round1.Commits)
	}

	duties, err := tracer.GetCommitteeDuties(slot, spectypes.RoleCommittee)
	require.NoError(t, err)
	require.NotNil(t, duties)
	require.Len(t, duties, 1)
	require.Equal(t, slot, duties[0].Slot)
	require.Equal(t, committeeID, duties[0].CommitteeID)
}

func TestCollector_GetCommitteeDuty(t *testing.T) {
	ctrl := gomock.NewController(t)
	vstore := registrystoragemocks.NewMockValidatorStore(ctrl)
	dutyStore := new(mockDutyTraceStore)
	dutyStore.committeeDutyTrace = &traces.CommitteeDutyTrace{
		Slot:        phase0.Slot(10),
		CommitteeID: spectypes.CommitteeID{1},
		OperatorIDs: []uint64{1, 2, 3, 4},
	}

	collector := New(zap.NewNop(), vstore, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)
	committeeID := spectypes.CommitteeID{1}
	slot := phase0.Slot(10)

	duty, err := collector.GetCommitteeDuty(slot, committeeID, spectypes.RoleCommittee)
	require.NoError(t, err)
	require.NotNil(t, duty)
	require.Equal(t, slot, duty.Slot)
	require.Equal(t, committeeID, duty.CommitteeID)

	// Requesting the aggregator-committee role must not return the committee-role trace.
	_, err = collector.GetCommitteeDuty(slot, committeeID, spectypes.RoleAggregatorCommittee)
	require.ErrorIs(t, err, ErrNotFound)
}

// TestCollector_CommitteeAndAggregatorCommitteeTracesCoexist is a regression guard: Committee and
// AggregatorCommittee duty traces for the SAME committeeID+slot must be kept as two distinct
// in-memory cache entries (keyed by {committeeID, role}), not overwrite one another.
func TestCollector_CommitteeAndAggregatorCommitteeTracesCoexist(t *testing.T) {
	logger := zap.NewNop()
	ctrl := gomock.NewController(t)
	vstore := registrystoragemocks.NewMockValidatorStore(ctrl)
	dutyStore := new(mockDutyTraceStore)

	collector := New(logger, vstore, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)

	slot := phase0.Slot(50)
	committeeID := spectypes.CommitteeID{7}

	committeeTrace, lateC, err := collector.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleCommittee)
	require.NoError(t, err)
	require.False(t, lateC)
	require.NotNil(t, committeeTrace)
	committeeTrace.OperatorIDs = []uint64{1, 2, 3}

	aggTrace, lateA, err := collector.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleAggregatorCommittee)
	require.NoError(t, err)
	require.False(t, lateA)
	require.NotNil(t, aggTrace)
	aggTrace.OperatorIDs = []uint64{4, 5, 6}

	// The two traces must be distinct objects, not aliases of the same underlying trace.
	require.NotSame(t, committeeTrace, aggTrace)
	require.Equal(t, spectypes.RoleCommittee, committeeTrace.Role)
	require.Equal(t, spectypes.RoleAggregatorCommittee, aggTrace.Role)
	require.Equal(t, []uint64{1, 2, 3}, committeeTrace.OperatorIDs)
	require.Equal(t, []uint64{4, 5, 6}, aggTrace.OperatorIDs)

	// Re-fetching by role must yield the same (unmutated-by-the-other-role) trace.
	committeeTraceAgain, _, err := collector.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleCommittee)
	require.NoError(t, err)
	require.Equal(t, []uint64{1, 2, 3}, committeeTraceAgain.OperatorIDs)

	aggTraceAgain, _, err := collector.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleAggregatorCommittee)
	require.NoError(t, err)
	require.Equal(t, []uint64{4, 5, 6}, aggTraceAgain.OperatorIDs)

	// Both keys must be present in the committeeTraces cache.
	var foundRoles []spectypes.RunnerRole
	collector.committeeTraces.Range(func(key committeeTraceKey, _ *hashmap.Map[phase0.Slot, *committeeDutyTrace]) bool {
		if key.id == committeeID {
			foundRoles = append(foundRoles, key.role)
		}
		return true
	})
	require.ElementsMatch(t, []spectypes.RunnerRole{spectypes.RoleCommittee, spectypes.RoleAggregatorCommittee}, foundRoles)

	// GetCommitteeDuty must resolve each role independently.
	duty, err := collector.GetCommitteeDuty(slot, committeeID, spectypes.RoleCommittee)
	require.NoError(t, err)
	require.Equal(t, []uint64{1, 2, 3}, duty.OperatorIDs)

	aggDuty, err := collector.GetCommitteeDuty(slot, committeeID, spectypes.RoleAggregatorCommittee)
	require.NoError(t, err)
	require.Equal(t, []uint64{4, 5, 6}, aggDuty.OperatorIDs)
}

func buildPartialSigMessage(identifier spectypes.MessageID, data []byte) *queue.SSVMessage {
	return &queue.SSVMessage{
		SSVMessage: &spectypes.SSVMessage{
			MsgID:   identifier,
			MsgType: spectypes.SSVPartialSignatureMsgType,
		},
		SignedSSVMessage: &spectypes.SignedSSVMessage{
			SSVMessage: &spectypes.SSVMessage{
				MsgType: spectypes.SSVPartialSignatureMsgType,
				Data:    data,
			},
		},
	}
}

func buildConsensusMsg(identifier spectypes.MessageID, msgType specqbft.MessageType, slot phase0.Slot, data []byte) *queue.SSVMessage {
	return &queue.SSVMessage{
		SignedSSVMessage: &spectypes.SignedSSVMessage{
			OperatorIDs: []spectypes.OperatorID{1, 2, 3, 4},
		},
		SSVMessage: &spectypes.SSVMessage{
			MsgType: spectypes.SSVConsensusMsgType,
			MsgID:   identifier,
			Data:    data,
		},
		Body: &specqbft.Message{
			MsgType:                  msgType,
			Height:                   specqbft.Height(slot),
			Round:                    1,
			DataRound:                1,
			Identifier:               identifier[:],
			Root:                     [32]byte{1, 2, 3},
			RoundChangeJustification: [][]byte{justification([][]byte{justification(nil)})},
			PrepareJustification:     [][]byte{justification([][]byte{justification(nil)})},
		},
	}
}

// buildCommitteeProposalWithBeaconVote creates a committee proposal carrying
// BeaconVote FullData so the collector derives role roots and classifies
// pending partial signatures via the normal code path.
func buildCommitteeProposalWithBeaconVote(identifier spectypes.MessageID, slot phase0.Slot, voteData []byte) *queue.SSVMessage {
	return withValue(buildConsensusMsg(identifier, specqbft.ProposalMsgType, slot, nil), voteData)
}

// withValue gives a consensus message a value (its full data) and the root message validation requires of it.
func withValue(msg *queue.SSVMessage, value []byte) *queue.SSVMessage {
	msg.SignedSSVMessage.FullData = value
	msg.Body.(*specqbft.Message).Root, _ = specqbft.HashDataRoot(value)
	return msg
}

// buildRoleRoots encodes a pre-Gloas BeaconVote for the given block root and asks the
// collector to derive sync-committee and attester signing roots for the slot.
// It returns (syncRoot, attRoot, encodedVote).
func buildRoleRoots(t *testing.T, c *Collector, slot phase0.Slot, blockRoot phase0.Root) (phase0.Root, phase0.Root, []byte) {
	t.Helper()
	bv := &ssvtypes.PreGloasBeaconVote{BlockRoot: blockRoot}
	data, err := bv.Encode()
	require.NoError(t, err)
	syncRoot, attRoot, err := c.computeRoleRoots(t.Context(), slot, data)
	require.NoError(t, err)
	return syncRoot, attRoot, data
}

// encodePartialSigMessages builds a PartialSignatureMessages payload for a
// single validator index and signer across multiple signing roots.
func encodePartialSigMessages(slot phase0.Slot, vIdx phase0.ValidatorIndex, signer spectypes.OperatorID, roots ...phase0.Root) []byte {
	fakeSig := [96]byte{}
	msgs := make([]*spectypes.PartialSignatureMessage, 0, len(roots))
	for _, r := range roots {
		msgs = append(msgs, &spectypes.PartialSignatureMessage{
			ValidatorIndex:   vIdx,
			Signer:           signer,
			PartialSignature: fakeSig[:],
			SigningRoot:      r,
		})
	}
	p := spectypes.PartialSignatureMessages{Slot: slot, Messages: msgs}
	data, _ := p.Encode()
	return data
}

func justification(rcj [][]byte) []byte {
	return justificationSignedBy([]spectypes.OperatorID{1, 2, 3, 4}, rcj)
}

// justificationSignedBy is justification with an explicit signer list; SSZ
// accepts an empty one.
func justificationSignedBy(signers []spectypes.OperatorID, rcj [][]byte) []byte {
	qmsg := &specqbft.Message{
		MsgType:                  specqbft.ProposalMsgType,
		Round:                    1,
		DataRound:                1,
		Height:                   1,
		Root:                     [32]byte{1, 2, 3},
		RoundChangeJustification: rcj,
	}

	qmsgData, _ := qmsg.Encode()

	m := &spectypes.SignedSSVMessage{
		OperatorIDs: signers,
		SSVMessage: &spectypes.SSVMessage{
			MsgType: spectypes.SSVConsensusMsgType,
			Data:    qmsgData,
		},
	}

	data, _ := m.Encode()

	return data
}

func TestDutyTracer_SyncCommitteeRoots(t *testing.T) {
	collector := New(zap.NewNop(), nil, mockclient{}, nil, networkconfig.TestNetwork.Beacon, nil, nil)

	root, err := collector.getSyncCommitteeRoot(t.Context(), 1, phase0.Root{1, 2, 3})
	require.NoError(t, err)

	wantRoot := [32]byte{3, 73, 222, 196, 134, 206, 159, 128,
		166, 167, 30, 61, 93, 176, 31, 245, 206, 128, 55, 43,
		252, 38, 103, 222, 41, 238, 156, 242, 86, 60, 152, 240}
	assert.Equal(t, phase0.Root(wantRoot), root)
}

func TestDutyTracer_DecodeCommitteeVote(t *testing.T) {
	// Pre-Gloas: a PreGloasBeaconVote decodes to the common vote with no attestation index.
	preGloas := New(zap.NewNop(), nil, mockclient{}, nil, networkconfig.TestNetwork.Beacon, nil, nil)
	bv := &ssvtypes.PreGloasBeaconVote{BlockRoot: phase0.Root{1, 2, 3}, Source: &phase0.Checkpoint{}, Target: &phase0.Checkpoint{Epoch: 1}}
	bvBytes, err := bv.Encode()
	require.NoError(t, err)

	gotVote, gotIndex, err := preGloas.decodeCommitteeVote(1, bvBytes)
	require.NoError(t, err)
	require.Equal(t, bv.BlockRoot, gotVote.BlockRoot)
	require.Nil(t, gotIndex)

	// Gloas (fork at epoch 0): a GloasBeaconVote yields the common vote plus the payload-status index.
	gloasTracer := New(zap.NewNop(), nil, mockclient{}, nil, networkconfig.TestNetworkWithGloas(0).Beacon, nil, nil)
	gv := &gloas.GloasBeaconVote{BlockRoot: phase0.Root{4, 5, 6}, Source: &phase0.Checkpoint{}, Target: &phase0.Checkpoint{Epoch: 1}, AttestationDataIndex: 1}
	gvBytes, err := gv.Encode()
	require.NoError(t, err)

	gotVote, gotIndex, err = gloasTracer.decodeCommitteeVote(1, gvBytes)
	require.NoError(t, err)
	require.Equal(t, gv.BlockRoot, gotVote.BlockRoot)
	require.Equal(t, phase0.Epoch(1), gotVote.Target.Epoch) // Source/Target carried over, not just BlockRoot
	require.NotNil(t, gotIndex)
	require.Equal(t, phase0.CommitteeIndex(1), *gotIndex)
}

type mockclient struct{}

func (m mockclient) DomainData(ctx context.Context, epoch phase0.Epoch, domain phase0.DomainType) (phase0.Domain, error) {
	return phase0.Domain{}, nil
}

func generateDecidedMessage(t *testing.T, identifier spectypes.MessageID) []byte {
	msg := specqbft.Message{
		MsgType:    specqbft.CommitMsgType,
		Height:     0,
		Round:      1,
		Identifier: identifier[:],
		Root:       [32]byte{1, 2, 3},
	}
	msgEncoded, err := msg.Encode()
	if err != nil {
		panic(err)
	}
	sig := append([]byte{1, 2, 3, 4}, make([]byte, 92)...)
	sm := &spectypes.SignedSSVMessage{
		SSVMessage: &spectypes.SSVMessage{
			MsgType: spectypes.SSVConsensusMsgType,
			MsgID:   spectypes.MessageID(msg.Identifier),
			Data:    msgEncoded,
		},
		FullData:    []byte{1, 2, 3, 4},
		Signatures:  append(make([][]byte, 0), sig),
		OperatorIDs: []spectypes.OperatorID{1, 2, 3},
	}
	res, err := sm.Encode()
	require.NoError(t, err)
	return res
}

func TestCollector_getOrCreateCommitteeTrace(t *testing.T) {
	db, err := kv.NewInMemory(zap.NewNop(), basedb.Options{})
	require.NoError(t, err)

	dutyStore := store.New(db)
	_, vstore, _ := storage.NewSharesStorage(networkconfig.TestNetwork.Beacon, db, dummyGetFeeRecipient, nil)

	var committeeID = spectypes.CommitteeID{1}

	t.Run("slot > last evicted", func(t *testing.T) {
		collector := New(zap.NewNop(), vstore, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)
		slot := phase0.Slot(10)
		collector.lastEvictedSlot.Store(uint64(5))

		t.Run("committee not found", func(t *testing.T) {
			trace, late, err := collector.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleCommittee)
			require.NoError(t, err)
			require.False(t, late)
			require.NotNil(t, trace)
			require.Equal(t, slot, trace.Slot)
			require.Equal(t, committeeID, trace.CommitteeID)
		})

		t.Run("committee found, slot not found", func(t *testing.T) {
			_, _, err := collector.getOrCreateCommitteeTrace(slot-1, committeeID, spectypes.RoleCommittee) // create for committee
			require.NoError(t, err)

			trace, late, err := collector.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleCommittee)
			require.NoError(t, err)
			require.False(t, late)
			require.NotNil(t, trace)
			require.Equal(t, slot, trace.Slot)
		})

		t.Run("committee and slot found", func(t *testing.T) {
			trace1, _, err := collector.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleCommittee)
			require.NoError(t, err)

			trace2, late, err := collector.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleCommittee)
			require.NoError(t, err)
			require.False(t, late)
			require.Same(t, trace1, trace2)
		})
	})

	t.Run("slot <= last evicted", func(t *testing.T) {
		slot := phase0.Slot(4)
		evictionSlot := phase0.Slot(5)

		t.Run("committeeID is in flight", func(t *testing.T) {
			collector := New(zap.NewNop(), vstore, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)
			collector.lastEvictedSlot.Store(uint64(evictionSlot))
			_, _ = collector.inFlightCommittee.GetOrSet(committeeTraceKey{id: committeeID, role: spectypes.RoleCommittee}, struct{}{})

			_, late, err := collector.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleCommittee)
			require.ErrorIs(t, err, errInFlight)
			require.False(t, late)
		})

		t.Run("committeeID not found on disk", func(t *testing.T) {
			collector := New(zap.NewNop(), vstore, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)
			collector.lastEvictedSlot.Store(uint64(evictionSlot))

			trace, late, err := collector.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleCommittee)
			require.NoError(t, err)
			require.True(t, late)
			require.NotNil(t, trace)
			require.Equal(t, slot, trace.Slot)
			require.Equal(t, committeeID, trace.CommitteeID)
		})

		t.Run("committeeID found on disk", func(t *testing.T) {
			collector := New(zap.NewNop(), vstore, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)
			// Setup: Create a collector, save a trace, and then evict it to disk.
			trace, _, err := collector.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleCommittee)
			require.NoError(t, err)
			trace.OperatorIDs = []uint64{1, 2, 3}
			collector.store.SaveCommitteeDuties(slot, spectypes.RoleCommittee, []*traces.CommitteeDutyTrace{trace.safeDeepCopy()})
			collector.lastEvictedSlot.Store(uint64(slot))
			// Test: Create a new collector to ensure cache is empty and get the trace.
			diskTrace, late, err := collector.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleCommittee)
			require.NoError(t, err)
			require.True(t, late)
			require.NotNil(t, diskTrace)
			require.Equal(t, trace.OperatorIDs, diskTrace.OperatorIDs)
			require.Equal(t, slot, diskTrace.Slot)
			require.Equal(t, committeeID, diskTrace.CommitteeID)
		})

		t.Run("getCommitteeDutyFromDisk errors", func(t *testing.T) {
			innerErr := errors.New("error")
			dutyTraceStore := &mockDutyTraceStore{err: innerErr}

			collector := New(zap.NewNop(), vstore, nil, dutyTraceStore, networkconfig.TestNetwork.Beacon, nil, nil)
			collector.lastEvictedSlot.Store(uint64(evictionSlot))

			trace, late, err := collector.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleCommittee)
			require.ErrorIs(t, err, innerErr)
			require.False(t, late)
			require.Nil(t, trace)
			require.False(t, collector.inFlightCommittee.Has(committeeTraceKey{id: committeeID, role: spectypes.RoleCommittee}))
		})
	})
}

func TestCollector_processPartialSigCommittee_UnknownRootBuffers(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	logger := zap.NewNop()
	validators := registrystoragemocks.NewMockValidatorStore(ctrl)
	dutyStore := new(mockDutyTraceStore)

	tracer := New(logger, validators, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)

	const slot = phase0.Slot(12)
	identifier := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), spectypes.RoleCommittee)

	var committeeID spectypes.CommitteeID
	copy(committeeID[:], identifier.GetDutyExecutorID()[16:])

	// Provide committee operators to satisfy processPartialSigCommittee
	committee := &storage.Committee{ID: committeeID, Operators: []spectypes.OperatorID{1, 2, 3, 4}}
	validators.EXPECT().Committee(committeeID).Return(committee, true).AnyTimes()

	// Prepare the trace with known roots so the message root is treated as unknown
	trace, _, err := tracer.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleCommittee)
	require.NoError(t, err)
	trace.Lock()
	trace.addPostConsensusRole(phase0.Root{1}, spectypes.BNRoleSyncCommittee)
	trace.addPostConsensusRole(phase0.Root{2}, spectypes.BNRoleAttester)
	trace.Unlock()

	// Build a partial signature message with an unknown root
	fakeSig := [96]byte{}
	unknownRoot := phase0.Root{9, 9, 9}
	partSig := spectypes.PartialSignatureMessages{
		Slot: slot,
		Messages: []*spectypes.PartialSignatureMessage{{
			ValidatorIndex:   phase0.ValidatorIndex(55),
			Signer:           99,
			PartialSignature: fakeSig[:],
			SigningRoot:      unknownRoot,
		}},
	}
	data, err := partSig.Encode()
	require.NoError(t, err)

	msg := buildPartialSigMessage(identifier, data)
	require.NoError(t, tracer.Collect(t.Context(), msg, dummyVerify))

	// Inspect internal pending buffer; nothing should be classified yet
	trace2, _, err := tracer.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleCommittee)
	require.NoError(t, err)
	trace2.Lock()
	defer trace2.Unlock()
	require.Empty(t, trace2.Attester)
	require.Empty(t, trace2.SyncCommittee)

	// Validate pending structure contains our root/signer and index
	perSigner, ok := trace2.pendingByRoot[unknownRoot]
	require.True(t, ok)
	byTs, ok := perSigner[99]
	require.True(t, ok)
	found := false
	for _, idxs := range byTs {
		if slices.Contains(idxs, 55) {
			found = true
		}
	}
	require.True(t, found, "expected buffered index for unknown root")
}

// TestCollector_LateEarlierRoundProposalKeepsDecidedRoots covers a slow round-1 leader whose proposal is
// processed after the round-2 proposal that decided, with a different vote: post-consensus signatures for
// the decided vote must still be classified, and the trace must keep the decided round's proposal data.
func TestCollector_LateEarlierRoundProposalKeepsDecidedRoots(t *testing.T) {
	ctrl := gomock.NewController(t)
	validators := registrystoragemocks.NewMockValidatorStore(ctrl)
	tracer := New(zap.NewNop(), validators, mockclient{}, new(mockDutyTraceStore), networkconfig.TestNetwork.Beacon, nil, nil)

	const (
		slot = phase0.Slot(20)
		vIdx = phase0.ValidatorIndex(42)
	)
	identifier := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), spectypes.RoleCommittee)
	var committeeID spectypes.CommitteeID
	copy(committeeID[:], identifier.GetDutyExecutorID()[16:])
	committee := &storage.Committee{ID: committeeID, Operators: []spectypes.OperatorID{1, 2, 3, 4}}
	validators.EXPECT().Committee(committeeID).Return(committee, true).AnyTimes()

	// The two leaders voted for different head blocks.
	_, _, voteRound1 := buildRoleRoots(t, tracer, slot, phase0.Root{0xB1})
	_, decidedAttRoot, voteRound2 := buildRoleRoots(t, tracer, slot, phase0.Root{0xB2})

	propose := func(round specqbft.Round, vote []byte) {
		msg := buildCommitteeProposalWithBeaconVote(identifier, slot, vote)
		msg.Body.(*specqbft.Message).Round = round
		require.NoError(t, tracer.Collect(t.Context(), msg, dummyVerify))
	}
	signPostConsensus := func(signer spectypes.OperatorID) {
		data := encodePartialSigMessages(slot, vIdx, signer, decidedAttRoot)
		require.NoError(t, tracer.Collect(t.Context(), buildPartialSigMessage(identifier, data), dummyVerify))
	}

	propose(2, voteRound2)
	signPostConsensus(1)
	signPostConsensus(2)
	propose(1, voteRound1) // processed late
	signPostConsensus(3)
	signPostConsensus(4)

	duty, err := tracer.GetCommitteeDuty(slot, committeeID, spectypes.RoleCommittee)
	require.NoError(t, err)
	assert.ElementsMatch(t, []spectypes.OperatorID{1, 2, 3, 4}, validatorSigners(duty.Attester, vIdx))
	assert.Equal(t, voteRound2, duty.ProposalData, "proposal data must come from the highest round")
}

// TestCollector_DecidedGivesRoleRootsWhenProposalIsMissed covers a duty that decided in round 2 while the exporter
// missed the round-2 proposal: the decided's value gives the role roots and the proposal data, so signatures for it
// are classified both in memory and after eviction.
func TestCollector_DecidedGivesRoleRootsWhenProposalIsMissed(t *testing.T) {
	db, err := kv.NewInMemory(zap.NewNop(), basedb.Options{})
	require.NoError(t, err)
	dutyStore := store.New(db)
	validators := registrystoragemocks.NewMockValidatorStore(gomock.NewController(t))
	tracer := New(zap.NewNop(), validators, mockclient{}, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)

	const (
		slot = phase0.Slot(21)
		vIdx = phase0.ValidatorIndex(42)
	)
	identifier := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), spectypes.RoleCommittee)
	var committeeID spectypes.CommitteeID
	copy(committeeID[:], identifier.GetDutyExecutorID()[16:])
	committee := &storage.Committee{ID: committeeID, Operators: []spectypes.OperatorID{1, 2, 3, 4}}
	validators.EXPECT().Committee(committeeID).Return(committee, true).AnyTimes()

	_, _, voteRound1 := buildRoleRoots(t, tracer, slot, phase0.Root{0xB1})
	_, attRoot, vote := buildRoleRoots(t, tracer, slot, phase0.Root{0xB2})
	signPostConsensus := func(signer spectypes.OperatorID) {
		data := encodePartialSigMessages(slot, vIdx, signer, attRoot)
		require.NoError(t, tracer.Collect(t.Context(), buildPartialSigMessage(identifier, data), dummyVerify))
	}

	require.NoError(t, tracer.Collect(t.Context(), buildCommitteeProposalWithBeaconVote(identifier, slot, voteRound1), dummyVerify))
	for _, signer := range []spectypes.OperatorID{1, 2, 3} {
		signPostConsensus(signer)
	}
	decided := withValue(buildConsensusMsg(identifier, specqbft.CommitMsgType, slot, nil), vote)
	decided.Body.(*specqbft.Message).Round = 2
	require.NoError(t, tracer.Collect(t.Context(), decided, dummyVerify))

	duty, err := tracer.GetCommitteeDuty(slot, committeeID, spectypes.RoleCommittee)
	require.NoError(t, err)
	assert.ElementsMatch(t, []spectypes.OperatorID{1, 2, 3}, validatorSigners(duty.Attester, vIdx))

	// Evict the duty, so the next signature reloads it from disk and derives the role roots from its proposal data.
	tracer.lastEvictedSlot.Store(uint64(slot))
	tracer.evictCommitteeTraces(slot)
	signPostConsensus(4)

	duty, err = dutyStore.GetCommitteeDuty(slot, spectypes.RoleCommittee, committeeID)
	require.NoError(t, err)
	assert.ElementsMatch(t, []spectypes.OperatorID{1, 2, 3, 4}, validatorSigners(duty.Attester, vIdx))
	assert.Equal(t, vote, duty.ProposalData, "proposal data must come from the decided round")
}

func TestCollector_LateCommitteeSignaturesAreClassified(t *testing.T) {
	const (
		slot = phase0.Slot(40)
		vIdx = phase0.ValidatorIndex(42)
	)

	tests := []struct {
		name string
		role spectypes.RunnerRole
		// proposal returns the proposal's data and a post-consensus root derived from it.
		proposal func(t *testing.T, tracer *Collector) ([]byte, phase0.Root)
		bucket   func(duty *traces.CommitteeDutyTrace) []*traces.SignerData
	}{
		{
			name: "committee",
			role: spectypes.RoleCommittee,
			proposal: func(t *testing.T, tracer *Collector) ([]byte, phase0.Root) {
				_, attRoot, vote := buildRoleRoots(t, tracer, slot, phase0.Root{1})
				return vote, attRoot
			},
			bucket: func(duty *traces.CommitteeDutyTrace) []*traces.SignerData { return duty.Attester },
		},
		{
			name: "aggregator committee",
			role: spectypes.RoleAggregatorCommittee,
			proposal: func(t *testing.T, tracer *Collector) ([]byte, phase0.Root) {
				data := buildAggregatorCommitteeConsensusData(t)
				rolesByRoot, err := tracer.computeAggregatorCommitteePostConsensusRoles(t.Context(), slot, data)
				require.NoError(t, err)
				var contributionRoot phase0.Root
				for root, role := range rolesByRoot {
					if role == spectypes.BNRoleSyncCommitteeContribution {
						contributionRoot = root
					}
				}
				require.NotZero(t, contributionRoot)
				return data, contributionRoot
			},
			bucket: func(duty *traces.CommitteeDutyTrace) []*traces.SignerData { return duty.SyncCommittee },
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, err := kv.NewInMemory(zap.NewNop(), basedb.Options{})
			require.NoError(t, err)
			dutyStore := store.New(db)

			identifier := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), tt.role)
			var committeeID spectypes.CommitteeID
			copy(committeeID[:], identifier.GetDutyExecutorID()[16:])
			validators := registrystoragemocks.NewMockValidatorStore(gomock.NewController(t))
			committee := &storage.Committee{ID: committeeID, Operators: []spectypes.OperatorID{1, 2, 3, 4}}
			validators.EXPECT().Committee(committeeID).Return(committee, true).AnyTimes()
			tracer := New(zap.NewNop(), validators, mockclient{}, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)

			data, root := tt.proposal(t, tracer)
			signPostConsensus := func(signer spectypes.OperatorID) {
				msg := buildPartialSigMessage(identifier, encodePartialSigMessages(slot, vIdx, signer, root))
				require.NoError(t, tracer.Collect(t.Context(), msg, dummyVerify))
			}

			proposal := buildConsensusMsg(identifier, specqbft.ProposalMsgType, slot, nil)
			proposal.SignedSSVMessage.FullData = data
			require.NoError(t, tracer.Collect(t.Context(), proposal, dummyVerify))
			signPostConsensus(1)

			// Evict the duty, so the next signature reloads it from disk.
			tracer.lastEvictedSlot.Store(uint64(slot))
			tracer.evictCommitteeTraces(slot)
			signPostConsensus(2)

			duty, err := dutyStore.GetCommitteeDuty(slot, tt.role, committeeID)
			require.NoError(t, err)
			assert.Equal(t, []spectypes.OperatorID{1, 2}, validatorSigners(tt.bucket(duty), vIdx))
		})
	}
}

// validatorSigners returns the signers of a role bucket's entries that include the validator.
func validatorSigners(bucket []*traces.SignerData, idx phase0.ValidatorIndex) []spectypes.OperatorID {
	var signers []spectypes.OperatorID
	for _, sd := range bucket {
		if slices.Contains(sd.ValidatorIdx, idx) {
			signers = append(signers, sd.Signer)
		}
	}
	return signers
}

// TestCollector_RestartMergesMessagesForFlushedSlots restarts the collector on the same store: a message for
// a slot flushed before the restart must merge with the disk copy, not start a trace that is never evicted.
func TestCollector_RestartMergesMessagesForFlushedSlots(t *testing.T) {
	db, err := kv.NewInMemory(zap.NewNop(), basedb.Options{})
	require.NoError(t, err)
	dutyStore := store.New(db)
	beacon := networkconfig.TestNetwork.Beacon
	// Far enough behind the clock to stay behind the eviction threshold while the test runs.
	slot := beacon.EstimatedCurrentSlot() - 2*slotTTL

	identifier := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), spectypes.RoleCommittee)
	var committeeID spectypes.CommitteeID
	copy(committeeID[:], identifier.GetDutyExecutorID()[16:])
	prepare := func(signer spectypes.OperatorID) *queue.SSVMessage {
		msg := buildConsensusMsg(identifier, specqbft.PrepareMsgType, slot, nil)
		msg.SignedSSVMessage.OperatorIDs = []spectypes.OperatorID{signer}
		return msg
	}

	tracer := New(zap.NewNop(), registrystoragemocks.NewMockValidatorStore(gomock.NewController(t)), nil, dutyStore, beacon, nil, nil)
	require.NoError(t, tracer.Collect(t.Context(), prepare(1), dummyVerify))
	tracer.lastEvictedSlot.Store(uint64(slot))
	tracer.evictCommitteeTraces(slot)

	// Restart: Start sets the eviction threshold from the clock (its ctx is already canceled, so it returns
	// at once), then the slot gets another prepare.
	restarted := New(zap.NewNop(), registrystoragemocks.NewMockValidatorStore(gomock.NewController(t)), nil, dutyStore, beacon, nil, nil)
	ticker := mockslotticker.NewMockSlotTicker(gomock.NewController(t))
	ticker.EXPECT().Next().Return(nil).AnyTimes()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	restarted.Start(ctx, func() slotticker.SlotTicker { return ticker })
	require.NoError(t, restarted.Collect(t.Context(), prepare(2), dummyVerify))

	duty, err := dutyStore.GetCommitteeDuty(slot, spectypes.RoleCommittee, committeeID)
	require.NoError(t, err)
	require.Len(t, duty.Rounds, 1)
	signers := make([]spectypes.OperatorID, 0, len(duty.Rounds[0].Prepares))
	for _, p := range duty.Rounds[0].Prepares {
		signers = append(signers, p.Signer)
	}
	assert.Equal(t, []spectypes.OperatorID{1, 2}, signers)
}

func TestCollector_LateProposalDoesNotRepublishQuorum(t *testing.T) {
	const (
		slot = phase0.Slot(50)
		vIdx = phase0.ValidatorIndex(42)
	)

	db, err := kv.NewInMemory(zap.NewNop(), basedb.Options{})
	require.NoError(t, err)
	dutyStore := store.New(db)

	identifier := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), spectypes.RoleCommittee)
	var committeeID spectypes.CommitteeID
	copy(committeeID[:], identifier.GetDutyExecutorID()[16:])
	validators := registrystoragemocks.NewMockValidatorStore(gomock.NewController(t))
	committee := &storage.Committee{ID: committeeID, Operators: []spectypes.OperatorID{1, 2, 3, 4}}
	validators.EXPECT().Committee(committeeID).Return(committee, true).AnyTimes()
	validators.EXPECT().ValidatorByIndex(vIdx).Return(&ssvtypes.SSVShare{}, true).AnyTimes()
	listener := &mockDecidedListener{}
	tracer := New(zap.NewNop(), validators, mockclient{}, dutyStore, networkconfig.TestNetwork.Beacon, listener.OnDecided, nil)

	_, attRoot, vote := buildRoleRoots(t, tracer, slot, phase0.Root{1})
	propose := func(round specqbft.Round) {
		msg := buildCommitteeProposalWithBeaconVote(identifier, slot, vote)
		msg.Body.(*specqbft.Message).Round = round
		require.NoError(t, tracer.Collect(t.Context(), msg, dummyVerify))
	}

	propose(1)
	for _, signer := range []spectypes.OperatorID{1, 2, 3} {
		data := encodePartialSigMessages(slot, vIdx, signer, attRoot)
		require.NoError(t, tracer.Collect(t.Context(), buildPartialSigMessage(identifier, data), dummyVerify))
	}
	require.Len(t, listener.GetCalls(), 1)

	// Evict the duty, so the next proposal reloads it from disk.
	tracer.lastEvictedSlot.Store(uint64(slot))
	tracer.evictCommitteeTraces(slot)
	propose(2)

	assert.Len(t, listener.GetCalls(), 1, "a late proposal must not publish the quorum again")
}

// TestCollector_QuorumCountsSignersPerRoot sends one signature for the round-1 value and two for the round-2 value,
// whose delayed proposal then classifies them: no root has a quorum, so none is published until a third signature
// for the round-2 value arrives.
func TestCollector_QuorumCountsSignersPerRoot(t *testing.T) {
	const (
		slot = phase0.Slot(51)
		vIdx = phase0.ValidatorIndex(42)
	)

	identifier := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), spectypes.RoleCommittee)
	var committeeID spectypes.CommitteeID
	copy(committeeID[:], identifier.GetDutyExecutorID()[16:])
	validators := registrystoragemocks.NewMockValidatorStore(gomock.NewController(t))
	committee := &storage.Committee{ID: committeeID, Operators: []spectypes.OperatorID{1, 2, 3, 4}}
	validators.EXPECT().Committee(committeeID).Return(committee, true).AnyTimes()
	validators.EXPECT().ValidatorByIndex(vIdx).Return(&ssvtypes.SSVShare{}, true).AnyTimes()
	listener := &mockDecidedListener{}
	tracer := New(zap.NewNop(), validators, mockclient{}, new(mockDutyTraceStore), networkconfig.TestNetwork.Beacon, listener.OnDecided, nil)

	_, attRoot1, vote1 := buildRoleRoots(t, tracer, slot, phase0.Root{0xB1})
	_, attRoot2, vote2 := buildRoleRoots(t, tracer, slot, phase0.Root{0xB2})
	propose := func(round specqbft.Round, vote []byte) {
		msg := buildCommitteeProposalWithBeaconVote(identifier, slot, vote)
		msg.Body.(*specqbft.Message).Round = round
		require.NoError(t, tracer.Collect(t.Context(), msg, dummyVerify))
	}
	signPostConsensus := func(signer spectypes.OperatorID, root phase0.Root) {
		data := encodePartialSigMessages(slot, vIdx, signer, root)
		require.NoError(t, tracer.Collect(t.Context(), buildPartialSigMessage(identifier, data), dummyVerify))
	}

	propose(1, vote1)
	signPostConsensus(1, attRoot1)
	signPostConsensus(2, attRoot2)
	signPostConsensus(3, attRoot2)
	propose(2, vote2) // delayed
	require.Empty(t, listener.GetCalls(), "signers of different roots must not make a quorum")

	signPostConsensus(4, attRoot2)
	calls := listener.GetCalls()
	require.Len(t, calls, 1)
	assert.Equal(t, []spectypes.OperatorID{2, 3, 4}, calls[0].Signers)
}

// countingDomainClient counts the attester domain lookups, one per derivation of a committee duty's role roots.
type countingDomainClient struct {
	attesterLookups atomic.Int32
}

func (c *countingDomainClient) DomainData(_ context.Context, _ phase0.Epoch, domain phase0.DomainType) (phase0.Domain, error) {
	if domain == spectypes.DomainAttester {
		c.attesterLookups.Add(1)
	}
	return phase0.Domain{}, nil
}

// TestCollector_RoleRootsAreDerivedOncePerValue checks that a value's role roots are derived once, not for every
// proposal and decided carrying it, and not for a trace reloaded from disk.
func TestCollector_RoleRootsAreDerivedOncePerValue(t *testing.T) {
	const slot = phase0.Slot(52)

	db, err := kv.NewInMemory(zap.NewNop(), basedb.Options{})
	require.NoError(t, err)
	dutyStore := store.New(db)
	client := &countingDomainClient{}
	tracer := New(zap.NewNop(), registrystoragemocks.NewMockValidatorStore(gomock.NewController(t)), client, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)

	identifier := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), spectypes.RoleCommittee)
	var committeeID spectypes.CommitteeID
	copy(committeeID[:], identifier.GetDutyExecutorID()[16:])
	vote, err := (&ssvtypes.PreGloasBeaconVote{BlockRoot: phase0.Root{1}, Source: &phase0.Checkpoint{}, Target: &phase0.Checkpoint{}}).Encode()
	require.NoError(t, err)
	collectValue := func(msgType specqbft.MessageType) {
		require.NoError(t, tracer.Collect(t.Context(), withValue(buildConsensusMsg(identifier, msgType, slot, nil), vote), dummyVerify))
	}

	collectValue(specqbft.ProposalMsgType)
	collectValue(specqbft.CommitMsgType)
	collectValue(specqbft.CommitMsgType)
	require.EqualValues(t, 1, client.attesterLookups.Load())

	tracer.lastEvictedSlot.Store(uint64(slot))
	tracer.evictCommitteeTraces(slot)
	collectValue(specqbft.CommitMsgType)
	require.EqualValues(t, 1, client.attesterLookups.Load())

	duty, err := dutyStore.GetCommitteeDuty(slot, spectypes.RoleCommittee, committeeID)
	require.NoError(t, err)
	require.Len(t, duty.Decideds, 3, "the late decided must still be recorded")
}

// TestValidatorDuty_ProposalDataComesFromTheHighestRound covers a validator duty that decided in round 2 while the
// exporter missed the round-2 proposal: the decided gives the proposal data, and the round-1 proposal processed
// after it doesn't replace it.
func TestValidatorDuty_ProposalDataComesFromTheHighestRound(t *testing.T) {
	const (
		slot = phase0.Slot(53)
		vIdx = phase0.ValidatorIndex(55)
	)
	identifier := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), spectypes.RoleProposer)
	validators := registrystoragemocks.NewMockValidatorStore(gomock.NewController(t))
	validators.EXPECT().ValidatorIndex(gomock.Any()).Return(vIdx, true).AnyTimes()
	tracer := New(zap.NewNop(), validators, nil, new(mockDutyTraceStore), networkconfig.TestNetwork.Beacon, nil, nil)

	collectValue := func(msgType specqbft.MessageType, round specqbft.Round, dataSSZ []byte) {
		value, err := (&spectypes.ProposerConsensusData{DataSSZ: dataSSZ}).Encode()
		require.NoError(t, err)
		msg := withValue(buildConsensusMsg(identifier, msgType, slot, nil), value)
		msg.Body.(*specqbft.Message).Round = round
		require.NoError(t, tracer.Collect(t.Context(), msg, dummyVerify))
	}

	collectValue(specqbft.CommitMsgType, 2, []byte{2})
	collectValue(specqbft.ProposalMsgType, 1, []byte{1})

	duty, err := tracer.GetValidatorDuty(spectypes.BNRoleProposer, slot, vIdx)
	require.NoError(t, err)
	assert.Equal(t, []byte{2}, duty.ProposalData)
}

func TestCollector_FlushPending_Timestamps(t *testing.T) {
	ctrl := gomock.NewController(t)
	defer ctrl.Finish()

	logger := zap.NewNop()
	validators := registrystoragemocks.NewMockValidatorStore(ctrl)
	dutyStore := new(mockDutyTraceStore)

	tracer := New(logger, validators, mockclient{}, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)

	const slot = phase0.Slot(13)
	identifier := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), spectypes.RoleCommittee)
	var committeeID spectypes.CommitteeID
	copy(committeeID[:], identifier.GetDutyExecutorID()[16:])

	// Committee mock
	committee := &storage.Committee{ID: committeeID, Operators: []spectypes.OperatorID{1, 2, 3, 4}}
	validators.EXPECT().Committee(committeeID).Return(committee, true).AnyTimes()

	// Derive a sync-committee root deterministically and use it in two separate batches
	var blockRoot = phase0.Root([32]byte{1, 2, 3})
	syncRoot, _, voteData := buildRoleRoots(t, tracer, slot, blockRoot)

	// Batch 1
	ps1 := spectypes.PartialSignatureMessages{
		Slot: slot,
		Messages: []*spectypes.PartialSignatureMessage{{
			ValidatorIndex:   77,
			Signer:           99,
			PartialSignature: make([]byte, 96),
			SigningRoot:      syncRoot,
		}},
	}
	d1, _ := ps1.Encode()
	require.NoError(t, tracer.Collect(t.Context(), buildPartialSigMessage(identifier, d1), dummyVerify))

	// Ensure a different timestamp for batch 2
	time.Sleep(2 * time.Millisecond)

	// Batch 2 (same root, same signer, same index)
	ps2 := spectypes.PartialSignatureMessages{
		Slot: slot,
		Messages: []*spectypes.PartialSignatureMessage{{
			ValidatorIndex:   77,
			Signer:           99,
			PartialSignature: make([]byte, 96),
			SigningRoot:      syncRoot,
		}},
	}
	d2, _ := ps2.Encode()
	require.NoError(t, tracer.Collect(t.Context(), buildPartialSigMessage(identifier, d2), dummyVerify))

	// Push a proposal carrying the BeaconVote so roots are computed and pending flushed
	proposal := buildCommitteeProposalWithBeaconVote(identifier, slot, voteData)
	require.NoError(t, tracer.Collect(t.Context(), proposal, dummyVerify))

	// Now the committee duty should contain two signer records for the same signer with distinct timestamps
	duty, err := tracer.GetCommitteeDuty(slot, committeeID, spectypes.RoleCommittee)
	require.NoError(t, err)
	require.NotNil(t, duty)

	// Filter SyncCommittee entries for signer 99 that include index 77
	var times []uint64
	for _, sd := range duty.SyncCommittee {
		if sd.Signer == 99 {
			if slices.Contains(sd.ValidatorIdx, 77) {
				times = append(times, sd.ReceivedTime)
			}
		}
	}
	require.Len(t, times, 2, "expected two timestamped batches for the same signer")
	assert.NotEqual(t, times[0], times[1], "timestamps should differ between batches")
}

func TestCollector_getOrCreateValidatorTrace(t *testing.T) {
	db, err := kv.NewInMemory(zap.NewNop(), basedb.Options{})
	require.NoError(t, err)

	dutyStore := store.New(db)
	_, vstore, _ := storage.NewSharesStorage(networkconfig.TestNetwork.Beacon, db, dummyGetFeeRecipient, nil)

	vIdx := phase0.ValidatorIndex(1)
	var role = spectypes.BNRoleAggregator

	t.Run("slot > last evicted", func(t *testing.T) {
		collector := New(zap.NewNop(), vstore, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)
		slot := phase0.Slot(10)
		collector.lastEvictedSlot.Store(uint64(5))

		t.Run("validator not found", func(t *testing.T) {
			trace, late, err := collector.getOrCreateValidatorTrace(slot, role, vIdx)
			require.NoError(t, err)
			require.False(t, late)
			require.NotNil(t, trace)
			roleTrace := trace.getOrCreate(slot, role)
			require.Equal(t, slot, roleTrace.Slot)
			require.Equal(t, role, roleTrace.Role)
		})

		t.Run("validator found, slot not found", func(t *testing.T) {
			_, _, err := collector.getOrCreateValidatorTrace(slot-1, role, vIdx) // create for validator
			require.NoError(t, err)

			trace, late, err := collector.getOrCreateValidatorTrace(slot, role, vIdx)
			require.NoError(t, err)
			require.False(t, late)
			require.NotNil(t, trace)
			roleTrace := trace.getOrCreate(slot, role)
			require.Equal(t, slot, roleTrace.Slot)
		})

		t.Run("validator and slot found", func(t *testing.T) {
			trace1, _, err := collector.getOrCreateValidatorTrace(slot, role, vIdx)
			require.NoError(t, err)

			trace2, late, err := collector.getOrCreateValidatorTrace(slot, role, vIdx)
			require.NoError(t, err)
			require.False(t, late)
			require.Same(t, trace1, trace2)
		})
	})

	t.Run("slot <= last evicted", func(t *testing.T) {
		slot := phase0.Slot(4)
		evictionSlot := phase0.Slot(5)

		t.Run("validator is in flight", func(t *testing.T) {
			collector := New(zap.NewNop(), vstore, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)
			collector.lastEvictedSlot.Store(uint64(evictionSlot))
			_, _ = collector.inFlightValidator.GetOrSet(vIdx, struct{}{})

			_, late, err := collector.getOrCreateValidatorTrace(slot, role, vIdx)
			require.ErrorIs(t, err, errInFlight)
			require.False(t, late)
		})

		t.Run("validator not found on disk", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			vstore := registrystoragemocks.NewMockValidatorStore(ctrl)

			collector := New(zap.NewNop(), vstore, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)
			collector.lastEvictedSlot.Store(uint64(evictionSlot))

			trace, late, err := collector.getOrCreateValidatorTrace(slot, role, vIdx)
			require.NoError(t, err)
			require.True(t, late)
			require.NotNil(t, trace)
			roleTrace := trace.getOrCreate(slot, role)
			require.Equal(t, slot, roleTrace.Slot)
			require.Equal(t, role, roleTrace.Role)
		})

		t.Run("getValidatorDutiesFromDisk errors", func(t *testing.T) {
			innerErr := errors.New("error")
			dutyStore := &mockDutyTraceStore{err: innerErr}

			ctrl := gomock.NewController(t)
			vstore := registrystoragemocks.NewMockValidatorStore(ctrl)

			collector := New(zap.NewNop(), vstore, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)
			collector.lastEvictedSlot.Store(uint64(evictionSlot))

			trace, late, err := collector.getOrCreateValidatorTrace(slot, role, vIdx)
			require.ErrorIs(t, err, innerErr)
			require.False(t, late)
			require.Nil(t, trace)
			require.False(t, collector.inFlightValidator.Has(vIdx))
		})

		t.Run("success late message", func(t *testing.T) {
			ctrl := gomock.NewController(t)
			vstore := registrystoragemocks.NewMockValidatorStore(ctrl)

			collector := New(zap.NewNop(), vstore, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)

			_, _, err := collector.getOrCreateValidatorTrace(slot, role, vIdx)
			require.NoError(t, err)

			collector.evictValidatorTraces(slot)

			collector.inFlightValidator.Delete(vIdx)

			collector.lastEvictedSlot.Store(uint64(slot))
			trace, late, err := collector.getOrCreateValidatorTrace(slot, role, vIdx)
			require.NoError(t, err)
			require.True(t, late)
			require.NotNil(t, trace)
			roleTrace := trace.getOrCreate(slot, role)
			require.Equal(t, slot, roleTrace.Slot)
			require.Equal(t, role, roleTrace.Role)
		})
	})

	t.Run("get or create validator duty", func(t *testing.T) {
		dt := new(validatorDutyTrace)
		m := dt.getOrCreate(1, role)
		require.Equal(t, phase0.Slot(1), m.Slot)
		require.Equal(t, role, m.Role)
	})
}

func TestValidatorDutyTrace_toBNRole(t *testing.T) {
	tests := []struct {
		role spectypes.RunnerRole
		want spectypes.BeaconRole
		err  bool
	}{
		{spectypes.RoleProposer, spectypes.BNRoleProposer, false},
		{ssvtypes.RoleAggregator, spectypes.BNRoleAggregator, false},
		{ssvtypes.RoleSyncCommitteeContribution, spectypes.BNRoleSyncCommitteeContribution, false},
		{ssvtypes.RoleValidatorRegistration, ssvtypes.BNRoleValidatorRegistration, false},
		{spectypes.RoleVoluntaryExit, spectypes.BNRoleVoluntaryExit, false},
		{spectypes.RoleCommittee, spectypes.BNRoleUnknown, true},
		{spectypes.RolePTCAttester, spectypes.BNRolePTCAttester, false},
		{spectypes.RoleProposerPreferences, spectypes.BNRoleProposerPreferences, false},
	}

	for _, test := range tests {
		t.Run(test.role.String(), func(t *testing.T) {
			got, err := toBNRole(test.role)
			if !test.err {
				require.NoError(t, err)
			}
			require.Equal(t, test.want, got)
		})
	}
}

// typedPartialSigMessage encodes a validator-role packet of the given type with one entry per root.
func typedPartialSigMessage(identifier spectypes.MessageID, msgType spectypes.PartialSigMsgType, slot phase0.Slot, vIdx phase0.ValidatorIndex, signer spectypes.OperatorID, roots ...phase0.Root) *queue.SSVMessage {
	fakeSig := [96]byte{}
	msgs := &spectypes.PartialSignatureMessages{Type: msgType, Slot: slot}
	for _, root := range roots {
		msgs.Messages = append(msgs.Messages, &spectypes.PartialSignatureMessage{
			ValidatorIndex:   vIdx,
			Signer:           signer,
			PartialSignature: fakeSig[:],
			SigningRoot:      root,
		})
	}
	data, _ := msgs.Encode()
	return buildPartialSigMessage(identifier, data)
}

// The Gloas duties without a consensus phase are traced from their partial signatures alone: a PTC
// attestation under PTC_ATTESTER; a proposer's preferences, re-emissions included, and its builder request
// auth under PROPOSER_PREFERENCES, told apart by type. Their participants are the pre-consensus signers,
// request auth aside.
func TestValidatorDuty_GloasPartialSignatures(t *testing.T) {
	const (
		slot   = phase0.Slot(7)
		vIndex = phase0.ValidatorIndex(55)
	)
	collector := New(zap.NewNop(), nil, nil, nil, networkconfig.TestNetworkWithGloas(0).Beacon, nil, nil)

	ptcID := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), spectypes.RolePTCAttester)
	require.NoError(t, collector.Collect(t.Context(), typedPartialSigMessage(ptcID, spectypes.PTCAttesterPartialSig, slot, vIndex, 1, phase0.Root{0xa}), dummyVerify))

	ptc, err := collector.GetValidatorDuty(spectypes.BNRolePTCAttester, slot, vIndex)
	require.NoError(t, err)
	require.Equal(t, vIndex, ptc.Validator)
	require.Len(t, ptc.Pre, 1)
	require.Equal(t, spectypes.PTCAttesterPartialSig, ptc.Pre[0].Type)
	require.Equal(t, phase0.Root{0xa}, ptc.Pre[0].BeaconRoot)
	require.Equal(t, spectypes.OperatorID(1), ptc.Pre[0].Signer)
	require.Empty(t, ptc.Post)

	prefsID := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), spectypes.RoleProposerPreferences)
	require.NoError(t, collector.Collect(t.Context(), typedPartialSigMessage(prefsID, spectypes.ProposerPreferencesPartialSig, slot, vIndex, 1, phase0.Root{0xb}), dummyVerify))
	require.NoError(t, collector.Collect(t.Context(), typedPartialSigMessage(prefsID, spectypes.ProposerPreferencesPartialSig, slot, vIndex, 1, phase0.Root{0xc}), dummyVerify)) // re-emission
	require.NoError(t, collector.Collect(t.Context(), typedPartialSigMessage(prefsID, spectypes.RequestAuthPartialSig, slot, vIndex, 2, phase0.Root{0xd}), dummyVerify))

	prefs, err := collector.GetValidatorDuty(spectypes.BNRoleProposerPreferences, slot, vIndex)
	require.NoError(t, err)
	require.Len(t, prefs.Pre, 3)
	require.Equal(t, spectypes.ProposerPreferencesPartialSig, prefs.Pre[0].Type)
	require.Equal(t, spectypes.ProposerPreferencesPartialSig, prefs.Pre[1].Type)
	require.Equal(t, spectypes.RequestAuthPartialSig, prefs.Pre[2].Type)

	participants, err := collector.GetValidatorDecideds(spectypes.BNRoleProposerPreferences, slot, []phase0.ValidatorIndex{vIndex})
	require.NoError(t, err)
	require.Len(t, participants, 1)
	require.Equal(t, []spectypes.OperatorID{1}, participants[0].Signers, "a signer seen on request-auth alone did not take part in the preferences duty")

	participants, err = collector.GetValidatorDecideds(spectypes.BNRolePTCAttester, slot, []phase0.ValidatorIndex{vIndex})
	require.NoError(t, err)
	require.Equal(t, []spectypes.OperatorID{1}, participants[0].Signers)
}

// Validation admits request-auth packets that repeat recorded roots, next to a new one or within the
// packet: each signer's root is traced once, at its first sighting.
func TestValidatorDuty_RequestAuthRootsTracedOncePerSigner(t *testing.T) {
	const (
		slot   = phase0.Slot(7)
		vIndex = phase0.ValidatorIndex(55)
	)
	collector := New(zap.NewNop(), nil, nil, nil, networkconfig.TestNetworkWithGloas(0).Beacon, nil, nil)
	prefsID := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), spectypes.RoleProposerPreferences)
	rootA, rootB, rootC, rootD := phase0.Root{0xa}, phase0.Root{0xb}, phase0.Root{0xc}, phase0.Root{0xd}

	for _, roots := range [][]phase0.Root{
		{rootA, rootB},        // the batch
		{rootA, rootC},        // a recorded root next to a new one
		{rootD, rootD, rootB}, // a root repeated within the packet, and a recorded one
	} {
		require.NoError(t, collector.Collect(t.Context(), typedPartialSigMessage(prefsID, spectypes.RequestAuthPartialSig, slot, vIndex, 2, roots...), dummyVerify))
	}
	require.NoError(t, collector.Collect(t.Context(), typedPartialSigMessage(prefsID, spectypes.RequestAuthPartialSig, slot, vIndex, 3, rootA), dummyVerify))

	duty, err := collector.GetValidatorDuty(spectypes.BNRoleProposerPreferences, slot, vIndex)
	require.NoError(t, err)
	type traced struct {
		signer spectypes.OperatorID
		root   phase0.Root
	}
	got := make([]traced, 0, len(duty.Pre))
	for _, pre := range duty.Pre {
		require.Equal(t, spectypes.RequestAuthPartialSig, pre.Type)
		got = append(got, traced{pre.Signer, pre.BeaconRoot})
	}
	require.Equal(t, []traced{{2, rootA}, {2, rootB}, {2, rootC}, {2, rootD}, {3, rootA}}, got)
}

// A Gloas proposer's post-consensus packet carries two roots, the block's and the envelope's; both are
// traced, one entry each, under one signer.
func TestValidatorDuty_GloasProposerTwoRootPacket(t *testing.T) {
	const (
		slot   = phase0.Slot(7)
		vIndex = phase0.ValidatorIndex(55)
	)
	collector := New(zap.NewNop(), nil, nil, nil, networkconfig.TestNetworkWithGloas(0).Beacon, nil, nil)
	proposerID := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), spectypes.RoleProposer)
	blockRoot, envelopeRoot := phase0.Root{0xb1}, phase0.Root{0xe1}

	require.NoError(t, collector.Collect(t.Context(), typedPartialSigMessage(proposerID, spectypes.PostConsensusPartialSig, slot, vIndex, 3, blockRoot, envelopeRoot), dummyVerify))

	duty, err := collector.GetValidatorDuty(spectypes.BNRoleProposer, slot, vIndex)
	require.NoError(t, err)
	require.Len(t, duty.Post, 2)
	require.Equal(t, blockRoot, duty.Post[0].BeaconRoot)
	require.Equal(t, envelopeRoot, duty.Post[1].BeaconRoot)
	for _, post := range duty.Post {
		require.Equal(t, spectypes.OperatorID(3), post.Signer)
	}

	participants, err := collector.GetValidatorDecideds(spectypes.BNRoleProposer, slot, []phase0.ValidatorIndex{vIndex})
	require.NoError(t, err)
	require.Equal(t, []spectypes.OperatorID{3}, participants[0].Signers)
}

// A preferences trace, keyed by its proposal slot up to a lookahead ahead of its messages, survives the
// evictions of earlier slots and is flushed to disk once its own slot is evicted.
func TestCollector_FutureSlotTraceOutlivesEarlierEvictions(t *testing.T) {
	db, err := kv.NewInMemory(zap.NewNop(), basedb.Options{})
	require.NoError(t, err)
	dutyStore := store.New(db)
	_, vstore, _ := storage.NewSharesStorage(networkconfig.TestNetwork.Beacon, db, dummyGetFeeRecipient, nil)
	collector := New(zap.NewNop(), vstore, nil, dutyStore, networkconfig.TestNetworkWithGloas(0).Beacon, nil, nil)

	const (
		current = phase0.Slot(100)
		future  = current + 64
		vIndex  = phase0.ValidatorIndex(55)
	)
	prefsID := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), spectypes.RoleProposerPreferences)
	require.NoError(t, collector.Collect(t.Context(), typedPartialSigMessage(prefsID, spectypes.ProposerPreferencesPartialSig, future, vIndex, 1, phase0.Root{0xb}), dummyVerify))

	collector.evict(current)
	slots, found := collector.validatorTraces.Get(vIndex)
	require.True(t, found)
	_, inMemory := slots.Get(future)
	require.True(t, inMemory, "a future-slot trace survives the eviction of earlier slots")
	_, err = dutyStore.GetValidatorDuty(future, spectypes.BNRoleProposerPreferences, vIndex)
	require.ErrorIs(t, err, store.ErrNotFound)

	collector.evict(future + slotTTL)
	_, inMemory = slots.Get(future)
	require.False(t, inMemory)
	saved, err := dutyStore.GetValidatorDuty(future, spectypes.BNRoleProposerPreferences, vIndex)
	require.NoError(t, err)
	require.Len(t, saved.Pre, 1)
}

// The request-auth round runs ahead of the preferences and outlives a failed build, so a preferences trace
// may hold request auth alone. Such a duty reports no participants entry, in memory or on disk, rather
// than an empty one.
func TestValidatorDecideds_RequestAuthOnlyPreferencesReportNothing(t *testing.T) {
	db, err := kv.NewInMemory(zap.NewNop(), basedb.Options{})
	require.NoError(t, err)
	_, vstore, _ := storage.NewSharesStorage(networkconfig.TestNetwork.Beacon, db, dummyGetFeeRecipient, nil)
	collector := New(zap.NewNop(), vstore, nil, store.New(db), networkconfig.TestNetworkWithGloas(0).Beacon, nil, nil)

	const (
		slot          = phase0.Slot(7)
		authOnly      = phase0.ValidatorIndex(55)
		withPrefs     = phase0.ValidatorIndex(56)
		prefsSigner   = spectypes.OperatorID(1)
		builderSigner = spectypes.OperatorID(2)
	)
	prefsID := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), spectypes.RoleProposerPreferences)
	require.NoError(t, collector.Collect(t.Context(), typedPartialSigMessage(prefsID, spectypes.RequestAuthPartialSig, slot, authOnly, builderSigner, phase0.Root{0xa}), dummyVerify))
	require.NoError(t, collector.Collect(t.Context(), typedPartialSigMessage(prefsID, spectypes.RequestAuthPartialSig, slot, withPrefs, builderSigner, phase0.Root{0xb}), dummyVerify))
	require.NoError(t, collector.Collect(t.Context(), typedPartialSigMessage(prefsID, spectypes.ProposerPreferencesPartialSig, slot, withPrefs, prefsSigner, phase0.Root{0xc}), dummyVerify))

	want := []ParticipantsRangeIndexEntry{{Slot: slot, Index: withPrefs, Signers: []spectypes.OperatorID{prefsSigner}}}

	inMemory, err := collector.GetValidatorDecideds(spectypes.BNRoleProposerPreferences, slot, []phase0.ValidatorIndex{authOnly, withPrefs})
	require.NoError(t, err)
	require.Equal(t, want, inMemory)

	collector.evict(slot + slotTTL)
	onDisk, err := collector.GetAllValidatorDecideds(spectypes.BNRoleProposerPreferences, slot)
	require.NoError(t, err)
	require.Equal(t, want, onDisk)
}

func TestCollector_newPartialSigVerifyCtx_EmptyMessages(t *testing.T) {
	collector := &Collector{logger: zap.NewNop()}
	msg := &queue.SSVMessage{
		SSVMessage: &spectypes.SSVMessage{
			MsgID: ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), ssvtypes.RoleAggregator),
		},
	}
	pSigMessages := &spectypes.PartialSignatureMessages{
		Slot:     12,
		Messages: nil,
	}

	var got partialSigVerifyCtx
	require.NotPanics(t, func() {
		got = collector.newPartialSigVerifyCtx(msg, pSigMessages)
	})

	require.Equal(t, ssvtypes.RoleAggregator, got.runnerRole)
	require.Equal(t, phase0.Slot(12), got.slot)
	require.Zero(t, got.signer)
	require.Zero(t, got.root)
	require.Zero(t, got.partialMsgsSize)
}

func TestCollector_Collect_WrapVerifyPartialSigErrForValidator(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)

	core, recorded := observer.New(zap.DebugLevel)
	logger := zap.New(core)

	const (
		slot         = phase0.Slot(12)
		signer       = spectypes.OperatorID(7)
		knownIndex   = phase0.ValidatorIndex(11)
		missingIndex = phase0.ValidatorIndex(12)
	)

	verifyErr := errors.New("verify boom")
	root := phase0.Root{1, 2, 3}
	otherRoot := phase0.Root{4, 5, 6}
	fakeSig := [96]byte{}

	validators := registrystoragemocks.NewMockValidatorStore(ctrl)
	validators.EXPECT().ValidatorByIndex(knownIndex).Return(&ssvtypes.SSVShare{}, true)
	validators.EXPECT().ValidatorByIndex(missingIndex).Return(nil, false)

	collector := New(logger, validators, nil, new(mockDutyTraceStore), networkconfig.TestNetwork.Beacon, nil, nil)
	msgID := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), ssvtypes.RoleAggregator)
	pSigMessages := &spectypes.PartialSignatureMessages{
		Type: spectypes.PostConsensusPartialSig,
		Slot: slot,
		Messages: []*spectypes.PartialSignatureMessage{
			{
				ValidatorIndex:   knownIndex,
				Signer:           signer,
				PartialSignature: fakeSig[:],
				SigningRoot:      root,
			},
			{
				ValidatorIndex:   missingIndex,
				Signer:           signer,
				PartialSignature: fakeSig[:],
				SigningRoot:      otherRoot,
			},
		},
	}

	data, err := pSigMessages.Encode()
	require.NoError(t, err)

	err = collector.Collect(t.Context(), buildPartialSigMessage(msgID, data), func(*spectypes.PartialSignatureMessages) error {
		return verifyErr
	})
	require.ErrorIs(t, err, verifyErr)
	require.ErrorContains(t, err, "verify partial sig")
	require.ErrorContains(t, err, fmt.Sprintf("slot=%d", slot))
	require.ErrorContains(t, err, fmt.Sprintf("runner_role=%d", ssvtypes.RoleAggregator))
	require.ErrorContains(t, err, fmt.Sprintf("signer=%d", signer))
	require.ErrorContains(t, err, fmt.Sprintf("root=%x", root))
	require.ErrorContains(t, err, "partial_msgs=2")
	require.ErrorContains(t, err, fmt.Sprintf("missing_first_validator_index=%d", missingIndex))
	require.ErrorContains(t, err, "missing_validator_index_count=1")

	logs := recorded.FilterMessage("❌ verify partial sig failed").All()
	require.Len(t, logs, 1)
	fields := logs[0].ContextMap()
	require.EqualValues(t, 2, fields["partial_msgs_count"])
	require.EqualValues(t, missingIndex, fields["missing_first_validator_index"])
	require.EqualValues(t, 1, fields["missing_validator_index_count"])
}

func TestCollector_Collect_WrapVerifyPartialSigErrForCommittee(t *testing.T) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)

	core, recorded := observer.New(zap.DebugLevel)
	logger := zap.New(core)

	const (
		slot         = phase0.Slot(14)
		signer       = spectypes.OperatorID(9)
		missingIndex = phase0.ValidatorIndex(21)
	)

	verifyErr := errors.New("verify boom")
	root := phase0.Root{9, 8, 7}
	fakeSig := [96]byte{}

	validators := registrystoragemocks.NewMockValidatorStore(ctrl)
	validators.EXPECT().ValidatorByIndex(missingIndex).Return(nil, false)

	collector := New(logger, validators, nil, new(mockDutyTraceStore), networkconfig.TestNetwork.Beacon, nil, nil)
	msgID := ssvtestingutils.NewMsgID([4]byte{}, []byte("committee_pk"), spectypes.RoleCommittee)
	var committeeID spectypes.CommitteeID
	copy(committeeID[:], msgID.GetDutyExecutorID()[16:])

	pSigMessages := &spectypes.PartialSignatureMessages{
		Type: spectypes.PostConsensusPartialSig,
		Slot: slot,
		Messages: []*spectypes.PartialSignatureMessage{
			{
				ValidatorIndex:   missingIndex,
				Signer:           signer,
				PartialSignature: fakeSig[:],
				SigningRoot:      root,
			},
		},
	}

	data, err := pSigMessages.Encode()
	require.NoError(t, err)

	err = collector.Collect(t.Context(), buildPartialSigMessage(msgID, data), func(*spectypes.PartialSignatureMessages) error {
		return verifyErr
	})
	require.ErrorIs(t, err, verifyErr)
	require.ErrorContains(t, err, "verify partial sig")
	require.ErrorContains(t, err, fmt.Sprintf("slot=%d", slot))
	require.ErrorContains(t, err, fmt.Sprintf("committee_id=%x", committeeID))
	require.ErrorContains(t, err, fmt.Sprintf("signer=%d", signer))
	require.ErrorContains(t, err, fmt.Sprintf("root=%x", root))
	require.ErrorContains(t, err, "partial_msgs=1")
	require.ErrorContains(t, err, fmt.Sprintf("missing_first_validator_index=%d", missingIndex))
	require.ErrorContains(t, err, "missing_validator_index_count=1")

	logs := recorded.FilterMessage("❌ verify partial sig failed").All()
	require.Len(t, logs, 1)
	fields := logs[0].ContextMap()
	require.Equal(t, fmt.Sprintf("%x", committeeID), fields["committee_id"])
	require.EqualValues(t, 1, fields["partial_msgs_count"])
	require.EqualValues(t, missingIndex, fields["missing_first_validator_index"])
	require.EqualValues(t, 1, fields["missing_validator_index_count"])
}

func TestCollector_lateMessage(t *testing.T) {
	ctrl := gomock.NewController(t)
	vstore := registrystoragemocks.NewMockValidatorStore(ctrl)
	dutyStore := new(mockDutyTraceStore)

	t.Run("late message in flight", func(t *testing.T) {
		core, logs := observer.New(zap.DebugLevel)
		logger := zap.New(core)
		collector := New(logger, vstore, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)

		msgID := ssvtestingutils.NewMsgID(spectypes.DomainType{1}, []byte{1}, spectypes.RoleCommittee)

		msg := &queue.SSVMessage{
			SSVMessage: &spectypes.SSVMessage{
				MsgType: spectypes.SSVConsensusMsgType,
				MsgID:   spectypes.MessageID{1},
			},
			Body: &specqbft.Message{
				Height:     1,
				MsgType:    specqbft.RoundChangeMsgType,
				Identifier: msgID[:],
			},
		}

		var committeeID spectypes.CommitteeID
		copy(committeeID[:], msgID.GetDutyExecutorID()[16:])
		collector.inFlightCommittee.Set(committeeTraceKey{id: committeeID, role: spectypes.RoleCommittee}, struct{}{})
		collector.lastEvictedSlot.Store(uint64(1))

		go func() {
			time.Sleep(time.Millisecond * 400)
			collector.inFlightCommittee.Delete(committeeTraceKey{id: committeeID, role: spectypes.RoleCommittee})
		}()

		dutyStore.err = errors.New("error")
		collector.collectLateMessage(t.Context(), msg, nil)

		require.Equal(t, 1, len(logs.All()))
		entry := logs.All()[0]
		require.Equal(t, "collect late message", entry.Message)
		err := entry.Context[0].Interface.(error)
		require.ErrorIs(t, err, dutyStore.err)
	})

	t.Run("late message in flight exhausted retries", func(t *testing.T) {
		core, logs := observer.New(zap.DebugLevel)
		logger := zap.New(core)
		collector := New(logger, vstore, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)

		msgID := ssvtestingutils.NewMsgID(spectypes.DomainType{1}, []byte{1}, spectypes.RoleCommittee)

		msg := &queue.SSVMessage{
			SSVMessage: &spectypes.SSVMessage{
				MsgType: spectypes.SSVConsensusMsgType,
				MsgID:   spectypes.MessageID{1},
			},
			Body: &specqbft.Message{
				Height:     1,
				MsgType:    specqbft.RoundChangeMsgType,
				Identifier: msgID[:],
			},
		}

		var committeeID spectypes.CommitteeID
		copy(committeeID[:], msgID.GetDutyExecutorID()[16:])
		collector.inFlightCommittee.Set(committeeTraceKey{id: committeeID, role: spectypes.RoleCommittee}, struct{}{})
		collector.lastEvictedSlot.Store(uint64(1))
		collector.collectLateMessage(t.Context(), msg, nil)

		require.Equal(t, 2, len(logs.All()))

		entry1 := logs.All()[0]
		require.Equal(t, "exhausted retries for late message", entry1.Message)
		require.Equal(t, zap.Int("tries", 3), entry1.Context[1])

		entry2 := logs.All()[1]
		require.Equal(t, "collect late message", entry2.Message)
		require.Equal(t, zap.Error(errors.New("in flight")), entry2.Context[0])
	})

	t.Run("success", func(t *testing.T) {
		core, logs := observer.New(zap.DebugLevel)
		logger := zap.New(core)
		collector := New(logger, vstore, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)

		msg := &queue.SSVMessage{
			SSVMessage: &spectypes.SSVMessage{
				MsgType: spectypes.SSVConsensusMsgType,
				MsgID:   spectypes.MessageID{1},
			},
		}

		collector.collectLateMessage(t.Context(), msg, nil)

		require.Equal(t, 0, len(logs.All()))
	})
}

// buildInFlightLateMsg returns a committee message whose trace is already marked
// in-flight on c, so collect() returns errInFlight and collectLateMessage stays in
// its retry loop until ctx is canceled (or the retries exhaust ~3s later) — giving
// a late-collect goroutine that is reliably still running.
func buildInFlightLateMsg(c *Collector) *queue.SSVMessage {
	msgID := ssvtestingutils.NewMsgID(spectypes.DomainType{1}, []byte{1}, spectypes.RoleCommittee)
	var committeeID spectypes.CommitteeID
	copy(committeeID[:], msgID.GetDutyExecutorID()[16:])
	c.inFlightCommittee.Set(committeeTraceKey{id: committeeID, role: spectypes.RoleCommittee}, struct{}{})
	c.lastEvictedSlot.Store(uint64(1))
	return &queue.SSVMessage{
		SSVMessage: &spectypes.SSVMessage{
			MsgType: spectypes.SSVConsensusMsgType,
			MsgID:   spectypes.MessageID{1},
		},
		Body: &specqbft.Message{
			Height:     1,
			MsgType:    specqbft.RoundChangeMsgType,
			Identifier: msgID[:],
		},
	}
}

// TestCollector_stopLateCollect covers the shutdown coordination between
// collectLateAsync (which Collect uses to retry late messages off the hot path) and
// stopLateCollect (which Start calls once ctx is canceled, before returning, so the
// caller can close the DB without racing a late write).
func TestCollector_stopLateCollect(t *testing.T) {
	ctrl := gomock.NewController(t)
	vstore := registrystoragemocks.NewMockValidatorStore(ctrl)
	dutyStore := new(mockDutyTraceStore)

	newCollector := func() *Collector {
		return New(zap.NewNop(), vstore, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)
	}

	t.Run("waits for in-flight late goroutine", func(t *testing.T) {
		c := newCollector()
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		// collectLateAsync does lateWG.Add(1) synchronously, so the retry goroutine
		// is tracked by the time this returns. It stays in-flight until we cancel.
		c.collectLateAsync(ctx, buildInFlightLateMsg(c), nil)

		stopped := make(chan struct{})
		go func() {
			c.stopLateCollect()
			close(stopped)
		}()

		// stopLateCollect must block while the late goroutine is still running.
		select {
		case <-stopped:
			t.Fatal("stopLateCollect returned before the in-flight late goroutine finished")
		case <-time.After(200 * time.Millisecond):
		}

		cancel() // release the late goroutine

		select {
		case <-stopped:
		case <-time.After(5 * time.Second):
			t.Fatal("stopLateCollect did not return after the late goroutine exited")
		}
	})

	t.Run("drops late collects after close", func(t *testing.T) {
		c := newCollector()
		c.stopLateCollect() // begin shutdown with no in-flight work

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		// A spawn after close must be dropped, not tracked — otherwise it could
		// outlive (and write to) a closed DB. Were it spawned, this in-flight message
		// would keep a goroutine busy ~3s and the join below would time out.
		c.collectLateAsync(ctx, buildInFlightLateMsg(c), nil)

		joined := make(chan struct{})
		go func() {
			c.stopLateCollect()
			close(joined)
		}()
		select {
		case <-joined:
		case <-time.After(2 * time.Second):
			t.Fatal("collectLateAsync spawned a tracked goroutine after close")
		}
	})

	t.Run("concurrent spawns race shutdown", func(t *testing.T) {
		c := newCollector()
		ctx := t.Context()
		// A bodyless consensus message returns from collect() immediately, keeping
		// this focused on the lateWG.Add/Wait coordination that -race validates.
		msg := &queue.SSVMessage{
			SSVMessage: &spectypes.SSVMessage{
				MsgType: spectypes.SSVConsensusMsgType,
				MsgID:   spectypes.MessageID{1},
			},
		}

		var spawners sync.WaitGroup
		for i := 0; i < 200; i++ {
			spawners.Add(1)
			go func() {
				defer spawners.Done()
				c.collectLateAsync(ctx, msg, nil)
			}()
		}
		c.stopLateCollect() // races the spawners; -race validates Add against Wait
		spawners.Wait()
	})
}

func TestEvict(t *testing.T) {
	t.Run("evict updates last evicted slot", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		vstore := registrystoragemocks.NewMockValidatorStore(ctrl)
		dutyStore := new(mockDutyTraceStore)

		slot := phase0.Slot(10)

		collector := New(zap.NewNop(), vstore, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)
		collector.evict(slot)

		threshold := slot - slotTTL
		require.Equal(t, uint64(threshold), collector.lastEvictedSlot.Load())
	})

	t.Run("evict waits for slot slotTTL", func(t *testing.T) {
		collector := New(zap.NewNop(), registrystoragemocks.NewMockValidatorStore(gomock.NewController(t)), nil, new(mockDutyTraceStore), networkconfig.TestNetwork.Beacon, nil, nil)

		for slot := phase0.Slot(0); slot < slotTTL; slot++ {
			collector.evict(slot)
			require.Zero(t, collector.lastEvictedSlot.Load(), "slot %d", slot)
		}
	})

	t.Run("evict flushes the slots of skipped ticks", func(t *testing.T) {
		db, err := kv.NewInMemory(zap.NewNop(), basedb.Options{})
		require.NoError(t, err)
		dutyStore := store.New(db)
		collector := New(zap.NewNop(), registrystoragemocks.NewMockValidatorStore(gomock.NewController(t)), nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)

		committeeID := spectypes.CommitteeID{1}
		slots := []phase0.Slot{10, 11, 12}
		for _, slot := range slots {
			_, _, err := collector.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleCommittee)
			require.NoError(t, err)
		}

		collector.evict(10 + slotTTL)
		collector.evict(12 + slotTTL) // the tick that would flush slot 11 was skipped

		for _, slot := range slots {
			_, err := dutyStore.GetCommitteeDuty(slot, spectypes.RoleCommittee, committeeID)
			require.NoError(t, err, "slot %d", slot)
		}
	})
}

func TestCollector_GetCommitteeID(t *testing.T) {
	slot := phase0.Slot(10)

	ctrl := gomock.NewController(t)
	vstore := registrystoragemocks.NewMockValidatorStore(ctrl)
	dutyStore := new(mockDutyTraceStore)

	collector := New(zap.NewNop(), vstore, nil, dutyStore, networkconfig.TestNetwork.Beacon, nil, nil)

	slotToCommittee := hashmap.New[phase0.Slot, spectypes.CommitteeID]()
	slotToCommittee.Set(slot, spectypes.CommitteeID{1})
	collector.validatorIndexToCommitteeLinks.Set(phase0.ValidatorIndex(1), slotToCommittee)

	committeeID, err := collector.GetCommitteeID(slot, phase0.ValidatorIndex(1))
	require.NoError(t, err)
	require.Equal(t, committeeID, spectypes.CommitteeID{1})
}

func TestCollector_PublishDecidedsToListener(t *testing.T) {
	logger := zap.NewNop()
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish)

	const (
		slot      = phase0.Slot(100)
		vIndex1   = phase0.ValidatorIndex(10)
		vIndex2   = phase0.ValidatorIndex(20)
		operator1 = spectypes.OperatorID(1)
		operator2 = spectypes.OperatorID(2)
		operator3 = spectypes.OperatorID(3)
		operator4 = spectypes.OperatorID(4)
	)

	identifier := ssvtestingutils.NewMsgID([4]byte{}, []byte("committee_pk"), spectypes.RoleCommittee)
	var committeeID spectypes.CommitteeID
	copy(committeeID[:], identifier.GetDutyExecutorID()[16:])

	committee := &storage.Committee{
		ID:        committeeID,
		Operators: []spectypes.OperatorID{operator1, operator2, operator3, operator4}, // 4 operators = need 3 for quorum
	}

	var validatorPK1 spectypes.ValidatorPK
	copy(validatorPK1[:], []byte("validator_pk_1_padded_to_48_bytes_exactly_here"))
	var validatorPK2 spectypes.ValidatorPK
	copy(validatorPK2[:], []byte("validator_pk_2_padded_to_48_bytes_exactly_here"))

	share1 := &ssvtypes.SSVShare{}
	share1.ValidatorPubKey = validatorPK1
	share2 := &ssvtypes.SSVShare{}
	share2.ValidatorPubKey = validatorPK2

	validators := registrystoragemocks.NewMockValidatorStore(ctrl)
	validators.EXPECT().Committee(committeeID).Return(committee, true).AnyTimes()
	validators.EXPECT().ValidatorByIndex(vIndex1).Return(share1, true).AnyTimes()
	validators.EXPECT().ValidatorByIndex(vIndex2).Return(share2, true).AnyTimes()

	listener := &mockDecidedListener{}
	dutyStore := new(mockDutyTraceStore)
	collector := New(logger, validators, nil, dutyStore, networkconfig.TestNetwork.Beacon, listener.OnDecided, nil)

	signingRoot := [32]byte{1, 2, 3, 4, 5}
	fakeSig := [96]byte{}

	t.Run("first validator reaches quorum", func(t *testing.T) {
		listener.Reset()

		// Pre-derive attester root so classification is active
		trace, _, err := collector.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleCommittee)
		require.NoError(t, err)
		trace.addPostConsensusRole(signingRoot, spectypes.BNRoleAttester)

		// Send partial signatures from 3 operators for validator1 (reaches quorum)
		// Send each operator's signature separately
		operators := []spectypes.OperatorID{operator1, operator2, operator3}
		for _, op := range operators {
			partSigMessages := &spectypes.PartialSignatureMessages{
				Slot: slot,
				Messages: []*spectypes.PartialSignatureMessage{
					{ValidatorIndex: vIndex1, Signer: op, PartialSignature: fakeSig[:], SigningRoot: signingRoot},
				},
			}

			partSigMessagesData, err := partSigMessages.Encode()
			require.NoError(t, err)

			partSigMsg := buildPartialSigMessage(identifier, partSigMessagesData)
			err = collector.Collect(t.Context(), partSigMsg, dummyVerify)
			require.NoError(t, err)
		}

		// Verify listener was called once (after reaching quorum)
		calls := listener.GetCalls()
		require.Len(t, calls, 1)

		// Verify the call has correct data
		call := calls[0]
		assert.Equal(t, vIndex1, call.Index)
		assert.Equal(t, slot, call.Slot)
		assert.Equal(t, spectypes.BNRoleAttester, call.Role)
		assert.ElementsMatch(t, []spectypes.OperatorID{operator1, operator2, operator3}, call.Signers)
	})

	t.Run("additional signers don't trigger duplicate publication", func(t *testing.T) {
		listener.Reset()

		// Send signature from 4th operator for same validator1 (should not trigger new publication)
		partSigMessages := &spectypes.PartialSignatureMessages{
			Slot: slot,
			Messages: []*spectypes.PartialSignatureMessage{
				{ValidatorIndex: vIndex1, Signer: operator4, PartialSignature: fakeSig[:], SigningRoot: signingRoot},
			},
		}

		partSigMessagesData, err := partSigMessages.Encode()
		require.NoError(t, err)

		partSigMsg := buildPartialSigMessage(identifier, partSigMessagesData)
		err = collector.Collect(t.Context(), partSigMsg, dummyVerify)
		require.NoError(t, err)

		// Verify listener was NOT called (deduplication working)
		calls := listener.GetCalls()
		require.Len(t, calls, 0)
	})

	t.Run("second validator reaches quorum", func(t *testing.T) {
		listener.Reset()

		// Prepare roots for the same committee at the slot
		trace, _, err := collector.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleCommittee)
		require.NoError(t, err)
		trace.addPostConsensusRole(signingRoot, spectypes.BNRoleAttester)

		// Send partial signatures from 3 operators for validator2 (reaches quorum)
		operators := []spectypes.OperatorID{operator1, operator2, operator3}
		for _, op := range operators {
			partSigMessages := &spectypes.PartialSignatureMessages{
				Slot: slot,
				Messages: []*spectypes.PartialSignatureMessage{
					{ValidatorIndex: vIndex2, Signer: op, PartialSignature: fakeSig[:], SigningRoot: signingRoot},
				},
			}

			partSigMessagesData, err := partSigMessages.Encode()
			require.NoError(t, err)

			partSigMsg := buildPartialSigMessage(identifier, partSigMessagesData)
			err = collector.Collect(t.Context(), partSigMsg, dummyVerify)
			require.NoError(t, err)
		}

		// Verify listener was called once for the new validator
		calls := listener.GetCalls()
		require.Len(t, calls, 1)

		// Verify the call has correct data for validator2
		call := calls[0]
		assert.Equal(t, vIndex2, call.Index)
		assert.Equal(t, slot, call.Slot)
		assert.Equal(t, spectypes.BNRoleAttester, call.Role)
		assert.ElementsMatch(t, []spectypes.OperatorID{operator1, operator2, operator3}, call.Signers)
	})

	t.Run("insufficient signers don't trigger publication", func(t *testing.T) {
		listener.Reset()

		// Prepare roots for slot+1 as well
		trace, _, err := collector.getOrCreateCommitteeTrace(slot+1, committeeID, spectypes.RoleCommittee)
		require.NoError(t, err)
		trace.addPostConsensusRole(signingRoot, spectypes.BNRoleAttester)

		// Send partial signatures from only 2 operators for a new validator (below quorum)
		operators := []spectypes.OperatorID{operator1, operator2}
		for _, op := range operators {
			partSigMessages := &spectypes.PartialSignatureMessages{
				Slot: slot + 1, // Different slot to avoid conflicts
				Messages: []*spectypes.PartialSignatureMessage{
					{ValidatorIndex: vIndex1, Signer: op, PartialSignature: fakeSig[:], SigningRoot: signingRoot},
				},
			}

			partSigMessagesData, err := partSigMessages.Encode()
			require.NoError(t, err)

			partSigMsg := buildPartialSigMessage(identifier, partSigMessagesData)
			err = collector.Collect(t.Context(), partSigMsg, dummyVerify)
			require.NoError(t, err)
		}

		// Verify listener was NOT called (insufficient quorum)
		calls := listener.GetCalls()
		require.Len(t, calls, 0)
	})
}

// mockDecidedListener captures calls to OnDecided for testing
type mockDecidedListener struct {
	calls []DecidedInfo
	mu    sync.Mutex
}

func (m *mockDecidedListener) OnDecided(msg DecidedInfo) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = append(m.calls, msg)
}

func (m *mockDecidedListener) GetCalls() []DecidedInfo {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]DecidedInfo{}, m.calls...)
}

func (m *mockDecidedListener) Reset() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls = nil
}

type mockDutyTraceStore struct {
	err                     error
	committeeDutyTrace      *traces.CommitteeDutyTrace
	saveCommitteeDutyLinkFn func(slot phase0.Slot, index phase0.ValidatorIndex, id spectypes.CommitteeID) error
	scheduled               map[phase0.Slot]map[phase0.ValidatorIndex]rolemask.Mask
}

func (m *mockDutyTraceStore) SaveCommitteeDuties(slot phase0.Slot, role spectypes.RunnerRole, duties []*traces.CommitteeDutyTrace) (int, error) {
	if m.err != nil {
		return 0, m.err
	}
	return len(duties), nil
}

func (m *mockDutyTraceStore) SaveCommitteeDutyLink(slot phase0.Slot, index phase0.ValidatorIndex, id spectypes.CommitteeID) error {
	if m.saveCommitteeDutyLinkFn != nil {
		return m.saveCommitteeDutyLinkFn(slot, index, id)
	}
	return m.err
}

func (m *mockDutyTraceStore) SaveCommitteeDutyLinks(slot phase0.Slot, linkMap map[phase0.ValidatorIndex]spectypes.CommitteeID) error {
	return m.err
}

func (m *mockDutyTraceStore) SaveCommitteeDuty(role spectypes.RunnerRole, duty *traces.CommitteeDutyTrace) error {
	return m.err
}

func (m *mockDutyTraceStore) GetCommitteeDuty(slot phase0.Slot, role spectypes.RunnerRole, committeeID spectypes.CommitteeID) (*traces.CommitteeDutyTrace, error) {
	if role != spectypes.RoleCommittee {
		return nil, ErrNotFound
	}
	return m.committeeDutyTrace, m.err
}

func (m *mockDutyTraceStore) GetCommitteeDuties(slot phase0.Slot, roles ...spectypes.RunnerRole) ([]*traces.CommitteeDutyTrace, error) {
	return nil, m.err
}

func (m *mockDutyTraceStore) SaveValidatorDuties(duties []*traces.ValidatorDutyTrace) (int, error) {
	if m.err != nil {
		return 0, m.err
	}
	return len(duties), nil
}

func (m *mockDutyTraceStore) SaveValidatorDuty(duty *traces.ValidatorDutyTrace) error {
	return m.err
}

func (m *mockDutyTraceStore) GetValidatorDuty(slot phase0.Slot, role spectypes.BeaconRole, index phase0.ValidatorIndex) (*traces.ValidatorDutyTrace, error) {
	return nil, m.err
}

func (m *mockDutyTraceStore) GetValidatorDuties(role spectypes.BeaconRole, slot phase0.Slot) ([]*traces.ValidatorDutyTrace, error) {
	return nil, m.err
}

func (m *mockDutyTraceStore) GetCommitteeDutyLink(slot phase0.Slot, index phase0.ValidatorIndex) (spectypes.CommitteeID, error) {
	return spectypes.CommitteeID{}, m.err
}

func (m *mockDutyTraceStore) GetCommitteeDutyLinks(slot phase0.Slot) ([]*traces.CommitteeDutyLink, error) {
	return nil, m.err
}

func (m *mockDutyTraceStore) SaveScheduled(slot phase0.Slot, schedule map[phase0.ValidatorIndex]rolemask.Mask) error {
	if m.scheduled == nil {
		m.scheduled = make(map[phase0.Slot]map[phase0.ValidatorIndex]rolemask.Mask)
	}
	copied := make(map[phase0.ValidatorIndex]rolemask.Mask, len(schedule))
	maps.Copy(copied, schedule)
	m.scheduled[slot] = copied
	return m.err
}

func (m *mockDutyTraceStore) GetScheduled(slot phase0.Slot) (map[phase0.ValidatorIndex]rolemask.Mask, error) {
	if m.scheduled == nil {
		return nil, m.err
	}
	sched, ok := m.scheduled[slot]
	if !ok {
		return nil, m.err
	}
	copyMap := make(map[phase0.ValidatorIndex]rolemask.Mask, len(sched))
	maps.Copy(copyMap, sched)
	return copyMap, m.err
}

// A justification with no signers must be skipped, not indexed.
func TestCollector_JustificationWithoutSigners(t *testing.T) {
	ctrl := gomock.NewController(t)
	validators := registrystoragemocks.NewMockValidatorStore(ctrl)
	validators.EXPECT().Committee(gomock.Any()).Return(&storage.Committee{Operators: []spectypes.OperatorID{1, 2, 3, 4}}, true).AnyTimes()
	validators.EXPECT().ValidatorIndex(gomock.Any()).Return(phase0.ValidatorIndex(1), true).AnyTimes()

	db, err := kv.NewInMemory(zap.NewNop(), basedb.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	collector := New(zap.NewNop(), validators, mockclient{}, store.New(db), networkconfig.TestNetwork.Beacon, func(DecidedInfo) {}, nil)

	id := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), spectypes.RoleCommittee)
	signerless := justificationSignedBy(nil, nil)

	for _, msgType := range []specqbft.MessageType{specqbft.ProposalMsgType, specqbft.RoundChangeMsgType} {
		msg := buildConsensusMsg(id, msgType, 10, nil)
		body := msg.Body.(*specqbft.Message)
		body.RoundChangeJustification = [][]byte{signerless}
		body.PrepareJustification = [][]byte{signerless}
		require.NoError(t, collector.Collect(t.Context(), msg, nil), "msgType=%d", msgType)
	}

	// Depth 2: a signed round change justification that itself carries a
	// signerless prepare.
	// createProposalTrace -> decodeJustificationWithRoundChanges ->
	// createRoundChangeTrace -> decodeJustificationWithPrepares.
	const nestedSlot = 11
	msg := buildConsensusMsg(id, specqbft.ProposalMsgType, nestedSlot, nil)
	body := msg.Body.(*specqbft.Message)
	body.RoundChangeJustification = [][]byte{justificationSignedBy([]spectypes.OperatorID{1}, [][]byte{signerless})}
	body.PrepareJustification = nil
	require.NotPanics(t, func() { require.NoError(t, collector.Collect(t.Context(), msg, nil)) })

	var committeeID spectypes.CommitteeID
	copy(committeeID[:], id.GetDutyExecutorID()[16:])
	duty, err := collector.GetCommitteeDuty(nestedSlot, committeeID, spectypes.RoleCommittee)
	require.NoError(t, err)
	require.Len(t, duty.Rounds, 1)
	require.NotNil(t, duty.Rounds[0].ProposalTrace)
	rcs := duty.Rounds[0].ProposalTrace.RoundChanges
	require.Len(t, rcs, 1)
	require.Equal(t, spectypes.OperatorID(1), rcs[0].Signer)
	require.Empty(t, rcs[0].PrepareMessages)
}

// A message that panics mid-processing must cost only itself: Collect returns an error, the trace lock and
// any late in-flight key are released, and the next message for the same duty is collected.
func TestCollector_RecoversFromPanickingMessage(t *testing.T) {
	const slot = phase0.Slot(10)
	id := ssvtestingutils.NewMsgID([4]byte{}, []byte("pk"), spectypes.RoleCommittee)
	var committeeID spectypes.CommitteeID
	copy(committeeID[:], id.GetDutyExecutorID()[16:])
	key := committeeTraceKey{id: committeeID, role: spectypes.RoleCommittee}

	for _, late := range []bool{false, true} {
		t.Run(fmt.Sprintf("late=%v", late), func(t *testing.T) {
			db, err := kv.NewInMemory(zap.NewNop(), basedb.Options{})
			require.NoError(t, err)
			t.Cleanup(func() { _ = db.Close() })
			collector := New(zap.NewNop(), nil, mockclient{}, store.New(db), networkconfig.TestNetwork.Beacon, func(DecidedInfo) {}, nil)
			if late {
				collector.lastEvictedSlot.Store(uint64(slot))
			}

			// No SignedSSVMessage: the committee path dereferences it while holding the trace lock.
			bad := buildConsensusMsg(id, specqbft.PrepareMsgType, slot, nil)
			bad.SignedSSVMessage = nil
			require.NotPanics(t, func() {
				require.ErrorContains(t, collector.collect(t.Context(), bad, nil), "collect panicked")
			})
			_, inFlight := collector.inFlightCommittee.Get(key)
			require.False(t, inFlight)

			require.NoError(t, collector.collect(t.Context(), buildConsensusMsg(id, specqbft.PrepareMsgType, slot, nil), nil))
			if !late {
				trace, _, err := collector.getOrCreateCommitteeTrace(slot, committeeID, spectypes.RoleCommittee)
				require.NoError(t, err)
				require.Len(t, trace.Rounds, 1)
				require.Len(t, trace.Rounds[0].Prepares, 1)
			}
		})
	}
}
