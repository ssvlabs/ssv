package p2pv1

import (
	"slices"
	"strings"
	"testing"
	"time"

	p2pnet "github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/network/peers"
	p2ptesting "github.com/ssvlabs/ssv/network/testing"
	"github.com/ssvlabs/ssv/network/topics/params"
)

// badGossipScore is a gossip score that makes a peer bad.
var badGossipScore = params.PeerScoreThresholds().GraylistThreshold

// TestParseTrustedPeers checks that the addresses of a peer listed in several TrustedPeers entries end up together
// under its ID, and that an entry that isn't a peer's multiaddr is an error naming it.
func TestParseTrustedPeers(t *testing.T) {
	const (
		idA = "16Uiu2HAkvaBh2xjstjs1koEx3jWUkVM9AMqSTE8Jn2ZTDyy5Zo3d"
		idB = "16Uiu2HAm4D4KPNAXbz7Ez9DCRZeM3jyxuzcYQjxcqgPMmA6FyeX3"
	)
	a1, a2 := "/ip4/10.0.0.1/tcp/13001/p2p/"+idA, "/dns4/a.example.com/tcp/13001/p2p/"+idA
	b1 := "/ip4/10.0.0.2/tcp/13001/p2p/" + idB

	n := &p2pNetwork{cfg: &Config{TrustedPeers: []string{a1 + "," + b1, a2}}}
	require.NoError(t, n.parseTrustedPeers())

	addrs := func(id string) []ma.Multiaddr {
		pid, err := peer.Decode(id)
		require.NoError(t, err)
		return n.trustedPeers[pid].Addrs
	}
	require.Len(t, n.trustedPeers, 2)
	require.Equal(t, []ma.Multiaddr{ma.StringCast(strings.TrimSuffix(a1, "/p2p/"+idA)), ma.StringCast(strings.TrimSuffix(a2, "/p2p/"+idA))}, addrs(idA))
	require.Equal(t, []ma.Multiaddr{ma.StringCast(strings.TrimSuffix(b1, "/p2p/"+idB))}, addrs(idB))

	n = &p2pNetwork{cfg: &Config{TrustedPeers: []string{"/ip4/10.0.0.1/tcp/13001"}}}
	require.ErrorContains(t, n.parseTrustedPeers(), `could not parse trusted peer "/ip4/10.0.0.1/tcp/13001"`)
}

// TestTrustedPeers_DialedOnStart checks that a started node dials its trusted peer when dialStartDelay passes, rather
// than well before or after it.
func TestTrustedPeers_DialedOnStart(t *testing.T) {
	keys, err := p2ptesting.CreateKeys(2)
	require.NoError(t, err)
	trusted := newTrustedPeersTestNode(t, keys, 0)
	require.NoError(t, trusted.Start())
	node := newTrustedPeersTestNode(t, keys, 1, trusted)
	connected := func() bool { return node.idx.State(trusted.Host().ID()) == peers.StateConnected }

	require.NoError(t, node.Start())
	require.Never(t, connected, dialStartDelay/2, 100*time.Millisecond, "the trusted peer was dialed before dialStartDelay")
	require.Eventually(t, connected, dialStartDelay, 100*time.Millisecond, "the trusted peer wasn't dialed on start")
}

// TestTrustedPeers_Redialed checks that a node dials its trusted peer, and dials it again once it disconnects, even
// with a score that keeps any other peer from being dialed or handshaken with.
func TestTrustedPeers_Redialed(t *testing.T) {
	keys, err := p2ptesting.CreateKeys(2)
	require.NoError(t, err)
	trusted := newTrustedPeersTestNode(t, keys, 0)
	require.NoError(t, trusted.Start())
	// The node stays unstarted, as Start would run keepTrustedPeersConnected too: its connections are still handled,
	// and the loop under test is the only one dialing.
	node := newTrustedPeersTestNode(t, keys, 1, trusted)
	trustedID := trusted.Host().ID()

	node.keepTrustedPeersConnected(0, 100*time.Millisecond)
	require.Eventually(t, func() bool {
		return node.idx.State(trustedID) == peers.StateConnected
	}, 10*time.Second, 50*time.Millisecond, "the trusted peer was never dialed")
	firstConn := node.Host().Network().ConnsToPeer(trustedID)[0].ID()

	node.idx.SetScores(map[peer.ID]float64{trustedID: badGossipScore})
	require.NoError(t, node.Host().Network().ClosePeer(trustedID))

	// A re-dial tries every address identify reported for the peer, and libp2p keeps each connection that succeeds:
	// require a fresh connection, not a single one.
	require.Eventually(t, func() bool {
		conns := node.Host().Network().ConnsToPeer(trustedID)
		fresh := len(conns) > 0 && !slices.ContainsFunc(conns, func(c p2pnet.Conn) bool { return c.ID() == firstConn })
		return fresh && node.idx.State(trustedID) == peers.StateConnected
	}, 10*time.Second, 50*time.Millisecond, "the trusted peer wasn't dialed again")
}

// TestTrustedPeers_ProtectedInLibp2pConnManager checks that libp2p's connection manager, which trims connections on
// its own, protects the trusted peers and no others.
func TestTrustedPeers_ProtectedInLibp2pConnManager(t *testing.T) {
	keys, err := p2ptesting.CreateKeys(2)
	require.NoError(t, err)
	trusted := newTrustedPeersTestNode(t, keys, 0)
	node := newTrustedPeersTestNode(t, keys, 1, trusted)

	require.True(t, node.libConnManager.IsProtected(trusted.Host().ID(), trustedPeerTag))
	require.False(t, trusted.libConnManager.IsProtected(node.Host().ID(), ""))
}

// TestDialTrustedPeers_LogLevels checks that a failed dial to a trusted peer is a warning, and that a dial libp2p then
// skips while it backs off the address is logged at debug level only.
func TestDialTrustedPeers_LogLevels(t *testing.T) {
	gone := newTestHost(t)
	trustedID, trustedAddrs := gone.ID(), gone.Addrs()
	require.NoError(t, gone.Close())

	core, logs := observer.New(zapcore.DebugLevel)
	h := newTestHost(t)
	n := &p2pNetwork{
		ctx:          t.Context(),
		logger:       zap.New(core),
		trustedPeers: map[peer.ID]peer.AddrInfo{trustedID: {ID: trustedID, Addrs: trustedAddrs}},
	}
	n.host.Store(&h)

	dials := map[peer.ID]int{}
	for _, level := range []zapcore.Level{zapcore.WarnLevel, zapcore.DebugLevel} {
		n.dialTrustedPeers(dials)
		entries := logs.TakeAll()
		require.Len(t, entries, 1)
		require.Equal(t, "could not connect to trusted peer", entries[0].Message)
		require.Equal(t, level, entries[0].Level)
	}
}

// TestDialTrustedPeers_SkipsSelf checks that a node listed in its own TrustedPeers, as when one list is shared across
// an operator's nodes, doesn't dial itself.
func TestDialTrustedPeers_SkipsSelf(t *testing.T) {
	core, logs := observer.New(zapcore.DebugLevel)
	h := newTestHost(t)
	n := &p2pNetwork{
		ctx:          t.Context(),
		logger:       zap.New(core),
		trustedPeers: map[peer.ID]peer.AddrInfo{h.ID(): {ID: h.ID(), Addrs: h.Addrs()}},
	}
	n.host.Store(&h)

	dials := map[peer.ID]int{}
	n.dialTrustedPeers(dials)
	require.Empty(t, logs.All(), "the node dialed itself")
	require.Empty(t, dials, "the node counted a dial to itself")
}

// TestDialTrustedPeers_WarnsWhenNotStayingConnected checks that a trusted peer the node has to dial
// trustedPeerDialsBeforeWarning rounds in a row, here because the connection drops after each dial as when the remote
// drops it, gets a single warning, and that a round finding the peer connected starts the count over.
func TestDialTrustedPeers_WarnsWhenNotStayingConnected(t *testing.T) {
	trusted := newTestHost(t)
	core, logs := observer.New(zapcore.DebugLevel)
	h := newTestHost(t)
	n := &p2pNetwork{
		ctx:          t.Context(),
		logger:       zap.New(core),
		trustedPeers: map[peer.ID]peer.AddrInfo{trusted.ID(): {ID: trusted.ID(), Addrs: trusted.Addrs()}},
	}
	n.host.Store(&h)

	dials := map[peer.ID]int{}
	warnings := func() int {
		return logs.FilterMessage("trusted peer still not connected after repeated dials").Len()
	}
	dialThenDrop := func() {
		n.dialTrustedPeers(dials)
		require.Equal(t, p2pnet.Connected, h.Network().Connectedness(trusted.ID()))
		require.NoError(t, h.Network().ClosePeer(trusted.ID()))
	}

	// The streak's trustedPeerDialsBeforeWarning-th round warns, and the next one doesn't.
	for range trustedPeerDialsBeforeWarning - 1 {
		dialThenDrop()
	}
	require.Zero(t, warnings(), "warned too early")
	dialThenDrop()
	require.Equal(t, 1, warnings())
	dialThenDrop()
	require.Equal(t, 1, warnings(), "warned twice in a streak")

	// A round that finds the peer connected ends the streak, and the next streak warns as the first did.
	n.dialTrustedPeers(dials)
	n.dialTrustedPeers(dials) // finds the peer connected
	require.NoError(t, h.Network().ClosePeer(trusted.ID()))
	for range trustedPeerDialsBeforeWarning - 1 {
		dialThenDrop()
	}
	require.Equal(t, 1, warnings(), "warned too early")
	dialThenDrop()
	require.Equal(t, 2, warnings(), "the streak didn't start over")
}

// newTrustedPeersTestNode creates and sets up node i of a local net, trusting the given nodes. Its cleanup closes it.
func newTrustedPeersTestNode(t *testing.T, keys []p2ptesting.NodeKeys, i uint64, trusted ...*p2pNetwork) *p2pNetwork {
	t.Helper()

	trustedPeers := make([]string, 0, len(trusted))
	for _, tn := range trusted {
		addrs, err := peer.AddrInfoToP2pAddrs(&peer.AddrInfo{ID: tn.Host().ID(), Addrs: tn.Host().Addrs()})
		require.NoError(t, err)
		entry := make([]string, len(addrs))
		for j, addr := range addrs {
			entry[j] = addr.String()
		}
		trustedPeers = append(trustedPeers, strings.Join(entry, ","))
	}

	node, err := (&LocalNet{}).NewTestP2pNetwork(t.Context(), i, keys[i], zap.NewNop(), LocalNetOptions{
		Nodes:        len(keys),
		TrustedPeers: trustedPeers,
	})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, node.Close()) })
	return node.(*p2pNetwork)
}
