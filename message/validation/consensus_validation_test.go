package validation

import (
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	specqbft "github.com/ssvlabs/ssv-spec/qbft"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"github.com/stretchr/testify/require"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/protocol/v2/qbft/roundtimer"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/ssvtestingutils"
)

func TestMessageValidator_currentEstimatedRound(t *testing.T) {
	netCfg := networkconfig.TestNetwork
	tt := []struct {
		name         string
		role         spectypes.RunnerRole
		timeIntoSlot time.Duration
		want         specqbft.Round
	}{
		{
			name:         "0s - expected first round",
			role:         spectypes.RoleProposer,
			timeIntoSlot: 0,
			want:         specqbft.FirstRound,
		},
		{
			name:         "DefaultProposerQuickTimeout/2 - expected first round",
			role:         spectypes.RoleProposer,
			timeIntoSlot: roundtimer.DefaultProposerQuickTimeout / 2,
			want:         specqbft.FirstRound,
		},
		{
			name:         "DefaultProposerQuickTimeout - expected first+1 round",
			role:         spectypes.RoleProposer,
			timeIntoSlot: roundtimer.DefaultProposerQuickTimeout,
			want:         specqbft.FirstRound + 1,
		},
		{
			name:         "DefaultProposerQuickTimeout*2 - expected first+2 round",
			role:         spectypes.RoleProposer,
			timeIntoSlot: roundtimer.DefaultProposerQuickTimeout * 2,
			want:         specqbft.FirstRound + 2,
		},
		{
			name:         "DefaultProposerQuickTimeout*3 - expected first+3 round",
			role:         spectypes.RoleProposer,
			timeIntoSlot: roundtimer.DefaultProposerQuickTimeout * 3,
			want:         specqbft.FirstRound + 3,
		},
		{
			name:         "DefaultProposerQuickTimeout*4 - expected first+4 round",
			role:         spectypes.RoleProposer,
			timeIntoSlot: roundtimer.DefaultProposerQuickTimeout * 4,
			want:         specqbft.FirstRound + 4,
		},
		{
			name:         "DefaultProposerQuickTimeout*5 - expected first+5 round",
			role:         spectypes.RoleProposer,
			timeIntoSlot: roundtimer.DefaultProposerQuickTimeout * 5,
			want:         specqbft.FirstRound + 5,
		},
		{
			name:         "DefaultProposerQuickTimeout*6 - expected first+6 round",
			role:         spectypes.RoleProposer,
			timeIntoSlot: roundtimer.DefaultProposerQuickTimeout * 6,
			want:         specqbft.FirstRound + 6,
		},
		{
			name:         "DefaultProposerQuickTimeout*7 - expected first+7 round",
			role:         spectypes.RoleProposer,
			timeIntoSlot: roundtimer.DefaultProposerQuickTimeout * 7,
			want:         specqbft.FirstRound + 7,
		},
		{
			name:         "DefaultProposerQuickTimeout*8 - expected first+8 round",
			role:         spectypes.RoleProposer,
			timeIntoSlot: roundtimer.DefaultProposerQuickTimeout * 8,
			want:         specqbft.FirstRound + 8,
		},
		{
			name:         "DefaultProposerQuickTimeout*9 - expected first+8 round",
			role:         spectypes.RoleProposer,
			timeIntoSlot: roundtimer.DefaultProposerQuickTimeout * time.Duration(roundtimer.QuickTimeoutThreshold+1),
			want:         roundtimer.QuickTimeoutThreshold + 1,
		},
		{
			name:         "DefaultProposerQuickTimeout*10 - expected first+8 round",
			role:         spectypes.RoleProposer,
			timeIntoSlot: roundtimer.DefaultProposerQuickTimeout * time.Duration(roundtimer.QuickTimeoutThreshold+2),
			want:         roundtimer.QuickTimeoutThreshold + 1,
		},
		{
			name:         "(DefaultProposerQuickTimeout*8 + SlowTimeout) - expected first+9 round",
			role:         spectypes.RoleProposer,
			timeIntoSlot: roundtimer.DefaultProposerQuickTimeout*time.Duration(roundtimer.QuickTimeoutThreshold) + roundtimer.SlowTimeout,
			want:         roundtimer.QuickTimeoutThreshold + 2,
		},
		{
			name:         "(DefaultProposerQuickTimeout*8 + SlowTimeout*2) - expected first+10 round",
			role:         spectypes.RoleProposer,
			timeIntoSlot: roundtimer.DefaultProposerQuickTimeout*time.Duration(roundtimer.QuickTimeoutThreshold) + roundtimer.SlowTimeout*2,
			want:         roundtimer.QuickTimeoutThreshold + 3,
		},
		{
			name:         "(DefaultProposerQuickTimeout*8 + SlowTimeout*3) - expected first+11 round",
			role:         spectypes.RoleProposer,
			timeIntoSlot: roundtimer.DefaultProposerQuickTimeout*time.Duration(roundtimer.QuickTimeoutThreshold) + roundtimer.SlowTimeout*3,
			want:         roundtimer.QuickTimeoutThreshold + 4,
		},
		{
			name:         "committee uses one-third slot delay before round timeouts start",
			role:         spectypes.RoleCommittee,
			timeIntoSlot: netCfg.SlotDuration / 3,
			want:         specqbft.FirstRound,
		},
		{
			name:         "committee round advances after one-third slot delay plus quick timeout",
			role:         spectypes.RoleCommittee,
			timeIntoSlot: netCfg.SlotDuration/3 + roundtimer.QuickTimeout,
			want:         specqbft.FirstRound + 1,
		},
		{
			name:         "aggregator uses two-third slot delay before round timeouts start",
			role:         ssvtypes.RoleAggregator,
			timeIntoSlot: netCfg.SlotDuration / 3 * 2,
			want:         specqbft.FirstRound,
		},
		{
			name:         "sync committee contribution advances after two-third slot delay plus quick timeout",
			role:         ssvtypes.RoleSyncCommitteeContribution,
			timeIntoSlot: netCfg.SlotDuration/3*2 + roundtimer.QuickTimeout,
			want:         specqbft.FirstRound + 1,
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			mv := &messageValidator{netCfg: netCfg}
			got, err := mv.estimatedRoundAt(tc.role, 0, tc.timeIntoSlot)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func TestMessageValidator_roundBelongsToAllowedSpread(t *testing.T) {
	netCfg := networkconfig.TestNetwork
	mv := &messageValidator{netCfg: netCfg}
	slot := netCfg.FirstSlotAtEpoch(1)
	signedSSVMessage := &spectypes.SignedSSVMessage{
		SSVMessage: &spectypes.SSVMessage{
			MsgID: ssvtestingutils.NewMsgID(netCfg.DomainType, make([]byte, 48), spectypes.RoleProposer),
		},
	}

	tt := []struct {
		name         string
		role         spectypes.RunnerRole
		timeIntoSlot time.Duration
		round        specqbft.Round
		wantErr      error
	}{
		// Clamp boundary: at estimated round 2 (= allowedRoundsInPast), the
		// `estimatedRound > allowedRoundsInPast` guard is false, so the subtraction branch is
		// skipped and lowestAllowedRound stays at FirstRound.
		{
			name:         "clamp engaged at estimated round 2 still allows first round",
			role:         spectypes.RoleCommittee,
			timeIntoSlot: netCfg.SlotDuration/3 + roundtimer.QuickTimeout, // estimated round = 2
			round:        specqbft.FirstRound,
		},
		// Clamp boundary: at estimated round 3 the subtraction branch IS entered, and
		// 3 - allowedRoundsInPast == FirstRound, so round 1 is still the lower bound.
		// This is the first estimated round where the subtraction path matters.
		{
			name:         "subtraction at estimated round 3 still allows first round",
			role:         spectypes.RoleCommittee,
			timeIntoSlot: netCfg.SlotDuration/3 + roundtimer.QuickTimeout*2, // estimated round = 3
			round:        specqbft.FirstRound,
		},
		// Clamp boundary: at estimated round 4 the subtraction yields lowestAllowed = 2,
		// so round 1 is now below the allowed spread and must be rejected.
		{
			name:         "subtraction at estimated round 4 rejects first round",
			role:         spectypes.RoleCommittee,
			timeIntoSlot: netCfg.SlotDuration/3 + roundtimer.QuickTimeout*3, // estimated round = 4
			round:        specqbft.FirstRound,
			wantErr:      ErrEstimatedRoundNotInAllowedSpread,
		},
		{
			name:         "rounds older than the allowed past spread are rejected",
			role:         spectypes.RoleCommittee,
			timeIntoSlot: netCfg.SlotDuration/3 + roundtimer.QuickTimeout*5,
			round:        specqbft.FirstRound + 2,
			wantErr:      ErrEstimatedRoundNotInAllowedSpread,
		},
		{
			name:         "lowest round in the allowed past spread is accepted",
			role:         spectypes.RoleCommittee,
			timeIntoSlot: netCfg.SlotDuration/3 + roundtimer.QuickTimeout*5,
			round:        specqbft.FirstRound + 3,
		},
		{
			name:         "proposer still allows first round when slot-start estimate advanced",
			role:         spectypes.RoleProposer,
			timeIntoSlot: roundtimer.QuickTimeout * 5,
			round:        specqbft.FirstRound,
		},
		{
			name:         "proposer bypasses allowed spread for higher rounds",
			role:         spectypes.RoleProposer,
			timeIntoSlot: roundtimer.QuickTimeout * 5,
			round:        specqbft.FirstRound + 7,
		},
	}

	for _, tc := range tt {
		t.Run(tc.name, func(t *testing.T) {
			signedSSVMessage.SSVMessage.MsgID = ssvtestingutils.NewMsgID(netCfg.DomainType, make([]byte, 48), tc.role)
			err := mv.roundBelongsToAllowedSpread(
				signedSSVMessage,
				&specqbft.Message{
					Height: specqbft.Height(slot),
					Round:  tc.round,
				},
				netCfg.SlotStartTime(slot).Add(tc.timeIntoSlot),
			)

			if tc.wantErr == nil {
				require.NoError(t, err)
				return
			}

			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}

// A consensus message's full data is held to its role's largest value at any fork: checked before hashing, and
// ignored rather than rejected.
func TestValidateConsensusMessageSemantics_FullDataSize(t *testing.T) {
	const gloasEpoch = 100
	gloasCfg := networkconfig.TestNetworkWithGloas(gloasEpoch)
	validatorWithBoole := func(boole phase0.Epoch) *messageValidator {
		ssvCfg := *gloasCfg.SSV
		ssvCfg.Forks.Boole = boole
		return &messageValidator{netCfg: &networkconfig.Network{Beacon: gloasCfg.Beacon, SSV: &ssvCfg}}
	}
	// The legacy aggregator roles run only before the Boole fork, the aggregator committee only after it.
	preBoole, postBoole := validatorWithBoole(math.MaxUint64), validatorWithBoole(0)

	preGloasSlot := phase0.Slot(uint64(gloasEpoch-1) * gloasCfg.SlotsPerEpoch)
	gloasSlot := phase0.Slot(uint64(gloasEpoch) * gloasCfg.SlotsPerEpoch)
	committee := []spectypes.OperatorID{1, 2, 3, 4}

	// proposal is a first-round proposal of the role at the slot, carrying fullData under its hash.
	proposal := func(role spectypes.RunnerRole, slot phase0.Slot, fullData []byte) (*spectypes.SignedSSVMessage, *specqbft.Message) {
		msgID := ssvtestingutils.NewMsgID(gloasCfg.DomainType, make([]byte, 48), role)
		root, err := specqbft.HashDataRoot(fullData)
		require.NoError(t, err)
		return &spectypes.SignedSSVMessage{
				OperatorIDs: []spectypes.OperatorID{1},
				SSVMessage:  &spectypes.SSVMessage{MsgType: spectypes.SSVConsensusMsgType, MsgID: msgID},
				FullData:    fullData,
			}, &specqbft.Message{
				MsgType:    specqbft.ProposalMsgType,
				Height:     specqbft.Height(slot),
				Round:      specqbft.FirstRound,
				Identifier: msgID[:],
				Root:       root,
			}
	}

	tests := []struct {
		name      string
		mv        *messageValidator
		role      spectypes.RunnerRole
		slot      phase0.Slot
		size      int
		wantLimit int // 0 if the message passes
	}{
		{"committee at its largest value", preBoole, spectypes.RoleCommittee, gloasSlot, maxCommitteeValueSize, 0},
		{"committee over its largest value", preBoole, spectypes.RoleCommittee, gloasSlot, maxCommitteeValueSize + 1, maxCommitteeValueSize},
		{"committee over its largest value before gloas", preBoole, spectypes.RoleCommittee, preGloasSlot, maxCommitteeValueSize + 1, maxCommitteeValueSize},
		{"legacy aggregator at its largest value", preBoole, ssvtypes.RoleAggregator, gloasSlot, maxAggregatorValueSize, 0},
		{"legacy aggregator over its largest value", preBoole, ssvtypes.RoleAggregator, gloasSlot, maxAggregatorValueSize + 1, maxAggregatorValueSize},
		{"legacy sync committee contribution at its largest value", preBoole, ssvtypes.RoleSyncCommitteeContribution, gloasSlot, maxSyncCommitteeContributionValueSize, 0},
		{"legacy sync committee contribution over its largest value", preBoole, ssvtypes.RoleSyncCommitteeContribution, gloasSlot, maxSyncCommitteeContributionValueSize + 1, maxSyncCommitteeContributionValueSize},
		{"proposer at full data's cap", preBoole, spectypes.RoleProposer, gloasSlot, maxFullDataSize, 0},
		{"aggregator committee at full data's cap", postBoole, spectypes.RoleAggregatorCommittee, gloasSlot, maxFullDataSize, 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			signed, msg := proposal(tc.role, tc.slot, make([]byte, tc.size))
			err := tc.mv.validateConsensusMessageSemantics(signed, msg, committee)
			if tc.wantLimit == 0 {
				require.NoError(t, err)
				return
			}
			require.ErrorIs(t, err, ErrFullDataTooBig)
			require.ErrorContains(t, err, fmt.Sprintf("got %d, want %d", tc.size, tc.wantLimit))
			kind, _ := classifyDiscard(err)
			require.Equal(t, discardIgnored, kind)
		})
	}

	t.Run("decided message over its largest value", func(t *testing.T) {
		signed, msg := proposal(spectypes.RoleCommittee, gloasSlot, make([]byte, maxCommitteeValueSize+1))
		signed.OperatorIDs = []spectypes.OperatorID{1, 2, 3}
		msg.MsgType = specqbft.CommitMsgType
		require.ErrorIs(t, preBoole.validateConsensusMessageSemantics(signed, msg, committee), ErrFullDataTooBig)
	})

	// A root that is not the full data's hash, which hashing the full data would reject (ErrInvalidHash).
	wrongRoot := [32]byte{1}

	t.Run("oversized full data is not hashed", func(t *testing.T) {
		signed, msg := proposal(spectypes.RoleCommittee, gloasSlot, make([]byte, maxCommitteeValueSize+1))
		msg.Root = wrongRoot
		require.ErrorIs(t, preBoole.validateConsensusMessageSemantics(signed, msg, committee), ErrFullDataTooBig)

		signed.FullData = signed.FullData[:maxCommitteeValueSize]
		require.ErrorIs(t, preBoole.validateConsensusMessageSemantics(signed, msg, committee), ErrInvalidHash)
	})

	t.Run("full data of a role without consensus is not hashed", func(t *testing.T) {
		signed, msg := proposal(spectypes.RoleVoluntaryExit, gloasSlot, make([]byte, maxFullDataSize))
		msg.Root = wrongRoot
		require.ErrorIs(t, preBoole.validateConsensusMessageSemantics(signed, msg, committee), ErrUnexpectedConsensusMessage)
	})
}
