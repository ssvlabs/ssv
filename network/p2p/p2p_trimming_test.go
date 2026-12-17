package p2pv1

import (
	"context"
	"crypto/rand"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/libp2p/go-libp2p"
	"github.com/libp2p/go-libp2p/core/crypto"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/network/commons"
	"github.com/ssvlabs/ssv/network/peers"
	"github.com/ssvlabs/ssv/network/topics"
	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/utils/hashmap"
	"github.com/ssvlabs/ssv/utils/ttl"
)

type testTopicsController struct {
	topics       []string
	peersByTopic map[string][]peer.ID
	allPeers     []peer.ID
}

func (c *testTopicsController) Subscribe(string) error {
	return nil
}

func (c *testTopicsController) Unsubscribe(string, bool) error {
	return nil
}

func (c *testTopicsController) Peers(topicName string) ([]peer.ID, error) {
	if topicName == "" {
		return append([]peer.ID(nil), c.allPeers...), nil
	}
	// The controller presents full topic names outward (see Topics); look up by subnet ID.
	subnet, _, err := commons.ParseTopicSubnet(topicName)
	if err != nil {
		return nil, nil
	}
	return append([]peer.ID(nil), c.peersByTopic[commons.SubnetTopicID(subnet)]...), nil
}

func (c *testTopicsController) Topics() []string {
	// Mirror the real controller, which lists subscribed topics by their full pubsub name.
	// Entries already carrying a full Boole-fork name (e.g. "/ssv/testnet/boole/11") pass
	// through unchanged; bare subnet strings are wrapped in the Alan-style full name.
	// Only those two input shapes are supported: an already-wrapped Alan name (e.g.
	// "ssv.v2.11") has no slash and would be wrapped again, yielding a mangled topic.
	full := make([]string, len(c.topics))
	for i, t := range c.topics {
		if strings.Contains(t, "/") {
			full[i] = t
			continue
		}
		full[i] = commons.GetTopicFullName(t)
	}
	return full
}

func (c *testTopicsController) Broadcast(string, []byte, time.Duration) error {
	return nil
}

func (c *testTopicsController) DeregisterTopics(...string) {}

func (c *testTopicsController) UpdateScoreParams() error {
	return nil
}

func (c *testTopicsController) Close() error {
	return nil
}

var _ topics.Controller = (*testTopicsController)(nil)

func TestBuildPeerTrimScores_CharacterizesDeadSoloDuoScoring(t *testing.T) {
	candidate := peer.ID("candidate")
	other1 := peer.ID("other-1")
	other2 := peer.ID("other-2")
	other3 := peer.ID("other-3")

	network := newTrimTestNetwork(
		nil,
		&testTopicsController{
			topics: []string{"0", "1", "2", "3"},
			peersByTopic: map[string][]peer.ID{
				"0": {candidate},
				"1": {candidate, other1},
				"2": {candidate, other1, other2},
				"3": {candidate, other1, other2, other3},
			},
		},
		nil,
		subnetsFor(0, 1, 2, 3),
	)

	assert.Equal(
		t,
		21.0, // dead + solo + duo
		singleTrimScore(network, candidate),
	)
}

func TestBuildPeerTrimScores_ExcludesCandidateFromSubnetCounts(t *testing.T) {
	candidate := peer.ID("candidate")
	other := peer.ID("other")

	network := newTrimTestNetwork(
		nil,
		&testTopicsController{
			topics: []string{"1"},
			peersByTopic: map[string][]peer.ID{
				"1": {candidate, other},
			},
		},
		nil,
		subnetsFor(1),
	)

	assert.Equal(
		t,
		4.0, // solo
		singleTrimScore(network, candidate),
	)
}

func TestBuildPeerTrimScores_IgnoresInvalidTopics(t *testing.T) {
	candidate := peer.ID("candidate")
	other := peer.ID("other")

	network := newTrimTestNetwork(
		nil,
		&testTopicsController{
			topics: []string{"0", "not-a-subnet", "999"},
			peersByTopic: map[string][]peer.ID{
				"0":            {candidate, other},
				"not-a-subnet": {candidate},
				"999":          {candidate},
			},
		},
		nil,
		subnetsFor(0),
	)

	assert.Equal(
		t,
		4.0, // solo
		singleTrimScore(network, candidate),
	)
}

func TestChoosePeersToTrim_SelectsLowestScorePeers(t *testing.T) {
	ctx := t.Context()
	localHost := newTestHost(t)
	highValuePeer := newTestHost(t)
	mediumValuePeer := newTestHost(t)
	lowValuePeer := newTestHost(t)

	connectHosts(t, ctx, localHost, highValuePeer)
	connectHosts(t, ctx, localHost, mediumValuePeer)
	connectHosts(t, ctx, localHost, lowValuePeer)

	network := newTrimTestNetwork(
		localHost,
		&testTopicsController{
			topics: []string{"0", "1", "3"},
			peersByTopic: map[string][]peer.ID{
				"0": {highValuePeer.ID()},
				"1": {highValuePeer.ID(), mediumValuePeer.ID()},
				"3": {lowValuePeer.ID()},
			},
			allPeers: []peer.ID{highValuePeer.ID(), mediumValuePeer.ID(), lowValuePeer.ID()},
		},
		nil,
		subnetsFor(0, 1),
	)

	trimmed := network.choosePeersToTrim(1, false)
	assert.Equal(t, map[peer.ID]struct{}{lowValuePeer.ID(): {}}, trimmed)
}

func TestChoosePeersToTrim_TrimInboundOnlySkipsOutboundPeers(t *testing.T) {
	ctx := t.Context()
	localHost := newTestHost(t)
	outboundPeer := newTestHost(t)
	inboundPeer := newTestHost(t)
	highValueInboundPeer := newTestHost(t)

	connectHosts(t, ctx, localHost, outboundPeer)
	connectHosts(t, ctx, inboundPeer, localHost)
	connectHosts(t, ctx, highValueInboundPeer, localHost)

	network := newTrimTestNetwork(
		localHost,
		&testTopicsController{
			topics: []string{"0", "1", "3"},
			peersByTopic: map[string][]peer.ID{
				"0": {highValueInboundPeer.ID()},
				"1": {highValueInboundPeer.ID(), inboundPeer.ID()},
				"3": {outboundPeer.ID()},
			},
			allPeers: []peer.ID{outboundPeer.ID(), inboundPeer.ID(), highValueInboundPeer.ID()},
		},
		nil,
		subnetsFor(0, 1),
	)

	trimmed := network.choosePeersToTrim(1, true)
	assert.Equal(t, map[peer.ID]struct{}{inboundPeer.ID(): {}}, trimmed)
}

func TestChoosePeersToTrim_TrimInboundOnlySkipsMixedDirectionPeers(t *testing.T) {
	ctx := t.Context()
	localHost := newTestHost(t)
	lowValueMixedPeer := connectMixedDirectionPeer(t, ctx, localHost)
	inboundPeer := newTestHost(t)

	connectHosts(t, ctx, inboundPeer, localHost)

	network := newTrimTestNetwork(
		localHost,
		&testTopicsController{
			topics: []string{"0", "1", "3"},
			peersByTopic: map[string][]peer.ID{
				"0": {inboundPeer.ID()},
				"1": {inboundPeer.ID()},
				"3": {lowValueMixedPeer},
			},
			allPeers: []peer.ID{lowValueMixedPeer, inboundPeer.ID()},
		},
		nil,
		subnetsFor(0, 1),
	)

	// lowValueMixedPeer counts as outbound, so its inbound connection doesn't make it eligible.
	trimmed := network.choosePeersToTrim(1, true)
	assert.Equal(t, map[peer.ID]struct{}{inboundPeer.ID(): {}}, trimmed)
}

func TestChoosePeersToTrim_DuplicateConnectionsTakeOneSlot(t *testing.T) {
	ctx := t.Context()
	localHost := newTestHost(t)
	lowValuePeer := connectDuplicateInboundPeer(t, ctx, localHost, 2)
	mediumValuePeer := newTestHost(t)
	highValuePeer := newTestHost(t)

	connectHosts(t, ctx, localHost, mediumValuePeer)
	connectHosts(t, ctx, localHost, highValuePeer)

	network := newTrimTestNetwork(
		localHost,
		&testTopicsController{
			topics: []string{"0", "1", "3"},
			peersByTopic: map[string][]peer.ID{
				"0": {highValuePeer.ID()},
				"1": {highValuePeer.ID(), mediumValuePeer.ID()},
				"3": {lowValuePeer},
			},
			allPeers: []peer.ID{highValuePeer.ID(), mediumValuePeer.ID(), lowValuePeer},
		},
		nil,
		subnetsFor(0, 1),
	)

	// lowValuePeer's two connections take one slot, so the other one goes to mediumValuePeer.
	trimmed := network.choosePeersToTrim(2, false)
	assert.Equal(t, map[peer.ID]struct{}{lowValuePeer: {}, mediumValuePeer.ID(): {}}, trimmed)
}

func TestChoosePeersToTrim_SkipsDisconnectedPeers(t *testing.T) {
	ctx := t.Context()
	localHost := newTestHost(t)
	connectedPeer := newTestHost(t)
	disconnectedPeer := newTestHost(t)

	connectHosts(t, ctx, localHost, connectedPeer)

	network := newTrimTestNetwork(
		localHost,
		&testTopicsController{
			topics: []string{"0", "3"},
			peersByTopic: map[string][]peer.ID{
				"0": {connectedPeer.ID()},
				"3": {disconnectedPeer.ID()},
			},
			allPeers: []peer.ID{connectedPeer.ID(), disconnectedPeer.ID()},
		},
		nil,
		subnetsFor(0),
	)

	// The topics controller lists disconnectedPeer, which scores lowest but isn't connected (as when it disconnects
	// after being listed), so the one slot goes to connectedPeer.
	trimmed := network.choosePeersToTrim(1, false)
	assert.Equal(t, map[peer.ID]struct{}{connectedPeer.ID(): {}}, trimmed)
}

func TestHostConnStats_CountsPeersNotConnections(t *testing.T) {
	ctx := t.Context()
	localHost := newTestHost(t)

	connectDuplicateInboundPeer(t, ctx, localHost, 2)
	connectMixedDirectionPeer(t, ctx, localHost)
	connectHosts(t, ctx, localHost, newTestHost(t)) // outbound peer

	stats := hostConnStats(localHost)
	assert.Equal(t, 3, stats.inboundConns, "inbound connections")
	assert.Equal(t, 2, stats.outboundConns, "outbound connections")
	assert.Equal(t, 1, stats.inboundPeers, "inbound peers")
	assert.Equal(t, 2, stats.outboundPeers, "outbound peers, including the one with connections both ways")
}

func TestAtInboundLimit_CountsPeersNotConnections(t *testing.T) {
	ctx := t.Context()
	localHost := newTestHost(t)
	network := newTrimTestNetwork(localHost, nil, nil, commons.ZeroSubnets)
	network.cfg.MaxPeers = 8 // inbound limit 4

	// 4 inbound connections, from 2 peers.
	for range 2 {
		connectDuplicateInboundPeer(t, ctx, localHost, 2)
	}
	require.False(t, network.atInboundLimit())

	// 2 more inbound peers reach the limit.
	for range 2 {
		connectHosts(t, ctx, newTestHost(t), localHost)
	}
	require.True(t, network.atInboundLimit())
}

func TestPeersTrimming_DuplicateConnectionsDoNotTriggerInboundTrim(t *testing.T) {
	ctx := t.Context()
	localHost := newTestHost(t)

	// 4 inbound connections, from 2 peers: the inbound limit of MaxPeers 8 if connections counted.
	inboundPeers := []peer.ID{
		connectDuplicateInboundPeer(t, ctx, localHost, 2),
		connectDuplicateInboundPeer(t, ctx, localHost, 2),
	}

	network := newTrimTestNetwork(
		localHost,
		&testTopicsController{
			topics:       []string{"0"},
			peersByTopic: map[string][]peer.ID{"0": inboundPeers},
			allPeers:     inboundPeers,
		},
		nil,
		subnetsFor(0),
	)
	network.ctx = ctx
	network.cfg.MaxPeers = 8
	network.setCurrentSubnets(subnetsFor(0))
	network.trimmedRecently = ttl.New[peer.ID, struct{}](ctx, time.Minute, time.Minute)

	// If connections counted, each round would trim inbound peers with a 1-in-5 chance; all 50
	// rounds skip that with probability 0.8^50 ≈ 1e-5.
	for range 50 {
		network.peersTrimming()()
	}
	require.ElementsMatch(t, inboundPeers, localHost.Network().Peers())
}

func TestBuildPeerTrimScores_ComputesScoresForAllCandidates(t *testing.T) {
	highValuePeer := peer.ID("high-value")
	mediumValuePeer := peer.ID("medium-value")
	lowValuePeer := peer.ID("low-value")

	network := newTrimTestNetwork(
		nil,
		&testTopicsController{
			topics: []string{"0", "1", "3"},
			peersByTopic: map[string][]peer.ID{
				"0": {highValuePeer},
				"1": {highValuePeer, mediumValuePeer},
				"3": {lowValuePeer},
			},
		},
		nil,
		subnetsFor(0, 1),
	)

	scores := network.buildPeerTrimScores([]peer.ID{highValuePeer, mediumValuePeer, lowValuePeer})
	assert.Equal(t, map[peer.ID]float64{
		highValuePeer:   16 + 4, // dead + solo
		mediumValuePeer: 4,      // solo
		lowValuePeer:    0,
	}, scores)
}

// TestBuildPeerTrimScores_ComputesScoresForAllCandidates_BooleTopics exercises the same scoring
// logic as TestBuildPeerTrimScores_ComputesScoresForAllCandidates but against a post-fork-pinned
// NetworkConfig and Boole-named topics ("/ssv/<network>/boole/<subnet>"), so the post leg of the
// SSV_TEST_BOOLE_FORK matrix isn't a pure re-run of the pre-fork case.
func TestBuildPeerTrimScores_ComputesScoresForAllCandidates_BooleTopics(t *testing.T) {
	highValuePeer := peer.ID("high-value")
	mediumValuePeer := peer.ID("medium-value")
	lowValuePeer := peer.ID("low-value")

	postForkCfg := trimTestNetCfg(0)
	booleTopic := func(subnet uint64) string {
		return commons.BooleTopic(postForkCfg.SSV.Name, subnet)
	}

	network := newTrimTestNetworkWithConfig(
		postForkCfg,
		nil,
		&testTopicsController{
			topics: []string{booleTopic(0), booleTopic(1), booleTopic(3)},
			peersByTopic: map[string][]peer.ID{
				"0": {highValuePeer},
				"1": {highValuePeer, mediumValuePeer},
				"3": {lowValuePeer},
			},
		},
		nil,
		subnetsFor(0, 1),
	)

	scores := network.buildPeerTrimScores([]peer.ID{highValuePeer, mediumValuePeer, lowValuePeer})
	assert.Equal(t, map[peer.ID]float64{
		highValuePeer:   16 + 4, // dead + solo
		mediumValuePeer: 4,      // solo
		lowValuePeer:    0,
	}, scores)
}

func BenchmarkChoosePeersToTrim_150Peers(b *testing.B) {
	ctx := context.Background()
	localHost := newBenchmarkHost(b)

	const (
		peerCount  = 150
		topicCount = 16
		trimCount  = 4
	)

	topicsByName := make(map[string][]peer.ID, topicCount)
	topicNames := make([]string, 0, topicCount)
	for subnet := range topicCount {
		topicNames = append(topicNames, commons.SubnetTopicID(uint64(subnet)))
	}

	allPeers := make([]peer.ID, 0, peerCount)
	for i := 0; i < peerCount; i++ {
		remoteHost := newBenchmarkHost(b)
		connectHostsForBenchmark(b, ctx, localHost, remoteHost)

		peerID := remoteHost.ID()
		subnet := uint64(i % topicCount)
		topicsByName[commons.SubnetTopicID(subnet)] = append(topicsByName[commons.SubnetTopicID(subnet)], peerID)
		allPeers = append(allPeers, peerID)
	}

	network := newTrimTestNetwork(
		localHost,
		&testTopicsController{
			topics:       topicNames,
			peersByTopic: topicsByName,
			allPeers:     allPeers,
		},
		nil,
		subnetsFor(0, 1, 2, 3, 4, 5, 6, 7),
	)

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = network.choosePeersToTrim(trimCount, false)
	}
}

func singleTrimScore(network *p2pNetwork, peerID peer.ID) float64 {
	return network.buildPeerTrimScores([]peer.ID{peerID})[peerID]
}

// trimTestNetCfg returns a per-test NetworkConfig copy (own SSV copy) with Forks.Boole pinned to
// the given epoch, mirroring subscribeRandomsTestNetCfg / TestSubscribedSubnetsForCurrentEpoch's
// pattern elsewhere in this package: never mutate the shared networkconfig.TestNetwork pointer.
func trimTestNetCfg(booleEpoch phase0.Epoch) *networkconfig.Network {
	cfg := *networkconfig.TestNetwork
	beaconCfg := *networkconfig.TestNetwork.Beacon
	ssvCfg := *networkconfig.TestNetwork.SSV
	ssvCfg.Forks.Boole = booleEpoch
	cfg.Beacon = &beaconCfg
	cfg.SSV = &ssvCfg
	return &cfg
}

// newTrimTestNetwork builds a p2pNetwork pinned to a pre-fork NetworkConfig copy, so these tests
// exercise scoring against Alan-shaped topic fixtures regardless of SSV_TEST_BOOLE_FORK: the
// Boole side of the scoring math (SubnetPeers.Score) is already covered fork-independently by
// TestSubnetPeers_Score_BooleTransition and TestSubnetPeers_Score_MixedSubnets in
// p2p_discovery_test.go.
func newTrimTestNetwork(host host.Host, topicsCtrl topics.Controller, idx peers.Index, ownSubnets commons.Subnets) *p2pNetwork {
	return newTrimTestNetworkWithConfig(trimTestNetCfg(phase0.Epoch(math.MaxUint64)), host, topicsCtrl, idx, ownSubnets)
}

func newTrimTestNetworkWithConfig(cfg *networkconfig.Network, host host.Host, topicsCtrl topics.Controller, idx peers.Index, ownSubnets commons.Subnets) *p2pNetwork {
	if idx == nil {
		if host != nil {
			idx = peers.NewPeersIndex(zap.NewNop(), host.Network(), nil, func(string) int { return 0 }, nil, peers.NewGossipScoreIndex())
		} else {
			idx = peers.NewPeersIndex(zap.NewNop(), nil, nil, func(string) int { return 0 }, nil, peers.NewGossipScoreIndex())
		}
		if topicsCtrl != nil {
			for _, topic := range topicsCtrl.Topics() {
				subnet, _, err := commons.ParseTopicSubnet(topic)
				if err != nil || subnet >= commons.SubnetsCount {
					continue
				}
				peersByTopic, err := topicsCtrl.Peers(topic)
				if err != nil {
					continue
				}
				for _, peerID := range peersByTopic {
					subnets, _ := idx.GetPeerSubnets(peerID)
					subnets.Set(subnet)
					idx.UpdatePeerSubnets(peerID, subnets)
				}
			}
		}
	}

	n := &p2pNetwork{
		logger:               zap.NewNop(),
		cfg:                  &Config{NetworkConfig: cfg},
		topicsCtrl:           topicsCtrl,
		idx:                  idx,
		persistentSubnets:    ownSubnets,
		subscribedCommittees: hashmap.New[string, statusWithSubnet](),
	}
	if host != nil {
		n.host.Store(&host)
	}
	return n
}

func subnetsFor(subnets ...uint64) commons.Subnets {
	result := commons.ZeroSubnets
	for _, subnet := range subnets {
		result.Set(subnet)
	}
	return result
}

func newTestHost(t *testing.T) host.Host {
	t.Helper()

	h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = h.Close()
	})
	return h
}

// newTwinTestHosts returns n hosts sharing one identity, so a connection from each of them is a
// connection to the same peer.
func newTwinTestHosts(t *testing.T, n int) []host.Host {
	t.Helper()

	key, _, err := crypto.GenerateEd25519Key(rand.Reader)
	require.NoError(t, err)
	hosts := make([]host.Host, n)
	for i := range hosts {
		h, err := libp2p.New(libp2p.Identity(key), libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
		require.NoError(t, err)
		t.Cleanup(func() {
			_ = h.Close()
		})
		hosts[i] = h
	}
	return hosts
}

// connectDuplicateInboundPeer connects a new peer to h over conns connections and returns its ID.
func connectDuplicateInboundPeer(t *testing.T, ctx context.Context, h host.Host, conns int) peer.ID {
	t.Helper()

	twins := newTwinTestHosts(t, conns)
	for _, twin := range twins {
		connectHosts(t, ctx, twin, h)
	}
	requireConnsToPeer(t, h, twins[0].ID(), conns)
	return twins[0].ID()
}

// connectMixedDirectionPeer connects a new peer to h with a connection in each direction and
// returns its ID.
func connectMixedDirectionPeer(t *testing.T, ctx context.Context, h host.Host) peer.ID {
	t.Helper()

	twins := newTwinTestHosts(t, 2)
	connectHosts(t, ctx, h, twins[0])
	connectHosts(t, ctx, twins[1], h)
	requireConnsToPeer(t, h, twins[0].ID(), 2)
	return twins[0].ID()
}

// connectHosts has from dial to and waits until both register the connection; the dialed side
// does so shortly after the dialer.
func connectHosts(t *testing.T, ctx context.Context, from host.Host, to host.Host) {
	t.Helper()

	require.NoError(t, from.Connect(ctx, peer.AddrInfo{ID: to.ID(), Addrs: to.Addrs()}))
	require.Eventually(t, func() bool {
		return len(from.Network().ConnsToPeer(to.ID())) > 0 && len(to.Network().ConnsToPeer(from.ID())) > 0
	}, 5*time.Second, 10*time.Millisecond)
}

// requireConnsToPeer waits until h has want connections to p.
func requireConnsToPeer(t *testing.T, h host.Host, p peer.ID, want int) {
	t.Helper()

	require.Eventually(t, func() bool {
		return len(h.Network().ConnsToPeer(p)) == want
	}, 5*time.Second, 10*time.Millisecond)
}

func newBenchmarkHost(b *testing.B) host.Host {
	b.Helper()

	h, err := libp2p.New(libp2p.ListenAddrStrings("/ip4/127.0.0.1/tcp/0"))
	require.NoError(b, err)
	b.Cleanup(func() {
		_ = h.Close()
	})
	return h
}

func connectHostsForBenchmark(b *testing.B, ctx context.Context, from host.Host, to host.Host) {
	b.Helper()

	require.NoError(b, from.Connect(ctx, peer.AddrInfo{ID: to.ID(), Addrs: to.Addrs()}))
	require.Eventually(b, func() bool {
		return len(from.Network().ConnsToPeer(to.ID())) > 0
	}, 5*time.Second, 10*time.Millisecond)
}
