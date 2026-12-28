package operator

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient/simulated"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/eth/eventhandler"
	"github.com/ssvlabs/ssv/eth/executionclient"
	"github.com/ssvlabs/ssv/eth/simulator"
	"github.com/ssvlabs/ssv/networkconfig"
	operatorstorage "github.com/ssvlabs/ssv/operator/storage"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	kv "github.com/ssvlabs/ssv/storage/badger"
	"github.com/ssvlabs/ssv/storage/basedb"
)

// The type assertion in syncContractEvents must succeed for both execution clients the node runs.
var (
	_ eventhandler.BlockTimeSource = (*executionclient.ExecutionClient)(nil)
	_ eventhandler.BlockTimeSource = (*executionclient.MultiClient)(nil)
)

// sharePoPNetwork returns a copy of the test network with the given share PoP fork and chain ID.
func sharePoPNetwork(fork *networkconfig.GlamsterdamFork, chainID uint64) *networkconfig.Network {
	ssv := *networkconfig.TestNetwork.SSV
	ssv.ChainID = chainID
	ssv.Forks.Glamsterdam = fork
	return &networkconfig.Network{Beacon: networkconfig.TestNetwork.Beacon, SSV: &ssv}
}

func TestCheckChainID(t *testing.T) {
	const chainID = 560048
	scheduled := sharePoPNetwork(&networkconfig.GlamsterdamFork{Epoch: 10}, chainID)

	testCases := []struct {
		name    string
		network *networkconfig.Network
		got     *big.Int // returned by ChainID; not called when nil and noCall is set
		rpcErr  error
		noCall  bool
		wantErr []string // substrings of the error; nil for no error
	}{
		{name: "fork unscheduled", network: sharePoPNetwork(nil, 1), noCall: true},
		{name: "fork unscheduled without chain ID", network: sharePoPNetwork(nil, 0), noCall: true},
		{name: "match", network: scheduled, got: big.NewInt(chainID)},
		{name: "mismatch", network: scheduled, got: big.NewInt(17000), wantErr: []string{"17000", "560048"}},
		{name: "rpc error", network: scheduled, rpcErr: errors.New("connection refused"), wantErr: []string{"connection refused"}},
		{name: "nil chain ID", network: scheduled, wantErr: []string{"560048"}},
		{
			name:    "chain ID overflows uint64",
			network: scheduled,
			got:     new(big.Int).Add(new(big.Int).Lsh(big.NewInt(1), 64), big.NewInt(chainID)), // 2^64 + chainID: its low 64 bits equal chainID
			wantErr: []string{"18446744073710111664", "560048"},
		},
		{name: "negative chain ID", network: scheduled, got: big.NewInt(-chainID), wantErr: []string{"-560048"}},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			// Without expectations, any call fails the test.
			provider := executionclient.NewMockProvider(ctrl)
			if !tc.noCall {
				provider.EXPECT().ChainID(gomock.Any()).Return(tc.got, tc.rpcErr).Times(1)
			}

			err := checkChainID(t.Context(), zaptest.NewLogger(t), tc.network, provider)
			if tc.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, s := range tc.wantErr {
				require.ErrorContains(t, err, s)
			}
			if tc.rpcErr != nil {
				require.ErrorIs(t, err, tc.rpcErr)
			}
		})
	}
}

// TestExecutionClientsAreBlockTimeSources checks the type assertion of syncContractEvents on the
// interface value it gets, for both execution clients connected to a simulated EL, and that the
// asserted source works.
func TestExecutionClientsAreBlockTimeSources(t *testing.T) {
	ctx := t.Context()
	logger := zaptest.NewLogger(t)

	sim := simulator.NewBackend(ethtypes.GenesisAlloc{}, simulated.WithBlockGasLimit(10_000_000))
	t.Cleanup(func() { require.NoError(t, sim.Close()) })
	rpcServer, err := sim.Node().RPCHandler()
	require.NoError(t, err)
	httpSrv := httptest.NewServer(rpcServer.WebsocketHandler([]string{"*"}))
	t.Cleanup(func() {
		rpcServer.Stop()
		httpSrv.Close()
	})
	addr := "ws:" + strings.TrimPrefix(httpSrv.URL, "http:")
	sim.Commit()
	header, err := sim.Client().HeaderByNumber(ctx, nil)
	require.NoError(t, err)

	single, err := executionclient.New(ctx, addr, ethcommon.Address{}, executionclient.WithLogger(logger))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, single.Close()) })

	multi, err := executionclient.NewMulti(ctx, []string{addr}, ethcommon.Address{}, executionclient.WithLoggerMulti(logger))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, multi.Close()) })

	for name, provider := range map[string]executionclient.Provider{"single": single, "multi": multi} {
		t.Run(name, func(t *testing.T) {
			// The Provider interface is the event handler's block time source, as eventsync.go passes it.
			var src eventhandler.BlockTimeSource = provider
			ts, err := src.BlockTimestamp(ctx, header.Number.Uint64(), header.Hash())
			require.NoError(t, err)
			require.Equal(t, header.Time, ts)
		})
	}
}

// Startup connects the EL(s) and fails when the fork is scheduled and they report another chain ID:
// the proofs sign the chain ID, so such a node would reject every registration from the fork on.
func TestConnectExecutionClientChecksChainID(t *testing.T) {
	sim := simulator.NewBackend(ethtypes.GenesisAlloc{}, simulated.WithBlockGasLimit(10_000_000))
	t.Cleanup(func() { require.NoError(t, sim.Close()) })
	rpcServer, err := sim.Node().RPCHandler()
	require.NoError(t, err)
	httpSrv := httptest.NewServer(rpcServer.WebsocketHandler([]string{"*"}))
	t.Cleanup(func() {
		rpcServer.Stop()
		httpSrv.Close()
	})
	addr := "ws:" + strings.TrimPrefix(httpSrv.URL, "http:")
	sim.Commit()
	elChainID, err := sim.Client().ChainID(t.Context())
	require.NoError(t, err)

	fork := &networkconfig.GlamsterdamFork{Epoch: 10}
	otherChainID := elChainID.Uint64() + 1
	testCases := []struct {
		name    string
		network *networkconfig.Network
		wantErr bool
	}{
		{name: "fork scheduled, same chain ID", network: sharePoPNetwork(fork, elChainID.Uint64())},
		{name: "fork scheduled, other chain ID", network: sharePoPNetwork(fork, otherChainID), wantErr: true},
		{name: "fork unscheduled, other chain ID", network: sharePoPNetwork(nil, otherChainID)},
	}
	for _, tc := range testCases {
		for clients, addrs := range map[string][]string{"single": {addr}, "multi": {addr, addr}} {
			t.Run(tc.name+"/"+clients, func(t *testing.T) {
				ec, err := connectExecutionClient(t.Context(), zaptest.NewLogger(t), tc.network, executionclient.Options{}, addrs)
				if tc.wantErr {
					require.ErrorContains(t, err, "does not match the network's chain ID")
					require.Nil(t, ec)
					return
				}
				require.NoError(t, err)
				require.NoError(t, ec.Close())
			})
		}
	}
}

// The Glamsterdam fork is logged once at boot, with its epoch and chain ID. A mismatch with the beacon
// node's Gloas fork is a warning, not an error: different epochs, or only one of the two scheduled.
func TestLogGlamsterdamFork(t *testing.T) {
	withGloas := func(gloas phase0.Epoch, fork *networkconfig.GlamsterdamFork) *networkconfig.Network {
		n := networkconfig.TestNetworkWithGloas(gloas)
		ssv := *n.SSV
		ssv.ChainID = 560048
		ssv.Forks.Glamsterdam = fork
		n.SSV = &ssv
		return n
	}
	const (
		differs = "SSV glamsterdam fork epoch differs from the beacon node's Gloas fork epoch; they are meant to coincide"
		noGloas = "SSV glamsterdam fork is scheduled but the beacon node has no Gloas fork scheduled; they are meant to coincide"
		noFork  = "SSV glamsterdam fork is not scheduled but the beacon node has a Gloas fork scheduled; they are meant to coincide"
	)

	testCases := []struct {
		name      string
		network   *networkconfig.Network
		scheduled bool
		warning   string
		fields    map[string]any
	}{
		{name: "unscheduled", network: sharePoPNetwork(nil, 0)},
		{name: "unscheduled, Gloas unscheduled (far future)", network: withGloas(networkconfig.FarFutureEpoch, nil)},
		{
			name: "unscheduled with Gloas", network: withGloas(100, nil),
			warning: noFork, fields: map[string]any{"gloas_epoch": uint64(100)},
		},
		{name: "same epoch", network: withGloas(100, &networkconfig.GlamsterdamFork{Epoch: 100}), scheduled: true},
		{
			name: "different epoch", network: withGloas(101, &networkconfig.GlamsterdamFork{Epoch: 100}), scheduled: true,
			warning: differs, fields: map[string]any{"glamsterdam_epoch": uint64(100), "gloas_epoch": uint64(101)},
		},
		{
			name: "no Gloas in the beacon config", network: sharePoPNetwork(&networkconfig.GlamsterdamFork{Epoch: 100}, 560048), scheduled: true,
			warning: noGloas, fields: map[string]any{"glamsterdam_epoch": uint64(100)},
		},
		{
			name: "Gloas unscheduled (far future)", network: withGloas(networkconfig.FarFutureEpoch, &networkconfig.GlamsterdamFork{Epoch: 100}), scheduled: true,
			warning: noGloas, fields: map[string]any{"glamsterdam_epoch": uint64(100)},
		},
	}
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			core, logs := observer.New(zapcore.DebugLevel)
			logGlamsterdamFork(zap.New(core), tc.network)

			scheduled := logs.FilterMessage("glamsterdam fork scheduled").All()
			if tc.scheduled {
				require.Len(t, scheduled, 1)
				require.Equal(t, zapcore.InfoLevel, scheduled[0].Level)
				require.Equal(t, uint64(100), scheduled[0].ContextMap()["epoch"])
				require.Equal(t, uint64(560048), scheduled[0].ContextMap()["chain_id"])
			} else {
				require.Empty(t, scheduled)
				require.Len(t, logs.FilterMessage("glamsterdam fork not scheduled").All(), 1)
			}

			warnings := logs.FilterLevelExact(zapcore.WarnLevel).All()
			if tc.warning == "" {
				require.Empty(t, warnings)
				return
			}
			require.Len(t, warnings, 1)
			require.Equal(t, tc.warning, warnings[0].Message)
			require.Equal(t, tc.fields, warnings[0].ContextMap())
		})
	}
}

// fakeHeaders serves block timestamps by number and counts the requests.
type fakeHeaders struct {
	timestamps map[uint64]uint64
	err        error
	calls      int
}

func (h *fakeHeaders) HeaderByNumber(_ context.Context, number *big.Int) (*ethtypes.Header, error) {
	h.calls++
	if h.err != nil {
		return nil, h.err
	}
	ts, ok := h.timestamps[number.Uint64()]
	if !ok {
		return nil, fmt.Errorf("block %s not found", number)
	}
	return &ethtypes.Header{Number: new(big.Int).Set(number), Time: ts}, nil
}

// countingStorage counts the registry fork schedule writes.
type countingStorage struct {
	operatorstorage.Storage
	saves int
}

func (s *countingStorage) SaveRegistryForkSchedule(rw basedb.ReadWriter, schedule *operatorstorage.RegistryForkSchedule) error {
	s.saves++
	return s.Storage.SaveRegistryForkSchedule(rw, schedule)
}

func newTestNodeStorage(t *testing.T, network *networkconfig.Network) operatorstorage.Storage {
	t.Helper()
	logger := zaptest.NewLogger(t)
	db, err := kv.NewInMemory(logger, basedb.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	nodeStorage, err := operatorstorage.NewNodeStorage(network.Beacon, logger, db)
	require.NoError(t, err)
	return nodeStorage
}

func epochPtr(e phase0.Epoch) *phase0.Epoch { return &e }

// TestEnsureRegistryForkSchedule checks the startup check of the fork schedule the registry was synced
// under. If a block it processed could get another verdict under the configured Glamsterdam fork than
// under the one it was processed with, the registry is stale: the check right before the event sync
// fails, and the one at the node's start drops the registry data so that it is synced again from
// scratch. Otherwise the configured schedule is recorded.
func TestEnsureRegistryForkSchedule(t *testing.T) {
	const (
		epoch      = phase0.Epoch(100)
		laterEpoch = phase0.Epoch(200)
		lastBlock  = uint64(5_000)
	)
	network := func(fork *phase0.Epoch) *networkconfig.Network {
		if fork == nil {
			return sharePoPNetwork(nil, 560048)
		}
		return sharePoPNetwork(&networkconfig.GlamsterdamFork{Epoch: *fork}, 560048)
	}
	start := func(e phase0.Epoch) uint64 {
		return uint64(network(&e).EpochStartTime(e).Unix()) // #nosec G115 -- test value
	}

	type stored struct {
		epoch *phase0.Epoch
		block uint64
	}
	tests := []struct {
		name       string
		configured *phase0.Epoch
		last       uint64  // last processed block; 0 for none
		record     *stored // nil: no record, as in a database from before it
		// timestamps of blocks on the EL
		timestamps map[uint64]uint64
		elErr      error
		wantErr    []string // substrings of the error; nil for success
		wantCalls  int
		wantSaves  int
	}{
		{name: "fresh database, fork scheduled", configured: epochPtr(epoch), wantSaves: 1},
		{name: "fresh database, fork unscheduled", wantSaves: 1},
		{name: "fresh database with a record, epoch moved", configured: epochPtr(laterEpoch), record: &stored{epochPtr(epoch), 0}, wantSaves: 1},
		{
			name: "old database, fork still unscheduled", last: lastBlock,
			wantSaves: 1,
		},
		{
			name: "old database, fork scheduled, last block before it", configured: epochPtr(epoch), last: lastBlock,
			timestamps: map[uint64]uint64{lastBlock: start(epoch) - 1},
			wantCalls:  1, wantSaves: 1,
		},
		{
			name: "old database, fork scheduled, last block at its start", configured: epochPtr(epoch), last: lastBlock,
			timestamps: map[uint64]uint64{lastBlock: start(epoch)},
			wantCalls:  1,
			wantErr:    []string{"another SSV Glamsterdam fork schedule", "blocks up to 5000 were processed with the fork unscheduled", "configured with the fork at epoch 100", "start of epoch 100", "must be dropped and synced again from scratch"},
		},
		{
			name: "unchanged schedule", configured: epochPtr(epoch), last: lastBlock, record: &stored{epochPtr(epoch), lastBlock},
		},
		{
			name: "unchanged, unscheduled", last: lastBlock, record: &stored{nil, lastBlock},
		},
		{
			name: "epoch moved later, last block before both", configured: epochPtr(laterEpoch), last: lastBlock, record: &stored{epochPtr(epoch), lastBlock},
			timestamps: map[uint64]uint64{lastBlock: start(epoch) - 1},
			wantCalls:  1, wantSaves: 1,
		},
		{
			name: "epoch moved later, last block after the old one", configured: epochPtr(laterEpoch), last: lastBlock, record: &stored{epochPtr(epoch), lastBlock},
			timestamps: map[uint64]uint64{lastBlock: start(epoch)},
			wantCalls:  1,
			wantErr:    []string{"processed with the fork at epoch 100", "configured with the fork at epoch 200", "start of epoch 100"},
		},
		{
			name: "epoch moved earlier, last block after the new one", configured: epochPtr(epoch), last: lastBlock, record: &stored{epochPtr(laterEpoch), lastBlock},
			timestamps: map[uint64]uint64{lastBlock: start(epoch) + 12},
			wantCalls:  1,
			wantErr:    []string{"processed with the fork at epoch 200", "configured with the fork at epoch 100", "start of epoch 100"},
		},
		{
			name: "epoch moved, last block after both", configured: epochPtr(laterEpoch), last: lastBlock, record: &stored{epochPtr(epoch), lastBlock},
			timestamps: map[uint64]uint64{lastBlock: start(laterEpoch) + 12},
			wantCalls:  1,
			wantErr:    []string{"start of epoch 100"},
		},
		{
			name: "fork unscheduled again, last block after it", last: lastBlock, record: &stored{epochPtr(epoch), lastBlock},
			timestamps: map[uint64]uint64{lastBlock: start(epoch)},
			wantCalls:  1,
			wantErr:    []string{"processed with the fork at epoch 100", "configured with the fork unscheduled", "start of epoch 100"},
		},
		{
			name: "fork unscheduled again, last block before it", last: lastBlock, record: &stored{epochPtr(epoch), lastBlock},
			timestamps: map[uint64]uint64{lastBlock: start(epoch) - 1},
			wantCalls:  1, wantSaves: 1,
		},
		{
			// A version without the record (a rollback) processed blocks 4000 to 5000 with the fork unscheduled.
			name: "rolled back past the fork", configured: epochPtr(epoch), last: lastBlock, record: &stored{epochPtr(epoch), 4_000},
			timestamps: map[uint64]uint64{lastBlock: start(epoch) + 1},
			wantCalls:  1,
			wantErr:    []string{"blocks up to 5000 were processed with the fork unscheduled", "configured with the fork at epoch 100"},
		},
		{
			name: "rolled back before the fork", configured: epochPtr(epoch), last: lastBlock, record: &stored{epochPtr(epoch), 4_000},
			timestamps: map[uint64]uint64{lastBlock: start(epoch) - 1},
			wantCalls:  1, wantSaves: 1,
		},
		{
			// Both spans differ from the configured schedule: up to 4000 under epoch 200, then unscheduled.
			name: "epoch moved and rolled back, before both", configured: epochPtr(epoch), last: lastBlock, record: &stored{epochPtr(laterEpoch), 4_000},
			timestamps: map[uint64]uint64{4_000: start(epoch) - 100, lastBlock: start(epoch) - 1},
			wantCalls:  2, wantSaves: 1,
		},
		{
			name: "EL error", configured: epochPtr(epoch), last: lastBlock,
			elErr:     errors.New("connection refused"),
			wantCalls: 1,
			wantErr:   []string{"connection refused", "block 5000"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			net := network(tc.configured)
			nodeStorage := &countingStorage{Storage: newTestNodeStorage(t, net)}
			if tc.last != 0 {
				require.NoError(t, nodeStorage.SaveLastProcessedBlock(nil, new(big.Int).SetUint64(tc.last)))
			}
			var before *operatorstorage.RegistryForkSchedule
			if tc.record != nil {
				before = &operatorstorage.RegistryForkSchedule{GlamsterdamEpoch: tc.record.epoch, LastProcessedBlock: tc.record.block}
				require.NoError(t, nodeStorage.Storage.SaveRegistryForkSchedule(nil, before))
			}
			headers := &fakeHeaders{timestamps: tc.timestamps, err: tc.elErr}

			// Without dropStale, as right before the event sync: a stale registry fails the call.
			err := ensureRegistryForkSchedule(t.Context(), zaptest.NewLogger(t), net, nodeStorage, headers, false)
			require.Equal(t, tc.wantCalls, headers.calls, "EL requests")
			require.Equal(t, tc.wantSaves, nodeStorage.saves, "record writes")

			got, found, getErr := nodeStorage.GetRegistryForkSchedule(nil)
			require.NoError(t, getErr)
			if tc.wantErr != nil {
				for _, s := range tc.wantErr {
					require.ErrorContains(t, err, s)
				}
				if tc.elErr != nil {
					require.ErrorIs(t, err, tc.elErr)
				}
				// The record is left as it was.
				require.Equal(t, before != nil, found)
				if before != nil {
					require.Equal(t, before, got)
				}
				if tc.elErr != nil {
					// Nothing is dropped on a failed read either.
					require.ErrorIs(t, ensureRegistryForkSchedule(t.Context(), zaptest.NewLogger(t), net, nodeStorage, headers, true), tc.elErr)
					lastProcessed, lastFound, getErr := nodeStorage.GetLastProcessedBlock(nil)
					require.NoError(t, getErr)
					require.True(t, lastFound)
					require.Equal(t, tc.last, lastProcessed.Uint64())
					return
				}

				// With dropStale, as at the node's start: the registry data is dropped, the configured
				// schedule is recorded as for a fresh database, and the next start changes nothing.
				share := &ssvtypes.SSVShare{}
				share.ValidatorPubKey = spectypes.ValidatorPK{1}
				share.SharePubKey = make([]byte, 48)
				require.NoError(t, nodeStorage.Shares().Save(nil, share))
				calls, saves := headers.calls, nodeStorage.saves
				require.NoError(t, ensureRegistryForkSchedule(t.Context(), zaptest.NewLogger(t), net, nodeStorage, headers, true))
				require.Greater(t, headers.calls, calls, "the stale span is found again from the EL")
				require.Equal(t, saves+1, nodeStorage.saves)
				_, lastFound, getErr := nodeStorage.GetLastProcessedBlock(nil)
				require.NoError(t, getErr)
				require.False(t, lastFound, "last processed block is dropped")
				require.Empty(t, nodeStorage.Shares().List(nil), "shares are dropped")
				pending, getErr := nodeStorage.RegistryDropPending()
				require.NoError(t, getErr)
				require.False(t, pending)
				got, found, getErr = nodeStorage.GetRegistryForkSchedule(nil)
				require.NoError(t, getErr)
				require.True(t, found)
				require.Equal(t, operatorstorage.NewRegistryForkSchedule(net, 0), got)
				for _, dropStale := range []bool{true, false} {
					calls, saves = headers.calls, nodeStorage.saves
					require.NoError(t, ensureRegistryForkSchedule(t.Context(), zaptest.NewLogger(t), net, nodeStorage, headers, dropStale))
					require.Equal(t, calls, headers.calls)
					require.Equal(t, saves, nodeStorage.saves)
				}
				return
			}
			require.NoError(t, err)
			require.True(t, found)
			require.Equal(t, operatorstorage.NewRegistryForkSchedule(net, tc.last), got)

			// A second start with the same configuration changes nothing and asks the EL nothing.
			calls, saves := headers.calls, nodeStorage.saves
			require.NoError(t, ensureRegistryForkSchedule(t.Context(), zaptest.NewLogger(t), net, nodeStorage, headers, true))
			require.Equal(t, calls, headers.calls)
			require.Equal(t, saves, nodeStorage.saves)
		})
	}
}

// A registry drop that stopped half way leaves a mark. The next start drops again before it looks at
// anything else, whatever the schedule: what is left of the registry can't be resumed.
func TestEnsureRegistryForkSchedule_UnfinishedDrop(t *testing.T) {
	const lastBlock = uint64(5_000)
	net := sharePoPNetwork(&networkconfig.GlamsterdamFork{Epoch: 100}, 560048)

	// A registry whose drop stopped right after its first write, as on a node that was killed there.
	db, err := kv.NewInMemory(zaptest.NewLogger(t), basedb.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	nodeStorage, err := operatorstorage.NewNodeStorage(net.Beacon, zaptest.NewLogger(t), db)
	require.NoError(t, err)
	share := &ssvtypes.SSVShare{}
	share.ValidatorPubKey = spectypes.ValidatorPK{1}
	share.SharePubKey = make([]byte, 48)
	require.NoError(t, nodeStorage.Shares().Save(nil, share))
	require.NoError(t, nodeStorage.SaveLastProcessedBlock(nil, new(big.Int).SetUint64(lastBlock)))
	require.NoError(t, nodeStorage.SaveRegistryForkSchedule(nil, operatorstorage.NewRegistryForkSchedule(net, lastBlock)))
	// The mark DropRegistryData sets before its first drop.
	require.NoError(t, db.Set(operatorstorage.OperatorStoragePrefix, []byte("registry-drop-pending"), []byte{1}))

	pending, err := nodeStorage.RegistryDropPending()
	require.NoError(t, err)
	require.True(t, pending)

	headers := &fakeHeaders{}
	require.ErrorContains(t,
		ensureRegistryForkSchedule(t.Context(), zaptest.NewLogger(t), net, nodeStorage, headers, false),
		"didn't finish")
	require.Len(t, nodeStorage.Shares().List(nil), 1, "nothing is dropped without dropStale")

	require.NoError(t, ensureRegistryForkSchedule(t.Context(), zaptest.NewLogger(t), net, nodeStorage, headers, true))
	require.Zero(t, headers.calls, "the schedule is unchanged: no EL request")
	require.Empty(t, nodeStorage.Shares().List(nil))
	_, found, err := nodeStorage.GetLastProcessedBlock(nil)
	require.NoError(t, err)
	require.False(t, found)
	pending, err = nodeStorage.RegistryDropPending()
	require.NoError(t, err)
	require.False(t, pending)
	got, found, err := nodeStorage.GetRegistryForkSchedule(nil)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, operatorstorage.NewRegistryForkSchedule(net, 0), got)
}

// syncContractEvents runs the fork schedule check before it syncs anything: a node whose registry
// was synced past the fork by a version without the rule doesn't resume.
func TestSyncContractEventsChecksRegistryForkSchedule(t *testing.T) {
	const lastBlock = uint64(5_000)
	net := sharePoPNetwork(&networkconfig.GlamsterdamFork{Epoch: 100}, 560048)
	nodeStorage := newTestNodeStorage(t, net)
	require.NoError(t, nodeStorage.SaveLastProcessedBlock(nil, new(big.Int).SetUint64(lastBlock)))

	ctrl := gomock.NewController(t)
	// Without other expectations, any other EL call fails the test: nothing is synced.
	provider := executionclient.NewMockProvider(ctrl)
	provider.EXPECT().HeaderByNumber(gomock.Any(), new(big.Int).SetUint64(lastBlock)).Return(&ethtypes.Header{
		Number: new(big.Int).SetUint64(lastBlock),
		Time:   uint64(net.EpochStartTime(100).Unix()), // #nosec G115 -- test value
	}, nil).Times(1)

	_, _, err := syncContractEvents(t.Context(), zaptest.NewLogger(t), &config{}, provider, nil, net, nodeStorage, nil, nil, nil)
	require.ErrorContains(t, err, "another SSV Glamsterdam fork schedule")
	_, found, err := nodeStorage.GetRegistryForkSchedule(nil)
	require.NoError(t, err)
	require.False(t, found)
}
