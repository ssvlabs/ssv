package qbft

import (
	"testing"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectests "github.com/ssvlabs/ssv-spec/qbft/spectest/tests"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"github.com/stretchr/testify/require"

	qbftimpl "github.com/ssvlabs/ssv/protocol/v2/qbft"
)

// proposerNetConfig is the part of the network config the node's proposer selection reads.
type proposerNetConfig interface {
	EstimatedEpochAtSlot(slot phase0.Slot) phase0.Epoch
	BooleForkAtSlot(slot phase0.Slot) bool
}

// assertNodeProposers checks the vector against Proposer, the fork-aware selection the runners and message
// validation use. The spec struct's own Run would only check the spec against itself.
func assertNodeProposers(t *testing.T, test *spectests.RoundRobinSpecTest, netCfg proposerNetConfig) {
	require.NotEmpty(t, test.Heights)
	require.Len(t, test.Rounds, len(test.Heights))
	require.Len(t, test.Proposers, len(test.Heights))

	committee := make([]spectypes.OperatorID, 0, len(test.Share.Committee))
	for _, op := range test.Share.Committee {
		committee = append(committee, op.OperatorID)
	}

	for i, height := range test.Heights {
		got := qbftimpl.Proposer(height, test.Rounds[i], committee, netCfg)
		require.EqualValuesf(t, test.Proposers[i], got, "height %d, round %d", height, test.Rounds[i])
	}
}
