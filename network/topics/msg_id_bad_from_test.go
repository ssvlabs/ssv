package topics_test

import (
	"context"
	"encoding/hex"
	"slices"
	"testing"
	"time"

	"github.com/libp2p/go-libp2p"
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
)

// publishWithoutFrom sends data on topic to target only, from a fresh host whose messages carry no From.
func publishWithoutFrom(t *testing.T, ctx context.Context, target *P, topic string, data []byte) {
	t.Helper()
	h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = h.Close() })
	ps, err := pubsub.NewGossipSub(ctx, h, pubsub.WithNoAuthor(), pubsub.WithMessageSignaturePolicy(pubsub.StrictNoSign),
		pubsub.WithMessageIdFn(func(m *ps_pb.Message) string { return string(m.Data) }))
	require.NoError(t, err)
	require.NoError(t, h.Connect(ctx, peer.AddrInfo{ID: target.host.ID(), Addrs: target.host.Addrs()}))
	tp, err := ps.Join(topic)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return slices.Contains(tp.ListPeers(), target.host.ID()) }, 10*time.Second, 50*time.Millisecond)
	require.NoError(t, tp.Publish(ctx, data))
}

// TestMsgIDV2MessageWithoutFrom: from the Glamsterdam fork on, a message without From gets the id of
// its content. On real gossipsub hosts, with the node's WithMessageIdFn wiring (topics.NewPubSub), such a
// message is delivered under MsgIDV2(topic, data).
func TestMsgIDV2MessageWithoutFrom(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ssv := *networkconfig.TestNetwork.SSV
	ssv.Forks.Glamsterdam = &networkconfig.GlamsterdamFork{Epoch: 0}
	netCfg := &networkconfig.Network{Beacon: networkconfig.TestNetwork.Beacon, SSV: &ssv}
	withNet := func(cfg *topics.PubSubConfig) { cfg.NetworkConfig = netCfg }
	all := commons.Topics(netCfg, netCfg.EstimatedCurrentSlot())
	require.NotEmpty(t, all)
	topic := all[len(all)-1]

	core, logs := observer.New(zapcore.DebugLevel)
	receiver := newPeer(t, ctx, zap.New(core), &DummyMessageValidator{}, nil, withNet, func(cfg *topics.PubSubConfig) {
		cfg.TraceLog = true
	})
	require.NoError(t, receiver.tm.Subscribe(topic))

	data := []byte("a message without From")
	publishWithoutFrom(t, ctx, receiver, topic, data)
	require.Eventually(t, func() bool { return receiver.getCount(topic) == 1 }, 10*time.Second, 50*time.Millisecond,
		"the message was never delivered")
	wantID := hex.EncodeToString([]byte(topics.MsgIDV2(topic, data)))
	require.Eventually(t, func() bool {
		for _, e := range logs.FilterField(zap.String("type", ps_pb.TraceEvent_DELIVER_MESSAGE.String())).All() {
			if e.ContextMap()["msgID"] == wantID && e.ContextMap()["topic"] == topic {
				return true
			}
		}
		return false
	}, 10*time.Second, 50*time.Millisecond, "no delivery traced under the v2 id")
}
