package eventhandler

import (
	"context"
	"errors"
	"fmt"

	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/eth/executionclient"
	registrystorage "github.com/ssvlabs/ssv/registry/storage"
)

// FetchLogsFunc fetches the contract's logs from fromBlock on, like executionclient's FetchHistoricalLogs.
type FetchLogsFunc func(ctx context.Context, fromBlock uint64) (<-chan executionclient.BlockLogs, <-chan error, error)

// BackfillFeeRecipientHistory completes the fee recipient history of a database that an earlier version had
// synced through lastProcessedBlock. It does nothing for a database whose history is complete, so it runs
// once, at the first start on a version that keeps the history, and must run before the events sync on.
//
// That version stored each owner's current fee recipient only, while proposer preferences sign the fee
// recipient as of a cutoff up to MIN_SEED_LOOKAHEAD + 1 epochs in the past (SIP-94 §5). For an owner whose
// fee recipient changed after a cutoff still in use, the stored value is not the one its peers sign. So the
// FeeRecipientAddressUpdated events of the last blocks that version processed are fetched again and handed
// to the storage, which records them and marks what preceded them as unknown: nothing is signed for those
// owners at the cutoffs before their change. The blocks fetched are the ones a cutoff still in use can fall
// in, executionclient.BlockTimestampFillWindow of them.
func (eh *EventHandler) BackfillFeeRecipientHistory(ctx context.Context, lastProcessedBlock uint64, fetchLogs FetchLogsFunc) error {
	done, err := eh.nodeStorage.FeeRecipientHistoryBackfilled(nil)
	if err != nil {
		return err
	}
	if done {
		return nil
	}

	var fromBlock uint64
	if lastProcessedBlock >= executionclient.BlockTimestampFillWindow {
		fromBlock = lastProcessedBlock - executionclient.BlockTimestampFillWindow + 1
	}

	// The fetch runs up to the chain's head: stop it once it is past the blocks to backfill.
	fetchCtx, stopFetch := context.WithCancel(ctx)
	defer stopFetch()
	logsCh, errsCh, err := fetchLogs(fetchCtx, fromBlock)
	if errors.Is(err, executionclient.ErrNothingToSync) {
		// The execution client's head is behind the blocks already processed, so there is nothing to read
		// them from. Leave the history unmarked for the next start.
		eh.logger.Warn("could not backfill the fee recipient history: the execution client is behind the last processed block",
			zap.Uint64("last_processed_block", lastProcessedBlock))
		return nil
	}
	if err != nil {
		return fmt.Errorf("fetch logs from block %d: %w", fromBlock, err)
	}

	var updates []registrystorage.FeeRecipientUpdate
	stopped := false
	for block := range logsCh {
		if stopped {
			continue // drain, so that the fetch can end
		}
		if block.BlockNumber > lastProcessedBlock {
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
	if err := <-errsCh; err != nil && !stopped {
		return fmt.Errorf("fetch logs from block %d: %w", fromBlock, err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	txn := eh.nodeStorage.Begin()
	defer txn.Discard()
	if err := eh.nodeStorage.BackfillFeeRecipientHistory(txn, updates); err != nil {
		return err
	}
	if err := txn.Commit(); err != nil {
		return fmt.Errorf("commit transaction: %w", err)
	}

	eh.logger.Info("backfilled the fee recipient history",
		zap.Uint64("from_block", fromBlock),
		zap.Uint64("to_block", lastProcessedBlock),
		zap.Int("fee_recipient_updates", len(updates)))
	return nil
}
