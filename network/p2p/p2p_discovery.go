package p2pv1

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	"github.com/oleiade/lane/v2"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/network/commons"
	"github.com/ssvlabs/ssv/network/discovery"
	"github.com/ssvlabs/ssv/observability/log/fields"
	"github.com/ssvlabs/ssv/utils/async"
)

type peerSelectionPoolStats struct {
	poolSize                     int
	readyCandidates              int
	cooldownBlockedCandidates    int
	zeroScoreReadyCandidates     int
	positiveScoreReadyCandidates int
}

const (
	peerSelectionRetryCooldownMin = 30 * time.Second
	peerSelectionRetryCooldownMax = 300 * time.Second
)

func (s *peerSelectionPoolStats) AsLogFields() []zap.Field {
	return []zap.Field{
		zap.Int("pool_size", s.poolSize),
		zap.Int("ready_candidates", s.readyCandidates),
		zap.Int("cooldown_blocked_candidates", s.cooldownBlockedCandidates),
		zap.Int("zero_score_ready_candidates", s.zeroScoreReadyCandidates),
		zap.Int("positive_score_ready_candidates", s.positiveScoreReadyCandidates),
	}
}

func (n *p2pNetwork) startDiscovery() error {
	startTime := time.Now()

	connector, err := n.getConnector()
	if err != nil {
		return err
	}

	// Spawn a goroutine to store discovered peers in the pool, which keeps one entry per peer.
	connectorProposals := make(chan discovery.DiscoveredPeer, connectorQueueSize)
	go n.bootstrapDiscovery(connectorProposals)
	go func() {
		for proposal := range connectorProposals {
			n.addDiscoveredPeer(proposal)
		}
	}()

	// Spawn a goroutine to repeatedly select & connect to the best peers.
	// To find the best set of peers to connect we'll:
	// - iterate over all available candidate-peers (peers discovered so far) and choose the best one
	//   scoring peers based on how many dead/solo/duo subnets they resolve for us
	// - add the best peer to "peersToConnect" set assuming (optimistically) we are gonna successfully
	//   connect with this peer
	// - repeat those steps from above N times (depending on how many connection slots we have available),
	//   also taking into account "peersToConnect" set of peers on each consecutive iteration
	async.Interval(n.ctx, 15*time.Second, func() {
		// Collect enough peers first to increase the quality of peer selection.
		const minDiscoveryTime = 1 * time.Minute
		if time.Since(startTime) < minDiscoveryTime {
			return
		}

		// Avoid connecting to more peers if we're already at the limit.
		vacantOutboundSlots, inbound, outbound := n.vacantOutboundSlots()
		if vacantOutboundSlots <= 0 {
			n.logger.Debug("no vacant outbound slots, skipping peer selection",
				zap.Int("inbound_peers", inbound),
				zap.Int("outbound_peers", outbound),
				zap.Int("max_peers", n.cfg.MaxPeers),
			)
			return
		}

		// Compute the number of peers we're connected to per (fork, subnet). During the
		// Boole-fork transition window Alan and Boole topics coexist for the same subnet
		// index but have independent peer populations, so we track them separately to
		// avoid a dead Alan-N topic hiding behind a healthy Boole-N (or vice versa).
		ownAlanSubnets, ownBooleSubnets := n.subscribedSubnetsForCurrentEpoch()
		currentSubnetPeers := newSubnetPeers()
		for topic, peers := range n.PeersByTopic() {
			subnet, isBoole, err := n.topicSubnet(topic)
			if err != nil {
				n.logger.Error("failed to convert topic to subnet", zap.String("topic", topic), zap.Error(err))
				continue
			}
			if isBoole {
				currentSubnetPeers.boole[subnet] = uint16(len(peers)) //nolint: gosec
			} else {
				currentSubnetPeers.alan[subnet] = uint16(len(peers)) //nolint: gosec
			}
		}

		poolStats := n.peerSelectionPoolStats(ownAlanSubnets, ownBooleSubnets, currentSubnetPeers)

		n.logger.Debug("selecting discovered peers", append([]zap.Field{
			zap.Int("trimmed_recently_size", n.trimmedRecently.SlowLen()),
			zap.String("own_subnet_peers", currentSubnetPeers.String()),
		}, poolStats.AsLogFields()...)...)

		// Limit new connections to the remaining outbound slots.
		maxPeersToConnect := max(vacantOutboundSlots, 1)

		// Repeatedly select the next best peer to connect to, adding its subnets to pendingSubnetPeers
		// so that the next selection is scored assuming the previous peers are already connected.
		pendingSubnetPeers := newSubnetPeers()
		peersToConnect := make(map[peer.ID]discovery.DiscoveredPeer)
		for i := range maxPeersToConnect {
			optimisticSubnetPeers := currentSubnetPeers.Add(pendingSubnetPeers)
			peersByPriority := lane.NewMaxPriorityQueue[discovery.DiscoveredPeer, float64]()
			minScore, maxScore := math.MaxFloat64, float64(0)
			now := time.Now()
			n.discoveredPeersPool.Range(func(peerID peer.ID, discoveredPeer discovery.DiscoveredPeer) bool {
				if _, ok := peersToConnect[peerID]; ok {
					// This peer was already selected.
					return true
				}

				// Predict this peer's score by estimating how much it would contribute to our subscribed subnets,
				// applying backoff penalty for peers with failed connection attempts:
				// - the more a peer has been tried, the less relevant it is (cooldown grows)
				// - the more time has passed since the last connect attempt the more relevant peer is (waited grows)
				peerSubnets, _ := n.PeersIndex().GetPeerSubnets(peerID)
				peerScore, ready := peerSelectionScore(
					now,
					discoveredPeer,
					optimisticSubnetPeers,
					ownAlanSubnets,
					ownBooleSubnets,
					peerSubnets,
				)
				if !ready {
					return true
				}

				peersByPriority.Push(discoveredPeer, peerScore)
				minScore = min(minScore, peerScore)
				maxScore = max(maxScore, peerScore)

				return true
			})

			bestPeer, peerScore, ok := peersByPriority.Pop()
			if !ok {
				// No more peers.
				break
			}

			// Add the selected(best) peer's subnets to pendingSubnetPeers to be used on the next iteration.
			bestPeerSubnets, _ := n.PeersIndex().GetPeerSubnets(bestPeer.ID)
			bestSubnetPeers := newSubnetPeersFromPeerENR(bestPeerSubnets, ownAlanSubnets, ownBooleSubnets)
			pendingSubnetPeers = pendingSubnetPeers.Add(bestSubnetPeers)
			peersToConnect[bestPeer.ID] = bestPeer

			n.logger.Debug("found the best peer to connect to",
				fields.PeerID(bestPeer.ID),
				zap.String("peer_subnets", bestPeerSubnets.StringHumanReadable()),
				zap.Float64("peer_score", peerScore),
				zap.Float64("min_score", minScore),
				zap.Float64("max_score", maxScore),
				zap.Uint("sample_size", peersByPriority.Size()+1),
				zap.String("iteration", fmt.Sprintf("%d of %d", i, maxPeersToConnect)),
			)
		}

		// Forward the selected peers for connection, counting each attempt; markTried skips a peer whose entry has
		// since been removed or moved to another address.
		proposed := 0
		for _, p := range peersToConnect {
			if n.markTried(p) {
				connector <- p.AddrInfo
				proposed++
			}
		}

		if len(peersToConnect) == 0 {
			n.logger.Debug("no discovered peers selected for connection", append([]zap.Field{
				zap.String("own_subnet_peers", currentSubnetPeers.String()),
			}, poolStats.AsLogFields()...)...)
			return
		}
		n.logger.Info("proposed discovered peers", append([]zap.Field{
			zap.Int("count", proposed),
		}, poolStats.AsLogFields()...)...)
	})

	return nil
}

// vacantOutboundSlots returns how many more peers discovery can connect to under MaxPeers, and the inbound and
// outbound peer counts it's based on. A peer counts once, however many connections it has.
func (n *p2pNetwork) vacantOutboundSlots() (vacant, inbound, outbound int) {
	inbound, outbound = n.peerStats()
	return n.cfg.MaxPeers - (inbound + outbound), inbound, outbound
}

// addDiscoveredPeer stores p, a peer discovery passed on, in the pool. checkPeer passes on only records newer than the
// pooled one, but it may check before earlier records reach the pool, so the check is repeated here: p is dropped if
// its record is older. Otherwise, at the pooled address, p only updates the entry's sequence number, keeping its retry
// count; at another address, p replaces the entry. Equal sequence numbers don't count as older, so that a peer without
// a record (sequence number 0) can still move.
func (n *p2pNetwork) addDiscoveredPeer(p discovery.DiscoveredPeer) {
	n.discoveredPeersMu.Lock()
	defer n.discoveredPeersMu.Unlock()

	current, ok := n.discoveredPeersPool.Get(p.ID)
	switch {
	case !ok:
		n.discoveredPeersPool.Set(p.ID, p)
	case p.Seq < current.Seq:
		// Keep the newer record.
	case slices.EqualFunc(current.Addrs, p.Addrs, ma.Multiaddr.Equal):
		current.Seq = p.Seq
		n.discoveredPeersPool.Set(p.ID, current)
	default:
		n.discoveredPeersPool.Set(p.ID, p)
	}
}

// markTried counts a connection attempt to p, which selection copied from the pool, in p's current pool entry. It
// reports whether to make the attempt: not if the entry has since been removed or moved to another address.
func (n *p2pNetwork) markTried(p discovery.DiscoveredPeer) bool {
	n.discoveredPeersMu.Lock()
	defer n.discoveredPeersMu.Unlock()

	current, ok := n.discoveredPeersPool.Get(p.ID)
	if !ok || !slices.EqualFunc(current.Addrs, p.Addrs, ma.Multiaddr.Equal) {
		return false
	}
	current.Tries++
	current.LastTry = time.Now()
	n.discoveredPeersPool.Set(p.ID, current)
	return true
}

// peerSelectionScore scores a discovered peer for outbound-connection selection. The peer's
// ENR bitfield is the union of their Alan and Boole subnets, so we pass it as both sides to
// SubnetPeers.Score — a bit set in the peer's ENR means the peer could be serving Alan-N,
// Boole-N, or both, and we credit them for each side we ourselves care about.
func peerSelectionScore(
	now time.Time,
	discoveredPeer discovery.DiscoveredPeer,
	currentSubnetPeers SubnetPeers,
	ownAlanSubnets, ownBooleSubnets commons.Subnets,
	peerSubnets commons.Subnets,
) (float64, bool) {
	peerScore := currentSubnetPeers.Score(ownAlanSubnets, ownBooleSubnets, peerSubnets, peerSubnets)
	if discoveredPeer.Tries == 0 {
		return peerScore, true
	}

	waited := now.Sub(discoveredPeer.LastTry)
	if waited < peerSelectionRetryCooldownMin {
		return 0, false
	}

	cooldown := min(peerSelectionRetryCooldownMax, peerSelectionRetryCooldownMin*time.Duration(discoveredPeer.Tries))
	peerRelevance := min(1, float64(waited)/float64(cooldown))
	return peerScore * peerRelevance * peerRelevance, true
}

func (n *p2pNetwork) peerSelectionPoolStats(ownAlanSubnets, ownBooleSubnets commons.Subnets, currentSubnetPeers SubnetPeers) peerSelectionPoolStats {
	var stats peerSelectionPoolStats
	now := time.Now()
	n.discoveredPeersPool.Range(func(peerID peer.ID, discoveredPeer discovery.DiscoveredPeer) bool {
		stats.poolSize++

		peerSubnets, _ := n.PeersIndex().GetPeerSubnets(peerID)
		peerScore, ready := peerSelectionScore(now, discoveredPeer, currentSubnetPeers, ownAlanSubnets, ownBooleSubnets, peerSubnets)
		if !ready {
			stats.cooldownBlockedCandidates++
			return true
		}

		stats.readyCandidates++
		if peerScore == 0 {
			stats.zeroScoreReadyCandidates++
		} else {
			stats.positiveScoreReadyCandidates++
		}

		return true
	})

	return stats
}
