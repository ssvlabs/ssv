package networkconfig

import (
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/stretchr/testify/require"
)

// The gossip message id v2 is placed by the wall-clock epoch: v1 before the Glamsterdam epoch, v2 from
// its first instant on, never v2 while the fork is unscheduled.
func TestGossipMsgIDV2AtTime(t *testing.T) {
	n := sharePoPTestNetwork(&GlamsterdamFork{Epoch: 5}, 1)
	start := n.EpochStartTime(5)

	require.False(t, n.GossipMsgIDV2AtEpoch(4))
	require.True(t, n.GossipMsgIDV2AtEpoch(5))
	require.True(t, n.GossipMsgIDV2AtEpoch(6))

	require.False(t, n.GossipMsgIDV2AtTime(n.GenesisTime))
	require.False(t, n.GossipMsgIDV2AtTime(start.Add(-time.Nanosecond)), "last instant before the fork epoch")
	require.True(t, n.GossipMsgIDV2AtTime(start), "first instant of the fork epoch")
	require.True(t, n.GossipMsgIDV2AtTime(start.Add(1000*time.Hour)))
	require.False(t, n.GossipMsgIDV2AtTime(n.GenesisTime.Add(-time.Hour)), "before genesis counts as epoch 0")

	// The wall-clock accessor agrees with the epoch accessor; move genesis instead of the clock.
	future := sharePoPTestNetwork(&GlamsterdamFork{Epoch: 5}, 1)
	future.GenesisTime = time.Now().Add(-future.EpochDuration()) // now is in epoch 1
	require.False(t, future.GossipMsgIDV2())
	past := sharePoPTestNetwork(&GlamsterdamFork{Epoch: 5}, 1)
	past.GenesisTime = time.Now().Add(-10 * past.EpochDuration()) // now is in epoch 10
	require.True(t, past.GossipMsgIDV2())

	atGenesis := sharePoPTestNetwork(&GlamsterdamFork{Epoch: 0}, 1)
	require.True(t, atGenesis.GossipMsgIDV2AtTime(atGenesis.GenesisTime.Add(-time.Hour)), "a fork at genesis never uses v1")
	require.True(t, atGenesis.GossipMsgIDV2AtTime(atGenesis.GenesisTime))

	unscheduled := sharePoPTestNetwork(nil, 0)
	require.False(t, unscheduled.GossipMsgIDV2AtEpoch(0))
	require.False(t, unscheduled.GossipMsgIDV2AtEpoch(phase0.Epoch(1<<62)))
	require.False(t, unscheduled.GossipMsgIDV2AtTime(start.Add(1000*time.Hour)))
	require.False(t, unscheduled.GossipMsgIDV2())
}

// The grace after the switch to the gossip message id v2 is the Glamsterdam fork epoch, all of it.
func TestGossipMsgIDSwitchGraceAtTime(t *testing.T) {
	n := sharePoPTestNetwork(&GlamsterdamFork{Epoch: 5}, 1)
	start := n.EpochStartTime(5)

	require.False(t, n.GossipMsgIDSwitchGraceAtTime(start.Add(-time.Nanosecond)))
	require.True(t, n.GossipMsgIDSwitchGraceAtTime(start))
	require.True(t, n.GossipMsgIDSwitchGraceAtTime(start.Add(n.SlotDuration)))
	require.True(t, n.GossipMsgIDSwitchGraceAtTime(start.Add(n.EpochDuration()-time.Nanosecond)))
	require.False(t, n.GossipMsgIDSwitchGraceAtTime(start.Add(n.EpochDuration())))
	require.Equal(t, n.EpochStartTime(6), start.Add(n.EpochDuration()), "the grace ends where the next epoch starts")
	require.False(t, n.GossipMsgIDSwitchGraceAtTime(start.Add(1000*time.Hour)))

	unscheduled := sharePoPTestNetwork(nil, 0)
	require.False(t, unscheduled.GossipMsgIDSwitchGraceAtTime(start))
}
