package topics_test

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"

	"github.com/ssvlabs/ssv/network/commons"
	"github.com/ssvlabs/ssv/network/topics"
	"github.com/ssvlabs/ssv/network/topics/params"
	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability/log"
)

// switchValidation is one run of the receiver's validator in the msg id switch test.
type switchValidation struct {
	afterSwitch time.Duration // negative before the receiver's switch
	inGrace     bool
	result      pubsub.ValidationResult
}

// samePeerDuplicateValidator stands in for SSV validation at the receiver. It accepts a message and
// rejects the same bytes from the same peer again, like ErrDuplicatedMessage with reject set, except
// during the receiver's fork grace, by its real clock, when grace is on: then it ignores them. That is
// the rule of handleValidationError, whose own tests pin it. This test is about when gossipsub runs it.
type samePeerDuplicateValidator struct {
	netCfg   *networkconfig.Network
	switchAt time.Time
	grace    bool

	mu    sync.Mutex
	seen  map[string]peer.ID
	calls []switchValidation
}

func (v *samePeerDuplicateValidator) ValidatorForTopic(string) func(context.Context, peer.ID, *pubsub.Message) pubsub.ValidationResult {
	return func(_ context.Context, from peer.ID, m *pubsub.Message) pubsub.ValidationResult {
		now := time.Now()
		v.mu.Lock()
		defer v.mu.Unlock()
		inGrace := v.netCfg.GossipMsgIDSwitchGraceAtTime(now)
		result := pubsub.ValidationAccept
		if prev, ok := v.seen[string(m.GetData())]; ok && prev == from {
			result = pubsub.ValidationReject
			if v.grace && inGrace {
				result = pubsub.ValidationIgnore
			}
		}
		v.seen[string(m.GetData())] = from
		v.calls = append(v.calls, switchValidation{afterSwitch: now.Sub(v.switchAt), inGrace: inGrace, result: result})
		return result
	}
}

func (v *samePeerDuplicateValidator) Validate(context.Context, peer.ID, *pubsub.Message) pubsub.ValidationResult {
	panic("the topic validators are used")
}

func (v *samePeerDuplicateValidator) SetSelfPID(peer.ID) {}

func (v *samePeerDuplicateValidator) validations() []switchValidation {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.calls)
}

// runMsgIDSwitchRedelivery runs the sequence that makes a peer deliver one message twice across
// the receiver's switch to the msg id v2, on two real gossipsub hosts, and returns the receiver's
// validations of the message and the sender's invalid-delivery count at the receiver.
//
// The sender A is past the fork from the start, so it ids and advertises the message under v2. It runs
// with a mesh degree of 0 and no flood publish, so the receiver B gets the message only by IHAVE and
// IWANT. B goes through topics.NewPubSub and switches switchIn after the start. A publishes shortly
// before that: B asks for the message, ids it v1 and accepts it. Past its switch B no longer
// recognizes the v2 id A keeps advertising, asks again, and validates the same bytes from A again.
func runMsgIDSwitchRedelivery(t *testing.T, grace bool) ([]switchValidation, float64) {
	const (
		switchIn      = 10 * time.Second
		publishBefore = 1200 * time.Millisecond
		watchAfter    = 6 * time.Second
	)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// B's fork epoch is 1 and starts switchIn from now.
	beaconB := *networkconfig.TestNetwork.Beacon
	switchAt := time.Now().Add(switchIn)
	beaconB.GenesisTime = switchAt.Add(-beaconB.EpochDuration())
	ssvB := *networkconfig.TestNetwork.SSV
	ssvB.Forks.Glamsterdam = &networkconfig.GlamsterdamFork{Epoch: 1}
	netB := &networkconfig.Network{Beacon: &beaconB, SSV: &ssvB}
	require.Equal(t, switchAt.Unix(), netB.EpochStartTime(1).Unix())
	all := commons.Topics(netB, netB.EstimatedCurrentSlot())
	topic := all[len(all)-1]

	ssvA := *networkconfig.TestNetwork.SSV
	ssvA.Forks.Glamsterdam = &networkconfig.GlamsterdamFork{Epoch: 0}
	netA := &networkconfig.Network{Beacon: networkconfig.TestNetwork.Beacon, SSV: &ssvA}
	gossipParams := params.GossipSubParams()
	gossipParams.D, gossipParams.Dlo, gossipParams.Dhi, gossipParams.Dout, gossipParams.Dscore = 0, 0, 0, 0, 0
	hostA, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = hostA.Close() })
	pubsubA, err := pubsub.NewGossipSub(ctx, hostA, pubsub.WithGossipSubParams(gossipParams), pubsub.WithFloodPublish(false),
		pubsub.WithMessageSignaturePolicy(pubsub.StrictNoSign), pubsub.WithMessageIdFn(topics.NewPubsubMsgIDFn(netA)))
	require.NoError(t, err)

	validator := &samePeerDuplicateValidator{netCfg: netB, switchAt: switchAt, grace: grace, seen: map[string]peer.ID{}}
	var mu sync.Mutex
	var scores map[peer.ID]*pubsub.PeerScoreSnapshot
	inspect := func(m map[peer.ID]*pubsub.PeerScoreSnapshot) {
		mu.Lock()
		defer mu.Unlock()
		scores = m
	}
	b := newPeer(t, ctx, log.TestLogger(t), validator, inspect, func(cfg *topics.PubSubConfig) { cfg.NetworkConfig = netB })

	// B dials A, and A (Dhi = 0) prunes B's GRAFT: A stays a gossip-only peer of B.
	require.NoError(t, b.host.Connect(ctx, peer.AddrInfo{ID: hostA.ID(), Addrs: hostA.Addrs()}))
	require.NoError(t, b.tm.Subscribe(topic))
	topicA, err := pubsubA.Join(topic)
	require.NoError(t, err)
	_, err = topicA.Subscribe()
	require.NoError(t, err)
	require.Eventually(t, func() bool { return slices.Contains(topicA.ListPeers(), b.host.ID()) }, switchIn/2, 50*time.Millisecond)

	time.Sleep(time.Until(switchAt.Add(-publishBefore)))
	require.NoError(t, topicA.Publish(ctx, []byte("a message delivered on both sides of the switch")))
	time.Sleep(time.Until(switchAt.Add(watchAfter)))

	mu.Lock()
	defer mu.Unlock()
	var invalidDeliveries float64
	if s := scores[hostA.ID()]; s != nil && s.Topics[topic] != nil {
		invalidDeliveries = s.Topics[topic].InvalidMessageDeliveries
	}
	return validator.validations(), invalidDeliveries
}

// TestMsgIDSwitchSamePeerRedelivery pins what the fork grace is for, with the real gossipsub parameters:
// across the receiver's switch to the msg id v2, a gossip peer delivers a message a second
// time, the second validation falls inside the grace, and with the grace the sender is not penalized.
// Without the grace the same sequence costs the sender an invalid delivery, which is the control: it
// shows the run reproduces the fault the grace removes.
//
// The sequence depends on timing (the message has to arrive before the switch and be advertised after
// it), so a run in which the second delivery did not happen is repeated, a few times at most.
func TestMsgIDSwitchSamePeerRedelivery(t *testing.T) {
	if testing.Short() {
		t.Skip("waits for a fork switch on real hosts")
	}
	const attempts = 3

	for _, tc := range []struct {
		name  string
		grace bool
	}{
		{"with the grace the sender is not penalized", true},
		{"without the grace the sender is penalized", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			for attempt := 1; ; attempt++ {
				calls, invalidDeliveries := runMsgIDSwitchRedelivery(t, tc.grace)
				for i, c := range calls {
					t.Logf("attempt %d, validation %d: %v after the switch, in grace %v, result %v", attempt, i+1, c.afterSwitch.Round(time.Millisecond), c.inGrace, c.result)
				}
				redelivered := len(calls) >= 2 && calls[0].afterSwitch < 0 && calls[1].afterSwitch >= 0
				if !redelivered {
					require.Less(t, attempt, attempts, "the message was never delivered on both sides of the switch")
					continue
				}

				require.Equal(t, pubsub.ValidationAccept, calls[0].result)
				for _, c := range calls[1:] {
					require.True(t, c.inGrace, "a second delivery %v after the switch is outside the grace", c.afterSwitch)
				}
				if tc.grace {
					require.Equal(t, pubsub.ValidationIgnore, calls[1].result)
					require.Zero(t, invalidDeliveries, "the sender must not get an invalid delivery")
				} else {
					require.Equal(t, pubsub.ValidationReject, calls[1].result)
					require.Positive(t, invalidDeliveries, "without the grace the second delivery is an invalid delivery")
				}
				return
			}
		})
	}
}
