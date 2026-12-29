package eventhandler

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/eth/executionclient"
	registrystorage "github.com/ssvlabs/ssv/registry/storage"
)

// FetchLogsFunc fetches the contract's logs from fromBlock on, like executionclient's FetchHistoricalLogs.
type FetchLogsFunc func(ctx context.Context, fromBlock uint64) (<-chan executionclient.BlockLogs, <-chan error, error)

// BackfillFeeRecipientHistory rebuilds the fee recipient history if it isn't kept through the last processed
// block, and must run before the events sync on. That is the case on the first start on a version that keeps
// the history, and after a version that keeps none processed blocks: the history then misses their changes.
// A database without processed events, or whose history is kept through them, needs nothing.
//
// Proposer preferences sign the fee recipient as of a cutoff up to MIN_SEED_LOOKAHEAD + 1 epochs in the past
// (SIP-94 §5). For an owner whose fee recipient changed after a cutoff still in use, the stored value is not
// the one its peers sign. So the FeeRecipientAddressUpdated events of the last processed blocks are fetched
// again and handed to the storage, which records them and marks what preceded them as unknown: nothing is
// signed for those owners at the cutoffs before their change. The blocks fetched are the ones a cutoff still
// in use can fall in, executionclient.BlockTimestampFillWindow of them.
//
// The fetch has to reach the last processed block. While the execution client is behind it, the fetch is
// retried every feeRecipientBackfillRetryDelay until it isn't or ctx is done.
func (eh *EventHandler) BackfillFeeRecipientHistory(ctx context.Context, fetchLogs FetchLogsFunc) error {
	lastProcessed, found, err := eh.nodeStorage.GetLastProcessedBlock(nil)
	if err != nil {
		return fmt.Errorf("get last processed block: %w", err)
	}
	if !found || lastProcessed == nil {
		return nil // no events processed, so the history is complete
	}
	lastProcessedBlock := lastProcessed.Uint64()

	through, found, err := eh.nodeStorage.FeeRecipientHistoryThrough(nil)
	if err != nil {
		return err
	}
	if found && through >= lastProcessedBlock {
		return nil
	}

	var fromBlock uint64
	if lastProcessedBlock >= executionclient.BlockTimestampFillWindow {
		fromBlock = lastProcessedBlock - executionclient.BlockTimestampFillWindow + 1
	}

	var updates []registrystorage.FeeRecipientUpdate
	for {
		var reached uint64
		updates, reached, err = eh.fetchFeeRecipientUpdates(ctx, fromBlock, lastProcessedBlock, fetchLogs)
		if err != nil {
			return fmt.Errorf("fetch logs from block %d: %w", fromBlock, err)
		}
		if reached >= lastProcessedBlock {
			break
		}
		eh.logger.Warn("can't backfill the fee recipient history yet: the execution client is behind the last processed block",
			zap.Uint64("last_processed_block", lastProcessedBlock),
			zap.Uint64("fetched_through_block", reached),
			zap.Uint64("history_kept_through_block", through))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(eh.feeRecipientBackfillRetryDelay):
		}
	}

	if err := eh.nodeStorage.RebuildFeeRecipientHistory(updates, lastProcessedBlock); err != nil {
		return fmt.Errorf("rebuild the fee recipient history: %w", err)
	}

	eh.logger.Info("backfilled the fee recipient history",
		zap.Uint64("from_block", fromBlock),
		zap.Uint64("to_block", lastProcessedBlock),
		zap.Int("fee_recipient_updates", len(updates)))
	return nil
}

// fetchFeeRecipientUpdates returns the FeeRecipientAddressUpdated events in [fromBlock, toBlock], and the last
// block the fetch reached, which is below toBlock if the execution client is behind it. The fetch reports each
// batch's last block even without logs, so a fetch that ends early is told apart from one without events.
func (eh *EventHandler) fetchFeeRecipientUpdates(
	ctx context.Context,
	fromBlock, toBlock uint64,
	fetchLogs FetchLogsFunc,
) (updates []registrystorage.FeeRecipientUpdate, reached uint64, err error) {
	// The fetch runs up to the chain's head: stop it once it is past toBlock.
	fetchCtx, stopFetch := context.WithCancel(ctx)
	defer stopFetch()
	logsCh, errsCh, err := fetchLogs(fetchCtx, fromBlock)
	if errors.Is(err, executionclient.ErrNothingToSync) {
		return nil, 0, nil // the execution client's head is before fromBlock
	}
	if err != nil {
		return nil, 0, err
	}

	stopped := false
	for block := range logsCh {
		if stopped {
			continue // drain, so that the fetch can end
		}
		reached = max(reached, block.BlockNumber)
		if block.BlockNumber > toBlock {
			stopFetch()
			stopped = true
			continue
		}
		for _, log := range block.Logs {
			if len(log.Topics) == 0 {
				continue
			}
			abiEvent, err := eh.eventParser.EventByID(log.Topics[0])
			if err != nil || abiEvent.Name != FeeRecipientAddressUpdated {
				continue
			}
			event, err := eh.eventParser.ParseFeeRecipientAddressUpdated(log)
			if err != nil {
				// The event handler skips an event it can't parse as well, so it changed nothing.
				continue
			}
			timestamp := log.BlockTimestamp
			if timestamp == 0 {
				timestamp = block.Timestamp
			}
			updates = append(updates, registrystorage.FeeRecipientUpdate{
				Owner:        event.Owner,
				FeeRecipient: bellatrix.ExecutionAddress(event.RecipientAddress),
				Block:        registrystorage.EventBlock{Number: log.BlockNumber, Timestamp: timestamp},
			})
		}
	}
	// A fetch cut short by ctx ends without an error, and reached tells how far it got: the blocks come in order.
	if err := <-errsCh; err != nil && !stopped {
		return nil, 0, err
	}
	return updates, reached, nil
}
