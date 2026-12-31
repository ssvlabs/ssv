package p2pv1

import (
	"context"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/common"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/host"
	"github.com/libp2p/go-libp2p/core/peer"
	ma "github.com/multiformats/go-multiaddr"
	manet "github.com/multiformats/go-multiaddr/net"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/message/validation"
	"github.com/ssvlabs/ssv/network"
	p2pcommons "github.com/ssvlabs/ssv/network/commons"
	"github.com/ssvlabs/ssv/network/testing"
	"github.com/ssvlabs/ssv/networkconfig"
	operatordatastore "github.com/ssvlabs/ssv/operator/datastore"
	"github.com/ssvlabs/ssv/operator/duties/dutystore"
	"github.com/ssvlabs/ssv/operator/storage"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	registrystorage "github.com/ssvlabs/ssv/registry/storage"
	kv "github.com/ssvlabs/ssv/storage/badger"
	"github.com/ssvlabs/ssv/storage/basedb"
)

// meshTimeout bounds each phase of wiring a local net: dialing the mesh, then waiting for every node to see its
// peers. The tests' context has no deadline, and libp2p's own dial timeout is 60s.
const meshTimeout = 15 * time.Second

// LocalNet holds the nodes in the local network
type LocalNet struct {
	NodeKeys []testing.NodeKeys
	Nodes    []network.P2PNetwork
}

// CreateAndStartLocalNet creates a LocalNet, starts its nodes and dials them into a full mesh. Without discovery the
// mesh forms the same way on every machine; should it not settle in time on a loaded machine, the whole setup is
// retried, up to maxAttempts times.
func CreateAndStartLocalNet(pCtx context.Context, logger *zap.Logger, options LocalNetOptions) (*LocalNet, error) {
	attempt := func(pCtx context.Context) (*LocalNet, error) {
		ln, err := NewLocalNet(pCtx, logger, options)
		if err != nil {
			return nil, err
		}

		for i, node := range ln.Nodes {
			if err := node.Start(); err != nil {
				return ln, fmt.Errorf("could not start node %d: %w", i, err)
			}
			// As an operator node does, keep the node's current subnets set: peer trimming compares each peer's
			// subnets with them. Stops when the node closes.
			go node.UpdateSubnets()
		}
		if err := connectMesh(pCtx, ln.Nodes); err != nil {
			return ln, err
		}

		// Connect returns once the dialer is connected; this waits for the dialed side to register it too.
		eg, ctx := errgroup.WithContext(pCtx)
		for i, node := range ln.Nodes {
			eg.Go(func() error {
				ctx, cancel := context.WithTimeout(ctx, meshTimeout)
				defer cancel()

				var peers []peer.ID
				for {
					peers = node.(HostProvider).Host().Network().Peers()
					// Check before the select, so a sibling canceling ctx can't fail a node that has enough peers.
					if len(peers) >= options.MinConnected {
						break
					}
					select {
					case <-ctx.Done():
						return fmt.Errorf("could not find enough peers for node %d, nodes quantity = %d, found = %d: %w", i, options.Nodes, len(peers), ctx.Err())
					case <-time.After(100 * time.Millisecond):
					}
				}
				logger.Debug("found enough peers", zap.Int("for node", i), zap.Int("nodesQuantity", options.Nodes), zap.String("found", fmt.Sprintf("%+v", peers)))
				return nil
			})
		}

		return ln, eg.Wait()
	}

	const maxAttempts = 3
	var lastErr error
	for attemptNum := 1; ; attemptNum++ {
		select {
		case <-pCtx.Done():
			if lastErr != nil {
				return nil, fmt.Errorf("network didn't start on time: %w", lastErr)
			}
			return nil, fmt.Errorf("context is done, network didn't start on time")
		default:
			ln, err := attempt(pCtx)
			if err != nil {
				lastErr = err
				// ln is nil when NewLocalNet itself failed. Only a failed attempt closes its nodes; a successful
				// one returns them open.
				if ln != nil {
					for _, node := range ln.Nodes {
						if closeErr := node.Close(); closeErr != nil {
							logger.Debug("could not close a node of the failed attempt", zap.Error(closeErr))
						}
					}
				}

				if attemptNum == maxAttempts {
					return nil, fmt.Errorf("network didn't start after %d attempts: %w", maxAttempts, lastErr)
				}
				logger.Debug("trying to relaunch local network", zap.Error(err))
				continue
			}

			return ln, nil
		}
	}
}

// connectMesh dials the nodes into a full mesh over loopback, in the order meshDials plans, within meshTimeout.
func connectMesh(ctx context.Context, nodes []network.P2PNetwork) error {
	ctx, cancel := context.WithTimeout(ctx, meshTimeout)
	defer cancel()

	hosts := make([]host.Host, len(nodes))
	for i, node := range nodes {
		hosts[i] = node.(HostProvider).Host()
	}
	for _, d := range meshDials(len(hosts)) {
		to := hosts[d.to]
		addr, err := loopbackAddr(to)
		if err != nil {
			return fmt.Errorf("node %d: %w", d.to, err)
		}
		if err := hosts[d.from].Connect(ctx, peer.AddrInfo{ID: to.ID(), Addrs: []ma.Multiaddr{addr}}); err != nil {
			return fmt.Errorf("node %d could not connect to node %d: %w", d.from, d.to, err)
		}
	}
	return nil
}

// loopbackAddr returns the host's loopback address. A node listens on every interface, and dialing all of its
// addresses can leave several connections to it: libp2p staggers private-address dials by only 30ms and keeps every
// one that succeeds.
func loopbackAddr(h host.Host) (ma.Multiaddr, error) {
	for _, addr := range h.Addrs() {
		if manet.IsIPLoopback(addr) {
			return addr, nil
		}
	}
	return nil, fmt.Errorf("no loopback address among %v", h.Addrs())
}

// meshDial is one dial of the mesh: node from dials node to.
type meshDial struct{ from, to int }

// meshDials plans the dials that wire n nodes into a full mesh. Node i dials the nodes up to half a ring ahead of
// it, so every edge is dialed exactly once and inbound dials spread evenly: each node takes at most n/2 of them.
func meshDials(n int) []meshDial {
	dials := make([]meshDial, 0, n*(n-1)/2)
	for i := range n {
		for k := 1; k <= n/2; k++ {
			j := (i + k) % n
			if 2*k == n && i > j {
				continue // the antipodal edge of an even ring is dialed from its lower end only
			}
			dials = append(dials, meshDial{from: i, to: j})
		}
	}
	return dials
}

type mockSignatureVerifier struct{}

func (mockSignatureVerifier) VerifySignature(operatorID spectypes.OperatorID, message *spectypes.SSVMessage, signature []byte) error {
	return nil
}

// NewTestP2pNetwork creates a new network.P2PNetwork instance
func (ln *LocalNet) NewTestP2pNetwork(ctx context.Context, nodeIndex uint64, keys testing.NodeKeys, logger *zap.Logger, options LocalNetOptions) (network.P2PNetwork, error) {
	operatorPubkey, err := keys.OperatorKey.Public().Base64()
	if err != nil {
		return nil, err
	}

	db, err := kv.NewInMemory(logger, basedb.Options{})
	if err != nil {
		return nil, err
	}

	nodeStorage, err := storage.NewNodeStorage(networkconfig.TestNetwork.Beacon, logger, db)
	if err != nil {
		return nil, err
	}

	for _, share := range options.Shares {
		if err := nodeStorage.Shares().Save(nil, share); err != nil {
			return nil, err
		}
	}

	for _, share := range options.Shares {
		for _, sm := range share.Committee {
			_, ok, err := nodeStorage.GetOperatorData(nil, sm.Signer)
			if err != nil {
				return nil, err
			}

			if !ok {
				_, err := nodeStorage.SaveOperatorData(nil, &registrystorage.OperatorData{
					ID:           sm.Signer,
					PublicKey:    operatorPubkey,
					OwnerAddress: common.BytesToAddress([]byte("testOwnerAddress")),
				})
				if err != nil {
					return nil, err
				}
			}
		}
	}

	dutyStore := dutystore.New()
	signatureVerifier := &mockSignatureVerifier{}

	// Use TCP/UDP port 0 so the kernel picks free ports atomically at bind time. Peer trimming kicks in within
	// maxPeersToDrop of MaxPeers, so MaxPeers keeps that much room above the full mesh.
	cfg := NewNetConfig(keys, 0, 0, options.Nodes+maxPeersToDrop)
	cfg.Ctx = ctx
	testSubnets := fixedTestSubnets(options.Shares)
	cfg.Subnets = testSubnets.StringHex()
	cfg.NodeStorage = nodeStorage
	cfg.NetworkConfig = networkconfig.TestNetwork
	cfg.TrustedPeers = options.TrustedPeers
	if options.TotalValidators > 0 {
		cfg.GetValidatorStats = func() (uint64, uint64, uint64, error) {
			return options.TotalValidators, options.ActiveValidators, options.MyValidators, nil
		}
	}

	pubKey, err := p2pcommons.ECDSAPrivToInterface(keys.NetKey)
	if err != nil {
		return nil, fmt.Errorf("could not convert network key: %w", err)
	}
	selfPeerID, err := peer.IDFromPublicKey(pubKey.GetPublic())
	if err != nil {
		return nil, fmt.Errorf("could not derive peer id: %w", err)
	}

	if options.MessageValidatorProvider != nil {
		cfg.MessageValidator = options.MessageValidatorProvider(nodeIndex)
	} else {
		cfg.MessageValidator = validation.New(
			networkconfig.TestNetwork,
			nodeStorage.ValidatorStore(),
			nodeStorage,
			dutyStore,
			signatureVerifier,
			validation.WithSelfAccept(selfPeerID, true),
			// Validation logs nothing by default; surface its verdicts in the test output.
			validation.WithLogger(logger),
		)
	}

	if options.PeerScoreInspector != nil && options.PeerScoreInspectorInterval > 0 {
		cfg.PeerScoreInspector = func(peerMap map[peer.ID]*pubsub.PeerScoreSnapshot) {
			options.PeerScoreInspector(selfPeerID, peerMap)
		}
		cfg.PeerScoreInspectorInterval = options.PeerScoreInspectorInterval
	}

	cfg.OperatorDataStore = operatordatastore.New(&registrystorage.OperatorData{ID: nodeIndex + 1})

	p, err := New(logger, cfg)
	if err != nil {
		return nil, err
	}
	err = p.Setup()
	if err != nil {
		return nil, err
	}
	return p, nil
}

type LocalNetOptions struct {
	MessageValidatorProvider                        func(uint64) validation.MessageValidator
	Nodes                                           int
	MinConnected                                    int
	TotalValidators, ActiveValidators, MyValidators uint64
	PeerScoreInspector                              func(selfPeer peer.ID, peerMap map[peer.ID]*pubsub.PeerScoreSnapshot)
	PeerScoreInspectorInterval                      time.Duration
	Shares                                          []*ssvtypes.SSVShare
	// TrustedPeers is every node's Config.TrustedPeers.
	TrustedPeers []string
}

// NewLocalNet creates the nodes of a local network; CreateAndStartLocalNet starts them and wires the mesh.
func NewLocalNet(ctx context.Context, logger *zap.Logger, options LocalNetOptions) (*LocalNet, error) {
	ln := &LocalNet{}
	nodes, keys, err := testing.NewLocalTestnet(ctx, options.Nodes, func(pctx context.Context, nodeIndex uint64, keys testing.NodeKeys) (network.P2PNetwork, error) {
		logger := logger.Named(fmt.Sprintf("node-%d", nodeIndex))
		// The error propagates: NewLocalTestnet wraps it with the node index
		// and CreateAndStartLocalNet logs it before retrying, so there's no
		// separate error log here.
		return ln.NewTestP2pNetwork(pctx, nodeIndex, keys, logger, options)
	})
	if err != nil {
		return nil, err
	}
	ln.NodeKeys = keys
	ln.Nodes = nodes

	return ln, nil
}

// fixedTestSubnets returns the persistent subnet set used by local test networks: two fixed
// subnets (64, 90) unrelated to any share - bit positions carried over from the legacy fixture
// constant this function replaced, kept so every node also stays subscribed to subnets with no
// local committee - plus - for every configured share's committee - both
// its Alan-fork subnet (CommitteeID-hash based) and its Boole-fork subnet (lowest-operator-hash
// based). persistentSubnets is a raw, fork-agnostic bit vector (see initCfg), so covering both
// mappings here is what keeps the committee's subnet persistently subscribed on either side of
// the Boole fork, rather than depending solely on the later Subscribe(vpk) path.
func fixedTestSubnets(shares []*ssvtypes.SSVShare) p2pcommons.Subnets {
	subnets := p2pcommons.ZeroSubnets
	subnets.Set(64)
	subnets.Set(90)
	for _, share := range shares {
		subnets.Set(p2pcommons.AlanCommitteeSubnet(share.CommitteeID()))

		operators := make([]spectypes.OperatorID, 0, len(share.Committee))
		for _, member := range share.Committee {
			operators = append(operators, member.Signer)
		}
		subnets.Set(p2pcommons.BooleCommitteeSubnet(operators))
	}
	return subnets
}

// NewNetConfig creates a new config for tests
func NewNetConfig(keys testing.NodeKeys, tcpPort, udpPort uint16, maxPeers int) *Config {
	return &Config{
		TCPPort:           tcpPort,
		UDPPort:           udpPort,
		RequestTimeout:    10 * time.Second,
		MaxBatchResponse:  25,
		MaxPeers:          maxPeers,
		PubSubScoring:     true,
		NetworkPrivateKey: keys.NetKey,
		// connectMesh wires the nodes together, so they run no discovery.
		Discovery: DiscoveryNone,
		// Every node dials from 127.0.0.1, so the connection gater's per-IP rate limit would refuse a large mesh
		// and pubsub's IP-colocation penalty would punish every node.
		DisableIPRateLimit: true,
	}
}
