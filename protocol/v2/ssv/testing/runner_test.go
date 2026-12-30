package testing

import (
	"testing"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	spectestingutils "github.com/ssvlabs/ssv-spec/types/testingutils"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/protocol/v2/ssv/runner"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
)

// The sync committee contribution runner's value check reads its runner's running slot, so the spec vectors run with
// the slot rule on: once the runner has a duty, a value for another slot is rejected. The spec tests swap in a vector's
// BaseRunner, and the check follows it.
func TestSyncCommitteeContributionRunnerValueCheckRunningDutySlot(t *testing.T) {
	keySet := spectestingutils.Testing4SharesSet()
	share := spectestingutils.TestingShare(keySet, spectestingutils.TestingValidatorIndex)
	fromShareMap, err := ConstructBaseRunnerWithShareMap(zap.NewNop(), ssvtypes.RoleSyncCommitteeContribution,
		map[phase0.ValidatorIndex]*spectypes.Share{share.ValidatorIndex: share})
	require.NoError(t, err)

	const runningSlot = phase0.Slot(100)
	duty := func(slot phase0.Slot) *spectypes.ValidatorDuty {
		return &spectypes.ValidatorDuty{Type: spectypes.BNRoleSyncCommitteeContribution, Slot: slot}
	}
	value, err := (&spectypes.ProposerConsensusData{Duty: *duty(runningSlot + 1)}).Encode()
	require.NoError(t, err)

	for name, r := range map[string]runner.Runner{
		"ConstructBaseRunner":             SyncCommitteeContributionRunner(zap.NewNop(), keySet),
		"ConstructBaseRunnerWithShareMap": fromShareMap,
	} {
		contributionRunner := r.(*runner.SyncCommitteeAggregatorRunner)
		contributionRunner.BaseRunner = &runner.BaseRunner{State: runner.NewRunnerState(keySet.Threshold, duty(runningSlot))}

		var specErr *spectypes.Error
		require.ErrorAs(t, contributionRunner.ValCheck.CheckValue(value), &specErr, name)
		require.Equal(t, spectypes.QBFTValueInvalidErrorCode, specErr.Code, name)
		require.ErrorContains(t, specErr, "does not match running duty slot", name)
	}
}
