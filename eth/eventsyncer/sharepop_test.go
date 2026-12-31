package eventsyncer

import (
	"context"
	"fmt"
	"math/big"
	"math/bits"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/herumi/bls-eth-go-binary/bls"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/ssvlabs/ssv/doppelganger"
	"github.com/ssvlabs/ssv/ekmadapter"
	"github.com/ssvlabs/ssv/eth/contract"
	"github.com/ssvlabs/ssv/eth/eventhandler"
	"github.com/ssvlabs/ssv/eth/eventparser"
	"github.com/ssvlabs/ssv/eth/executionclient"
	"github.com/ssvlabs/ssv/eth/sharepop"
	"github.com/ssvlabs/ssv/eth/sharepop/sharepoptest"
	"github.com/ssvlabs/ssv/eth/simulator/simcontract"
	"github.com/ssvlabs/ssv/networkconfig"
	operatordatastore "github.com/ssvlabs/ssv/operator/datastore"
	operatorstorage "github.com/ssvlabs/ssv/operator/storage"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	registrystorage "github.com/ssvlabs/ssv/registry/storage"
	"github.com/ssvlabs/ssv/ssvsigner/ekm"
	"github.com/ssvlabs/ssv/ssvsigner/keys"
	kv "github.com/ssvlabs/ssv/storage/badger"
	"github.com/ssvlabs/ssv/storage/basedb"
	"github.com/ssvlabs/ssv/utils/threshold"
)

// TestSyncHistoryGlamsterdamFork registers validators on a simulated chain on both sides of a scheduled share PoP
// fork, and syncs them through the execution client, the event syncer and the event handler: before the fork the
// legacy layout is accepted; from the fork the PoP layout is, and the legacy layout is malformed but still bumps the
// owner's nonce. It runs once with the block timestamps the EL puts in the logs, and once with them zeroed, so the
// handler fetches them with eth_getBlockByHash.
func TestSyncHistoryGlamsterdamFork(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	logger := zaptest.NewLogger(t)
	threshold.Init()

	sim := simTestBackend(testAddr)
	t.Cleanup(func() { require.NoError(t, sim.Close()) })
	rpcServer, err := sim.Node().RPCHandler()
	require.NoError(t, err)
	httpSrv := httptest.NewServer(rpcServer.WebsocketHandler([]string{"*"}))
	t.Cleanup(func() {
		rpcServer.Stop()
		httpSrv.Close()
	})
	wsURL := "ws:" + strings.TrimPrefix(httpSrv.URL, "http:")

	chainID, err := sim.Client().ChainID(ctx)
	require.NoError(t, err)
	auth, err := bind.NewKeyedTransactorWithChainID(testKey, chainID)
	require.NoError(t, err)
	parsed, err := abi.JSON(strings.NewReader(simcontract.SimcontractMetaData.ABI))
	require.NoError(t, err)
	contractAddr, _, _, err := bind.DeployContract(auth, parsed, ethcommon.FromHex(simcontract.SimcontractMetaData.Bin), sim.Client())
	require.NoError(t, err)
	sim.Commit()
	boundContract, err := simcontract.NewSimcontract(contractAddr, sim.Client())
	require.NoError(t, err)

	// Four operators with IDs 1 to 4, of which the node is operator 1.
	operatorKeys := make([]keys.OperatorPrivateKey, 4)
	operators := make([]*registrystorage.OperatorData, len(operatorKeys))
	for i := range operatorKeys {
		operatorKeys[i], err = keys.GeneratePrivateKey()
		require.NoError(t, err)
		pubKey, err := operatorKeys[i].Public().Base64()
		require.NoError(t, err)
		operators[i] = &registrystorage.OperatorData{ID: uint64(i + 1), PublicKey: pubKey}
	}

	network := sharePoPSimNetwork(chainID.Uint64(), contractAddr)

	// register sends owner's registration at nonce, with the PoP layout if pop, in a block of its own, and returns the
	// validator public key and the block's timestamp.
	register := func(nonce uint16, pop bool) ([]byte, uint64) {
		validatorPK, shares := sharesData(t, operatorKeys, network, auth.From, nonce, pop)
		operatorIDs := []uint64{1, 2, 3, 4}
		_, err := boundContract.RegisterValidator(auth, validatorPK, operatorIDs, shares, big.NewInt(100_000_000),
			simcontract.CallableCluster{ValidatorCount: 1, NetworkFeeIndex: 1, Index: 1, Active: true, Balance: big.NewInt(100_000_000)})
		require.NoError(t, err)
		sim.Commit()
		header, err := sim.Client().HeaderByNumber(ctx, nil)
		require.NoError(t, err)
		return validatorPK, header.Time
	}

	legacyBefore, legacyBeforeTime := register(0, false)

	// The fork starts at the start of epoch 1, a few seconds after that block: genesis is set one epoch earlier.
	const forkEpoch = 1
	forkStart := legacyBeforeTime + 5
	epochDuration := time.Duration(network.SlotsPerEpoch) * network.SlotDuration
	network.GenesisTime = time.Unix(int64(forkStart), 0).Add(-forkEpoch * epochDuration) // #nosec G115 -- test value
	network.SSV.Forks.Glamsterdam = &networkconfig.GlamsterdamFork{Epoch: forkEpoch}
	require.NoError(t, network.Validate())
	require.False(t, network.SharePoPAtBlockTime(legacyBeforeTime))

	// The simulated beacon seals each block at least a second after its parent, so commits advance block time
	// past the fork without waiting for the wall clock.
	for {
		header, err := sim.Client().HeaderByNumber(ctx, nil)
		require.NoError(t, err)
		if network.SharePoPAtBlockTime(header.Time) {
			break
		}
		sim.Commit()
	}

	popAfter, popAfterTime := register(1, true)
	legacyAfter, _ := register(2, false)
	popNext, _ := register(3, true)
	require.True(t, network.SharePoPAtBlockTime(popAfterTime))

	// Past the follow distance, so that the history sync reaches the last registration, and far enough past the
	// first registration for the handler to look ahead (see eventhandler.forkBounds).
	for range executionclient.FollowDistance + 128 {
		sim.Commit()
	}
	head, err := sim.Client().HeaderByNumber(ctx, nil)
	require.NoError(t, err)
	lastBlock := head.Number.Uint64() - executionclient.FollowDistance

	client, err := executionclient.New(ctx, wsURL, contractAddr, executionclient.WithLogger(logger))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })

	for _, rpcTimestamps := range []bool{false, true} {
		t.Run(fmt.Sprintf("rpc timestamps %v", rpcTimestamps), func(t *testing.T) {
			db, err := kv.NewInMemory(logger, basedb.Options{Ctx: ctx})
			require.NoError(t, err)
			nodeStorage, err := operatorstorage.NewNodeStorage(network.Beacon, logger, db)
			require.NoError(t, err)
			for _, op := range operators {
				_, err := nodeStorage.SaveOperatorData(nil, op)
				require.NoError(t, err)
			}
			keyManager, err := ekm.NewLocalKeyManager(logger, ekmadapter.NewDatabaseAdapter(db), network.Beacon, operatorKeys[0])
			require.NoError(t, err)
			filterer, err := contract.NewContractFilterer(ethcommon.Address{}, nil)
			require.NoError(t, err)
			parser, err := eventparser.New(filterer)
			require.NoError(t, err)

			syncerClient := &logTimestampClient{ExecutionClient: client, zero: rpcTimestamps}
			opts := []eventhandler.Option{eventhandler.WithFullNode(), eventhandler.WithLogger(logger)}
			source := &countingBlockTimeSource{src: client}
			if rpcTimestamps {
				// Without the zeroing, no source is set: a log without a timestamp would fail the sync.
				opts = append(opts, eventhandler.WithBlockTimeSource(source))
			}
			// The history sync executes no tasks, so the event handler needs no task executor.
			eh, err := eventhandler.New(nodeStorage, parser, nil, network, operatordatastore.New(operators[0]),
				keyManager, doppelganger.NoOpHandler{}, opts...)
			require.NoError(t, err)

			_, err = New(nodeStorage, syncerClient, eh, WithLogger(logger)).SyncHistory(ctx, 0, false)
			require.NoError(t, err)

			require.EqualValues(t, 4, syncerClient.logs.Load())
			if rpcTimestamps {
				// With the fork scheduled every event needs its block placed. The first one's block is fetched by
				// hash; it is before the fork, so the handler reads the head and the last block it may process by
				// number, finds that one after the fork, and binary-searches the first block of the fork. That
				// places the other three events without a fetch.
				require.EqualValues(t, 1, source.calls.Load())
				require.GreaterOrEqual(t, source.headerCalls.Load(), int32(3))
				require.LessOrEqual(t, source.headerCalls.Load(), int32(2+bits.Len64(lastBlock))) // #nosec G115 -- small
			} else {
				require.EqualValues(t, 4, syncerClient.withTimestamp.Load(), "the simulated EL puts blockTimestamp in its logs")
				require.Zero(t, source.calls.Load())
				require.Zero(t, source.headerCalls.Load())
			}

			for name, tc := range map[string]struct {
				pk    []byte
				saved bool
			}{
				"legacy before the fork":  {legacyBefore, true},
				"pop after the fork":      {popAfter, true},
				"legacy after the fork":   {legacyAfter, false},
				"next pop after the fork": {popNext, true},
			} {
				_, found := nodeStorage.Shares().Get(nil, tc.pk)
				require.Equal(t, tc.saved, found, name)
			}
			nonce, err := nodeStorage.GetNextNonce(nil, auth.From)
			require.NoError(t, err)
			require.EqualValues(t, 4, nonce)
		})
	}
}

// sharePoPSimNetwork returns a copy of the test network on the simulated chain, without the share PoP fork.
func sharePoPSimNetwork(chainID uint64, contractAddr ethcommon.Address) *networkconfig.Network {
	beacon := *networkconfig.TestNetwork.Beacon
	ssv := *networkconfig.TestNetwork.SSV
	ssv.ChainID = chainID
	ssv.RegistryContractAddr = contractAddr
	return &networkconfig.Network{Beacon: &beacon, SSV: &ssv}
}

// sharesData returns a new validator's public key and the sharesData of owner's registration of it at nonce on the
// operators with IDs 1 to len(operatorKeys), in the PoP layout if pop, else in the legacy layout.
func sharesData(
	t *testing.T,
	operatorKeys []keys.OperatorPrivateKey,
	network *networkconfig.Network,
	owner ethcommon.Address,
	nonce uint16,
	pop bool,
) ([]byte, []byte) {
	t.Helper()
	validatorKey := &bls.SecretKey{}
	validatorKey.SetByCSPRNG()
	validatorPK := validatorKey.GetPublicKey().Serialize()
	quorum, _ := ssvtypes.ComputeQuorumAndPartialQuorum(uint64(len(operatorKeys)))
	shareKeys, err := threshold.Create(validatorKey.Serialize(), quorum, uint64(len(operatorKeys)))
	require.NoError(t, err)

	sd := &sharepop.SharesData{
		Layout:    sharepop.LayoutLegacy,
		Signature: validatorKey.SignByte(crypto.Keccak256([]byte(fmt.Sprintf("%s:%d", owner.String(), nonce)))).Serialize(),
	}
	registration := sharepop.Registration{
		ChainID:         network.ChainID,
		Contract:        network.RegistryContractAddr,
		Owner:           owner,
		Nonce:           nonce,
		ValidatorPubKey: validatorPK,
	}
	for i, operatorKey := range operatorKeys {
		operatorID := uint64(i + 1)
		encryptedKey, err := operatorKey.Public().Encrypt([]byte(shareKeys[operatorID].SerializeToHexStr()))
		require.NoError(t, err)
		sd.SharePublicKeys = append(sd.SharePublicKeys, shareKeys[operatorID].GetPublicKey().Serialize())
		sd.EncryptedKeys = append(sd.EncryptedKeys, encryptedKey)
		if pop {
			sd.Proofs = append(sd.Proofs, sharepoptest.Sign(shareKeys[operatorID], registration, operatorID, encryptedKey))
		}
	}
	if pop {
		sd.Layout = sharepop.LayoutPoP
	}
	return validatorPK, sharepoptest.Bytes(sd)
}

// logTimestampClient counts the logs the history sync fetches, and those with a block timestamp, and zeroes the
// timestamps if zero.
type logTimestampClient struct {
	*executionclient.ExecutionClient
	zero                bool
	logs, withTimestamp atomic.Int32
}

func (c *logTimestampClient) FetchHistoricalLogs(ctx context.Context, fromBlock uint64, verify bool) (<-chan executionclient.BlockLogs, <-chan error, error) {
	logsCh, errsCh, err := c.ExecutionClient.FetchHistoricalLogs(ctx, fromBlock, verify)
	if err != nil {
		return nil, nil, err
	}
	out := make(chan executionclient.BlockLogs)
	go func() {
		defer close(out)
		for block := range logsCh {
			for i := range block.Logs {
				c.logs.Add(1)
				if block.Logs[i].BlockTimestamp != 0 {
					c.withTimestamp.Add(1)
				}
				if c.zero {
					block.Logs[i].BlockTimestamp = 0
				}
			}
			select {
			case out <- block:
			case <-ctx.Done():
				return
			}
		}
	}()
	return out, errsCh, nil
}

// countingBlockTimeSource counts the timestamps fetched from src.
type countingBlockTimeSource struct {
	src                eventhandler.BlockTimeSource
	calls, headerCalls atomic.Int32
}

func (s *countingBlockTimeSource) BlockTimestamp(ctx context.Context, number uint64, hash ethcommon.Hash) (uint64, error) {
	s.calls.Add(1)
	return s.src.BlockTimestamp(ctx, number, hash)
}

func (s *countingBlockTimeSource) HeaderByNumber(ctx context.Context, number *big.Int) (*ethtypes.Header, error) {
	s.headerCalls.Add(1)
	return s.src.HeaderByNumber(ctx, number)
}
