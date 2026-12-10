package topics_test

import (
	"context"
	"encoding/hex"
	"slices"
	"sync"
	"testing"
	"time"

	pubsub "github.com/libp2p/go-libp2p-pubsub"
	ps_pb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/network/commons"
	"github.com/ssvlabs/ssv/network/topics"
	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability/log"
)

// recordingValidator counts the validator calls per topic and accepts every message.
type recordingValidator struct {
	mu    sync.Mutex
	calls map[string]int
}

func (v *recordingValidator) ValidatorForTopic(topic string) func(context.Context, peer.ID, *pubsub.Message) pubsub.ValidationResult {
	return func(context.Context, peer.ID, *pubsub.Message) pubsub.ValidationResult {
		v.mu.Lock()
		v.calls[topic]++
		v.mu.Unlock()
		return pubsub.ValidationAccept
	}
}

func (v *recordingValidator) Validate(context.Context, peer.ID, *pubsub.Message) pubsub.ValidationResult {
	panic("the topic validators are used")
}

func (v *recordingValidator) SetSelfPID(peer.ID) {}

func (v *recordingValidator) count(topic string) int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.calls[topic]
}

// TestPubSubMsgIDV2Delivery: from the Glamsterdam fork on, on real gossipsub hosts with the node's
// WithMessageIdFn wiring (topics.NewPubSub), a published message is validated and delivered under its
// v2 id, the id PublishMsgID logs for it.
func TestPubSubMsgIDV2Delivery(t *testing.T) {
	ssv := *networkconfig.TestNetwork.SSV
	ssv.Forks.Glamsterdam = &networkconfig.GlamsterdamFork{Epoch: 0}
	netCfg := &networkconfig.Network{Beacon: networkconfig.TestNetwork.Beacon, SSV: &ssv}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	// A whitelisted topic; under SSV_TEST_BOOLE_FORK=post the list holds only Boole topics.
	all := commons.Topics(netCfg, netCfg.EstimatedCurrentSlot())
	require.NotEmpty(t, all)
	topic := all[len(all)-1]

	withNet := func(cfg *topics.PubSubConfig) { cfg.NetworkConfig = netCfg }
	core, logs := observer.New(zapcore.DebugLevel)
	validator := &recordingValidator{calls: map[string]int{}}
	receiver := newPeer(t, ctx, zap.New(core), validator, nil, withNet, func(cfg *topics.PubSubConfig) {
		cfg.TraceLog = true
	})
	publisher := newPeer(t, ctx, log.TestLogger(t), &DummyMessageValidator{}, nil, withNet)
	require.NoError(t, publisher.host.Connect(ctx, peer.AddrInfo{ID: receiver.host.ID(), Addrs: receiver.host.Addrs()}))
	require.NoError(t, receiver.tm.Subscribe(topic))

	msg, err := dummyMsg("b768cdc2b2e0a859052bf04d1cd66383c96d95096a5287d08151494ce709556ba39c1300fbb902a0e2ebb7c31dc4e400", 0, false)
	require.NoError(t, err)
	m, err := msg.Encode()
	require.NoError(t, err)

	// The publisher joins the topic without subscribing, so it sends only to the receiver.
	pt, err := publisher.ps.Join(topic)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		return slices.Contains(pt.ListPeers(), receiver.host.ID())
	}, 10*time.Second, 50*time.Millisecond, "publisher does not see the receiver on %s", topic)
	require.NoError(t, pt.Publish(ctx, m))

	require.Eventually(t, func() bool { return validator.count(topic) == 1 }, 10*time.Second, 50*time.Millisecond,
		"the message was never validated")
	require.Eventually(t, func() bool { return receiver.getCount(topic) == 1 }, 10*time.Second, 50*time.Millisecond,
		"the message was never delivered")
	// The tracer's id for the delivery is the v2 id, as PublishMsgID logs it.
	wantID := hex.EncodeToString([]byte(topics.PublishMsgID(netCfg, topic, m)))
	require.Equal(t, hex.EncodeToString([]byte(topics.MsgIDV2(topic, m))), wantID)
	require.Eventually(t, func() bool {
		for _, e := range logs.FilterField(zap.String("type", ps_pb.TraceEvent_DELIVER_MESSAGE.String())).All() {
			if e.ContextMap()["msgID"] == wantID && e.ContextMap()["topic"] == topic {
				return true
			}
		}
		return false
	}, 10*time.Second, 50*time.Millisecond, "no delivery traced under the v2 id")
}
