package goclient

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	eth2client "github.com/attestantio/go-eth2-client"
	"github.com/attestantio/go-eth2-client/api"
	eth2apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	eth2clienthttp "github.com/attestantio/go-eth2-client/http"
	eth2clientmulti "github.com/attestantio/go-eth2-client/multi"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/jellydator/ttlcache/v3"
	"github.com/rs/zerolog"
	"go.uber.org/zap"
	"tailscale.com/util/singleflight"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability/log"
	"github.com/ssvlabs/ssv/observability/log/fields"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
	"github.com/ssvlabs/ssv/utils/async"
	"github.com/ssvlabs/ssv/utils/format"
	"github.com/ssvlabs/ssv/utils/hashmap"
)

const (
	// DataVersionNil is just a placeholder for a nil data version.
	// Don't check for it, check for errors or nil data instead.
	DataVersionNil spec.DataVersion = math.MaxUint64

	BlockRootToSlotCacheCapacityEpochs = 64

	// ProposalPreparationBatchSize is the maximum number of preparations to submit in a single request
	ProposalPreparationBatchSize = 500
)

// NodeClient is the type of the Beacon node.
type NodeClient string

const (
	NodeLighthouse NodeClient = "lighthouse"
	NodePrysm      NodeClient = "prysm"
	NodeNimbus     NodeClient = "nimbus"
	NodeUnknown    NodeClient = "unknown"
)

// parseNodeClient derives the Beacon client implementation from node version string (that we get from it).
func parseNodeClient(version string) NodeClient {
	version = strings.ToLower(version)
	switch {
	case strings.Contains(version, "lighthouse"):
		return NodeLighthouse
	case strings.Contains(version, "prysm"):
		return NodePrysm
	case strings.Contains(version, "nimbus"):
		return NodeNimbus
	default:
		return NodeUnknown
	}
}

// Client defines all go-eth2-client interfaces used in ssv
type Client interface {
	MultiClient

	eth2client.NodeVersionProvider
	eth2client.NodeClientProvider
	eth2client.BlindedProposalSubmitter
}

type MultiClient interface {
	eth2client.Service
	eth2client.SpecProvider
	eth2client.GenesisProvider

	eth2client.AttestationDataProvider
	eth2client.AttestationsSubmitter
	eth2client.AggregateAttestationProvider
	eth2client.AggregateAttestationsSubmitter
	eth2client.BeaconCommitteeSubscriptionsSubmitter
	eth2client.SyncCommitteeSubscriptionsSubmitter
	eth2client.AttesterDutiesProvider
	eth2client.ProposerDutiesProvider
	eth2client.SyncCommitteeDutiesProvider
	eth2client.NodeSyncingProvider
	eth2client.ProposalProvider
	eth2client.ProposalSubmitter
	eth2client.DomainProvider
	eth2client.SyncCommitteeMessagesSubmitter
	eth2client.BeaconBlockRootProvider
	eth2client.SyncCommitteeContributionProvider
	eth2client.SyncCommitteeContributionsSubmitter
	eth2client.BeaconBlockHeadersProvider
	eth2client.ValidatorsProvider
	eth2client.BeaconCommitteesProvider
	eth2client.ProposalPreparationsSubmitter
	eth2client.EventsProvider
	eth2client.ValidatorRegistrationsSubmitter
	eth2client.VoluntaryExitSubmitter
	eth2client.ValidatorLivenessProvider
	eth2client.ForkScheduleProvider
}

// GoClient implementing Beacon struct
type GoClient struct {
	log *zap.Logger

	beaconConfigMu   sync.RWMutex
	beaconConfig     *networkconfig.Beacon
	beaconConfigInit chan struct{} // closed once chooseBeaconConfig has set beaconConfig
	// beaconConfigSource is the address of the client beaconConfig was taken from, named when another
	// client's fork schedule lags or leads it, and beaconConfigSourceAlone tells whether it was the only
	// client to report beaconConfig at startup. Both are written once, with beaconConfig and under
	// beaconConfigMu, so a reader that has seen a non-nil beaconConfig reads them without the lock.
	beaconConfigSource      string
	beaconConfigSourceAlone bool
	// gasLimitScheduleSource is the address of the client beaconConfig's GAS_LIMIT_SCHEDULE was taken from (see
	// chooseGasLimitSchedule), or noGasLimitScheduleSource if no client served one. Written once, like
	// beaconConfigSource.
	gasLimitScheduleSource string
	// gasLimitScheduleUnused is Options.GasLimitScheduleUnused and gasLimitConfigured Options.GasLimitConfigured:
	// GAS_LIMIT_SCHEDULE problems are then logged at debug level, or as warnings, rather than as errors.
	gasLimitScheduleUnused bool
	gasLimitConfigured     bool
	// gasLimitScheduleMismatches holds, per client, the schedule difference logGasLimitScheduleMismatch last
	// reported for it, so each distinct difference is logged once rather than on every activation and recheck.
	// Guarded by gasLimitScheduleMismatchMu.
	gasLimitScheduleMismatchMu sync.Mutex
	gasLimitScheduleMismatches map[Client]string
	// malformedGasLimitSchedules holds, per client, the GAS_LIMIT_SCHEDULE parse error fetchBeaconConfig last
	// logged for it, so each distinct error is logged once rather than on every activation and recheck. Guarded by
	// malformedGasLimitScheduleMu.
	malformedGasLimitScheduleMu sync.Mutex
	malformedGasLimitSchedules  map[eth2client.Service]string
	// beaconConfigCandidates are the configs the clients reported at startup, one per client in the order they first
	// reported, for chooseBeaconConfig to choose from; nil once it has. Guarded by beaconConfigMu.
	beaconConfigCandidates []beaconConfigCandidate
	// beaconConfigCandidateAdded wakes chooseBeaconConfig when a client reports. Sends never block, so one
	// wake-up can stand for several reports.
	beaconConfigCandidateAdded chan struct{}
	// proposerDutiesDependentRoots remembers the dependent root each epoch's last successful
	// ProposerDutiesDependentRoot call returned, for LastProposerDutiesDependentRoot.
	proposerDutiesDependentRoots *ttlcache.Cache[phase0.Epoch, phase0.Root]

	clients     []Client
	multiClient MultiClient

	// clientAddresses holds each client's address for the hand-rolled Gloas requests, which can't be sent to
	// the log-masked Client.Address(). Drop it once those requests become typed go-eth2-client calls.
	clientAddresses map[Client]unmaskedAddr

	syncDistanceTolerance phase0.Slot

	// attestationReqInflight helps prevent duplicate attestation data requests
	// from running in parallel.
	attestationReqInflight singleflight.Group[phase0.Slot, *phase0.AttestationData]
	// attestationDataCache helps reuse recently fetched attestation data.
	// AttestationData is cached by slot only, because Beacon nodes should return the same
	// data regardless of the requested committeeIndex.
	attestationDataCache *ttlcache.Cache[phase0.Slot, *phase0.AttestationData]
	// attestedDataRootCache remembers the root of the attestation data this node actually
	// submitted (the cluster-decided value), per (slot, committee), for the aggregator flow.
	// Unlike attestationDataCache — this node's local, pre-consensus view — this is the value
	// the cluster attested with, which is the one an aggregate must match.
	attestedDataRootCache *ttlcache.Cache[attestedDataRootKey, phase0.Root]
	// payloadAttestationReqInflight joins the simultaneous fetches of a slot's payload-attestation data —
	// one per PTC member of the slot, all at the PTC cutoff — into a single request (issue #3031).
	payloadAttestationReqInflight singleflight.Group[phase0.Slot, *gloas.PayloadAttestationData]
	// payloadAttestationDataCache reuses a slot's fetched payload-attestation data, so every PTC member of
	// this node signs the same observation. The data is slot-level; nil — the beacon node's "no block seen"
	// abstain signal — is never cached, since a block may still arrive.
	payloadAttestationDataCache *ttlcache.Cache[phase0.Slot, *gloas.PayloadAttestationData]
	// domainDataReqInflight joins parallel requests for the same epoch/domain pair.
	domainDataReqInflight singleflight.Group[domainDataCacheKey, phase0.Domain]
	// domainDataCache helps reuse recently fetched domains. Domains change only at epoch boundaries,
	// so an approximately two-epoch TTL is sufficient.
	domainDataCache                    *ttlcache.Cache[domainDataCacheKey, phase0.Domain]
	weightedAttestationDataSoftTimeout time.Duration
	weightedAttestationDataHardTimeout time.Duration

	// proposalSoftTimeout is the collection period during which we gather proposals
	// from multiple beacon nodes to select the best one. After this timeout, we return
	// the best proposal seen so far, or wait for the first valid proposal if none
	// received yet. The parent context (duty deadline) serves as the hard timeout.
	proposalSoftTimeout time.Duration

	// blockRootToSlotCache is used for attestation data scoring. When multiple Consensus clients are used,
	// the cache helps reduce the number of Consensus Client calls by `n-1`, where `n` is the number of Consensus clients
	// that successfully fetched attestation data and proceeded to the scoring phase. Capacity is rather an arbitrary number,
	// intended for cases where some objects within the application may need to fetch attestation data for more than one slot.
	blockRootToSlotCache *ttlcache.Cache[phase0.Root, phase0.Slot]

	// committeesCache caches Beacon committees by epoch to avoid repeated fetching
	committeesCache *ttlcache.Cache[phase0.Epoch, []*eth2apiv1.BeaconCommittee]

	// proposerDutiesDependentRootInflight collapses the per-epoch dependent_root GETs that the
	// proposer-preferences runners issue concurrently — one per local proposing validator in the epoch
	// (SIP #94 §5) — into a single request. Deliberately not TTL-cached: a reorg re-emission must
	// observe a fresh dependent_root, and the duplication removed here is a same-instant burst across
	// the epoch's proposers, not reuse over time.
	proposerDutiesDependentRootInflight singleflight.Group[phase0.Epoch, phase0.Root]

	commonTimeout time.Duration
	longTimeout   time.Duration

	withWeightedAttestationData bool
	withParallelSubmissions     bool

	subscribersLock      sync.RWMutex
	headEventSubscribers []subscriber[*eth2apiv1.HeadEvent]
	supportedTopics      []eventTopic

	// voluntaryExitDomainCached is voluntary exit domain value calculated lazily and re-used
	// since it doesn't change over time
	voluntaryExitDomainCached atomic.Pointer[phase0.Domain]

	// Provider for proposal preparations from fee recipient controller
	proposalPreparationsProviderMu sync.RWMutex
	proposalPreparationsProvider   func() ([]*eth2apiv1.ProposalPreparation, error)

	// activatedClients tracks which clients have been activated before (for reconnection detection)
	activatedClients *hashmap.Map[string, struct{}]

	// headCache maps Slot → Root from HeadEvents, to detect stale attestation data and to answer
	// HeadRootAtSlot.
	headCache *ttlcache.Cache[phase0.Slot, phase0.Root]

	// fetchAttestationDataFunc allows overriding fetchAttestationData for testing.
	fetchAttestationDataFunc func(ctx context.Context, slot phase0.Slot) (*phase0.AttestationData, error)
	// fetchPayloadAttestationDataFunc allows overriding fetchPayloadAttestationData for testing.
	fetchPayloadAttestationDataFunc func(ctx context.Context, slot phase0.Slot) (*gloas.PayloadAttestationData, error)
}

type domainDataCacheKey struct {
	epoch      phase0.Epoch
	domainType phase0.DomainType
}

func New(ctx context.Context, logger *zap.Logger, opt Options) (*GoClient, error) {
	if opt.BeaconNodeAddr == "" {
		return nil, fmt.Errorf("no beacon node address provided")
	}

	beaconAddrList := strings.Split(opt.BeaconNodeAddr, ";")

	client := &GoClient{
		log:                                logger.Named(log.NameConsensusClient),
		beaconConfigInit:                   make(chan struct{}),
		beaconConfigCandidateAdded:         make(chan struct{}, 1),
		syncDistanceTolerance:              phase0.Slot(opt.SyncDistanceTolerance),
		commonTimeout:                      opt.CommonTimeout,
		longTimeout:                        opt.LongTimeout,
		withWeightedAttestationData:        opt.WithWeightedAttestationData,
		withParallelSubmissions:            opt.WithParallelSubmissions,
		weightedAttestationDataSoftTimeout: time.Duration(float64(opt.CommonTimeout) / 2.5),
		weightedAttestationDataHardTimeout: opt.CommonTimeout,
		proposalSoftTimeout:                opt.ProposalSoftTimeout,
		gasLimitScheduleUnused:             opt.GasLimitScheduleUnused,
		gasLimitConfigured:                 opt.GasLimitConfigured,
		supportedTopics:                    []eventTopic{eventTopicHead, eventTopicBlock},
		activatedClients:                   hashmap.New[string, struct{}](),
		clientAddresses:                    make(map[Client]unmaskedAddr),
	}

	// First error stops the loop on purpose. addSingleClient sets WithAllowDelayedStart(true), so a valid
	// but currently-unreachable CL does not error here - it's tolerated and connected to later. Only a genuine
	// construction error (e.g. a malformed address) surfaces, and that must reach the operator rather than be
	// silently skipped.
	for i, beaconAddr := range beaconAddrList {
		if err := client.addSingleClient(ctx, beaconAddr); err != nil {
			return nil, fmt.Errorf("beacon node address #%d: %w", i+1, err)
		}
	}

	client.log.Debug("connecting")

	err := client.initMultiClient(ctx)
	if err != nil {
		// Name the clients by their masked addresses: opt.BeaconNodeAddr may carry credentials.
		addrs := make([]string, 0, len(client.clients))
		for _, c := range client.clients {
			addrs = append(addrs, c.Address())
		}
		return nil, fmt.Errorf("initialize consensus client(s), address(es)=%s: %w", strings.Join(addrs, ";"), err)
	}

	client.log.Debug("connected successfully, fetching beacon config")

	if err := client.chooseBeaconConfig(ctx, client.longTimeout, beaconConfigChoiceWaitTimeouts*client.commonTimeout); err != nil {
		return nil, fmt.Errorf("timed out awaiting Beacon config initialization, timeout=%s: %w", client.longTimeout, err)
	}

	config := client.getBeaconConfig()
	if config == nil {
		return nil, fmt.Errorf("no beacon config set")
	}

	client.log.Debug("fetched beacon config successfully")

	client.blockRootToSlotCache = ttlcache.New(
		ttlcache.WithCapacity[phase0.Root, phase0.Slot](config.SlotsPerEpoch * BlockRootToSlotCacheCapacityEpochs),
	)

	client.attestationDataCache = ttlcache.New(
		// we only fetch attestation data during the slot of the relevant duty (and never later),
		// hence caching it for 2 slots is sufficient
		ttlcache.WithTTL[phase0.Slot, *phase0.AttestationData](2 * config.SlotDuration),
	)

	// Start automatic expired item deletion for attestationDataCache.
	go client.attestationDataCache.Start()

	client.attestedDataRootCache = ttlcache.New(
		// aggregates are requested during the duty slot (and never later),
		// hence caching the attested roots for 2 slots is sufficient
		ttlcache.WithTTL[attestedDataRootKey, phase0.Root](2 * config.SlotDuration),
	)
	go client.attestedDataRootCache.Start()

	client.payloadAttestationDataCache = ttlcache.New(
		// PTC members fetch at their slot's cutoff and never later, so two slots is plenty.
		ttlcache.WithTTL[phase0.Slot, *gloas.PayloadAttestationData](2 * config.SlotDuration),
	)
	go client.payloadAttestationDataCache.Start()

	// Domain data and committee assignments change at epoch boundaries, so keep both caches
	// for approximately two epochs.
	twoEpochTTL := config.SlotDuration * time.Duration(config.SlotsPerEpoch) * 2 //nolint:gosec
	client.domainDataCache = ttlcache.New(
		ttlcache.WithTTL[domainDataCacheKey, phase0.Domain](twoEpochTTL),
	)
	go client.domainDataCache.Start()

	client.committeesCache = ttlcache.New(ttlcache.WithTTL[phase0.Epoch, []*eth2apiv1.BeaconCommittee](twoEpochTTL))
	go client.committeesCache.Start()

	// A proposal slot's preference is emitted up to the proposer lookahead (two epochs) ahead of it.
	client.proposerDutiesDependentRoots = ttlcache.New(ttlcache.WithTTL[phase0.Epoch, phase0.Root](twoEpochTTL))
	go client.proposerDutiesDependentRoots.Start()

	// Initialize before startEventListener to capture HeadEvents.
	client.headCache = ttlcache.New[phase0.Slot, phase0.Root](ttlcache.WithTTL[phase0.Slot, phase0.Root](2 * config.SlotDuration))
	go client.headCache.Start()

	// Set default fetch function (can be overridden in tests).
	client.fetchAttestationDataFunc = client.fetchAttestationData
	client.fetchPayloadAttestationDataFunc = client.fetchPayloadAttestationData

	client.log.Debug("starting event listener")

	if err := client.startEventListener(ctx); err != nil {
		return nil, fmt.Errorf("failed to launch event listener: %w", err)
	}

	// The node's fork schedule is fixed from here on; keep checking the clients' for drift from it.
	async.Interval(ctx, forkScheduleRecheckInterval, func() { client.recheckForkSchedules(ctx) })

	return client, nil
}

// SetProposalPreparationsProvider sets the callback to get current proposal preparations
func (gc *GoClient) SetProposalPreparationsProvider(provider func() ([]*eth2apiv1.ProposalPreparation, error)) {
	gc.proposalPreparationsProviderMu.Lock()
	defer gc.proposalPreparationsProviderMu.Unlock()
	gc.proposalPreparationsProvider = provider
}

// getBeaconConfig provides thread-safe access to the beacon configuration
func (gc *GoClient) getBeaconConfig() *networkconfig.Beacon {
	gc.beaconConfigMu.RLock()
	defer gc.beaconConfigMu.RUnlock()
	return gc.beaconConfig
}

func (gc *GoClient) initMultiClient(ctx context.Context) error {
	services := make([]eth2client.Service, 0, len(gc.clients))
	for _, client := range gc.clients {
		services = append(services, client)
	}

	multiClient, err := eth2clientmulti.New(
		ctx,
		eth2clientmulti.WithClients(services),
		eth2clientmulti.WithLogLevel(zerolog.DebugLevel),
		eth2clientmulti.WithTimeout(gc.commonTimeout),
		// Mirrors WithAllowDelayedStart on individual CL clients - avoids ErrNotActive on transient CL outages at startup.
		eth2clientmulti.WithAllowDelayedStart(true),
	)
	if err != nil {
		return fmt.Errorf("create multi client: %w", err)
	}

	gc.multiClient = multiClient.(*eth2clientmulti.Service)
	return nil
}

// normalizeBeaconAddr ensures the configured beacon address carries an http(s) scheme, mirroring
// go-eth2-client's parseAddress. eth2clienthttp normalizes internally, but the hand-rolled Gloas/PTC
// requests concatenate this stored address into request URLs, so a scheme-less config (e.g. "host:port")
// would otherwise fail http.NewRequest. Basic-auth credentials and any path prefix are preserved.
func normalizeBeaconAddr(addr string) string {
	if !strings.HasPrefix(addr, "http://") && !strings.HasPrefix(addr, "https://") {
		addr = "http://" + addr
	}
	return strings.TrimSuffix(addr, "/")
}

// RedactBeaconAddr masks what may be a credential in a BeaconNodeAddr value (one address, or several separated
// by ";") for logging, each address normalized and then masked by format.RedactURL.
func RedactBeaconAddr(addrs string) string {
	redacted := strings.Split(addrs, ";")
	for i, addr := range redacted {
		redacted[i] = format.RedactURL(normalizeBeaconAddr(addr))
	}
	return strings.Join(redacted, ";")
}

func (gc *GoClient) addSingleClient(ctx context.Context, addr string) error {
	addr = normalizeBeaconAddr(addr)
	httpClient, err := eth2clienthttp.New(
		ctx,
		// WithAddress supplies the address of the beacon node, in host:port format.
		eth2clienthttp.WithAddress(addr),
		// LogLevel supplies the level of logging to carry out.
		eth2clienthttp.WithLogLevel(zerolog.DebugLevel),
		eth2clienthttp.WithTimeout(gc.commonTimeout),
		eth2clienthttp.WithReducedMemoryUsage(true),
		eth2clienthttp.WithAllowDelayedStart(true),
		eth2clienthttp.WithHooks(gc.singleClientHooks()),
	)
	if err != nil {
		// A malformed address fails here, and the error quotes it raw (see withoutRequestURL).
		err = withoutRequestURL(err)
		gc.log.Error("Consensus http client initialization failed",
			fields.Address(RedactBeaconAddr(addr)),
			zap.Error(err),
		)

		return fmt.Errorf("create http client: %w", err)
	}

	svc := httpClient.(*eth2clienthttp.Service)
	gc.clients = append(gc.clients, svc)
	gc.clientAddresses[svc] = unmaskedAddr{addr}

	return nil
}

func (gc *GoClient) singleClientHooks() *eth2clienthttp.Hooks {
	return &eth2clienthttp.Hooks{
		OnActive: func(ctx context.Context, s *eth2clienthttp.Service) {
			logger := gc.log.With(fields.Name(s.Name()), fields.Address(s.Address()))

			nodeVersion, err := gc.fetchNodeVersion(ctx, s)
			if err != nil {
				// Since connection can become active/inactive multiple times, we don't need to terminate
				// the SSV node here. Unlike with the "unexpected beacon config" case below, here we might
				// be able to recover automatically, so - we log an error and return for now.
				logger.Error("couldn't fetch node version", zap.Error(err))
				return
			}

			beaconConfig, err := gc.fetchBeaconConfig(ctx, s)
			if err != nil {
				// Since connection can become active/inactive multiple times, we don't need to terminate
				// the SSV node here. Unlike with the "unexpected beacon config" case below, here we might
				// be able to recover automatically, so - we log an error and return for now.
				logger.Error("couldn't fetch beacon config", zap.Error(err))
				return
			}

			currentConfig, err := gc.applyBeaconConfig(ctx, s, beaconConfig)
			if err != nil {
				if ctx.Err() != nil {
					return // shutting down
				}
				logger.Fatal("client returned unexpected beacon config, make sure all clients use the same Ethereum network",
					zap.Error(err),
					zap.Any("current_forks", currentConfig.Forks),
					zap.Any("got_forks", beaconConfig.Forks),
					zap.Stringer("client_config", beaconConfig),
					zap.Stringer("expected_config", currentConfig),
				)
				return // tests may override Fatal's behavior, hence gotta return in addition to the Fatal call
			}

			dataVersion, _ := currentConfig.ForkAtEpoch(currentConfig.EstimatedCurrentEpoch())
			logger.Info("consensus client connected and retrieved beacon config",
				zap.String("client", string(parseNodeClient(nodeVersion))),
				zap.String("version", nodeVersion),
				zap.Uint64("data_version", uint64(dataVersion)),
				zap.Stringer("config", currentConfig),
			)

			// Note, this also records that client in gc.activatedClients map.
			_, isReconnection := gc.activatedClients.GetOrSet(s.Address(), struct{}{})
			if isReconnection {
				// Re-submit proposal preparations on reconnection
				go gc.handleProposalPreparationsOnReconnect(ctx, s, logger)
			}
		},
		OnInactive: func(ctx context.Context, s *eth2clienthttp.Service) {
			logger := gc.log.With(fields.Name(s.Name()), fields.Address(s.Address()))

			logger.Warn("consensus client disconnected")
		},
		OnSynced: func(ctx context.Context, s *eth2clienthttp.Service) {
			logger := gc.log.With(fields.Name(s.Name()), fields.Address(s.Address()))

			logger.Info("consensus client synced")
		},
		OnDesynced: func(ctx context.Context, s *eth2clienthttp.Service) {
			logger := gc.log.With(fields.Name(s.Name()), fields.Address(s.Address()))

			logger.Warn("consensus client de-synced")
		},
	}
}

// beaconConfigChoiceWaitTimeouts is how many request timeouts (Options.CommonTimeout) the node waits at startup for
// the other clients to report their configs, once all are dialed and one has reported.
const beaconConfigChoiceWaitTimeouts = 2

// beaconConfigCandidate is a config a client reported at startup, for chooseBeaconConfig to choose from.
type beaconConfigCandidate struct {
	client Client
	config *networkconfig.Beacon
}

// chooseBeaconConfig fixes the node's beacon config at startup. It waits up to firstTimeout for a client to report its
// config, then up to wait for the rest to report theirs, and takes the newest compatible config: going through the
// reports in order, one replaces the chosen config if it extends its fork schedule
// (networkconfig.Beacon.ExtendsForkSchedule). A restart thus adopts a fork as long as a client that schedules it
// reports in time, whichever reports first, while of two clients that schedule a fork differently, the earlier
// report wins. Each client is then checked against the choice (applyBeaconConfig). It fails, choosing nothing, if no
// client reports within firstTimeout or ctx is done first.
func (gc *GoClient) chooseBeaconConfig(ctx context.Context, firstTimeout, wait time.Duration) error {
	firstCtx, cancel := context.WithTimeout(ctx, firstTimeout)
	defer cancel()
	for gc.reportedBeaconConfigs() == 0 {
		select {
		case <-firstCtx.Done():
			if gc.reportedBeaconConfigs() == 0 {
				return firstCtx.Err()
			}
		case <-gc.beaconConfigCandidateAdded:
		}
	}

	// Timed from here rather than from the first report: New dials the clients one by one first, an unresponsive one
	// taking a full request timeout, which could use up the wait before the last client is even dialed.
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
waitForOthers:
	for gc.reportedBeaconConfigs() < len(gc.clients) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline.C:
			break waitForOthers
		case <-gc.beaconConfigCandidateAdded:
		}
	}

	gc.fixBeaconConfig()
	return nil
}

// reportedBeaconConfigs is how many clients have reported a candidate config.
func (gc *GoClient) reportedBeaconConfigs() int {
	gc.beaconConfigMu.RLock()
	defer gc.beaconConfigMu.RUnlock()
	return len(gc.beaconConfigCandidates)
}

// fixBeaconConfig makes the newest compatible candidate the node's config for as long as the node runs, and
// releases the clients waiting to be checked against it. A config most of the reporting clients don't share is
// still taken, since starting without a genuine fork fails every duty past it, but with an error: it may name a fork
// the network doesn't schedule.
func (gc *GoClient) fixBeaconConfig() {
	gc.beaconConfigMu.Lock()
	defer gc.beaconConfigMu.Unlock()

	candidates := gc.beaconConfigCandidates
	chosen := candidates[0]
	for _, candidate := range candidates[1:] {
		if candidate.config.ExtendsForkSchedule(chosen.config) {
			chosen = candidate
		}
	}
	nodeConfig, scheduleSource := gc.chooseGasLimitSchedule(chosen, candidates)
	// How each client's report compares with the chosen config.
	sharing, reports := 0, make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		err := chosen.config.AssertSame(candidate.config)
		var lag *networkconfig.ForkScheduleLagError
		report := "the node's config"
		switch {
		case err == nil:
			sharing++
		case errors.As(err, &lag):
			report = lag.Version.String() + " " + networkconfig.DescribeForkSchedule(lag.Theirs)
		default:
			report = err.Error()
		}
		reports = append(reports, candidate.client.Address()+": "+report)
	}
	source := chosen.client.Address()
	gc.beaconConfig = nodeConfig
	gc.beaconConfigSource = source
	gc.gasLimitScheduleSource = noGasLimitScheduleSource
	if scheduleSource != nil {
		gc.gasLimitScheduleSource = scheduleSource.Address()
	}
	gc.beaconConfigSourceAlone = sharing == 1
	gc.beaconConfigCandidates = nil
	close(gc.beaconConfigInit)

	gc.log.Info("beacon config has been initialized",
		zap.Stringer("beacon_config", nodeConfig),
		fields.Address(source),
		zap.Any("gas_limit_schedule", nodeConfig.GasLimitSchedule),
		zap.String("gas_limit_schedule_source", gc.gasLimitScheduleSource),
		zap.Int("clients_reported", len(candidates)),
		zap.Int("clients", len(gc.clients)),
	)
	if 2*sharing < len(candidates) {
		gc.log.Error("beacon config: most clients that reported at startup don't share the config the node took; "+
			"if it schedules a fork the network doesn't, fix the node's config source and restart the node",
			zap.String("node_config_source", source),
			zap.Strings("reports", reports),
		)
	}
}

// noGasLimitScheduleSource is gasLimitScheduleSource when no client served a GAS_LIMIT_SCHEDULE at startup.
const noGasLimitScheduleSource = "none"

// chooseGasLimitSchedule picks the node's GAS_LIMIT_SCHEDULE (EIP-8261) among the startup candidates that share the
// chosen config (AssertSame), so the choice doesn't depend on which client reports first: the schedule is the default
// target gas limit of proposer preferences, which a cluster's operators threshold-sign. A client gains the schedule,
// or an entry of it, by being upgraded, mirroring the fork rule, so a schedule beats none, and of two schedules the
// one that extends the other (networkconfig.Beacon.ExtendsGasLimitSchedule, on the whole schedules) wins. Of
// schedules neither of which extends the other, the first by configured client order (gc.clients) wins, and each
// such conflict is logged as an error (and recorded, so the client's activation hook doesn't log it again). It
// returns the config, a copy of the chosen one if the schedule came from elsewhere (candidates' configs are never
// modified: their clients' activation hooks still hold them), and the client the schedule came from, nil if no
// client served one.
func (gc *GoClient) chooseGasLimitSchedule(chosen beaconConfigCandidate, candidates []beaconConfigCandidate) (*networkconfig.Beacon, Client) {
	type scheduled struct {
		beaconConfigCandidate
		effective networkconfig.EffectiveGasLimitSchedule
		order     int
	}
	epoch := chosen.config.EstimatedCurrentEpoch()
	var eligible []scheduled
	for i, candidate := range candidates {
		if len(candidate.config.GasLimitSchedule) == 0 || chosen.config.AssertSame(candidate.config) != nil {
			continue
		}
		order := slices.Index(gc.clients, candidate.client)
		if order < 0 { // not expected: every candidate is one of gc.clients
			order = len(gc.clients) + i
		}
		eligible = append(eligible, scheduled{candidate, candidate.config.EffectiveGasLimitSchedule(epoch), order})
	}
	if len(eligible) == 0 {
		return chosen.config, nil
	}
	slices.SortFunc(eligible, func(a, b scheduled) int { return cmp.Compare(a.order, b.order) })

	// The first schedule no other one extends. Extends is a strict partial order, so there is one.
	best := eligible[0]
	for _, candidate := range eligible {
		if !slices.ContainsFunc(eligible, func(other scheduled) bool { return other.config.ExtendsGasLimitSchedule(candidate.config) }) {
			best = candidate
			break
		}
	}

	for _, candidate := range eligible {
		// A client whose schedule the chosen one extends lags; its activation hook flags it
		// (logGasLimitScheduleMismatch), as it does a client without a schedule.
		if candidate.client == best.client || candidate.effective.Equal(best.effective) ||
			best.config.ExtendsGasLimitSchedule(candidate.config) {
			continue
		}
		if !gc.recordGasLimitScheduleMismatch(candidate.client, best.effective, candidate.effective) {
			continue
		}
		gc.logGasLimitScheduleProblem("beacon config: clients that reported at startup serve conflicting "+
			"GAS_LIMIT_SCHEDULEs, neither extending the other; the node takes the schedule of "+
			"gas_limit_schedule_source (the first of them in the configured client order) for the default gas limit of "+
			"proposer preferences, so if the other client is right, fix that client and restart the node, or the "+
			"cluster's operators may sign different preferences",
			zap.String("gas_limit_schedule_source", best.client.Address()),
			zap.Stringer("node_gas_limit_schedule", best.effective),
			fields.Address(candidate.client.Address()),
			zap.Stringer("client_gas_limit_schedule", candidate.effective),
		)
	}

	if best.client == chosen.client {
		return chosen.config, chosen.client
	}
	adopted := *chosen.config
	adopted.GasLimitSchedule = slices.Clone(best.config.GasLimitSchedule)
	return &adopted, best.client
}

// offerBeaconConfig records a client's config as a candidate, replacing the client's earlier one, and reports
// whether it did: not once the node's config is chosen. Candidates are keyed by client rather than Address(), which
// masks paths and query values, so two beacon nodes can share one.
func (gc *GoClient) offerBeaconConfig(client Client, config *networkconfig.Beacon) bool {
	gc.beaconConfigMu.Lock()
	defer gc.beaconConfigMu.Unlock()

	if gc.beaconConfig != nil {
		return false
	}
	if i := slices.IndexFunc(gc.beaconConfigCandidates, func(c beaconConfigCandidate) bool { return c.client == client }); i >= 0 {
		gc.beaconConfigCandidates[i].config = config
	} else {
		gc.beaconConfigCandidates = append(gc.beaconConfigCandidates, beaconConfigCandidate{client: client, config: config})
	}
	select {
	case gc.beaconConfigCandidateAdded <- struct{}{}:
	default:
	}
	return true
}

// applyBeaconConfig checks a client's config against the node's and returns the node's. At startup, before the
// node's config is chosen, it first offers the client's config for the choice (chooseBeaconConfig) and waits for it.
func (gc *GoClient) applyBeaconConfig(ctx context.Context, client Client, beaconConfig *networkconfig.Beacon) (*networkconfig.Beacon, error) {
	if gc.offerBeaconConfig(client, beaconConfig) {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-gc.beaconConfigInit:
		}
	}

	gc.beaconConfigMu.RLock()
	defer gc.beaconConfigMu.RUnlock()

	gc.logGasLimitScheduleMismatch(client, gc.beaconConfig, beaconConfig)

	if err := gc.beaconConfig.AssertSame(beaconConfig); err != nil {
		var lag *networkconfig.ForkScheduleLagError
		if errors.As(err, &lag) {
			// The client and the node agree on the chain so far and differ only about a fork ahead of it: the
			// same network at different configuration versions, the normal state of a staggered client
			// upgrade. The node keeps the schedule it started with and keeps serving from the client, until
			// it gets close to a fork its schedule lacks (see reportForkScheduleLag).
			// A single client can't tell whether the node's schedule is still shared: leave that to the recheck.
			gc.reportForkScheduleLag(client.Address(), gc.beaconConfig, lag, true)
			return gc.beaconConfig, nil
		}
		return gc.beaconConfig, fmt.Errorf("beacon config misalign: %w", err)
	}

	return gc.beaconConfig, nil
}

// forkScheduleRecheckInterval paces recheckForkSchedules. go-eth2-client serves the spec from a cache it
// clears every five minutes, so a faster poll would only re-read the cached copy.
const forkScheduleRecheckInterval = 5 * time.Minute

// recheckForkSchedules re-reads every active client's config and reports any fork-schedule drift from the
// node's. The node's schedule is fixed when its config is chosen at startup and cannot change while it runs, so a
// client that learns of a fork later — the only client upgraded, or every client, while the connection came
// back within one probe so the activation hook never re-read it — would otherwise carry the node across
// that fork on the old schedule, failing every duty from then on with nothing in the logs naming the fork.
// Every client is read before any is reported, since whether the node's schedule is the stale one depends on
// whether any client still shares it (see reportForkScheduleLag).
func (gc *GoClient) recheckForkSchedules(ctx context.Context) {
	node := gc.getBeaconConfig()
	type clientConfig struct {
		client Client
		cfg    *networkconfig.Beacon
	}
	var read []clientConfig
	nodeBacked := false
	for _, c := range gc.clients {
		if !c.IsActive() {
			continue
		}
		cfg, err := gc.fetchBeaconConfig(ctx, c)
		if err != nil {
			gc.log.Debug("couldn't re-read a client's beacon config for the fork-schedule recheck", fields.Address(c.Address()), zap.Error(err))
			continue
		}
		read = append(read, clientConfig{c, cfg})
		nodeBacked = nodeBacked || node.AssertSame(cfg) == nil
	}
	for _, r := range read {
		gc.checkForkSchedule(r.client, r.cfg, nodeBacked)
	}
}

// checkForkSchedule compares a client's freshly read config with the node's: a fork-schedule lag on either
// side goes through reportForkScheduleLag; any other difference is reported as an error and the node carries
// on (the activation hook, which admits a client, fatals on it instead). nodeBacked tells whether some active
// client still shares the node's schedule.
func (gc *GoClient) checkForkSchedule(client Client, cfg *networkconfig.Beacon, nodeBacked bool) {
	clientAddr := client.Address()
	node := gc.getBeaconConfig()
	gc.logGasLimitScheduleMismatch(client, node, cfg)
	err := node.AssertSame(cfg)
	if err == nil {
		return
	}
	var lag *networkconfig.ForkScheduleLagError
	if errors.As(err, &lag) {
		gc.reportForkScheduleLag(clientAddr, node, lag, nodeBacked)
		return
	}
	gc.log.Error("beacon config: a client's config no longer matches the node's", fields.Address(clientAddr), zap.Error(err))
}

// logGasLimitScheduleMismatch reports a client whose GAS_LIMIT_SCHEDULE (EIP-8261) differs from the node's. The node
// keeps the schedule it started with: it is the default target gas limit of proposer preferences, which a cluster's
// operators threshold-sign without a consensus round, so operators whose schedules differ build different
// preferences and the cluster misses quorum on them. Not fatal, and not part of AssertSame: the client is on the
// same chain, and an operator-configured gas limit doesn't depend on the schedule.
//
// Only what can still change a signed value is compared (networkconfig.EffectiveGasLimitSchedule at the current
// epoch), and each distinct difference is logged once per client, not on every activation and recheck; a client
// that comes back in line and later differs again is logged again. Clients are keyed by object, not Address(),
// which masks paths and query values.
func (gc *GoClient) logGasLimitScheduleMismatch(client Client, node, cfg *networkconfig.Beacon) {
	epoch := node.EstimatedCurrentEpoch()
	ours, theirs := node.EffectiveGasLimitSchedule(epoch), cfg.EffectiveGasLimitSchedule(epoch)
	if !gc.recordGasLimitScheduleMismatch(client, ours, theirs) {
		return
	}
	gc.logGasLimitScheduleProblem("beacon config: a client's GAS_LIMIT_SCHEDULE differs from the node's; proposer "+
		"preferences keep the node's schedule for their default gas limit, so if the client is right, upgrade or fix "+
		"the client the node took its schedule from (gas_limit_schedule_source; none if no client served one) and "+
		"restart the node, or the cluster's operators may sign different preferences",
		zap.Stringer("node_gas_limit_schedule", ours),
		zap.String("gas_limit_schedule_source", gc.gasLimitScheduleSource),
		zap.Stringer("client_gas_limit_schedule", theirs),
		fields.Address(client.Address()),
	)
}

// Notes on why a gas-limit schedule problem is logged below error level.
const (
	gasLimitScheduleUnusedNote     = "this node doesn't use the gas-limit schedule (exporter mode)"
	gasLimitScheduleConfiguredNote = "the configured gas limit (ExperimentalGasLimit) overrides the gas-limit " +
		"schedule in proposer preferences, but the startup check that it doesn't exceed the schedule could not use " +
		"this client's schedule"
)

// logGasLimitScheduleProblem logs a GAS_LIMIT_SCHEDULE problem: as an error, since it changes the gas limit the
// operator signs in proposer preferences; as a warning, with a note, when a configured gas limit overrides the
// schedule (Options.GasLimitConfigured); or at debug level, with a note, on a node that doesn't use the schedule
// (Options.GasLimitScheduleUnused).
func (gc *GoClient) logGasLimitScheduleProblem(msg string, logFields ...zap.Field) {
	switch {
	case gc.gasLimitScheduleUnused:
		gc.log.Debug(msg, append(logFields, zap.String("note", gasLimitScheduleUnusedNote))...)
	case gc.gasLimitConfigured:
		gc.log.Warn(msg, append(logFields, zap.String("note", gasLimitScheduleConfiguredNote))...)
	default:
		gc.log.Error(msg, logFields...)
	}
}

// recordGasLimitScheduleMismatch records the client's schedule difference from the node's, and reports whether it is
// one not reported for the client yet. A client without a difference is forgotten.
func (gc *GoClient) recordGasLimitScheduleMismatch(client Client, ours, theirs networkconfig.EffectiveGasLimitSchedule) bool {
	gc.gasLimitScheduleMismatchMu.Lock()
	defer gc.gasLimitScheduleMismatchMu.Unlock()

	if ours.Equal(theirs) {
		delete(gc.gasLimitScheduleMismatches, client)
		return false
	}
	difference := ours.String() + " / " + theirs.String()
	if gc.gasLimitScheduleMismatches[client] == difference {
		return false
	}
	if gc.gasLimitScheduleMismatches == nil {
		gc.gasLimitScheduleMismatches = make(map[Client]string)
	}
	gc.gasLimitScheduleMismatches[client] = difference
	return true
}

// forkScheduleLagStopEpochs is how close to a fork the node stops when its schedule is the stale side (it lacks
// the fork, or no client shares its schedule for it): two epochs, so the restarted node has the new schedule
// before the fork's one-epoch pre-fork window opens (Gloas' preference pre-emission).
const forkScheduleLagStopEpochs = 2

// reportForkScheduleLag says which side of a fork-schedule disagreement has to move. Ours is the node's
// schedule, chosen at startup (chooseBeaconConfig; node_config_source names the client it came from) and
// fixed since.
//
// When it lacks a fork the client schedules, the node is the stale side: it adopts the fork only on a
// restart, as long as a client that schedules the fork reports in time. Crossing the fork on the old
// schedule fails every duty, so this is an error, and within forkScheduleLagStopEpochs of the fork the
// node stops.
//
// When the node schedules the fork and the client doesn't, or both schedule it differently, the node is the
// stale side if no active client still shares its schedule (nodeBacked is false): the fork moved or was
// dropped after the node started. Crossing the earlier of the two epochs on that schedule fails every duty, so
// this is an error, and within forkScheduleLagStopEpochs of that epoch the node stops. Otherwise the client is
// the likely stale side. When it lacks the fork it needs upgrading before the fork: a warning, as the node
// keeps serving from it until then; if only the config source reported the node's config at startup, the
// warning says so, as the fork may then be one the network doesn't schedule. Two schedules that both name the
// fork but differ (epoch or version) can't be told apart from here, so that is an error, with the restart
// advice conditional on the client being right.
func (gc *GoClient) reportForkScheduleLag(clientAddr string, node *networkconfig.Beacon, lag *networkconfig.ForkScheduleLagError, nodeBacked bool) {
	logFields := []zap.Field{
		zap.String("fork", lag.Version.String()),
		zap.String("node_config", networkconfig.DescribeForkSchedule(lag.Ours)),
		zap.String("node_config_source", gc.beaconConfigSource),
		zap.String("client", networkconfig.DescribeForkSchedule(lag.Theirs)),
		fields.Address(clientAddr),
	}
	nodeScheduled := lag.Ours.Epoch != networkconfig.FarFutureEpoch
	clientScheduled := lag.Theirs.Epoch != networkconfig.FarFutureEpoch
	switch {
	case clientScheduled && !nodeScheduled:
		const nodeLags = "beacon config: a client schedules a fork the node started without, which the node cannot adopt while running; " +
			"upgrade every client that lacks it, then restart the node before that fork"
		logFields = append(logFields, fields.Epoch(lag.Theirs.Epoch))
		if node.EstimatedCurrentEpoch()+forkScheduleLagStopEpochs >= lag.Theirs.Epoch {
			gc.log.Fatal(nodeLags+"; stopping, as the fork is too close to cross on the old schedule", logFields...)
			return // tests may override Fatal's behavior
		}
		gc.log.Error(nodeLags, logFields...)
	case !nodeBacked:
		const nodeStale = "beacon config: no client schedules a fork as the node's config does; if the clients are right, " +
			"the fork moved or was dropped after the node started, which the node cannot adopt while running: restart the node before the logged epoch"
		earlier := min(lag.Ours.Epoch, lag.Theirs.Epoch)
		logFields = append(logFields, fields.Epoch(earlier))
		if node.EstimatedCurrentEpoch()+forkScheduleLagStopEpochs >= earlier {
			gc.log.Fatal(nodeStale+"; stopping, as that epoch is too close to cross on a schedule no client shares", logFields...)
			return // tests may override Fatal's behavior
		}
		gc.log.Error(nodeStale, logFields...)
	case nodeScheduled && !clientScheduled:
		const clientLags = "beacon config: a client has not scheduled a fork the node's config schedules"
		logFields = append(logFields, fields.Epoch(lag.Ours.Epoch))
		if gc.beaconConfigSourceAlone {
			gc.log.Warn(clientLags+", a config only its source reported at startup; if the network schedules the fork, "+
				"upgrade the client before that fork, otherwise fix the node's config source and restart the node", logFields...)
		} else {
			gc.log.Warn(clientLags+"; upgrade the client before that fork", logFields...)
		}
	default:
		gc.log.Error("beacon config: a client and the node's config schedule a fork differently; "+
			"if the client is right, fix every client that disagrees with it, the node's config source included, then restart the node before that fork",
			logFields...)
	}
}

var (
	errSyncing    = fmt.Errorf("syncing")
	errOptimistic = fmt.Errorf("optimistic")
)

// Healthy returns if the consensus client (for single-client) or at least one of consensus clients (for multi-client)
// is currently healthy.
// It's healthy if it:
// - responds to API requests
// - is already synced (including sync-distance check)
// - is not optimistic (see https://github.com/ethereum/consensus-specs/blob/dev/sync/optimistic.md#block-production)
// Note, for multi-client case this function is checking every client separately instead of simply relying on the
// corresponding multi-client `NodeSyncing` endpoint - this is because multi-client implementation does not allow
// for sync-distance to be > 1 while we do want to allow for that (in case we have multiple clients and none of them
// has sync-distance of <= 1 we still want Healthy to report success so that SSV node can survive such occasional CL
// hiccups without having to restart).
func (gc *GoClient) Healthy(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var hasHealthy atomic.Bool
	errCh := make(chan error, len(gc.clients))

	for _, client := range gc.clients {
		go func() {
			if err := gc.checkNodeHealth(ctx, client); err != nil {
				errCh <- fmt.Errorf("check node health: %w", err)
				return
			}

			if hasHealthy.CompareAndSwap(false, true) {
				cancel() // one healthy node is enough
			}
		}()
	}

	// Wait only for the result: either one success or all errors
	var errs error
	for i := 0; i < len(gc.clients); i++ {
		select {
		case <-ctx.Done():
			// If we have a healthy client, return no error
			if hasHealthy.Load() {
				return nil
			}
			// Otherwise, collect errors and keep going
		case err := <-errCh:
			errs = errors.Join(errs, err)
		}
	}

	if !hasHealthy.Load() {
		return errs
	}

	return nil
}

// checkNodeHealth checks client's healthiness by checking if it's synced.
func (gc *GoClient) checkNodeHealth(ctx context.Context, client Client) error {
	reqStart := time.Now()
	nodeSyncingResp, err := client.NodeSyncing(ctx, &api.NodeSyncingOpts{})
	recordRequest(ctx, gc.log, "NodeSyncing", client, http.MethodGet, false, time.Since(reqStart), err)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil // already found healthy nodes
		}
		recordBeaconClientStatus(ctx, statusUnknown, client.Address())
		return errSingleClient(fmt.Errorf("fetch node syncing status: %w", err), client.Address(), "NodeSyncing")
	}
	if err := checkPtrResponse(nodeSyncingResp, "node syncing"); err != nil {
		recordBeaconClientStatus(ctx, statusUnknown, client.Address())
		return errSingleClient(err, client.Address(), "NodeSyncing")
	}

	syncState := nodeSyncingResp.Data

	recordBeaconClientStatus(ctx, statusSyncing, client.Address())
	recordSyncDistance(ctx, syncState.SyncDistance, client.Address())

	if syncState.IsSyncing && syncState.SyncDistance > gc.syncDistanceTolerance {
		return errSyncing
	}
	if syncState.IsOptimistic {
		return errOptimistic
	}

	recordBeaconClientStatus(ctx, statusSynced, client.Address())

	return nil
}
