package executionclient

import (
	"context"
	"fmt"
	"sort"
	"sync"

	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"

	"github.com/ssvlabs/ssv/eth/contract"
)

// BlockLogs holds a block's number and its logs.
type BlockLogs struct {
	BlockNumber uint64
	// Timestamp is the block's Unix timestamp, or zero when it isn't known: the execution client's logs
	// didn't carry it and the block's header wasn't fetched (historical sync fetches no headers).
	Timestamp uint64
	Logs      []ethtypes.Log
}

// sortLogsCanonical sorts logs in place into canonical on-chain order: block number, then
// transaction index, then log index. The log-index tiebreaker is what keeps logs from the
// same transaction ordered — sort.Slice is not stable, and one transaction can emit several
// order-dependent events (e.g. bulkRegisterValidator emits one ValidatorAdded per validator,
// each bumping the owner's nonce); without it, same-tx logs can reorder and valid
// registrations get silently rejected on a nonce mismatch. It is the only log-ordering
// function in the package: route every raw-log sort through it (e.g. bloom recovery) so a
// second, divergent comparator can't creep back in.
func sortLogsCanonical(logs []ethtypes.Log) {
	sort.Slice(logs, func(i, j int) bool {
		if logs[i].BlockNumber != logs[j].BlockNumber {
			return logs[i].BlockNumber < logs[j].BlockNumber
		}
		if logs[i].TxIndex != logs[j].TxIndex {
			return logs[i].TxIndex < logs[j].TxIndex
		}
		return logs[i].Index < logs[j].Index
	})
}

// PackLogs packs logs into []BlockLogs by their block number.
func PackLogs(logs []ethtypes.Log) []BlockLogs {
	sortLogsCanonical(logs)

	var all []BlockLogs
	for _, log := range logs {
		// Create a BlockLogs if there isn't one for this block yet.
		if len(all) == 0 || all[len(all)-1].BlockNumber != log.BlockNumber {
			all = append(all, BlockLogs{
				BlockNumber: log.BlockNumber,
				Timestamp:   log.BlockTimestamp,
			})
		}

		// Append the log to the current BlockLogs.
		all[len(all)-1].Logs = append(all[len(all)-1].Logs, log)
	}

	return all
}

// feeRecipientAddressUpdatedTopic returns the topic of the contract's FeeRecipientAddressUpdated event.
var feeRecipientAddressUpdatedTopic = sync.OnceValues(func() (ethcommon.Hash, error) {
	contractABI, err := contract.ContractMetaData.GetAbi()
	if err != nil {
		return ethcommon.Hash{}, fmt.Errorf("get the contract ABI: %w", err)
	}
	event, found := contractABI.Events["FeeRecipientAddressUpdated"]
	if !found {
		return ethcommon.Hash{}, fmt.Errorf("the contract ABI has no FeeRecipientAddressUpdated event")
	}
	return event.ID, nil
})

// fillFeeRecipientTimestamps sets the block timestamp on the logs of every block that has a
// FeeRecipientAddressUpdated event and came without one, from the block's header. The timestamp of such a
// block decides which proposer preferences the change applies to (SIP-94 §5), so operators must agree on it.
// Execution clients that return the timestamp with the logs need no header.
//
// The header is fetched by the log's block hash, so it is the header of the block the log is from, and once
// per block. Fetching it here, with the logs, means a failure is retried the way a failed log fetch is.
func fillFeeRecipientTimestamps(
	ctx context.Context,
	logs []ethtypes.Log,
	headerByHash func(ctx context.Context, hash ethcommon.Hash) (*ethtypes.Header, error),
) error {
	topic, err := feeRecipientAddressUpdatedTopic()
	if err != nil {
		return err
	}

	timestamps := make(map[ethcommon.Hash]uint64)
	for i := range logs {
		log := &logs[i]
		if log.BlockTimestamp != 0 || len(log.Topics) == 0 || log.Topics[0] != topic {
			continue
		}
		if _, fetched := timestamps[log.BlockHash]; fetched {
			continue
		}
		header, err := headerByHash(ctx, log.BlockHash)
		if err != nil {
			return fmt.Errorf("fetch header of block %d (%s) for its timestamp: %w", log.BlockNumber, log.BlockHash.Hex(), err)
		}
		timestamps[log.BlockHash] = header.Time
	}
	if len(timestamps) == 0 {
		return nil
	}

	for i := range logs {
		if logs[i].BlockTimestamp != 0 {
			continue
		}
		if timestamp, fetched := timestamps[logs[i].BlockHash]; fetched {
			logs[i].BlockTimestamp = timestamp
		}
	}
	return nil
}
