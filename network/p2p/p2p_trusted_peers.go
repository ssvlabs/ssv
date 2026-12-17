package p2pv1

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	p2pnet "github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"github.com/libp2p/go-libp2p/p2p/net/swarm"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/observability/log/fields"
	"github.com/ssvlabs/ssv/utils/async"
)

const (
	// trustedPeersRedialInterval is how often the node re-dials the trusted peers it isn't connected to.
	trustedPeersRedialInterval = 30 * time.Second
	// trustedPeerDialsBeforeWarning is how many consecutive rounds must find a trusted peer disconnected for the node
	// to warn about it.
	trustedPeerDialsBeforeWarning = 3
	// trustedPeerTag is the tag the trusted peers are protected under in libp2p's connection manager.
	trustedPeerTag = "trusted"
)

// parseTrustedPeers parses Config.TrustedPeers into trustedPeers. Each entry is a comma-separated list of multiaddrs
// ending in /p2p/<peer ID>; a peer listed more than once gets all of its addresses.
func (n *p2pNetwork) parseTrustedPeers() error {
	n.trustedPeers = make(map[peer.ID]peer.AddrInfo)
	for _, addrs := range n.cfg.TrustedPeers {
		for addr := range strings.SplitSeq(addrs, ",") {
			addrInfo, err := peer.AddrInfoFromString(addr)
			if err != nil {
				return fmt.Errorf("could not parse trusted peer %q: %w", addr, err)
			}
			trusted := n.trustedPeers[addrInfo.ID]
			trusted.ID = addrInfo.ID
			trusted.Addrs = append(trusted.Addrs, addrInfo.Addrs...)
			n.trustedPeers[addrInfo.ID] = trusted
		}
	}
	return nil
}

// isTrustedPeer reports whether id is one of the trusted peers.
func (n *p2pNetwork) isTrustedPeer(id peer.ID) bool {
	_, ok := n.trustedPeers[id]
	return ok
}

// untrustedPeers returns peers without the trusted ones.
func (n *p2pNetwork) untrustedPeers(peers []peer.ID) []peer.ID {
	if len(n.trustedPeers) == 0 {
		return peers
	}
	return slices.DeleteFunc(slices.Clone(peers), n.isTrustedPeer)
}

// keepTrustedPeersConnected dials the trusted peers after startDelay, then re-dials any disconnected one every
// interval, until the network closes.
func (n *p2pNetwork) keepTrustedPeersConnected(startDelay, interval time.Duration) {
	if len(n.trustedPeers) == 0 {
		return
	}
	go func() {
		select {
		case <-n.ctx.Done():
			return
		case <-time.After(startDelay):
		}
		dials := make(map[peer.ID]int)
		n.dialTrustedPeers(dials)
		async.Interval(n.ctx, interval, func() { n.dialTrustedPeers(dials) })
	}()
}

// dialTrustedPeers dials every trusted peer the node isn't connected to, and waits for the dials to finish.
//
// A failed dial is logged as a warning; libp2p then backs off re-dialing the address, for up to 5 minutes, and a dial
// skipped for the backoff is logged at debug level. A peer that connects but fails the handshake is dropped, with a
// warning, by the connection handler. For anything else that keeps a peer from staying connected, such as a remote
// that drops the connection right after the handshake because it doesn't trust this node and shares no subnet with
// it, dials counts, per peer, the consecutive calls that found it disconnected, and the node warns when the count
// reaches trustedPeerDialsBeforeWarning.
func (n *p2pNetwork) dialTrustedPeers(dials map[peer.ID]int) {
	h := n.Host()
	var wg sync.WaitGroup
	for id, addrInfo := range n.trustedPeers {
		if id == h.ID() {
			continue
		}
		if h.Network().Connectedness(id) == p2pnet.Connected {
			delete(dials, id)
			continue
		}
		dials[id]++
		if dials[id] == trustedPeerDialsBeforeWarning {
			n.logger.Warn("trusted peer still not connected after repeated dials",
				fields.PeerID(id),
				zap.Int("dials", dials[id]),
				zap.Stringers("addrs", addrInfo.Addrs))
		}
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(n.ctx, connectTimeout)
			defer cancel()
			err := h.Connect(ctx, addrInfo)
			if err == nil || n.ctx.Err() != nil { // connected, or the network is closing
				return
			}
			level := zap.WarnLevel
			if errors.Is(err, swarm.ErrDialBackoff) {
				level = zap.DebugLevel
			}
			n.logger.Log(level, "could not connect to trusted peer",
				fields.PeerID(id),
				zap.Stringers("addrs", addrInfo.Addrs),
				zap.Error(err))
		})
	}
	wg.Wait()
}
