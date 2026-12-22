// Package eventhandler provides support for handling registry contract events
// and persisting them to the database.
package eventhandler

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/ssvsigner/ekm"

	"github.com/ssvlabs/ssv/eth/contract"
	"github.com/ssvlabs/ssv/eth/eventparser"
	"github.com/ssvlabs/ssv/eth/executionclient"
	"github.com/ssvlabs/ssv/eth/localevents"
	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability/log/fields"
	"github.com/ssvlabs/ssv/observability/metrics"
	operatordatastore "github.com/ssvlabs/ssv/operator/datastore"
	nodestorage "github.com/ssvlabs/ssv/operator/storage"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/storage/basedb"
)

// Ethereum SSV network contract event names.
const (
	OperatorAdded              = "OperatorAdded"
	OperatorRemoved            = "OperatorRemoved"
	ValidatorAdded             = "ValidatorAdded"
	ValidatorRemoved           = "ValidatorRemoved"
	ClusterLiquidated          = "ClusterLiquidated"
	ClusterReactivated         = "ClusterReactivated"
	FeeRecipientAddressUpdated = "FeeRecipientAddressUpdated"
	ValidatorExited            = "ValidatorExited"
)

var (
	// ErrInferiorBlock is returned when trying to process a block that is
	// not higher than the last processed block.
	ErrInferiorBlock = errors.New("block is not higher than the last processed block")
)

type taskExecutor interface {
	StopValidator(pubKey spectypes.ValidatorPK) error
	LiquidateCluster(owner ethcommon.Address, operatorIDs []uint64, toLiquidate []*ssvtypes.SSVShare) error
	ReactivateCluster(owner ethcommon.Address, operatorIDs []uint64, toReactivate []*ssvtypes.SSVShare) error
	UpdateFeeRecipient(owner, recipient ethcommon.Address, blockNumber uint64) error
	ExitValidator(pubKey phase0.BLSPubKey, blockNumber uint64, validatorIndex phase0.ValidatorIndex, ownValidator bool) error
}

type DoppelgangerProvider interface {
	RemoveValidatorState(validatorIndex phase0.ValidatorIndex)
}

type EventHandler struct {
	nodeStorage         nodestorage.Storage
	taskExecutor        taskExecutor
	eventParser         eventparser.Parser
	networkConfig       *networkconfig.Network
	operatorDataStore   operatordatastore.OperatorDataStore
	keyManager          ekm.KeyManager
	doppelgangerHandler DoppelgangerProvider

	// blockTimeSource and forkBounds place blocks relative to the share PoP fork when their logs carry
	// no timestamp.
	blockTimeSource BlockTimeSource
	forkBounds      forkBounds

	fullNode bool
	logger   *zap.Logger

	// feeRecipientBackfillRetryDelay is how long BackfillFeeRecipientHistory waits for an execution client
	// that is behind the last processed block before it tries again.
	feeRecipientBackfillRetryDelay time.Duration
}

func New(
	nodeStorage nodestorage.Storage,
	eventParser eventparser.Parser,
	taskExecutor taskExecutor,
	networkConfig *networkconfig.Network,
	operatorDataStore operatordatastore.OperatorDataStore,
	keyManager ekm.KeyManager,
	doppelgangerHandler DoppelgangerProvider,
	opts ...Option,
) (*EventHandler, error) {
	eh := &EventHandler{
		nodeStorage:         nodeStorage,
		taskExecutor:        taskExecutor,
		eventParser:         eventParser,
		networkConfig:       networkConfig,
		operatorDataStore:   operatorDataStore,
		keyManager:          keyManager,
		doppelgangerHandler: doppelgangerHandler,
		logger:              zap.NewNop(),

		feeRecipientBackfillRetryDelay: 5 * time.Second,
	}

	for _, opt := range opts {
		opt(eh)
	}

	return eh, nil
}

// HandleBlockEventsStream processes each block's events, advancing the last-processed marker.
// A non-nil journalFrom marks an optimistic historical sync: in the same transaction that
// advances the marker, it records the IDs of the logs received per block and extends an
// unverified range [*journalFrom, block], so the background verifier can later confirm the
// getLogs responses were complete — and a crash can't leave a processed block outside the range
// it checks. Streaming and verified resyncs pass nil. (It's a pointer, not a sentinel value, so
// block 0 — e.g. a RegistrySyncOffset of 0 — is journalled rather than silently skipped.) A block
// the inline verification couldn't settle (BlockLogs.Unsettled) is processed as empty and
// recorded in the same transaction, for the background verifier to settle.
func (eh *EventHandler) HandleBlockEventsStream(
	ctx context.Context,
	logStreamCh <-chan executionclient.BlockLogs,
	executeTasks bool,
	journalFrom *uint64,
) (lastProcessedBlock uint64, progressed bool, err error) {
	for blockLogs := range logStreamCh {
		logger := eh.logger.With(fields.BlockNumber(blockLogs.BlockNumber))

		start := time.Now()
		tasks, err := eh.processBlockEvents(ctx, blockLogs, journalFrom)
		if err != nil {
			return lastProcessedBlock, progressed, fmt.Errorf("process block events: %w", err)
		}

		logger.Debug("processed events from block",
			fields.Count(len(blockLogs.Logs)),
			fields.Took(time.Since(start)),
		)

		progressed = true
		lastProcessedBlock = blockLogs.BlockNumber

		metrics.RecordUint64Value(ctx, lastProcessedBlock, lastProcessedBlockGauge.Record)

		if !executeTasks || len(tasks) == 0 {
			continue
		}

		logger.Debug("executing tasks", fields.Count(len(tasks)))

		for _, task := range tasks {
			logger = logger.With(fields.Type(task))
			logger.Debug("executing task")
			if err := task.Execute(); err != nil {
				logger.Error("failed to execute task", zap.Error(err))
			} else {
				logger.Debug("executed task")
			}
		}
	}

	return lastProcessedBlock, progressed, nil
}

func (eh *EventHandler) processBlockEvents(ctx context.Context, block executionclient.BlockLogs, journalFrom *uint64) ([]Task, error) {
	// Resolved before the transaction is opened: it may need the EL, with retries for minutes, and a
	// read-write transaction must not stay open that long. Every log of block is in the same block.
	popActive, err := eh.sharePoPActiveInBlock(ctx, block)
	if err != nil {
		// Not malformed: the verdict needs the block's timestamp, and guessing it could differ from
		// other nodes. The error stops event sync at this block (see blockTimestamp for the retries).
		return nil, fmt.Errorf("share PoP fork at block %d: %w", block.BlockNumber, err)
	}

	txn := eh.nodeStorage.Begin()
	defer txn.Discard()

	lastProcessedBlock, found, err := eh.nodeStorage.GetLastProcessedBlock(txn)
	if err != nil {
		return nil, fmt.Errorf("get last processed block: %w", err)
	}
	if !found {
		lastProcessedBlock = new(big.Int).SetUint64(0)
	} else if lastProcessedBlock == nil {
		return nil, fmt.Errorf("last processed block is nil")
	}
	if lastProcessedBlock.Uint64() >= block.BlockNumber {
		// Same or higher block has already been processed, this should never happen!
		// Returning an error to signal that we should stop processing and
		// investigate the issue.
		//
		// TODO: this may happen during reorgs, and we should either
		// implement reorg support or only process finalized blocks.
		return nil, ErrInferiorBlock
	}

	var tasks []Task
	for _, log := range block.Logs {
		if log.BlockTimestamp == 0 {
			log.BlockTimestamp = block.Timestamp
		}
		task, err := eh.processEvent(ctx, txn, log, popActive)
		if err != nil {
			return nil, err
		}
		if task != nil {
			tasks = append(tasks, task)
		}
	}

	// The block's fee recipient changes are written once per owner, however many events it has.
	if err := eh.nodeStorage.FlushRecipientData(txn); err != nil {
		return nil, fmt.Errorf("write fee recipients: %w", err)
	}

	if err := eh.nodeStorage.SaveLastProcessedBlock(txn, new(big.Int).SetUint64(block.BlockNumber)); err != nil {
		return nil, fmt.Errorf("set last processed block: %w", err)
	}
	// With the last processed block: a version without this record would advance only the latter,
	// which tells the node at startup that blocks were processed without the share PoP rule.
	if err := eh.nodeStorage.SaveRegistryForkSchedule(txn, nodestorage.NewRegistryForkSchedule(eh.networkConfig, block.BlockNumber)); err != nil {
		return nil, fmt.Errorf("set registry fork schedule: %w", err)
	}

	// Record the verifier's bookkeeping in this same transaction, so a crash can't advance the
	// marker past a block the verifier won't later check (which would silently skip its events).
	// For an optimistic sync, the range [journalFrom, block] tells the verifier which blocks to
	// check, and the per-block log IDs let it confirm the logs received there were complete. Only
	// non-empty blocks get IDs — a block the verifier finds to have logs but no IDs was missed
	// entirely.
	if journalFrom != nil {
		if len(block.Logs) > 0 {
			ids := executionclient.EncodeLogIDs(executionclient.BlockLogIDs(block.Logs))
			if err := eh.nodeStorage.SaveBlockLogIDs(txn, block.BlockNumber, ids); err != nil {
				return nil, fmt.Errorf("save block log IDs: %w", err)
			}
		}
		r := nodestorage.UnverifiedRange{From: *journalFrom, To: block.BlockNumber, Cursor: *journalFrom}
		if err := eh.nodeStorage.SaveUnverifiedRange(txn, r); err != nil {
			return nil, fmt.Errorf("extend unverified range: %w", err)
		}
	}
	if block.Unsettled {
		if err := eh.nodeStorage.SaveUnsettledBlock(txn, block.BlockNumber); err != nil {
			return nil, fmt.Errorf("record unsettled block: %w", err)
		}
	}

	if err := txn.Commit(); err != nil {
		return nil, fmt.Errorf("commit transaction: %w", err)
	}

	// Blocks are processed in order, so every fee recipient event up to this block is now applied: proposer
	// preferences whose fee recipient cutoff precedes its timestamp may be signed (SIP-94 §5). A block
	// without a known timestamp leaves the coverage where it was.
	if block.Timestamp != 0 {
		eh.nodeStorage.SetFeeRecipientEventCoverage(block.Timestamp)
	}

	return tasks, nil
}

// processEvent handles one log of a block. popActive is whether the share PoP fork is active for the
// block (see sharePoPActiveInBlock).
func (eh *EventHandler) processEvent(ctx context.Context, txn basedb.Txn, event ethtypes.Log, popActive bool) (Task, error) {
	abiEvent, err := eh.eventParser.EventByID(event.Topics[0])
	if err != nil {
		eh.logger.Error("failed to find event by ID", zap.String("hash", event.Topics[0].String()))
		return nil, nil
	}

	switch abiEvent.Name {
	case OperatorAdded:
		operatorAddedEvent, err := eh.eventParser.ParseOperatorAdded(event)
		if err != nil {
			eh.logger.Warn("could not parse event",
				fields.EventName(abiEvent.Name),
				zap.Error(err))
			recordEventProcessFailure(ctx, abiEvent.Name)
			return nil, nil
		}

		if err := eh.handleOperatorAdded(txn, operatorAddedEvent); err != nil {
			recordEventProcessFailure(ctx, abiEvent.Name)

			var malformedEventError *MalformedEventError
			if errors.As(err, &malformedEventError) {
				return nil, nil
			}
			return nil, fmt.Errorf("handle OperatorAdded: %w", err)
		}

		eventsProcessSuccessCounter.Add(ctx, 1, metric.WithAttributes(eventNameAttribute(abiEvent.Name)))

		return nil, nil

	case OperatorRemoved:
		operatorRemovedEvent, err := eh.eventParser.ParseOperatorRemoved(event)
		if err != nil {
			eh.logger.Warn("could not parse event",
				fields.EventName(abiEvent.Name),
				zap.Error(err))

			recordEventProcessFailure(ctx, abiEvent.Name)
			return nil, nil
		}

		if err := eh.handleOperatorRemoved(txn, operatorRemovedEvent); err != nil {
			recordEventProcessFailure(ctx, abiEvent.Name)

			var malformedEventError *MalformedEventError
			if errors.As(err, &malformedEventError) {
				return nil, nil
			}
			return nil, fmt.Errorf("handle OperatorRemoved: %w", err)
		}

		eventsProcessSuccessCounter.Add(ctx, 1, metric.WithAttributes(eventNameAttribute(abiEvent.Name)))

		return nil, nil

	case ValidatorAdded:
		validatorAddedEvent, err := eh.eventParser.ParseValidatorAdded(event)
		if err != nil {
			eh.logger.Warn("could not parse event",
				fields.EventName(abiEvent.Name),
				zap.Error(err))

			recordEventProcessFailure(ctx, abiEvent.Name)
			return nil, nil
		}

		share, err := eh.handleValidatorAdded(ctx, txn, validatorAddedEvent, popActive)
		if err != nil {
			recordEventProcessFailure(ctx, abiEvent.Name)

			var malformedEventError *MalformedEventError
			if errors.As(err, &malformedEventError) {
				return nil, nil
			}
			return nil, fmt.Errorf("handle ValidatorAdded: %w", err)
		}

		eventsProcessSuccessCounter.Add(ctx, 1, metric.WithAttributes(eventNameAttribute(abiEvent.Name)))

		if share == nil {
			return nil, nil
		}

		return nil, nil

	case ValidatorRemoved:
		validatorRemovedEvent, err := eh.eventParser.ParseValidatorRemoved(event)
		if err != nil {
			eh.logger.Warn("could not parse event",
				fields.EventName(abiEvent.Name),
				zap.Error(err))

			recordEventProcessFailure(ctx, abiEvent.Name)
			return nil, nil
		}

		validatorPubKey, err := eh.handleValidatorRemoved(ctx, txn, validatorRemovedEvent)
		if err != nil {
			recordEventProcessFailure(ctx, abiEvent.Name)

			var malformedEventError *MalformedEventError
			if errors.As(err, &malformedEventError) {
				return nil, nil
			}
			return nil, fmt.Errorf("handle ValidatorRemoved: %w", err)
		}

		eventsProcessSuccessCounter.Add(ctx, 1, metric.WithAttributes(eventNameAttribute(abiEvent.Name)))

		if validatorPubKey != emptyPK {
			return NewStopValidatorTask(eh.taskExecutor, validatorPubKey), nil
		}

		return nil, nil

	case ClusterLiquidated:
		clusterLiquidatedEvent, err := eh.eventParser.ParseClusterLiquidated(event)
		if err != nil {
			eh.logger.Warn("could not parse event",
				fields.EventName(abiEvent.Name),
				zap.Error(err))

			recordEventProcessFailure(ctx, abiEvent.Name)
			return nil, nil
		}

		sharesToLiquidate, err := eh.handleClusterLiquidated(txn, clusterLiquidatedEvent)
		if err != nil {
			recordEventProcessFailure(ctx, abiEvent.Name)

			var malformedEventError *MalformedEventError
			if errors.As(err, &malformedEventError) {
				return nil, nil
			}
			return nil, fmt.Errorf("handle ClusterLiquidated: %w", err)
		}

		eventsProcessSuccessCounter.Add(ctx, 1, metric.WithAttributes(eventNameAttribute(abiEvent.Name)))

		if len(sharesToLiquidate) == 0 {
			return nil, nil
		}

		task := NewLiquidateClusterTask(eh.taskExecutor, clusterLiquidatedEvent.Owner, clusterLiquidatedEvent.OperatorIds, sharesToLiquidate)

		return task, nil

	case ClusterReactivated:
		clusterReactivatedEvent, err := eh.eventParser.ParseClusterReactivated(event)
		if err != nil {
			eh.logger.Warn("could not parse event",
				fields.EventName(abiEvent.Name),
				zap.Error(err))

			recordEventProcessFailure(ctx, abiEvent.Name)
			return nil, nil
		}

		sharesToReactivate, err := eh.handleClusterReactivated(txn, clusterReactivatedEvent)
		if err != nil {
			recordEventProcessFailure(ctx, abiEvent.Name)

			var malformedEventError *MalformedEventError
			if errors.As(err, &malformedEventError) {
				return nil, nil
			}
			return nil, fmt.Errorf("handle ClusterReactivated: %w", err)
		}

		eventsProcessSuccessCounter.Add(ctx, 1, metric.WithAttributes(eventNameAttribute(abiEvent.Name)))

		if len(sharesToReactivate) == 0 {
			return nil, nil
		}

		task := NewReactivateClusterTask(eh.taskExecutor, clusterReactivatedEvent.Owner, clusterReactivatedEvent.OperatorIds, sharesToReactivate)

		return task, nil

	case FeeRecipientAddressUpdated:
		feeRecipientAddressUpdatedEvent, err := eh.eventParser.ParseFeeRecipientAddressUpdated(event)
		if err != nil {
			eh.logger.Warn("could not parse event",
				fields.EventName(abiEvent.Name),
				zap.Error(err))

			recordEventProcessFailure(ctx, abiEvent.Name)
			return nil, nil
		}

		updated, err := eh.handleFeeRecipientAddressUpdated(txn, feeRecipientAddressUpdatedEvent)
		if err != nil {
			recordEventProcessFailure(ctx, abiEvent.Name)

			var malformedEventError *MalformedEventError
			if errors.As(err, &malformedEventError) {
				return nil, nil
			}
			return nil, fmt.Errorf("handle FeeRecipientAddressUpdated: %w", err)
		}

		eventsProcessSuccessCounter.Add(ctx, 1, metric.WithAttributes(eventNameAttribute(abiEvent.Name)))

		if !updated {
			return nil, nil
		}

		task := NewUpdateFeeRecipientTask(
			eh.taskExecutor,
			feeRecipientAddressUpdatedEvent.Owner,
			feeRecipientAddressUpdatedEvent.RecipientAddress,
			feeRecipientAddressUpdatedEvent.Raw.BlockNumber,
		)
		return task, nil

	case ValidatorExited:
		validatorExitedEvent, err := eh.eventParser.ParseValidatorExited(event)
		if err != nil {
			eh.logger.Warn("could not parse event",
				fields.EventName(abiEvent.Name),
				zap.Error(err))

			recordEventProcessFailure(ctx, abiEvent.Name)
			return nil, nil
		}

		exitDescriptor, err := eh.handleValidatorExited(txn, validatorExitedEvent)
		if err != nil {
			recordEventProcessFailure(ctx, abiEvent.Name)

			var malformedEventError *MalformedEventError
			if errors.As(err, &malformedEventError) {
				return nil, nil
			}
			return nil, fmt.Errorf("handle ValidatorExited: %w", err)
		}

		eventsProcessSuccessCounter.Add(ctx, 1, metric.WithAttributes(eventNameAttribute(abiEvent.Name)))

		if exitDescriptor == nil {
			return nil, nil
		}

		task := NewExitValidatorTask(
			eh.taskExecutor,
			exitDescriptor.PubKey,
			exitDescriptor.BlockNumber,
			exitDescriptor.ValidatorIndex,
			exitDescriptor.OwnValidator,
		)
		return task, nil

	default:
		eh.logger.Warn("unknown event name", fields.Name(abiEvent.Name))
		return nil, nil
	}
}

func (eh *EventHandler) HandleLocalEvents(ctx context.Context, localEvents []localevents.Event) error {
	txn := eh.nodeStorage.Begin()
	defer txn.Discard()

	for _, event := range localEvents {
		if err := eh.processLocalEvent(ctx, txn, event); err != nil {
			return fmt.Errorf("process local event: %w", err)
		}
	}

	if err := eh.nodeStorage.FlushRecipientData(txn); err != nil {
		return fmt.Errorf("write fee recipients: %w", err)
	}

	if err := txn.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}

	return nil
}

func (eh *EventHandler) processLocalEvent(ctx context.Context, txn basedb.Txn, event localevents.Event) error {
	switch event.Name {
	case OperatorAdded:
		data := event.Data.(contract.ContractOperatorAdded)
		if err := eh.handleOperatorAdded(txn, &data); err != nil {
			return fmt.Errorf("handle OperatorAdded: %w", err)
		}
		return nil
	case OperatorRemoved:
		data := event.Data.(contract.ContractOperatorRemoved)
		if err := eh.handleOperatorRemoved(txn, &data); err != nil {
			return fmt.Errorf("handle OperatorRemoved: %w", err)
		}
		return nil
	case ValidatorAdded:
		data := event.Data.(contract.ContractValidatorAdded)
		// A local event has no block, so it is placed before the share PoP fork.
		if _, err := eh.handleValidatorAdded(ctx, txn, &data, false); err != nil {
			return fmt.Errorf("handle ValidatorAdded: %w", err)
		}
		return nil
	case ValidatorRemoved:
		data := event.Data.(contract.ContractValidatorRemoved)
		if _, err := eh.handleValidatorRemoved(ctx, txn, &data); err != nil {
			return fmt.Errorf("handle ValidatorRemoved: %w", err)
		}
		return nil
	case ClusterLiquidated:
		data := event.Data.(contract.ContractClusterLiquidated)
		_, err := eh.handleClusterLiquidated(txn, &data)
		if err != nil {
			return fmt.Errorf("handle ClusterLiquidated: %w", err)
		}
		return nil
	case ClusterReactivated:
		data := event.Data.(contract.ContractClusterReactivated)
		_, err := eh.handleClusterReactivated(txn, &data)
		if err != nil {
			return fmt.Errorf("handle ClusterReactivated: %w", err)
		}
		return nil
	case FeeRecipientAddressUpdated:
		data := event.Data.(contract.ContractFeeRecipientAddressUpdated)
		_, err := eh.handleFeeRecipientAddressUpdated(txn, &data)
		if err != nil {
			return fmt.Errorf("handle FeeRecipientAddressUpdated: %w", err)
		}
		return nil
	case ValidatorExited:
		data := event.Data.(contract.ContractValidatorExited)
		_, err := eh.handleValidatorExited(txn, &data)
		if err != nil {
			return fmt.Errorf("handle ValidatorExited: %w", err)
		}
		return nil
	default:
		eh.logger.Warn("unknown local event name", fields.Name(event.Name))
		return nil
	}
}
