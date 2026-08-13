package executionclient

import (
	"context"
	"errors"
	"testing"

	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPackLogs(t *testing.T) {
	// Empty input case
	logs := []types.Log{}
	result := PackLogs(logs)
	assert.Empty(t, result)

	// Single log case
	logs = []types.Log{
		{BlockNumber: 1, TxIndex: 0},
	}
	result = PackLogs(logs)
	assert.Len(t, result, 1)
	assert.Equal(t, uint64(1), result[0].BlockNumber)
	assert.Len(t, result[0].Logs, 1)
	assert.Equal(t, uint(0), result[0].Logs[0].TxIndex)

	// Multiple logs, same block
	logs = []types.Log{
		{BlockNumber: 2, TxIndex: 0},
		{BlockNumber: 2, TxIndex: 1},
	}
	result = PackLogs(logs)
	assert.Len(t, result, 1)
	assert.Equal(t, uint64(2), result[0].BlockNumber)
	assert.Len(t, result[0].Logs, 2)
	assert.Equal(t, uint(0), result[0].Logs[0].TxIndex)
	assert.Equal(t, uint(1), result[0].Logs[1].TxIndex)

	// Multiple logs, different blocks
	logs = []types.Log{
		{BlockNumber: 1, TxIndex: 1},
		{BlockNumber: 2, TxIndex: 0},
	}
	result = PackLogs(logs)
	assert.Len(t, result, 2)
	assert.Equal(t, uint64(1), result[0].BlockNumber)
	assert.Equal(t, uint(1), result[0].Logs[0].TxIndex)
	assert.Equal(t, uint64(2), result[1].BlockNumber)
	assert.Equal(t, uint(0), result[1].Logs[0].TxIndex)

	// Logs not sorted by block
	logs = []types.Log{
		{BlockNumber: 3, TxIndex: 1},
		{BlockNumber: 2, TxIndex: 0},
		{BlockNumber: 1, TxIndex: 1},
		{BlockNumber: 3, TxIndex: 0},
		{BlockNumber: 1, TxIndex: 0},
		{BlockNumber: 2, TxIndex: 1},
	}
	result = PackLogs(logs)
	assert.Len(t, result, 3)
	assert.Equal(t, uint64(1), result[0].BlockNumber)
	assert.Len(t, result[0].Logs, 2)
	assert.Equal(t, uint(0), result[0].Logs[0].TxIndex) // should be sorted
	assert.Equal(t, uint(1), result[0].Logs[1].TxIndex)
	assert.Equal(t, uint64(2), result[1].BlockNumber)
	assert.Len(t, result[1].Logs, 2)
	assert.Equal(t, uint(0), result[1].Logs[0].TxIndex)
	assert.Equal(t, uint(1), result[1].Logs[1].TxIndex)
	assert.Equal(t, uint64(3), result[2].BlockNumber)
	assert.Len(t, result[2].Logs, 2)
	assert.Equal(t, uint(0), result[2].Logs[0].TxIndex)
	assert.Equal(t, uint(1), result[2].Logs[1].TxIndex)

	// Logs not sorted by TxIndex
	logs = []types.Log{
		{BlockNumber: 1, TxIndex: 1},
		{BlockNumber: 1, TxIndex: 0},
	}
	result = PackLogs(logs)
	assert.Len(t, result, 1)
	assert.Equal(t, uint64(1), result[0].BlockNumber)
	assert.Len(t, result[0].Logs, 2)
	assert.Equal(t, uint(0), result[0].Logs[0].TxIndex) // should be sorted
	assert.Equal(t, uint(1), result[0].Logs[1].TxIndex)
}

// TestPackLogsOrdersByLogIndexWithinTransaction covers logs emitted by the same transaction
// (same TxIndex, distinct logIndex) — e.g. bulkRegisterValidator, whose per-owner nonces require
// in-order processing. They must be packed in logIndex order, not left in the arbitrary order a
// non-stable sort by (block, tx) would leave them. Input is deliberately shuffled.
func TestPackLogsOrdersByLogIndexWithinTransaction(t *testing.T) {
	logs := []types.Log{
		{BlockNumber: 5, TxIndex: 2, Index: 11},
		{BlockNumber: 5, TxIndex: 2, Index: 9},
		{BlockNumber: 5, TxIndex: 0, Index: 3}, // earlier tx in the same block
		{BlockNumber: 5, TxIndex: 2, Index: 10},
	}

	result := PackLogs(logs)
	assert.Len(t, result, 1)
	assert.Equal(t, uint64(5), result[0].BlockNumber)

	gotIndexes := make([]uint, 0, len(result[0].Logs))
	for _, l := range result[0].Logs {
		gotIndexes = append(gotIndexes, l.Index)
	}
	assert.Equal(t, []uint{3, 9, 10, 11}, gotIndexes)
}

// PackLogs carries the block timestamp the logs came with, when they came with one.
func TestPackLogsKeepsBlockTimestamp(t *testing.T) {
	packed := PackLogs([]types.Log{
		{BlockNumber: 2, Index: 0},
		{BlockNumber: 1, Index: 0, BlockTimestamp: 1_000},
		{BlockNumber: 1, Index: 1, BlockTimestamp: 1_000},
	})
	assert.Len(t, packed, 2)
	assert.Equal(t, uint64(1), packed[0].BlockNumber)
	assert.Equal(t, uint64(1_000), packed[0].Timestamp)
	assert.Equal(t, uint64(2), packed[1].BlockNumber)
	assert.Zero(t, packed[1].Timestamp)
}

func TestFillBlockTimestamps(t *testing.T) {
	hash := func(b byte) ethcommon.Hash { return ethcommon.Hash{b} }

	t.Run("fetches the header once per block that needs it, by hash", func(t *testing.T) {
		logs := []types.Log{
			// Block 1 is before the blocks to fill.
			{BlockNumber: 1, BlockHash: hash(1)},
			// Block 2 has three logs.
			{BlockNumber: 2, BlockHash: hash(2), Index: 0},
			{BlockNumber: 2, BlockHash: hash(2), Index: 1},
			{BlockNumber: 2, BlockHash: hash(2), Index: 2},
			// Block 3: the execution client sent the timestamp.
			{BlockNumber: 3, BlockHash: hash(3), BlockTimestamp: 3_000},
			{BlockNumber: 4, BlockHash: hash(4)},
			// A removed log needs no timestamp.
			{BlockNumber: 5, BlockHash: hash(5), Removed: true},
		}
		var fetched []ethcommon.Hash
		err := fillBlockTimestamps(t.Context(), logs, 2, func(_ context.Context, h ethcommon.Hash) (*types.Header, error) {
			fetched = append(fetched, h)
			return &types.Header{Time: uint64(h[0]) * 1_000}, nil
		})
		require.NoError(t, err)
		require.Equal(t, []ethcommon.Hash{hash(2), hash(4)}, fetched)

		timestamps := make([]uint64, 0, len(logs))
		for _, log := range logs {
			timestamps = append(timestamps, log.BlockTimestamp)
		}
		require.Equal(t, []uint64{0, 2_000, 2_000, 2_000, 3_000, 4_000, 0}, timestamps)
	})

	t.Run("a failed header fetch fails the batch", func(t *testing.T) {
		logs := []types.Log{{BlockNumber: 2, BlockHash: hash(2)}}
		err := fillBlockTimestamps(t.Context(), logs, 0, func(context.Context, ethcommon.Hash) (*types.Header, error) {
			return nil, errors.New("no header")
		})
		require.ErrorContains(t, err, "no header")
		require.Zero(t, logs[0].BlockTimestamp)
	})
}

func TestBlockLogsDigest(t *testing.T) {
	logs := []types.Log{
		{TxIndex: 0, Index: 0},
		{TxIndex: 0, Index: 1},
		{TxIndex: 2, Index: 5},
	}

	// Digesting is order-independent: it identifies logs by (TxIndex, Index), so the same set
	// in any order yields the same digest.
	shuffled := []types.Log{logs[2], logs[0], logs[1]}
	assert.Equal(t, BlockLogsDigest(logs), BlockLogsDigest(shuffled))

	// Dropping any log changes the digest — this is what lets the verifier detect a subset that
	// an incomplete eth_getLogs response returned.
	assert.NotEqual(t, BlockLogsDigest(logs), BlockLogsDigest(logs[:2]))

	// Only the (TxIndex, Index) identity matters; other log fields don't affect the digest.
	tagged := []types.Log{
		{TxIndex: 0, Index: 0, BlockNumber: 99, Removed: true},
		{TxIndex: 0, Index: 1},
		{TxIndex: 2, Index: 5},
	}
	assert.Equal(t, BlockLogsDigest(logs), BlockLogsDigest(tagged))

	// A different identity yields a different digest.
	moved := []types.Log{
		{TxIndex: 0, Index: 0},
		{TxIndex: 0, Index: 1},
		{TxIndex: 2, Index: 6}, // was Index 5
	}
	assert.NotEqual(t, BlockLogsDigest(logs), BlockLogsDigest(moved))

	// Empty/no logs is stable and distinct from any non-empty set.
	assert.Equal(t, BlockLogsDigest(nil), BlockLogsDigest([]types.Log{}))
	assert.NotEqual(t, BlockLogsDigest(nil), BlockLogsDigest(logs))
}
