package connections

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	libp2pnetwork "github.com/libp2p/go-libp2p/core/network"
	"github.com/libp2p/go-libp2p/core/peer"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/network/commons"
	"github.com/ssvlabs/ssv/network/discovery"
	"github.com/ssvlabs/ssv/network/peers"
	"github.com/ssvlabs/ssv/observability/log"
	"github.com/ssvlabs/ssv/observability/log/fields"
	"github.com/ssvlabs/ssv/utils/ttl"
)

// ConnHandler handles new connections (inbound / outbound) using libp2pnetwork.NotifyBundle
type ConnHandler interface {
	Handle() *libp2pnetwork.NotifyBundle
}

// IsTrustedPeerF reports whether a peer is one of the node's trusted peers.
type IsTrustedPeerF func(peerID peer.ID) bool

// connHandler implements ConnHandler
type connHandler struct {
	ctx    context.Context
	logger *zap.Logger

	handshaker          Handshaker
	subnetsProvider     SubnetsProvider
	subnetsIndex        peers.SubnetsIndex
	connIdx             peers.ConnectionIndex
	peerInfos           peers.PeerInfoIndex
	peerStateIdx        peers.PeerStateIndex
	discoveredPeersPool *ttl.Map[peer.ID, discovery.DiscoveredPeer]
	isTrustedPeer       IsTrustedPeerF
}

// NewConnHandler creates a new connection handler. It keeps a peer isTrustedPeer reports even past the peers limit,
// or sharing no subnet with the node; dropping one anyway (a failed handshake, say) is a warning, as the node keeps
// re-dialing it.
func NewConnHandler(
	ctx context.Context,
	logger *zap.Logger,
	handshaker Handshaker,
	subnetsProvider SubnetsProvider,
	subnetsIndex peers.SubnetsIndex,
	connIdx peers.ConnectionIndex,
	peerInfos peers.PeerInfoIndex,
	peerStateIdx peers.PeerStateIndex,
	discoveredPeersPool *ttl.Map[peer.ID, discovery.DiscoveredPeer],
	isTrustedPeer IsTrustedPeerF,
) ConnHandler {
	return &connHandler{
		ctx:                 ctx,
		logger:              logger,
		handshaker:          handshaker,
		subnetsProvider:     subnetsProvider,
		subnetsIndex:        subnetsIndex,
		connIdx:             connIdx,
		peerInfos:           peerInfos,
		peerStateIdx:        peerStateIdx,
		discoveredPeersPool: discoveredPeersPool,
		isTrustedPeer:       isTrustedPeer,
	}
}

// Handle configures a network notifications handler that handshakes and tracks all p2p connections
func (ch *connHandler) Handle() *libp2pnetwork.NotifyBundle {
	disconnect := func(logger *zap.Logger, net libp2pnetwork.Network, conn libp2pnetwork.Conn) {
		id := conn.RemotePeer()
		errClose := net.ClosePeer(id)
		if errClose == nil {
			recordFiltered(ch.ctx, conn.Stat().Direction)
		}
	}

	ongoingHandshakes := map[peer.ID]struct{}{}
	ongoingHandshakesMutex := &sync.Mutex{}
	beginHandshake := func(pid peer.ID) bool {
		ongoingHandshakesMutex.Lock()
		defer ongoingHandshakesMutex.Unlock()
		if _, ongoing := ongoingHandshakes[pid]; ongoing {
			return false
		}
		ongoingHandshakes[pid] = struct{}{}
		return true
	}
	endHandshake := func(pid peer.ID) {
		ongoingHandshakesMutex.Lock()
		defer ongoingHandshakesMutex.Unlock()
		delete(ongoingHandshakes, pid)
	}

	var ignoredConnection = errors.New("ignored connection")
	acceptConnection := func(logger *zap.Logger, net libp2pnetwork.Network, conn libp2pnetwork.Conn) (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("panic: %v", r)
			}
		}()

		pid := conn.RemotePeer()

		if !beginHandshake(pid) {
			// Another connection with the same peer is already being handled.
			logger.Debug("peer is already being handled")
			return ignoredConnection
		}
		defer func() {
			// Unset this peer as being handled.
			endHandshake(pid)
		}()

		switch ch.peerInfos.State(pid) {
		case peers.StateConnected, peers.StateConnecting:
			logger.Debug("peer is already connected or connecting")
			return ignoredConnection
		}
		ch.peerInfos.AddPeerInfo(pid, conn.RemoteMultiaddr(), conn.Stat().Direction)

		if conn.Stat().Direction == libp2pnetwork.DirInbound {
			// Connection is inbound -> wait for peer to initiate a successful handshake request.
			logger.Debug("waiting for peer to initiate handshake")
			start := time.Now()
			deadline := time.NewTimer(20 * time.Second)
			ticker := time.NewTicker(1 * time.Second)
			defer deadline.Stop()
			defer ticker.Stop()
		Wait:
			for {
				select {
				case <-deadline.C:
					return errors.New("peer hasn't sent a handshake request")
				case <-ticker.C:
					// Check if peer has sent a handshake request.
					if pi := ch.peerInfos.PeerInfo(pid); pi != nil && pi.LastHandshake.After(start) {
						if pi.LastHandshakeError != nil {
							// Handshake failed.
							return fmt.Errorf("peer handshake request failed: %w", pi.LastHandshakeError)
						}

						// Handshake succeeded.
						break Wait
					}

					if net.Connectedness(pid) != libp2pnetwork.Connected {
						return errors.New("lost connection")
					}
				}
			}

			if !ch.isTrustedPeer(pid) && !ch.sharesEnoughSubnets(conn) {
				return errors.New("peer doesn't share enough subnets")
			}

			return nil
		}

		// Connection is outbound -> initiate handshake ourselves.
		logger.Debug("initiating handshake")

		ch.peerInfos.SetState(pid, peers.StateConnecting)
		if err := ch.handshaker.Handshake(logger, conn); err != nil {
			return fmt.Errorf("could not handshake: %w", err)
		}

		logger.Debug("handshake completed successfully")

		return nil
	}

	connLogger := func(conn libp2pnetwork.Conn) *zap.Logger {
		return ch.logger.Named(log.NameConnHandler).
			With(
				fields.PeerID(conn.RemotePeer()),
				zap.String("remote_addr", conn.RemoteMultiaddr().String()),
				zap.String("conn_dir", conn.Stat().Direction.String()),
			)
	}
	return &libp2pnetwork.NotifyBundle{
		ConnectedF: func(net libp2pnetwork.Network, conn libp2pnetwork.Conn) {
			if conn == nil || conn.RemoteMultiaddr() == nil {
				return
			}

			// Handle the connection (could be either incoming or outgoing) without blocking.
			go func() {
				pid := conn.RemotePeer()
				defer func() {
					// All goroutine writes precede this check. If connectedness changes later,
					// DisconnectedF performs the same cleanup.
					if net.Connectedness(pid) != libp2pnetwork.Connected {
						ch.peerStateIdx.RemovePeerState(pid)
					}
				}()

				logger := connLogger(conn)
				err := acceptConnection(logger, net, conn)
				if err == nil && !ch.isTrustedPeer(pid) {
					if ch.connIdx.AtLimit(conn.Stat().Direction) {
						err = errors.New("reached total connected peers limit")
					}
				}
				if errors.Is(err, ignoredConnection) {
					return
				}
				if err != nil {
					disconnect(logger, net, conn)
					level := zap.DebugLevel
					if ch.isTrustedPeer(pid) {
						level = zap.WarnLevel
					}
					logger.Log(level, "not gonna connect this peer", zap.Error(err))
					return
				}

				// Successfully connected.
				recordConnected(ch.ctx, conn.Stat().Direction)

				ch.peerInfos.SetState(conn.RemotePeer(), peers.StateConnected)
				logger.Debug("peer connected")

				// if this connection is the one we found through discovery - remove it from discoveredPeersPool
				// so we won't be retrying connecting that same peer again until discovery stumbles upon it again
				// (discovery also filters out peers we are already connected to, meaning it should re-discover
				// that same peer only after we'll disconnect him). Note, this is best-effort solution meaning
				// we still might try connecting to this peer even though we've connected him here - this is
				// because it would be hard to implement the prevention for this that works atomically
				ch.discoveredPeersPool.Delete(conn.RemotePeer())
			}()
		},
		DisconnectedF: func(net libp2pnetwork.Network, conn libp2pnetwork.Conn) {
			if conn == nil || conn.RemoteMultiaddr() == nil {
				return
			}

			// Skip if we are still connected to the peer.
			if net.Connectedness(conn.RemotePeer()) == libp2pnetwork.Connected {
				return
			}

			recordDisconnected(ch.ctx, conn.Stat().Direction)

			pid := conn.RemotePeer()
			ch.peerStateIdx.RemovePeerState(pid)

			logger := connLogger(conn)
			logger.Debug("peer disconnected")
		},
	}
}

func (ch *connHandler) sharesEnoughSubnets(conn libp2pnetwork.Conn) bool {
	pid := conn.RemotePeer()

	peerSubnets, ok := ch.subnetsIndex.GetPeerSubnets(pid)
	if !ok {
		return false // this peer has no subnets
	}

	mySubnets := ch.subnetsProvider()
	if mySubnets == commons.ZeroSubnets {
		return true // this node has no subnets
	}

	ch.logger.Debug("checking if peer shares at least 1 subnet with us",
		fields.PeerID(pid),
		zap.String("my_subnets", mySubnets.StringHumanReadable()),
		zap.String("peer_subnets", peerSubnets.StringHumanReadable()),
	)

	return len(mySubnets.SharedSubnetsN(peerSubnets, 1)) == 1
}
