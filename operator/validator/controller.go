package validator

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/ethereum/go-ethereum/common"
	"github.com/jellydator/ttlcache/v3"
	specqbft "github.com/ssvlabs/ssv-spec/qbft"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/ssvsigner/ekm"

	"github.com/ssvlabs/ssv/doppelganger"
	"github.com/ssvlabs/ssv/ibft/storage"
	"github.com/ssvlabs/ssv/message/validation"
	"github.com/ssvlabs/ssv/network"
	"github.com/ssvlabs/ssv/network/commons"
	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability"
	"github.com/ssvlabs/ssv/observability/log"
	"github.com/ssvlabs/ssv/observability/log/fields"
	"github.com/ssvlabs/ssv/observability/traces"
	operatordatastore "github.com/ssvlabs/ssv/operator/datastore"
	"github.com/ssvlabs/ssv/operator/duties"
	nodestorage "github.com/ssvlabs/ssv/operator/storage"
	"github.com/ssvlabs/ssv/operator/validator/metadata"
	"github.com/ssvlabs/ssv/operator/validators"
	beaconprotocol "github.com/ssvlabs/ssv/protocol/v2/blockchain/beacon"
	"github.com/ssvlabs/ssv/protocol/v2/message"
	protocolp2p "github.com/ssvlabs/ssv/protocol/v2/p2p"
	"github.com/ssvlabs/ssv/protocol/v2/qbft"
	qbftcontroller "github.com/ssvlabs/ssv/protocol/v2/qbft/controller"
	"github.com/ssvlabs/ssv/protocol/v2/qbft/roundtimer"
	"github.com/ssvlabs/ssv/protocol/v2/queue/worker"
	"github.com/ssvlabs/ssv/protocol/v2/ssv"
	"github.com/ssvlabs/ssv/protocol/v2/ssv/queue"
	"github.com/ssvlabs/ssv/protocol/v2/ssv/runner"
	"github.com/ssvlabs/ssv/protocol/v2/ssv/validator"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
	registrystorage "github.com/ssvlabs/ssv/registry/storage"
	"github.com/ssvlabs/ssv/storage/basedb"
)

//go:generate go tool -modfile=../../tool.mod mockgen -package=mocks -destination=./mocks/controller.go -source=./controller.go

// MessageTraceHandler traces consensus and partial-signature messages observed for validators this node does not run.
type MessageTraceHandler func(
	ctx context.Context,
	msg *queue.SSVMessage,
	verifySig func(*spectypes.PartialSignatureMessages) error,
) error

// ControllerOptions for creating a validator controller
type ControllerOptions struct {
	Context                        context.Context
	DB                             basedb.Database
	SignatureCollectionTimeout     time.Duration `yaml:"SignatureCollectionTimeout" env:"SIGNATURE_COLLECTION_TIMEOUT" env-description:"Timeout for signature collection after consensus"`
	MetadataUpdateInterval         time.Duration `yaml:"MetadataUpdateInterval" env:"METADATA_UPDATE_INTERVAL" env-description:"Interval for updating validator metadata"` // used outside of validator controller, left for compatibility
	HistorySyncBatchSize           int           `yaml:"HistorySyncBatchSize" env:"HISTORY_SYNC_BATCH_SIZE" env-description:"Maximum number of messages to sync in a single batch"`
	MinPeers                       int           `yaml:"MinimumPeers" env:"MINIMUM_PEERS" env-description:"Minimum number of peers required for sync"`
	Network                        P2PNetwork
	Beacon                         beaconprotocol.BeaconNode
	FullNode                       bool `yaml:"FullNode" env:"FULLNODE" env-description:"Store complete message history instead of just latest messages"`
	ExporterMode                   bool
	BeaconSigner                   ekm.BeaconSigner
	OperatorSigner                 ssvtypes.OperatorSigner
	OperatorDataStore              operatordatastore.OperatorDataStore
	RegistryStorage                nodestorage.Storage
	ValidatorRegistrationSubmitter runner.ValidatorRegistrationSubmitter
	NewDecidedHandler              qbftcontroller.NewDecidedHandler
	DutyRoles                      []spectypes.BeaconRole
	MessageTraceHandler            MessageTraceHandler
	StorageMap                     *storage.ParticipantStores
	ValidatorStore                 registrystorage.ValidatorStore
	MessageValidator               validation.MessageValidator
	ValidatorsMap                  *validators.ValidatorsMap
	DoppelgangerHandler            doppelganger.Provider
	NetworkConfig                  *networkconfig.Network
	ValidatorSyncer                *metadata.Syncer
	Graffiti                       []byte
	ProposerDelay                  time.Duration
	ProposerDelayEPBS              time.Duration
	LegacyProposerRoundTimeout     bool
	Builders                       gloas.BuilderConfig

	// worker flags
	WorkersCount    int `yaml:"MsgWorkersCount" env:"MSG_WORKERS_COUNT" env-description:"Number of message processing workers"`
	QueueBufferSize int `yaml:"MsgWorkerBufferSize" env:"MSG_WORKER_BUFFER_SIZE" env-description:"Size of message worker queue buffer"`
	// Chosen from BenchmarkRouterFanout for the current pod shape, where the
	// 3.6 CPU cgroup quota rounds to GOMAXPROCS=4.
	MsgRouterConcurrency int    `yaml:"MsgRouterConcurrency" env:"MSG_ROUTER_CONCURRENCY" env-description:"Number of goroutines draining the network message router; 16 is tuned for ~4 vCPU pods, override on larger hosts"`
	GasLimit             uint64 `yaml:"ExperimentalGasLimit" env:"EXPERIMENTAL_GAS_LIMIT" env-description:"Target gas limit of validator registrations, which stop at the Gloas fork (ExperimentalGasLimitEPBS applies from then on). Must match across the committee, otherwise the threshold signature fails. Unset (0): 36000000. Do not change unless you know what you're doing"`
	GasLimitEPBS         uint64 `yaml:"ExperimentalGasLimitEPBS" env:"EXPERIMENTAL_GAS_LIMIT_EPBS" env-description:"Post-ePBS (Gloas) counterpart of ExperimentalGasLimit: target gas limit of proposer preferences, which replace validator registrations at the Gloas fork. Must match across the committee, otherwise the threshold signature fails. Unset (0): the SSV network config's gas-limit schedule (EIP-8261) value for the proposal epoch, otherwise 36000000. Do not change unless you know what you're doing"`
}

func (o *ControllerOptions) ApplyDefaults() {
	o.SignatureCollectionTimeout = 5 * time.Second
	o.MetadataUpdateInterval = 12 * time.Minute
	o.HistorySyncBatchSize = 25
	o.MinPeers = 2
	o.WorkersCount = 256
	o.QueueBufferSize = 65536
	o.MsgRouterConcurrency = 16
}

type SharesStorage interface {
	Get(txn basedb.Reader, pubKey []byte) (*ssvtypes.SSVShare, bool)
	List(txn basedb.Reader, filters ...registrystorage.SharesFilter) []*ssvtypes.SSVShare
	Range(txn basedb.Reader, fn func(*ssvtypes.SSVShare) bool)
}

type P2PNetwork interface {
	protocolp2p.Network
	UseMessageRouter(router network.MessageRouter)
	SubscribeRandoms(numSubnets int) error
	ActiveSubnets() commons.Subnets
	FixedSubnets() commons.Subnets
}

// Controller manages SSV node validators (their shares).
type Controller struct {
	ctx context.Context

	logger *zap.Logger

	networkConfig                  *networkconfig.Network
	sharesStorage                  SharesStorage
	operatorsStorage               registrystorage.Operators
	validatorRegistrationSubmitter runner.ValidatorRegistrationSubmitter
	ibftStorageMap                 *storage.ParticipantStores

	beacon         beaconprotocol.BeaconNode
	beaconSigner   ekm.BeaconSigner
	operatorSigner ssvtypes.OperatorSigner

	operatorDataStore operatordatastore.OperatorDataStore

	validatorCommonOpts *validator.CommonOptions
	validatorStore      registrystorage.ValidatorStore
	validatorsMap       *validators.ValidatorsMap

	// validatorStartFunc is a struct-field so we can mock it out for testing.
	validatorStartFunc func(validator *validator.Validator) (bool, error)
	// validatorsInitDone is closed once all committee validators have been initialized.
	validatorsInitDone chan struct{}

	// dutyGuard ensures once-per-validator committee duty execution, it is defined here so we can
	// share it between different committees.
	dutyGuard *validator.CommitteeDutyGuard

	validatorSyncer *metadata.Syncer

	operatorsIDs         *sync.Map
	network              P2PNetwork
	messageRouter        *messageRouter
	msgRouterConcurrency int
	messageWorker        *worker.Worker
	historySyncBatchSize int
	messageValidator     validation.MessageValidator

	// messageWorkerFillReg reports the exporter queue fill gauge in exporter mode; Stop unregisters it.
	messageWorkerFillReg metric.Registration

	// committeesObservers is a cache of initialized committeeObserver instances
	committeesObservers      *ttlcache.Cache[spectypes.MessageID, *validator.CommitteeObserver]
	committeesObserversMutex sync.Mutex

	attesterRoots        *ttlcache.Cache[phase0.Root, struct{}]
	aggregatorRoots      *ttlcache.Cache[phase0.Root, struct{}]
	syncCommRoots        *ttlcache.Cache[phase0.Root, struct{}]
	syncCommContribRoots *ttlcache.Cache[phase0.Root, struct{}]
	envelopeRoots        *ttlcache.Cache[phase0.Root, struct{}]
	beaconVoteRoots      *ttlcache.Cache[validator.BeaconVoteCacheKey, struct{}]
	aggregatorCommRoots  *ttlcache.Cache[validator.AggregatorCommitteeCacheKey, struct{}]

	domainCache *validator.DomainCache

	indicesChangeCh         chan struct{}
	validatorRegistrationCh chan duties.RegistrationDescriptor
	validatorExitCh         chan duties.ExitDescriptor
	feeRecipientChangeCh    chan struct{}

	messageTraceHandler MessageTraceHandler
}

// NewController creates a new validator controller instance.
func NewController(logger *zap.Logger, options ControllerOptions) *Controller {
	logger.Debug("setting up validator controller")
	if !options.ExporterMode && options.NetworkConfig != nil {
		warnPreGloasGasLimitIgnored(logger, options.NetworkConfig, options.GasLimit)
		warnGasLimitDiffersFromSchedule(logger, options.NetworkConfig, options.GasLimitEPBS)
	}

	// lookup in a map that holds all relevant operators
	operatorsIDs := &sync.Map{}

	workerCfg := &worker.Config{
		Ctx:          options.Context,
		WorkersCount: options.WorkersCount,
		Buffer:       options.QueueBufferSize,
	}
	validatorCommonOpts := validator.NewCommonOptions(validator.CommonOptions{
		NetworkConfig:              options.NetworkConfig,
		Network:                    options.Network,
		Beacon:                     options.Beacon,
		Storage:                    options.StorageMap,
		Signer:                     options.BeaconSigner,
		OperatorSigner:             options.OperatorSigner,
		DoppelgangerHandler:        options.DoppelgangerHandler,
		NewDecidedHandler:          options.NewDecidedHandler,
		FullNode:                   options.FullNode,
		ExporterMode:               options.ExporterMode,
		GasLimit:                   options.GasLimit,
		GasLimitEPBS:               options.GasLimitEPBS,
		FeeRecipients:              options.RegistryStorage,
		MessageValidator:           options.MessageValidator,
		Graffiti:                   options.Graffiti,
		ProposerDelay:              options.ProposerDelay,
		ProposerDelayEPBS:          options.ProposerDelayEPBS,
		LegacyProposerRoundTimeout: options.LegacyProposerRoundTimeout,
		Builders:                   options.Builders,
	}, options.HistorySyncBatchSize)

	cacheTTL := 2 * options.NetworkConfig.EpochDuration() // #nosec G115

	ctrl := &Controller{
		logger:                         logger.Named(log.NameController),
		networkConfig:                  options.NetworkConfig,
		sharesStorage:                  options.RegistryStorage.Shares(),
		operatorsStorage:               options.RegistryStorage,
		validatorRegistrationSubmitter: options.ValidatorRegistrationSubmitter,
		ibftStorageMap:                 options.StorageMap,
		validatorStore:                 options.ValidatorStore,
		ctx:                            options.Context,
		beacon:                         options.Beacon,
		operatorDataStore:              options.OperatorDataStore,
		beaconSigner:                   options.BeaconSigner,
		operatorSigner:                 options.OperatorSigner,
		network:                        options.Network,
		messageTraceHandler:            options.MessageTraceHandler,

		validatorsMap:       options.ValidatorsMap,
		validatorCommonOpts: validatorCommonOpts,

		validatorSyncer: options.ValidatorSyncer,

		operatorsIDs: operatorsIDs,

		messageRouter:        newMessageRouter(logger),
		msgRouterConcurrency: options.MsgRouterConcurrency,
		messageWorker:        worker.NewWorker(logger, workerCfg),
		historySyncBatchSize: options.HistorySyncBatchSize,

		committeesObservers: ttlcache.New(
			ttlcache.WithTTL[spectypes.MessageID, *validator.CommitteeObserver](cacheTTL),
		),
		attesterRoots: ttlcache.New(
			ttlcache.WithTTL[phase0.Root, struct{}](cacheTTL),
		),
		aggregatorRoots: ttlcache.New(
			ttlcache.WithTTL[phase0.Root, struct{}](cacheTTL),
		),
		syncCommRoots: ttlcache.New(
			ttlcache.WithTTL[phase0.Root, struct{}](cacheTTL),
		),
		syncCommContribRoots: ttlcache.New(
			ttlcache.WithTTL[phase0.Root, struct{}](cacheTTL),
		),
		envelopeRoots: ttlcache.New(
			ttlcache.WithTTL[phase0.Root, struct{}](cacheTTL),
		),
		domainCache: validator.NewDomainCache(options.Beacon, cacheTTL),
		beaconVoteRoots: ttlcache.New(
			ttlcache.WithTTL[validator.BeaconVoteCacheKey, struct{}](cacheTTL),
		),
		aggregatorCommRoots: ttlcache.New(
			ttlcache.WithTTL[validator.AggregatorCommitteeCacheKey, struct{}](cacheTTL),
		),
		indicesChangeCh:         make(chan struct{}),
		validatorRegistrationCh: make(chan duties.RegistrationDescriptor),
		validatorExitCh:         make(chan duties.ExitDescriptor),
		feeRecipientChangeCh:    make(chan struct{}, 1),

		validatorStartFunc: func(validator *validator.Validator) (bool, error) {
			return validator.Start()
		},
		validatorsInitDone: make(chan struct{}),

		dutyGuard: validator.NewCommitteeDutyGuard(),

		messageValidator: options.MessageValidator,
	}

	// Start automatic expired item deletion in nonCommitteeValidators.
	go ctrl.committeesObservers.Start()
	// Delete old root and domain entries.
	go ctrl.attesterRoots.Start()
	go ctrl.aggregatorRoots.Start()
	go ctrl.syncCommRoots.Start()
	go ctrl.syncCommContribRoots.Start()
	go ctrl.envelopeRoots.Start()
	go ctrl.domainCache.Start()
	go ctrl.beaconVoteRoots.Start()
	go ctrl.aggregatorCommRoots.Start()

	return ctrl
}

// Stop releases what isn't tied to the controller's context: the ttlcache cleanup loops started in
// NewController, which otherwise run until the process exits, and the exporter queue fill gauge's callback.
// Context-bound goroutines (e.g. the message worker) stop via the controller's ctx instead.
func (c *Controller) Stop() {
	c.committeesObservers.Stop()
	c.attesterRoots.Stop()
	c.aggregatorRoots.Stop()
	c.syncCommRoots.Stop()
	c.syncCommContribRoots.Stop()
	c.envelopeRoots.Stop()
	c.domainCache.Stop()
	c.beaconVoteRoots.Stop()
	c.aggregatorCommRoots.Stop()
	if c.messageWorkerFillReg != nil {
		_ = c.messageWorkerFillReg.Unregister()
	}
}

func (c *Controller) IndicesChangeChan() chan struct{} {
	return c.indicesChangeCh
}

func (c *Controller) ValidatorRegistrationChan() <-chan duties.RegistrationDescriptor {
	return c.validatorRegistrationCh
}

func (c *Controller) ValidatorExitChan() <-chan duties.ExitDescriptor {
	return c.validatorExitCh
}

func (c *Controller) FeeRecipientChangeChan() <-chan struct{} {
	return c.feeRecipientChangeCh
}

// GetValidatorStats returns stats of validators, including the following:
//   - the amount of validators in the network
//   - the amount of active validators (i.e. not slashed or existed)
//   - the amount of validators assigned to this operator
func (c *Controller) GetValidatorStats() (uint64, uint64, uint64, error) {
	operatorShares := uint64(0)
	active, total := uint64(0), uint64(0)
	c.sharesStorage.Range(nil, func(s *ssvtypes.SSVShare) bool {
		if ok := s.BelongsToOperator(c.operatorDataStore.GetOperatorID()); ok {
			operatorShares++
		}
		if s.IsParticipating(c.networkConfig.Beacon, c.networkConfig.EstimatedCurrentEpoch()) {
			active++
		}
		total++
		return true
	})
	return total, active, operatorShares, nil
}

// enqueueExporterMessage hands a consensus or partial-signature message to the exporter's message
// worker, counting it as dropped when the worker queue is full.
func (c *Controller) enqueueExporterMessage(m *queue.SSVMessage) {
	if !c.messageWorker.TryEnqueue(m) {
		exporterQueueDroppedMessagesCounter.Add(c.ctx, 1, metric.WithAttributes(
			observability.ValidatorMsgTypeAttribute(m.MsgType),
			observability.RunnerRoleAttribute(m.MsgID.GetRoleType()),
		))
		c.logger.Warn("exporter message queue is full, dropping message",
			fields.MessageType(m.MsgType), fields.RunnerRole(m.MsgID.GetRoleType()))
	}
}

func (c *Controller) handleRouterMessages() {
	for {
		msg, ok := c.messageRouter.Receive(c.ctx)
		if !ok {
			c.logger.Debug("router message handler stopped")
			return
		}

		switch m := msg.(type) {
		case *queue.SSVMessage:
			if m.MsgType == message.SSVEventMsgType {
				continue
			}

			// TODO: only try copying clusterid if validator failed
			dutyExecutorID := m.GetID().GetDutyExecutorID()
			var cid spectypes.CommitteeID
			copy(cid[:], dutyExecutorID[16:])

			if v, ok := c.validatorsMap.GetValidator(spectypes.ValidatorPK(dutyExecutorID)); ok {
				v.EnqueueMessage(c.ctx, m)
			} else if vc, ok := c.validatorsMap.GetCommittee(cid); ok {
				vc.EnqueueMessage(c.ctx, m)
			} else if c.validatorCommonOpts.ExporterMode {
				if m.MsgType != spectypes.SSVConsensusMsgType && m.MsgType != spectypes.SSVPartialSignatureMsgType {
					continue
				}
				c.enqueueExporterMessage(m)
			} else {
				c.logUndeliverableOwnValidatorMessage(m, dutyExecutorID)
			}

		default:
			// This should be impossible because the channel is typed.
			c.logger.Fatal("unknown message type from router", zap.Any("message", m))
		}
	}
}

// logUndeliverableOwnValidatorMessage makes the silent drop of a message routed to a validator with
// no running local instance diagnosable — but only when the validator is ours: on shared subnets this
// fall-through also swallows other operators' validator traffic, which is routine and must stay
// quiet. The own-validator case is typically a peer's message racing this node's validator startup
// right after registration (the share already passes message validation before the instance starts).
// A one-shot broadcast lost here — e.g. a §5 proposer-preferences partial — has no redelivery, so
// this line is what a starved-duty investigation greps for.
func (c *Controller) logUndeliverableOwnValidatorMessage(msg *queue.SSVMessage, dutyExecutorID []byte) {
	if c.validatorStore == nil || c.operatorDataStore == nil {
		return
	}
	share, ok := c.validatorStore.Validator(dutyExecutorID)
	if !ok || !share.BelongsToOperator(c.operatorDataStore.GetOperatorID()) {
		return
	}

	logger := c.logger.With(
		fields.RunnerRole(msg.GetID().GetRoleType()),
		fields.MessageType(msg.MsgType),
		fields.PubKey(dutyExecutorID),
	)
	if psm, ok := msg.Body.(*spectypes.PartialSignatureMessages); ok && psm != nil {
		logger = logger.With(fields.Slot(psm.Slot), zap.Uint64("signer", ssvtypes.PartialSigMsgSigner(psm)))
	}
	logger.Debug("dropping message for own validator with no running instance")
}

var nonCommitteeValidatorTTLs = map[spectypes.RunnerRole]int{
	spectypes.RoleCommittee:           64,
	spectypes.RoleAggregatorCommittee: 4,
	spectypes.RoleProposer:            4,
	ssvtypes.RoleAggregator:           4,
	//spectypes.BNRoleSyncCommittee:             4,
	ssvtypes.RoleSyncCommitteeContribution: 4,
	spectypes.RolePTCAttester:              4,
	// Preferences for a proposal slot arrive across the proposer lookahead, up to two epochs early.
	spectypes.RoleProposerPreferences: 64,
}

func (c *Controller) handleWorkerMessages(ctx context.Context, msg network.DecodedSSVMessage) error {
	ssvMsg := msg.(*queue.SSVMessage)

	var ncv *validator.CommitteeObserver

	item := c.committeesObservers.Get(ssvMsg.GetID())
	if item == nil || item.Value() == nil {
		committeeObserverOptions := validator.CommitteeObserverOptions{
			Logger:               c.logger,
			BeaconConfig:         c.networkConfig.Beacon,
			ValidatorStore:       c.validatorStore,
			Network:              c.validatorCommonOpts.Network,
			Storage:              c.validatorCommonOpts.Storage,
			FullNode:             c.validatorCommonOpts.FullNode,
			OperatorSigner:       c.validatorCommonOpts.OperatorSigner,
			NewDecidedHandler:    c.validatorCommonOpts.NewDecidedHandler,
			AttesterRoots:        c.attesterRoots,
			AggregatorRoots:      c.aggregatorRoots,
			SyncCommRoots:        c.syncCommRoots,
			SyncCommContribRoots: c.syncCommContribRoots,
			EnvelopeRoots:        c.envelopeRoots,
			DomainCache:          c.domainCache,
			BeaconVoteRoots:      c.beaconVoteRoots,
			AggregatorCommRoots:  c.aggregatorCommRoots,
		}

		ncv = validator.NewCommitteeObserver(ssvMsg.GetID(), committeeObserverOptions)

		ttlSlots := nonCommitteeValidatorTTLs[ssvMsg.MsgID.GetRoleType()]
		ttl := time.Duration(ttlSlots) * c.networkConfig.SlotDuration

		c.committeesObservers.Set(ssvMsg.GetID(), ncv, ttl)
	} else {
		ncv = item.Value()
	}

	if c.messageTraceHandler != nil {
		return c.messageTraceHandler(c.ctx, ssvMsg, ncv.VerifySig)
	}

	return c.handleNonCommitteeMessages(ctx, ssvMsg, ncv)
}

func (c *Controller) handleNonCommitteeMessages(
	ctx context.Context,
	msg *queue.SSVMessage,
	ncv *validator.CommitteeObserver,
) error {
	c.committeesObserversMutex.Lock()
	defer c.committeesObserversMutex.Unlock()

	if msg.MsgType == spectypes.SSVConsensusMsgType {
		// Only proposals matter, for the roots they carry: the committee roles' per-role roots and the
		// Gloas proposer's §6 envelope root.
		role := msg.MsgID.GetRoleType()
		if role != spectypes.RoleCommittee && role != spectypes.RoleAggregatorCommittee && role != spectypes.RoleProposer {
			return nil
		}

		subMsg, ok := msg.Body.(*specqbft.Message)
		if !ok || subMsg == nil || subMsg.MsgType != specqbft.ProposalMsgType {
			return nil
		}

		return ncv.SaveRoots(ctx, msg)
	}

	if msg.MsgType == spectypes.SSVPartialSignatureMsgType {
		return ncv.ProcessMessage(msg)
	}

	return nil
}

// StartValidators loads all persisted shares and sets up the corresponding validators
func (c *Controller) StartValidators(_ context.Context, validators []*validator.Validator) error {
	// TODO: Pass context wherever the execution flow may be blocked.

	started, errs := c.startValidators(validators)

	if started == 0 {
		return fmt.Errorf("none of %d validators started successfully", len(validators))
	}

	c.logger.Info("started validators",
		zap.Int("attempted", len(validators)),
		zap.Int("started", started),
		zap.Int("failures", len(errs)),
	)

	return nil
}

func (c *Controller) startValidators(validators []*validator.Validator) (started int, errs []error) {
	for _, v := range validators {
		s, err := c.startValidator(v)
		if err != nil {
			c.logger.Error("could not start validator", zap.Error(err))
			errs = append(errs, err)
			continue
		}
		if s {
			started++
		}
	}

	return started, errs
}

// InitValidators initializes validators our own Operator manages. This func skips initializing shares
// w/o metadata - those will be initialized and started later on (once we can fetch metadata for those).
func (c *Controller) InitValidators() ([]*validator.Validator, error) {
	defer close(c.validatorsInitDone)

	if c.validatorCommonOpts.ExporterMode {
		// For Exporter, there are no committee validators to set up.
		return nil, nil
	}

	c.logger.Info("loading own non-liquidated validators to initialize ...")

	// Load non-liquidated shares that belong to our own Operator.
	ownShares := c.sharesStorage.List(
		nil,
		registrystorage.ByNotLiquidated(),
		registrystorage.ByOperatorID(c.operatorDataStore.GetOperatorID()),
	)
	if len(ownShares) == 0 {
		c.logger.Info("no validators to initialize: no own non-liquidated validator shares found in DB")
		return nil, nil
	}

	c.logger.Info("initializing validators ...", zap.Int("shares", len(ownShares)))

	var errs []error
	var missingMetadata, invalidShares int
	validatorsInitialized := make([]*validator.Validator, 0, len(ownShares))
	start := time.Now()
	for _, share := range ownShares {
		v, hasMetadata, err := c.onShareInit(share)
		if errors.Is(err, ssvtypes.ErrInvalidSharePublicKeys) {
			// Skip rather than fail, so a node whose own shares are all invalid can still start.
			c.logger.Error("skipping validator with invalid share",
				fields.PubKey(share.ValidatorPubKey[:]),
				zap.Bool("own_validator", true),
				zap.Error(err))
			invalidShares++
			continue
		}
		if err != nil {
			c.logger.Warn("could not initialize validator", fields.PubKey(share.ValidatorPubKey[:]), zap.Error(err))
			errs = append(errs, err)
			continue
		}
		if !hasMetadata {
			missingMetadata++
			continue
		}
		validatorsInitialized = append(validatorsInitialized, v)
	}

	c.logger.Info(
		"initialized validators",
		zap.Int("attempted", len(ownShares)),
		zap.Int("initialized", len(validatorsInitialized)),
		zap.Int("missing_metadata", missingMetadata),
		zap.Int("failures", len(errs)),
		zap.Int("invalid_shares", invalidShares),
		zap.Int("committees", c.validatorsMap.SizeCommittees()),
		fields.Took(time.Since(start)),
	)

	// Invalid shares are skipped above, so they don't count toward "all".
	if len(errs) > 0 && len(errs) == len(ownShares)-invalidShares {
		return nil, fmt.Errorf("all %d validators errored during initialization", len(errs))
	}

	return validatorsInitialized, nil
}

// StartNetworkHandlers init msg worker that handles network messages
func (c *Controller) StartNetworkHandlers() {
	if c.msgRouterConcurrency <= 0 {
		c.logger.Fatal("msgRouterConcurrency must be > 0")
	}
	c.network.UseMessageRouter(c.messageRouter)
	for i := 0; i < c.msgRouterConcurrency; i++ {
		go c.handleRouterMessages()
	}
	c.messageWorker.UseHandler(c.handleWorkerMessages)
	if c.validatorCommonOpts.ExporterMode {
		// It fails only on instrument misuse, and the gauge is optional: log rather than fail.
		if reg, err := observeExporterQueueFill(c.messageWorker); err != nil {
			c.logger.Warn("could not register exporter queue fill gauge", zap.Error(err))
		} else {
			c.messageWorkerFillReg = reg
		}
	}
}

// startEligibleValidators starts validators that transitioned to eligible to start due to a metadata update.
func (c *Controller) startEligibleValidators(ctx context.Context, pubKeys []spectypes.ValidatorPK) (count int) {
	// Build a map for quick lookup to ensure only explicitly listed validators start.
	validatorsSet := make(map[spectypes.ValidatorPK]struct{}, len(pubKeys))
	for _, v := range pubKeys {
		validatorsSet[v] = struct{}{}
	}

	// Filtering shares again ensures:
	// 1. Validators still exist (not removed or liquidated).
	// 2. They belong to this operator (ownership check).

	// Note: A validator might be removed from storage after being fetched but before starting.
	// In this case, it could still be added to validatorsMap despite no longer existing in sharesStorage,
	// leading to unnecessary tracking.
	operatorID := c.operatorDataStore.GetOperatorID()
	shares := c.sharesStorage.List(
		nil,
		registrystorage.ByOperatorID(operatorID),
		registrystorage.ByNotLiquidated(),
		func(share *ssvtypes.SSVShare) bool {
			_, exists := validatorsSet[share.ValidatorPubKey]
			return exists
		},
	)

	startedValidators := 0

	for _, share := range shares {
		select {
		case <-ctx.Done():
			c.logger.Info("terminating validator start loop (due to context canceled)")
			return startedValidators
		default:
		}

		// Start validator (if not already started).
		// TODO: why its in the map if not started?
		if v, found := c.validatorsMap.GetValidator(share.ValidatorPubKey); found {
			started, err := c.startValidator(v)
			if err != nil {
				c.logger.Warn("could not start validator", zap.Error(err))
			}
			if started {
				startedValidators++
			}
			vc, found := c.validatorsMap.GetCommittee(v.Share.CommitteeID())
			if found {
				vc.AddShare(&v.Share.Share)
			}
		} else {
			c.logger.Info("starting new validator", fields.PubKey(share.ValidatorPubKey[:]))

			started, err := c.onShareStart(share)
			if err != nil {
				c.logger.Warn("could not start newly active validator", zap.Error(err))
				continue
			}
			if started {
				startedValidators++
				c.logger.Debug("started share after metadata sync", zap.Bool("started", started))
			}
		}
	}

	return startedValidators
}

// GetValidator returns a validator instance from ValidatorsMap
func (c *Controller) GetValidator(pubKey spectypes.ValidatorPK) (*validator.Validator, bool) {
	return c.validatorsMap.GetValidator(pubKey)
}

func (c *Controller) ExecuteDuty(ctx context.Context, logger *zap.Logger, duty *spectypes.ValidatorDuty) {
	dutyEpoch := c.networkConfig.EstimatedEpochAtSlot(duty.Slot)
	role := ssvtypes.RunnerRoleForValidatorDuty(duty, c.networkConfig.BooleForkAtSlot(duty.Slot))
	dutyID := fields.BuildDutyID(dutyEpoch, duty.Slot, role, duty.ValidatorIndex)
	ctx, span := tracer.Start(traces.Context(ctx, dutyID),
		observability.InstrumentName(observabilityNamespace, "execute_duty"),
		trace.WithAttributes(
			observability.RunnerRoleAttribute(role),
			observability.BeaconRoleAttribute(duty.Type),
			observability.CommitteeIndexAttribute(duty.CommitteeIndex),
			observability.BeaconEpochAttribute(dutyEpoch),
			observability.BeaconSlotAttribute(duty.Slot),
			observability.ValidatorPublicKeyAttribute(duty.PubKey),
			observability.ValidatorIndexAttribute(duty.ValidatorIndex),
			observability.DutyIDAttribute(dutyID),
		),
		trace.WithLinks(trace.LinkFromContext(ctx)))
	defer span.End()

	v, ok := c.GetValidator(spectypes.ValidatorPK(duty.PubKey))
	if !ok {
		eventMsg := fmt.Sprintf("could not find validator: %s", duty.PubKey.String())
		logger.Warn(eventMsg)
		span.AddEvent(eventMsg)
		span.SetStatus(codes.Ok, "")
		return
	}

	span.AddEvent("executing validator duty")
	if err := v.ExecuteDuty(ctx, logger, duty); err != nil {
		logger.Error("could not execute validator duty", zap.Error(err))
		span.SetStatus(codes.Error, err.Error())
		return
	}

	span.SetStatus(codes.Ok, "")
}

func (c *Controller) ExecuteCommitteeDuty(
	ctx context.Context,
	logger *zap.Logger,
	committeeID spectypes.CommitteeID,
	duty spectypes.Duty,
) {
	cm, ok := c.validatorsMap.GetCommittee(committeeID)
	if !ok {
		const eventMsg = "could not find committee"
		c.logger.Warn(eventMsg, fields.CommitteeID(committeeID))
		return
	}

	committee := make([]spectypes.OperatorID, 0, len(cm.CommitteeMember.Committee))
	for _, operator := range cm.CommitteeMember.Committee {
		committee = append(committee, operator.OperatorID)
	}

	dutyEpoch := c.networkConfig.EstimatedEpochAtSlot(duty.DutySlot())
	role := ssvtypes.RunnerRoleForDuty(duty, c.networkConfig.BooleForkAtSlot(duty.DutySlot()))
	dutyID := fields.BuildCommitteeDutyID(committee, dutyEpoch, duty.DutySlot(), role)
	ctx, span := tracer.Start(traces.Context(ctx, dutyID),
		observability.InstrumentName(observabilityNamespace, "execute_committee_duty"),
		trace.WithAttributes(
			observability.RunnerRoleAttribute(role),
			observability.BeaconEpochAttribute(dutyEpoch),
			observability.BeaconSlotAttribute(duty.DutySlot()),
			observability.CommitteeIDAttribute(committeeID),
			observability.DutyIDAttribute(dutyID),
		),
		trace.WithLinks(trace.LinkFromContext(ctx)))
	defer span.End()

	span.AddEvent("starting committee duty")
	r, q, err := cm.StartDuty(ctx, logger, duty)
	if err != nil {
		logger.Error("could not start committee duty", zap.Error(err))
		span.SetStatus(codes.Error, err.Error())
		return
	}

	cm.ConsumeQueue(ctx, logger, q, cm.ProcessMessage, r)

	span.SetStatus(codes.Ok, "")
}

func (c *Controller) FilterIndices(waitForInit bool, filter func(*ssvtypes.SSVShare) bool) []phase0.ValidatorIndex {
	if waitForInit {
		<-c.validatorsInitDone
	}
	var indices []phase0.ValidatorIndex
	c.sharesStorage.Range(nil, func(share *ssvtypes.SSVShare) bool {
		if filter(share) {
			indices = append(indices, share.ValidatorIndex)
		}
		return true
	})
	return indices
}

// onShareStop is called when a validator was removed or liquidated
func (c *Controller) onShareStop(pubKey spectypes.ValidatorPK) {
	v := c.validatorsMap.RemoveValidator(pubKey)
	if v == nil {
		c.logger.Warn("could not find validator to stop", fields.PubKey(pubKey[:]))
		return
	}

	v.Stop()
	c.logger.Debug("validator was stopped", fields.PubKey(pubKey[:]))

	vc, ok := c.validatorsMap.GetCommittee(v.Share.CommitteeID())
	if ok {
		vc.RemoveShare(v.Share.ValidatorIndex)
		if len(vc.Shares) == 0 {
			deletedCommittee := c.validatorsMap.RemoveCommittee(v.Share.CommitteeID())
			if deletedCommittee == nil {
				c.logger.Warn("could not find committee to remove on no validators",
					fields.CommitteeID(v.Share.CommitteeID()),
					fields.PubKey(pubKey[:]),
				)
				return
			}
		}
	}
}

func (c *Controller) onShareInit(share *ssvtypes.SSVShare) (v *validator.Validator, hasMetadata bool, err error) {
	// Don't start validators whose share public keys are invalid: an identity validator or share
	// public key, or shares that don't reconstruct the validator public key. ValidatorAdded handling
	// rejects such shares too, but stored shares may predate those checks.
	// The check doesn't need metadata, so it runs first: a share without metadata is reported as
	// invalid rather than skipped until it becomes active.
	//
	// The share's secret key is kept in the key manager on purpose: removing it can't be undone, and
	// share keys are only used by the runners set up below, so it stays unused.
	if err := validateShareCommittee(share); err != nil {
		return nil, false, err
	}

	if !share.HasBeaconMetadata() {
		c.logger.Info("skipping validator until it becomes active", fields.PubKey(share.ValidatorPubKey[:]))
		return nil, false, nil
	}

	operator, err := c.committeeMemberFromShare(share)
	if err != nil {
		return nil, true, fmt.Errorf("build committee member from share: %w", err)
	}

	// Start a committee validator.
	v, found := c.validatorsMap.GetValidator(share.ValidatorPubKey)
	if !found {
		// Create dedicated context to use for both the validator and the runners,
		// so that when the validator is stopped, the runners are stopped as well.
		validatorCtx, validatorCancel := context.WithCancel(c.ctx)

		dutyRunners, err := SetupRunners(validatorCtx, share, operator, c.validatorRegistrationSubmitter, c.validatorStore, c.validatorCommonOpts)
		if err != nil {
			validatorCancel()
			return nil, true, fmt.Errorf("could not setup runners: %w", err)
		}

		opts := c.validatorCommonOpts.NewOptions(share, operator, dutyRunners)
		v = validator.NewValidator(validatorCtx, validatorCancel, c.logger, opts)

		c.validatorsMap.PutValidator(share.ValidatorPubKey, v)

		c.printShare(share, "set up new validator")
	}

	// Start a committee validator.
	vc, found := c.validatorsMap.GetCommittee(operator.CommitteeID)
	if !found {
		opts := c.validatorCommonOpts.NewOptions(share, operator, nil)
		committeeRunnerFunc := SetupCommitteeRunners(c.ctx, opts)

		vc = validator.NewCommittee(
			c.logger,
			c.networkConfig,
			operator,
			committeeRunnerFunc,
			nil,
			c.dutyGuard,
		)
		vc.AddShare(&share.Share)
		c.validatorsMap.PutCommittee(operator.CommitteeID, vc)

		c.printShare(share, "set up new committee")
	} else {
		vc.AddShare(&share.Share)
		c.printShare(share, "added share to existing committee")
	}

	return v, true, nil
}

func validateShareCommittee(share *ssvtypes.SSVShare) error {
	operatorIDs := make([]uint64, len(share.Committee))
	sharePubKeys := make([][]byte, len(share.Committee))
	for i, member := range share.Committee {
		operatorIDs[i] = member.Signer
		sharePubKeys[i] = member.SharePubKey
	}
	return ssvtypes.ValidateSharePublicKeys(share.ValidatorPubKey[:], operatorIDs, sharePubKeys)
}

func (c *Controller) committeeMemberFromShare(share *ssvtypes.SSVShare) (*spectypes.CommitteeMember, error) {
	operators := make([]*spectypes.Operator, 0, len(share.Committee))
	var activeOperators uint64

	for _, cm := range share.Committee {
		operator := &spectypes.Operator{
			OperatorID: cm.Signer,
		}

		opdata, found, err := c.operatorsStorage.GetOperatorData(nil, operator.OperatorID)
		if err != nil {
			return nil, fmt.Errorf("could not get operator data: %w", err)
		}
		if !found {
			c.logger.Warn(
				"operator data not found, validator will only start if the number of available operators is greater than or equal to the committee quorum",
				fields.OperatorID(cm.Signer),
				fields.CommitteeID(share.CommitteeID()),
			)
			operators = append(operators, operator)
			continue
		}

		activeOperators++

		operatorPEM, err := base64.StdEncoding.DecodeString(opdata.PublicKey)
		if err != nil {
			return nil, fmt.Errorf("could not decode public key: %w", err)
		}
		operator.SSVOperatorPubKey = operatorPEM

		operators = append(operators, operator)
	}

	// This check is needed in case not all operators are available in storage.
	// It can happen after an operator is removed. In such a scenario, the committee should
	// continue conducting duties, but the number of operators must still meet the quorum.
	quorum, _ := ssvtypes.ComputeQuorumAndPartialQuorum(uint64(len(share.Committee)))
	if activeOperators < quorum {
		return nil, fmt.Errorf("insufficient active operators for quorum: %d available, %d required", activeOperators, quorum)
	}

	faultyNodeTolerance := ssvtypes.ComputeF(uint64(len(share.Committee)))

	operatorPEM, err := base64.StdEncoding.DecodeString(c.operatorDataStore.GetOperatorData().PublicKey)
	if err != nil {
		return nil, fmt.Errorf("could not decode public key: %w", err)
	}

	return &spectypes.CommitteeMember{
		OperatorID:        c.operatorDataStore.GetOperatorID(),
		CommitteeID:       share.CommitteeID(),
		SSVOperatorPubKey: operatorPEM,
		FaultyNodes:       faultyNodeTolerance,
		Committee:         operators,
	}, nil
}

func (c *Controller) onShareStart(share *ssvtypes.SSVShare) (bool, error) {
	v, hasMetadata, err := c.onShareInit(share)
	if err != nil {
		return false, fmt.Errorf("init validator: %w", err)
	}
	if !hasMetadata {
		return false, nil
	}

	started, err := c.startValidator(v)
	if err != nil {
		return false, fmt.Errorf("start validator: %w", err)
	}

	return started, nil
}

func (c *Controller) printShare(s *ssvtypes.SSVShare, msg string) {
	committee := make([]string, len(s.Committee))
	for i, c := range s.Committee {
		committee[i] = fmt.Sprintf(`[OperatorID=%d, PubKey=%x]`, c.Signer, c.SharePubKey)
	}

	c.logger.Debug(msg,
		fields.PubKey(s.ValidatorPubKey[:]),
		zap.Bool("own_validator", s.BelongsToOperator(c.operatorDataStore.GetOperatorID())),
		zap.Strings("committee", committee),
	)
}

// startValidator will start the given validator if applicable
func (c *Controller) startValidator(v *validator.Validator) (bool, error) {
	c.reportValidatorStatus(v.Share)
	if v.Share.ValidatorIndex == 0 {
		return false, fmt.Errorf("validator index not found")
	}
	started, err := c.validatorStartFunc(v)
	if err != nil {
		validatorErrorsCounter.Add(c.ctx, 1)
		return false, fmt.Errorf("could not start validator: %w", err)
	}

	return started, nil
}

func (c *Controller) HandleMetadataUpdates(ctx context.Context) {
	// TODO: Consider getting rid of `Stream` method because it adds complexity.
	// Instead, validatorSyncer could return the next batch, which would be passed to handleMetadataUpdate afterwards.
	// There doesn't seem to exist any logic that requires these processes to be parallel.
	for syncBatch := range c.validatorSyncer.Stream(ctx) {
		if err := c.handleMetadataUpdate(ctx, syncBatch); err != nil {
			c.logger.Warn("could not handle metadata sync", zap.Error(err))
		}
	}
}

// handleMetadataUpdate processes metadata changes for validators.
func (c *Controller) handleMetadataUpdate(ctx context.Context, syncBatch metadata.SyncBatch) error {
	// Skip processing for full nodes (exporters) and operators that are still syncing
	// (i.e., haven't received their OperatorAdded event yet).
	if !c.operatorDataStore.OperatorIDReady() {
		return nil
	}

	// Identify validators that changed state (eligible to start, slashed, or exited) after the metadata update.
	eligibleToStart, slashedShares, exitedShares := syncBatch.DetectValidatorStateChanges()

	// Start only the validators that became eligible to start as a result of the metadata update.
	if len(eligibleToStart) > 0 || len(slashedShares) > 0 || len(exitedShares) > 0 {
		c.logger.Debug("validators state changed after metadata sync",
			zap.Int("eligible_to_start_count", len(eligibleToStart)),
			zap.Int("slashed_count", len(slashedShares)),
			zap.Int("exited_count", len(exitedShares)),
		)
	}

	if len(eligibleToStart) > 0 {
		startedValidators := c.startEligibleValidators(ctx, eligibleToStart)
		if startedValidators > 0 {
			c.logger.Debug("started new eligible validators", zap.Int("started_validators", startedValidators))

			// Notify duty scheduler about validator indices changes so the scheduler can update its duties
			if !c.reportIndicesChange(ctx) {
				c.logger.Error("failed to notify indices change")
			}
			// Notify fee recipient controller about validator changes due to metadata updates
			// so it can submit proposal preparations for the newly started validators
			if !c.reportFeeRecipientChange(ctx) {
				c.logger.Error("failed to notify fee recipient change")
			}
		} else {
			c.logger.Warn("no eligible validators started despite metadata changes")
		}
	}

	return nil
}

func (c *Controller) reportIndicesChange(ctx context.Context) bool {
	timeoutCtx, cancel := context.WithTimeout(ctx, 2*c.networkConfig.SlotDuration)
	defer cancel()

	select {
	case <-timeoutCtx.Done():
		return false
	case c.indicesChangeCh <- struct{}{}:
		return true
	}
}

func (c *Controller) reportFeeRecipientChange(ctx context.Context) bool {
	timeoutCtx, cancel := context.WithTimeout(ctx, 2*c.networkConfig.SlotDuration)
	defer cancel()

	select {
	case <-timeoutCtx.Done():
		return false
	case c.feeRecipientChangeCh <- struct{}{}:
		return true
	}
}

func (c *Controller) ReportValidatorStatuses(ctx context.Context) {
	ticker := time.NewTicker(time.Second * 30)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			start := time.Now()
			validatorsPerStatus := make(map[validatorStatus]uint32)

			for _, share := range c.validatorStore.OperatorValidators(c.operatorDataStore.GetOperatorID()) {
				currentEpoch := c.networkConfig.EstimatedCurrentEpoch()
				if share.IsParticipating(c.networkConfig.Beacon, currentEpoch) {
					validatorsPerStatus[statusParticipating]++
				}
				if share.IsAttesting(currentEpoch) {
					validatorsPerStatus[statusAttesting]++
				}
				if !share.HasBeaconMetadata() {
					validatorsPerStatus[statusNotFound]++
				} else if share.IsActive() {
					validatorsPerStatus[statusActive]++
				} else if share.Slashed() {
					validatorsPerStatus[statusSlashed]++
				} else if share.Exited() {
					validatorsPerStatus[statusExiting]++
				} else if !share.Activated() {
					validatorsPerStatus[statusNotActivated]++
				} else if share.Pending() {
					validatorsPerStatus[statusPending]++
				} else if share.ValidatorIndex == 0 {
					validatorsPerStatus[statusNoIndex]++
				} else {
					validatorsPerStatus[statusUnknown]++
				}
			}
			for status, count := range validatorsPerStatus {
				c.logger.
					With(zap.String("status", string(status))).
					With(zap.Uint32("count", count)).
					With(zap.Duration("elapsed_time", time.Since(start))).
					Info("recording validator status")
				recordValidatorStatus(ctx, count, status)
			}
		case <-ctx.Done():
			c.logger.Info("terminating reporting validator statuses (due to context canceled)")
			return
		}
	}
}

// newIdentifierFn returns a per-height QBFT identifier resolver for the given executor
// (committee ID or validator public key), carrying the fork-correct SSV domain for the
// height's slot.
func newIdentifierFn(cfg *networkconfig.Network, executorID []byte, role spectypes.RunnerRole) func(specqbft.Height) []byte {
	return func(height specqbft.Height) []byte {
		domain := cfg.DomainTypeAtSlot(phase0.Slot(height))
		// executorID is a 32-byte committee ID (committee/aggregator-committee runners) or a
		// 48-byte validator pubkey (all other roles); pick the matching typed MsgID constructor.
		var id spectypes.MessageID
		if len(executorID) == len(spectypes.CommitteeID{}) {
			id = spectypes.NewCommitteeMsgID(domain, spectypes.CommitteeID(executorID), role)
		} else {
			id = spectypes.NewValidatorMsgID(domain, spectypes.ValidatorPK(executorID), role)
		}
		return id[:]
	}
}

func SetupCommitteeRunners(
	ctx context.Context,
	options *validator.Options,
) validator.CommitteeRunnerFunc {
	if options.ExporterMode {
		return func(
			spectypes.Duty,
			map[phase0.ValidatorIndex]*spectypes.Share,
			[]phase0.BLSPubKey,
			runner.CommitteeDutyGuard,
		) (runner.Runner, error) {
			return nil, fmt.Errorf("cannot set up committee runners in exporter mode")
		}
	}

	buildController := func(role spectypes.RunnerRole) *qbftcontroller.Controller {
		config := &qbft.Config{
			BeaconSigner: options.Signer,
			ProposerF: func(state *specqbft.State, round specqbft.Round) spectypes.OperatorID {
				committee := ssvtypes.OperatorIDsFromOperators(state.CommitteeMember.Committee)
				return qbft.Proposer(state.Height, round, committee, options.NetworkConfig)
			},
			Network:     options.Network,
			CutOffRound: roundtimer.CutOffRoundFor(role),
		}

		committeeID := options.Operator.CommitteeID
		identifierFn := newIdentifierFn(options.NetworkConfig, committeeID[:], role)
		identifier := identifierFn(specqbft.FirstHeight) // domain at slot 0; used as Controller.Identifier (diagnostics only, not persisted)
		qbftCtrl := qbftcontroller.NewController(identifier, options.Operator, config, options.OperatorSigner, options.FullNode)
		qbftCtrl.IdentifierFn = identifierFn
		return qbftCtrl
	}

	return func(
		duty spectypes.Duty,
		shares map[phase0.ValidatorIndex]*spectypes.Share,
		attestingValidators []phase0.BLSPubKey,
		dutyGuard runner.CommitteeDutyGuard,
	) (runner.Runner, error) {
		switch duty.(type) {
		case *spectypes.CommitteeDuty:
			crunner, err := runner.NewCommitteeRunner(runner.CommitteeRunnerOptions{
				BaseRunnerOptions: runner.BaseRunnerOptions{
					NetworkConfig:  options.NetworkConfig,
					Share:          shares,
					Beacon:         options.Beacon,
					Network:        options.Network,
					Signer:         options.Signer,
					OperatorSigner: options.OperatorSigner,
				},
				AttestingValidators: attestingValidators,
				QBFTController:      buildController(spectypes.RoleCommittee),
				DutyGuard:           dutyGuard,
				DoppelgangerHandler: options.DoppelgangerHandler,
			})
			if err != nil {
				return nil, err
			}
			return crunner, nil
		case *spectypes.AggregatorCommitteeDuty:
			acrunner, err := runner.NewAggregatorCommitteeRunner(runner.AggregatorCommitteeRunnerOptions{
				BaseRunnerOptions: runner.BaseRunnerOptions{
					NetworkConfig:  options.NetworkConfig,
					Share:          shares,
					Beacon:         options.Beacon,
					Network:        options.Network,
					Signer:         options.Signer,
					OperatorSigner: options.OperatorSigner,
				},
				QBFTController: buildController(spectypes.RoleAggregatorCommittee),
			})
			if err != nil {
				return nil, err
			}
			return acrunner, nil
		default:
			return nil, fmt.Errorf("unsupported committee duty type: %T", duty)
		}
	}
}

// SetupRunners initializes duty runners for the given validator
func SetupRunners(
	ctx context.Context,
	share *ssvtypes.SSVShare,
	operator *spectypes.CommitteeMember,
	validatorRegistrationSubmitter runner.ValidatorRegistrationSubmitter,
	validatorStore registrystorage.ValidatorStore,
	options *validator.CommonOptions,
) (runner.ValidatorDutyRunners, error) {
	if options.ExporterMode {
		return nil, fmt.Errorf("cannot set up duty runners in exporter mode")
	}

	runnersType := []spectypes.RunnerRole{
		spectypes.RoleProposer,
		ssvtypes.RoleAggregator,
		ssvtypes.RoleSyncCommitteeContribution,
		ssvtypes.RoleValidatorRegistration,
		spectypes.RoleVoluntaryExit,
	}
	// The Gloas roles get no duty or message until the fork is scheduled, and the node's fork schedule is fixed
	// while it runs, so their runners, and the queue consumers the validator starts for them, exist only on a
	// Gloas-scheduled network. Scheduled, not active: §5 emits the first Gloas epoch's preferences before the fork.
	if options.NetworkConfig.GloasScheduled() {
		runnersType = append(runnersType, spectypes.RolePTCAttester, spectypes.RoleProposerPreferences)
	}

	buildController := func(role spectypes.RunnerRole) *qbftcontroller.Controller {
		config := &qbft.Config{
			BeaconSigner: options.Signer,
			ProposerF: func(state *specqbft.State, round specqbft.Round) spectypes.OperatorID {
				committee := ssvtypes.OperatorIDsFromOperators(state.CommitteeMember.Committee)
				return qbft.Proposer(state.Height, round, committee, options.NetworkConfig)
			},
			Network:     options.Network,
			CutOffRound: roundtimer.CutOffRoundFor(role),
		}

		validatorPubKey := share.ValidatorPubKey
		identifierFn := newIdentifierFn(options.NetworkConfig, validatorPubKey[:], role)
		identifier := identifierFn(specqbft.FirstHeight) // domain at slot 0; used as Controller.Identifier (diagnostics only, not persisted)
		qbftCtrl := qbftcontroller.NewController(identifier, operator, config, options.OperatorSigner, options.FullNode)
		qbftCtrl.IdentifierFn = identifierFn
		return qbftCtrl
	}

	shareMap := make(map[phase0.ValidatorIndex]*spectypes.Share)
	shareMap[share.ValidatorIndex] = &share.Share

	baseOpts := runner.BaseRunnerOptions{
		NetworkConfig:  options.NetworkConfig,
		Share:          shareMap,
		Beacon:         options.Beacon,
		Network:        options.Network,
		Signer:         options.Signer,
		OperatorSigner: options.OperatorSigner,
	}

	// requestAuthCache holds this validator's threshold-reconstructed builder request auths: the
	// proposer-preferences runner writes each reconstruction, and the proposer runner's §4 produce path
	// reads the slot's auths into the produceBlockV4 POST body.
	requestAuthCache := ssv.NewRequestAuthCache(options.NetworkConfig.EstimatedCurrentSlot)

	feeRecipients := cutoffFeeRecipients{owner: share.OwnerAddress, recipients: options.FeeRecipients}

	runners := runner.ValidatorDutyRunners{}
	var err error
	for _, role := range runnersType {
		switch role {
		case spectypes.RoleProposer:
			// The value check reads the runner's running slot, but the runner is built from the check, so the
			// closure resolves the runner once it exists.
			var proposerRunner *runner.ProposerRunner
			proposedValueCheck := ssv.NewProposerChecker(options.Signer, options.NetworkConfig.Beacon, share.ValidatorPubKey, share.ValidatorIndex, phase0.BLSPubKey(share.SharePubKey),
				func() phase0.Slot { return proposerRunner.RunningDutySlot() }, feeRecipients)
			runners[role], err = runner.NewProposerRunner(runner.ProposerRunnerOptions{
				BaseRunnerOptions:   baseOpts,
				QBFTController:      buildController(spectypes.RoleProposer),
				DoppelgangerHandler: options.DoppelgangerHandler,
				ValCheck:            proposedValueCheck,
				HighestDecidedSlot:  0,
				Graffiti:            options.Graffiti,
				ProposerDelay:       options.ProposerDelay,
				ProposerDelayEPBS:   options.ProposerDelayEPBS,
				Builders:            options.Builders,
				RequestAuthCache:    requestAuthCache,
			})
			if err == nil {
				proposerRunner = runners[role].(*runner.ProposerRunner)
			}
		case ssvtypes.RoleAggregator:
			// Post-Boole, aggregator duties route through the merged AggregatorCommitteeRunner
			// (committee-scoped) instead of this legacy per-validator runner.
			//
			// Gating on BooleFork() here is a deliberate snapshot taken at share-add time: once a
			// share is added, this runner set is fixed until the share is re-added, so a share added
			// shortly before the fork keeps its legacy runner across the transition. The resulting
			// cross-population asymmetry (some operators still running the legacy runner while others
			// have moved to the committee runner) is bounded to the Boole subsequent window
			// (SlotsPerEpoch + booleSubsequentWindowLateSlots; 34 slots on mainnet — see InBooleTransitionWindow)
			// and only affects already-decided pre-fork aggregator stragglers — no correctness impact.
			// These legacy runners retire wholesale together with the Alan topics.
			if !options.NetworkConfig.BooleFork() {
				// The value check reads the runner's running slot, but the runner is built from the check, so the
				// closure resolves the runner once it exists.
				var aggregatorRunner *runner.AggregatorRunner
				aggregatorValueChecker := ssv.NewAggregatorChecker(options.NetworkConfig.Beacon, share.ValidatorPubKey, share.ValidatorIndex,
					func() phase0.Slot { return aggregatorRunner.RunningDutySlot() })
				runners[role], err = runner.NewAggregatorRunner(runner.AggregatorRunnerOptions{
					BaseRunnerOptions:  baseOpts,
					QBFTController:     buildController(ssvtypes.RoleAggregator),
					ValCheck:           aggregatorValueChecker,
					HighestDecidedSlot: 0,
				})
				if err == nil {
					aggregatorRunner = runners[role].(*runner.AggregatorRunner)
				}
			}
		case ssvtypes.RoleSyncCommitteeContribution:
			// Post-Boole, sync committee contribution duties route through the merged
			// AggregatorCommitteeRunner (committee-scoped) instead of this legacy per-validator runner.
			//
			// Gating on BooleFork() here is a deliberate snapshot taken at share-add time: once a
			// share is added, this runner set is fixed until the share is re-added, so a share added
			// shortly before the fork keeps its legacy runner across the transition. The resulting
			// cross-population asymmetry (some operators still running the legacy runner while others
			// have moved to the committee runner) is bounded to the Boole subsequent window
			// (SlotsPerEpoch + booleSubsequentWindowLateSlots; 34 slots on mainnet — see InBooleTransitionWindow)
			// and only affects already-decided pre-fork sync committee contribution stragglers — no
			// correctness impact. These legacy runners retire wholesale together with the Alan topics.
			if !options.NetworkConfig.BooleFork() {
				syncCommitteeContributionValueChecker := ssv.NewSyncCommitteeContributionChecker(options.NetworkConfig.Beacon, share.ValidatorPubKey, share.ValidatorIndex)
				runners[role], err = runner.NewSyncCommitteeAggregatorRunner(runner.SyncCommitteeAggregatorRunnerOptions{
					BaseRunnerOptions:  baseOpts,
					QBFTController:     buildController(ssvtypes.RoleSyncCommitteeContribution),
					ValCheck:           syncCommitteeContributionValueChecker,
					HighestDecidedSlot: 0,
				})
			}
		case ssvtypes.RoleValidatorRegistration:
			runners[role], err = runner.NewValidatorRegistrationRunner(runner.ValidatorRegistrationRunnerOptions{
				BaseRunnerOptions:              baseOpts,
				ValidatorRegistrationSubmitter: validatorRegistrationSubmitter,
				FeeRecipientProvider:           validatorStore,
				GasLimit:                       options.GasLimit,
			})
		case spectypes.RoleVoluntaryExit:
			runners[role], err = runner.NewVoluntaryExitRunner(runner.VoluntaryExitRunnerOptions{
				BaseRunnerOptions: baseOpts,
			})
		case spectypes.RolePTCAttester:
			runners[role], err = runner.NewPTCAttesterRunner(runner.PTCAttesterRunnerOptions{
				BaseRunnerOptions: baseOpts,
			})
		case spectypes.RoleProposerPreferences:
			runners[role], err = runner.NewProposerPreferencesRunner(runner.ProposerPreferencesRunnerOptions{
				BaseRunnerOptions:    baseOpts,
				FeeRecipientProvider: feeRecipients,
				GasLimit:             options.GasLimitEPBS,
				Builders:             options.Builders,
				RequestAuthCache:     requestAuthCache,
			})
		default:
			return nil, fmt.Errorf("unexpected duty runner type: %s", role)
		}
		if err != nil {
			return nil, fmt.Errorf("could not create duty runner: %w", err)
		}
	}
	return runners, nil
}

// cutoffFeeRecipients gives one validator's proposer preferences and proposer value check the owner's fee
// recipient as of a cutoff (SIP #94 §5). A validator's owner never changes.
type cutoffFeeRecipients struct {
	owner      common.Address
	recipients validator.OwnerFeeRecipients
}

func (c cutoffFeeRecipients) GetFeeRecipientAt(cutoff uint64) (bellatrix.ExecutionAddress, error) {
	if c.recipients == nil {
		return bellatrix.ExecutionAddress{}, fmt.Errorf("no fee recipient storage")
	}
	return c.recipients.GetFeeRecipientAt(c.owner, cutoff)
}
