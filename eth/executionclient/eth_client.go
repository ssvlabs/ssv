package executionclient

import (
	"context"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
)

// ethClient is a wrapper around ethclient.Client to add a default timeout for every call we
// make with ethclient.Client. This allows us to manage timeouts for ethclient.Client in one
// place such that we don't accidentally forget to set a timeout for some ethclient.Client call.
type ethClient struct {
	client *ethclient.Client

	// reqTimeout specifies the default timeout to be used with every ethclient.Client call.
	reqTimeout time.Duration
}

func newEthClient(client *ethclient.Client, reqTimeout time.Duration) *ethClient {
	return &ethClient{
		client:     client,
		reqTimeout: reqTimeout,
	}
}

func (c *ethClient) SyncProgress(ctx context.Context) (*ethereum.SyncProgress, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.reqTimeout)
	defer cancel()

	return c.client.SyncProgress(reqCtx)
}

func (c *ethClient) BlockNumber(ctx context.Context) (uint64, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.reqTimeout)
	defer cancel()

	return c.client.BlockNumber(reqCtx)
}

func (c *ethClient) HeaderByNumber(ctx context.Context, blockNumber *big.Int) (*ethtypes.Header, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.reqTimeout)
	defer cancel()

	return c.client.HeaderByNumber(reqCtx, blockNumber)
}

func (c *ethClient) HeaderByHash(ctx context.Context, hash ethcommon.Hash) (*ethtypes.Header, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.reqTimeout)
	defer cancel()

	return c.client.HeaderByHash(reqCtx, hash)
}

func (c *ethClient) SubscribeFilterLogs(ctx context.Context, q ethereum.FilterQuery, ch chan<- ethtypes.Log) (ethereum.Subscription, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.reqTimeout)
	defer cancel()

	return c.client.SubscribeFilterLogs(reqCtx, q, ch)
}

func (c *ethClient) FilterLogs(ctx context.Context, q ethereum.FilterQuery) ([]ethtypes.Log, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.reqTimeout)
	defer cancel()

	return c.client.FilterLogs(reqCtx, q)
}

func (c *ethClient) SubscribeNewHead(ctx context.Context, heads chan *ethtypes.Header) (ethereum.Subscription, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.reqTimeout)
	defer cancel()

	return c.client.SubscribeNewHead(reqCtx, heads)
}

func (c *ethClient) ChainID(ctx context.Context) (*big.Int, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.reqTimeout)
	defer cancel()

	return c.client.ChainID(reqCtx)
}

func (c *ethClient) Close() {
	c.client.Close()
}

// BlockTimestamp returns the timestamp of the block with the given hash, read from the raw
// eth_getBlockByHash response. Only the number, hash and timestamp fields are decoded, so it does not
// depend on the header layout of the fork (a header type that lags the EL would hash differently).
// It errors unless the EL returns that very block at the expected number, with a timestamp.
func (c *ethClient) BlockTimestamp(ctx context.Context, number uint64, hash ethcommon.Hash) (uint64, error) {
	reqCtx, cancel := context.WithTimeout(ctx, c.reqTimeout)
	defer cancel()

	var block *struct {
		Number    hexutil.Uint64  `json:"number"`
		Hash      ethcommon.Hash  `json:"hash"`
		Timestamp *hexutil.Uint64 `json:"timestamp"`
	}
	if err := c.client.Client().CallContext(reqCtx, &block, "eth_getBlockByHash", hash, false); err != nil {
		return 0, err
	}
	if block == nil {
		return 0, fmt.Errorf("block %d (%s) not found", number, hash)
	}
	if block.Hash != hash || uint64(block.Number) != number {
		return 0, fmt.Errorf("EL returned block %d (%s) for block %d (%s)", block.Number, block.Hash, number, hash)
	}
	// A response without a timestamp must not read as timestamp 0, which is before every fork.
	if block.Timestamp == nil {
		return 0, fmt.Errorf("EL returned block %d (%s) without a timestamp", number, hash)
	}
	return uint64(*block.Timestamp), nil
}
