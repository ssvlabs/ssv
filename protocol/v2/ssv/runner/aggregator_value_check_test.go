package runner

import (
	"testing"

	"github.com/attestantio/go-eth2-client/spec"
	spectestingutils "github.com/ssvlabs/ssv-spec/types/testingutils"
	"github.com/stretchr/testify/require"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/protocol/v2/ssv"
	protocoltesting "github.com/ssvlabs/ssv/protocol/v2/testing"
)

// RunningDutySlot is the slot of the last started duty, finished or not, and 0 before the first duty or on a nil
// runner.
func TestAggregatorRunnerRunningDutySlot(t *testing.T) {
	var nilRunner *AggregatorRunner
	require.Zero(t, nilRunner.RunningDutySlot())
	require.Zero(t, (&AggregatorRunner{}).RunningDutySlot(), "a nil BaseRunner")

	env := newAggregatorRunnerEnv(t, protocoltesting.NewTestingBeaconNodeWrapped())
	require.Zero(t, env.runner.RunningDutySlot())

	duty := testingAggregatorDuty(spec.DataVersionPhase0)
	require.NoError(t, env.runner.StartNewDuty(t.Context(), env.logger, duty, env.keySet.Threshold))
	require.Equal(t, duty.Slot, env.runner.RunningDutySlot())

	env.runner.State.Succeeded = true
	require.Equal(t, duty.Slot, env.runner.RunningDutySlot(), "a finished duty keeps its slot")
}

// An honest Gloas aggregator duty completes with the value check wired as in the validator controller: the
// operator's own value, the leader's proposal and the decided value all pass it.
func TestAggregatorRunnerGloasDutyPassesValueCheck(t *testing.T) {
	const version = spec.DataVersionGloas

	base := protocoltesting.NewTestingBeaconNodeWrapped().(*protocoltesting.BeaconNodeWrapped)
	env := newAggregatorRunnerEnv(t, base)
	cfg := networkconfig.TestNetworkWithGloas(spectestingutils.ForkEpochGloas)
	env.runner.NetworkConfig = cfg
	share := env.runner.GetShare()
	env.runner.ValCheck = ssv.NewAggregatorChecker(cfg.Beacon, share.ValidatorPubKey, share.ValidatorIndex, env.runner.RunningDutySlot)

	duty := testingAggregatorDuty(version)
	require.True(t, cfg.IsGloasAtSlot(duty.Slot))

	concluded, err := env.startAndDecideAggregatorDuty(t, t.Context(), duty, version)
	require.NoError(t, err)
	for _, msg := range aggregatorPostConsensusMsgs(env.keySet, version) {
		require.NoError(t, env.runner.ProcessPostConsensus(t.Context(), env.logger, msg))
	}

	require.True(t, env.runner.State.Succeeded)
	require.Len(t, base.GetBroadcastedRoots(), 1)
	requireConcluded(t, concluded, dutyOutcomeSucceeded)
}
