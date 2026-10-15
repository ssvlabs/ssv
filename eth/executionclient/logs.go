package executionclient

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sort"

	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
)

// BlockLogsDigest returns an order-independent digest of the given logs' in-block identities
// (transaction index + log index). Because eth_getLogs can only ever return a subset of a
// block's logs — it drops, never invents — a digest that matches the one recomputed from
// authoritative data (receipts) proves the original response was complete. The background
// verifier uses this to detect logs an optimistic sync silently missed.
func BlockLogsDigest(logs []ethtypes.Log) []byte {
	type id struct{ tx, idx uint }
	ids := make([]id, len(logs))
	for i, l := range logs {
		ids[i] = id{tx: l.TxIndex, idx: l.Index}
	}
	sort.Slice(ids, func(i, j int) bool {
		if ids[i].tx != ids[j].tx {
			return ids[i].tx < ids[j].tx
		}
		return ids[i].idx < ids[j].idx
	})

	h := sha256.New()
	var buf [16]byte
	for _, id := range ids {
		binary.BigEndian.PutUint64(buf[:8], uint64(id.tx))
		binary.BigEndian.PutUint64(buf[8:], uint64(id.idx))
		_, _ = h.Write(buf[:])
	}
	return h.Sum(nil)
}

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

// BlockTimestampFillWindow is how many blocks at the end of a fetched range get their timestamp from the
// block's header when the execution client's logs come without one.
//
// A block's timestamp decides which proposer preferences a FeeRecipientAddressUpdated event in it applies to,
// and how far the contract events are known to be processed (SIP-94 §5), so operators must agree on it. Only
// recent blocks need one: a fee recipient is read as of a cutoff at most MIN_SEED_LOOKAHEAD + 1 epochs (64
// slots) in the past, and a block this far behind the range's end, which itself is behind the head, is more
// than 256 slots old. Its events precede every cutoff still in use, which is what an unknown (zero)
// timestamp means to the readers. Older blocks are left without one, so syncing the contract's history costs
// no header requests.
const BlockTimestampFillWindow = 256

// fillBlockTimestamps sets the block timestamp on the logs that came without one, for blocks from fromBlock
// on, from the block's header. Execution clients that return the timestamp with the logs need no header.
//
// The header is fetched by the log's block hash, so it is the header of the block the log is from, and once
// per block. Fetching it here, with the logs, means a failure is retried the way a failed log fetch is.
func fillBlockTimestamps(
	ctx context.Context,
	logs []ethtypes.Log,
	fromBlock uint64,
	headerByHash func(ctx context.Context, hash ethcommon.Hash) (*ethtypes.Header, error),
) error {
	timestamps := make(map[ethcommon.Hash]uint64)
	for i := range logs {
		log := &logs[i]
		// A removed log is dropped by the caller, and its block may be gone.
		if log.BlockTimestamp != 0 || log.BlockNumber < fromBlock || log.Removed {
			continue
		}
		timestamp, fetched := timestamps[log.BlockHash]
		if !fetched {
			header, err := headerByHash(ctx, log.BlockHash)
			if err != nil {
				return fmt.Errorf("fetch header of block %d (%s) for its timestamp: %w", log.BlockNumber, log.BlockHash.Hex(), err)
			}
			timestamp = header.Time
			timestamps[log.BlockHash] = timestamp
		}
		log.BlockTimestamp = timestamp
	}
	return nil
}
