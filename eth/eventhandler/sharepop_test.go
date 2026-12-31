package eventhandler

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"math/bits"
	"math/rand/v2"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/eth/contract"
	"github.com/ssvlabs/ssv/eth/executionclient"
	"github.com/ssvlabs/ssv/eth/localevents"
	"github.com/ssvlabs/ssv/eth/sharepop"
	"github.com/ssvlabs/ssv/eth/sharepop/sharepoptest"
	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability/log/fields"
	operatorstorage "github.com/ssvlabs/ssv/operator/storage"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	registrystorage "github.com/ssvlabs/ssv/registry/storage"
	"github.com/ssvlabs/ssv/ssvsigner/ekm"
	kv "github.com/ssvlabs/ssv/storage/badger"
	"github.com/ssvlabs/ssv/storage/basedb"
)

const (
	popTestChainID   = 1337
	popTestForkEpoch = phase0.Epoch(20)
)

func popTestNetwork() *networkconfig.Network {
	beaconConfig := *networkconfig.TestNetwork.Beacon
	ssvConfig := *networkconfig.TestNetwork.SSV
	ssvConfig.ChainID = popTestChainID
	ssvConfig.RegistryContractAddr = ethcommon.HexToAddress("0xBFfF570853d97636b78ebf262af953308924D3D8")
	ssvConfig.Forks.Glamsterdam = &networkconfig.GlamsterdamFork{Epoch: popTestForkEpoch}
	return &networkconfig.Network{Beacon: &beaconConfig, SSV: &ssvConfig}
}

// popRegistration is the registration that the proofs of owner's event at nonce sign.
func popRegistration(net *networkconfig.Network, event *contract.ContractValidatorAdded, nonce uint16) sharepop.Registration {
	return sharepop.Registration{
		ChainID:         net.ChainID,
		Contract:        net.RegistryContractAddr,
		Owner:           event.Owner,
		Nonce:           nonce,
		ValidatorPubKey: event.PublicKey,
	}
}

// withPoP returns event's shares in the PoP layout, each share key signing reg.
func withPoP(t *testing.T, vd *testValidatorData, event *contract.ContractValidatorAdded, reg sharepop.Registration) []byte {
	t.Helper()
	sd, err := sharepop.Parse(event.Shares, len(event.OperatorIds))
	require.NoError(t, err)
	require.Equal(t, sharepop.LayoutLegacy, sd.Layout)
	sd.Layout = sharepop.LayoutPoP
	for i, operatorID := range event.OperatorIds {
		sd.Proofs = append(sd.Proofs, sharepoptest.Sign(vd.operatorsShares[i].sec, reg, operatorID, sd.EncryptedKeys[i]))
	}
	return sharepoptest.Bytes(sd)
}

// popEvent returns owner's registration of vd at nonce, in the PoP layout with valid proofs.
func popEvent(t *testing.T, net *networkconfig.Network, vd *testValidatorData, ops []*testOperator, owner ethcommon.Address, nonce uint16) *contract.ContractValidatorAdded {
	t.Helper()
	event := validatorAddedEvent(t, vd, ops, owner, int(nonce))
	event.Shares = withPoP(t, vd, event, popRegistration(net, event, nonce))
	return event
}

// inBlockAt places event in a block whose timestamp is the start of epoch, plus offset seconds.
func inBlockAt(net *networkconfig.Network, event *contract.ContractValidatorAdded, epoch phase0.Epoch, offset int64) {
	event.Raw = ethtypes.Log{
		BlockNumber:    1000 + uint64(epoch),
		BlockHash:      ethcommon.BytesToHash([]byte{0xb1, byte(epoch), byte(offset)}),
		BlockTimestamp: uint64(net.EpochStartTime(epoch).Unix() + offset), // #nosec G115 -- test values
	}
}

// requireAccepted checks that event was accepted: no error, share saved.
func requireAccepted(t *testing.T, eh *EventHandler, txn basedb.Txn, event *contract.ContractValidatorAdded, err error) {
	t.Helper()
	require.NoError(t, err)
	_, saved := eh.nodeStorage.Shares().Get(txn, event.PublicKey)
	require.True(t, saved, "share must be saved")
}

// requireRejected checks that event was skipped as malformed with every one of wantErrs, that no share was
// saved, that the key manager holds wantAccounts accounts (none imported by this event), and that the
// owner's next nonce is wantNextNonce (bumped whatever the verdict).
func requireRejected(
	t *testing.T,
	eh *EventHandler,
	txn basedb.Txn,
	event *contract.ContractValidatorAdded,
	err error,
	wantAccounts int,
	wantNextNonce registrystorage.Nonce,
	wantErrs ...error,
) {
	t.Helper()
	var malformed *MalformedEventError
	require.ErrorAs(t, err, &malformed)
	for _, want := range wantErrs {
		require.ErrorIs(t, err, want)
	}

	_, saved := eh.nodeStorage.Shares().Get(txn, event.PublicKey)
	require.False(t, saved, "share must not be saved")

	accounts, accErr := eh.keyManager.(*ekm.LocalKeyManager).ListAccounts()
	require.NoError(t, accErr)
	require.Len(t, accounts, wantAccounts, "no share key may be imported")

	nonce, nonceErr := eh.nodeStorage.GetNextNonce(txn, event.Owner)
	require.NoError(t, nonceErr)
	require.Equal(t, wantNextNonce, nonce, "the nonce is bumped whatever the verdict")
}

func requireAccounts(t *testing.T, eh *EventHandler, want int) {
	t.Helper()
	accounts, err := eh.keyManager.(*ekm.LocalKeyManager).ListAccounts()
	require.NoError(t, err)
	require.Len(t, accounts, want)
}

// setupPoPCommittee is setupValidatorAddedTestWithNetwork for a committee of n operators.
func setupPoPCommittee(t *testing.T, ctx context.Context, net *networkconfig.Network, n uint64) (*EventHandler, []*testOperator) {
	t.Helper()
	ops, err := createOperators(n, 0)
	require.NoError(t, err)

	eh, _, err := setupEventHandler(t, ctx, zaptest.NewLogger(t), net, ops[0], true)
	require.NoError(t, err)
	for _, op := range ops {
		pubKey, err := op.privateKey.Public().Base64()
		require.NoError(t, err)
		_, err = eh.nodeStorage.SaveOperatorData(nil, &registrystorage.OperatorData{ID: op.id, PublicKey: pubKey, OwnerAddress: testAddr})
		require.NoError(t, err)
	}
	return eh, ops
}

// setBlockTimeRetry sets the first delay and the total duration of block timestamp retries for the
// test (the delay doubles up to maxDelay = 2*delay).
func setBlockTimeRetry(t *testing.T, delay, total time.Duration) {
	prevDelay, prevMax, prevFor := blockTimeRetryDelay, blockTimeRetryMaxDelay, blockTimeRetryFor
	blockTimeRetryDelay, blockTimeRetryMaxDelay, blockTimeRetryFor = delay, 2*delay, total
	t.Cleanup(func() {
		blockTimeRetryDelay, blockTimeRetryMaxDelay, blockTimeRetryFor = prevDelay, prevMax, prevFor
	})
}

func TestHandleValidatorAddedGlamsterdamForkRule(t *testing.T) {
	type outcome int
	const (
		accepted outcome = iota
		wrongLength
		popRequired
	)

	tests := []struct {
		name   string
		epoch  phase0.Epoch
		offset int64
		pop    bool
		want   outcome
	}{
		{"legacy one epoch before the fork", popTestForkEpoch - 1, 0, false, accepted},
		{"pop one epoch before the fork", popTestForkEpoch - 1, 0, true, wrongLength},
		{"legacy one second before the fork", popTestForkEpoch, -1, false, accepted},
		{"pop one second before the fork", popTestForkEpoch, -1, true, wrongLength},
		{"legacy at the fork", popTestForkEpoch, 0, false, popRequired},
		{"pop at the fork", popTestForkEpoch, 0, true, accepted},
		{"legacy well after the fork", popTestForkEpoch + 1000, 0, false, popRequired},
		{"pop well after the fork", popTestForkEpoch + 1000, 0, true, accepted},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			net := popTestNetwork()
			eh, ops, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)

			vd, err := createNewValidator(ops)
			require.NoError(t, err)
			event := validatorAddedEvent(t, vd, ops, testAddr, 0)
			if tc.pop {
				event.Shares = withPoP(t, vd, event, popRegistration(net, event, 0))
			}
			inBlockAt(net, event, tc.epoch, tc.offset)

			txn := eh.nodeStorage.Begin()
			defer txn.Discard()

			ownShare, err := handleValidatorAddedInBlock(ctx, eh, txn, event)
			switch tc.want {
			case accepted:
				requireAccepted(t, eh, txn, event, err)
				require.NotNil(t, ownShare)
				requireAccounts(t, eh, 1)
				nonce, err := eh.nodeStorage.GetNextNonce(txn, testAddr)
				require.NoError(t, err)
				require.EqualValues(t, 1, nonce)
			case wrongLength:
				requireRejected(t, eh, txn, event, err, 0, 1, ErrIncorrectSharesLength)
			case popRequired:
				requireRejected(t, eh, txn, event, err, 0, 1, ErrSharePoPRequired)
			}
		})
	}
}

// TestResyncUnderEarlierForkForgetsRefusedShareKey syncs two legacy registrations before the fork, then drops
// the registry and syncs them again with the fork moved between their blocks, as on a node whose fork epoch
// was corrected. The second one is now refused, so the node must not keep its share key.
func TestResyncUnderEarlierForkForgetsRefusedShareKey(t *testing.T) {
	const earlierFork = popTestForkEpoch - 10
	ctx := t.Context()
	logger := zaptest.NewLogger(t)
	db, err := kv.NewInMemory(logger, basedb.Options{Ctx: ctx})
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	ops, err := createOperators(4, 0)
	require.NoError(t, err)

	var events [2]*contract.ContractValidatorAdded
	var sharePubKeys [2]phase0.BLSPubKey
	for i, epoch := range []phase0.Epoch{earlierFork - 1, earlierFork} {
		vd, err := createNewValidator(ops)
		require.NoError(t, err)
		events[i] = validatorAddedEvent(t, vd, ops, testAddr, i)
		inBlockAt(popTestNetwork(), events[i], epoch, 0)
		sharePubKeys[i] = phase0.BLSPubKey(vd.operatorsShares[0].pub.Serialize())
	}

	// syncEvents handles both events with a new event handler on db and the given fork epoch, as a sync from
	// the contract's first block does. It returns the second event's error.
	syncEvents := func(fork phase0.Epoch) (*EventHandler, error) {
		net := popTestNetwork()
		net.SSV.Forks.Glamsterdam.Epoch = fork
		eh, _, err := setupEventHandlerWithDB(t, ctx, logger, net, ops[0], true, db)
		require.NoError(t, err)
		txn := eh.nodeStorage.Begin()
		defer txn.Discard()
		for _, op := range ops {
			pubKey, err := op.privateKey.Public().Base64()
			require.NoError(t, err)
			_, err = eh.nodeStorage.SaveOperatorData(txn, &registrystorage.OperatorData{ID: op.id, PublicKey: pubKey, OwnerAddress: testAddr})
			require.NoError(t, err)
		}
		_, err = handleValidatorAddedInBlock(ctx, eh, txn, events[0])
		requireAccepted(t, eh, txn, events[0], err)
		_, err = handleValidatorAddedInBlock(ctx, eh, txn, events[1])
		require.NoError(t, txn.Commit())
		return eh, err
	}

	eh, err := syncEvents(popTestForkEpoch)
	requireAccepted(t, eh, nil, events[1], err)
	requireAccounts(t, eh, 2)
	signed := seedSlashingProtection(t, eh, eh.keyManager.(*ekm.LocalKeyManager), sharePubKeys[1])

	require.NoError(t, eh.nodeStorage.DropRegistryData())

	eh, err = syncEvents(earlierFork)
	requireRejected(t, eh, nil, events[1], err, 1, 2, ErrSharePoPRequired)
	accounts, err := eh.keyManager.(*ekm.LocalKeyManager).ListAccounts()
	require.NoError(t, err)
	require.Equal(t, sharePubKeys[0][:], accounts[0].ValidatorPublicKey(), "only the accepted registration's key is left")
	requireSlashingProtection(t, eh.keyManager.(*ekm.LocalKeyManager), sharePubKeys[1], signed)
}

// handleValidatorAddedInBlock handles event as processBlockEvents does: it places event's block
// relative to the share PoP fork first, then runs the handler with that verdict.
func handleValidatorAddedInBlock(ctx context.Context, eh *EventHandler, txn basedb.Txn, event *contract.ContractValidatorAdded) (*ssvtypes.SSVShare, error) {
	popActive, err := eh.sharePoPActive(ctx, event.Raw)
	if err != nil {
		return nil, err
	}
	return eh.handleValidatorAdded(ctx, txn, event, popActive)
}

// failingBlockTimeSource fails the test if it is called.
type failingBlockTimeSource struct{ t *testing.T }

func (f failingBlockTimeSource) BlockTimestamp(context.Context, uint64, ethcommon.Hash) (uint64, error) {
	f.t.Error("the block time source must not be called")
	return 0, errors.New("must not be called")
}

func (f failingBlockTimeSource) HeaderByNumber(context.Context, *big.Int) (*ethtypes.Header, error) {
	f.t.Error("the block time source must not be called")
	return nil, errors.New("must not be called")
}

// TestHandleValidatorAddedSharePoPUnscheduled checks that a network without the fork keeps today's
// rule whatever the block time: legacy accepted, the PoP layout a wrong length, and no block timestamp
// is ever fetched.
func TestHandleValidatorAddedSharePoPUnscheduled(t *testing.T) {
	ctx := context.Background()
	scheduled := popTestNetwork()

	blocks := []struct {
		name string
		raw  ethtypes.Log
	}{
		{"no timestamp", ethtypes.Log{BlockNumber: 5, BlockHash: ethcommon.Hash{1}}},
		{"genesis", ethtypes.Log{BlockNumber: 5, BlockHash: ethcommon.Hash{2}, BlockTimestamp: uint64(scheduled.GenesisTime.Unix())}},                                                 // #nosec G115 -- test value
		{"far after the would-be fork", ethtypes.Log{BlockNumber: 5, BlockHash: ethcommon.Hash{3}, BlockTimestamp: uint64(scheduled.EpochStartTime(popTestForkEpoch + 1000).Unix())}}, // #nosec G115 -- test value
	}

	for _, block := range blocks {
		for _, pop := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/pop=%v", block.name, pop), func(t *testing.T) {
				net := popTestNetwork()
				net.SSV.Forks.Glamsterdam = nil
				eh, ops, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)
				eh.blockTimeSource = failingBlockTimeSource{t}

				vd, err := createNewValidator(ops)
				require.NoError(t, err)
				event := validatorAddedEvent(t, vd, ops, testAddr, 0)
				if pop {
					event.Shares = withPoP(t, vd, event, popRegistration(scheduled, event, 0))
				}
				event.Raw = block.raw

				txn := eh.nodeStorage.Begin()
				defer txn.Discard()
				_, err = handleValidatorAddedInBlock(ctx, eh, txn, event)
				if pop {
					requireRejected(t, eh, txn, event, err, 0, 1, ErrIncorrectSharesLength)
				} else {
					requireAccepted(t, eh, txn, event, err)
				}
			})
		}
	}
}

// TestHandleValidatorAddedSharePoPLocalEvent checks that a local event, which has no block, is handled
// as before the fork, without fetching a block timestamp.
func TestHandleValidatorAddedSharePoPLocalEvent(t *testing.T) {
	ctx := context.Background()
	net := popTestNetwork()

	for _, pop := range []bool{false, true} {
		t.Run(fmt.Sprintf("pop=%v", pop), func(t *testing.T) {
			eh, ops, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)
			eh.blockTimeSource = failingBlockTimeSource{t}

			vd, err := createNewValidator(ops)
			require.NoError(t, err)
			event := validatorAddedEvent(t, vd, ops, testAddr, 0)
			if pop {
				event.Shares = withPoP(t, vd, event, popRegistration(net, event, 0))
			}
			require.Equal(t, ethcommon.Hash{}, event.Raw.BlockHash)

			txn := eh.nodeStorage.Begin()
			defer txn.Discard()
			err = eh.processLocalEvent(ctx, txn, localevents.Event{Name: ValidatorAdded, Data: *event})
			if pop {
				requireRejected(t, eh, txn, event, err, 0, 1, ErrIncorrectSharesLength)
			} else {
				requireAccepted(t, eh, txn, event, err)
			}
		})
	}
}

func TestHandleValidatorAddedSharePoPInvalidProofs(t *testing.T) {
	net := popTestNetwork()

	tests := []struct {
		name    string
		mutate  func(t *testing.T, vd *testValidatorData, event *contract.ContractValidatorAdded) []byte
		wantErr error
	}{
		{
			name: "proof for another nonce",
			mutate: func(t *testing.T, vd *testValidatorData, event *contract.ContractValidatorAdded) []byte {
				return withPoP(t, vd, event, popRegistration(net, event, 1))
			},
			wantErr: sharepop.ErrProof,
		},
		{
			name: "proof for another chain",
			mutate: func(t *testing.T, vd *testValidatorData, event *contract.ContractValidatorAdded) []byte {
				reg := popRegistration(net, event, 0)
				reg.ChainID++
				return withPoP(t, vd, event, reg)
			},
			wantErr: sharepop.ErrProof,
		},
		{
			name: "proof for another contract",
			mutate: func(t *testing.T, vd *testValidatorData, event *contract.ContractValidatorAdded) []byte {
				reg := popRegistration(net, event, 0)
				reg.Contract = ethcommon.Address{1}
				return withPoP(t, vd, event, reg)
			},
			wantErr: sharepop.ErrProof,
		},
		{
			name: "proof for another owner",
			mutate: func(t *testing.T, vd *testValidatorData, event *contract.ContractValidatorAdded) []byte {
				reg := popRegistration(net, event, 0)
				reg.Owner = ethcommon.Address{2}
				return withPoP(t, vd, event, reg)
			},
			wantErr: sharepop.ErrProof,
		},
		{
			name: "proofs swapped between shares",
			mutate: func(t *testing.T, vd *testValidatorData, event *contract.ContractValidatorAdded) []byte {
				sd, err := sharepop.Parse(withPoP(t, vd, event, popRegistration(net, event, 0)), len(event.OperatorIds))
				require.NoError(t, err)
				sd.Proofs[0], sd.Proofs[1] = sd.Proofs[1], sd.Proofs[0]
				return sharepoptest.Bytes(sd)
			},
			wantErr: sharepop.ErrProof,
		},
		{
			name: "ciphertext swapped after signing",
			mutate: func(t *testing.T, vd *testValidatorData, event *contract.ContractValidatorAdded) []byte {
				sd, err := sharepop.Parse(withPoP(t, vd, event, popRegistration(net, event, 0)), len(event.OperatorIds))
				require.NoError(t, err)
				enc := sd.EncryptedKeys[2]
				enc[len(enc)-1] ^= 1
				return sharepoptest.Bytes(sd)
			},
			wantErr: sharepop.ErrProof,
		},
		{
			name: "identity proof",
			mutate: func(t *testing.T, vd *testValidatorData, event *contract.ContractValidatorAdded) []byte {
				sd, err := sharepop.Parse(withPoP(t, vd, event, popRegistration(net, event, 0)), len(event.OperatorIds))
				require.NoError(t, err)
				identity := make([]byte, sharepop.SignatureLength)
				identity[0] = 0xc0
				sd.Proofs[3] = identity
				return sharepoptest.Bytes(sd)
			},
			wantErr: sharepop.ErrEncoding,
		},
		{
			name: "garbage proof",
			mutate: func(t *testing.T, vd *testValidatorData, event *contract.ContractValidatorAdded) []byte {
				sd, err := sharepop.Parse(withPoP(t, vd, event, popRegistration(net, event, 0)), len(event.OperatorIds))
				require.NoError(t, err)
				for i := range sd.Proofs[1] {
					sd.Proofs[1][i] = 0xff
				}
				return sharepoptest.Bytes(sd)
			},
			wantErr: sharepop.ErrEncoding,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			eh, ops, _ := setupValidatorAddedTestWithNetwork(t, ctx, popTestNetwork())

			vd, err := createNewValidator(ops)
			require.NoError(t, err)
			event := validatorAddedEvent(t, vd, ops, testAddr, 0)
			event.Shares = tc.mutate(t, vd, event)
			inBlockAt(net, event, popTestForkEpoch, 0)

			txn := eh.nodeStorage.Begin()
			defer txn.Discard()

			_, err = handleValidatorAddedInBlock(ctx, eh, txn, event)
			requireRejected(t, eh, txn, event, err, 0, 1, ErrSharePoPVerification, tc.wantErr)
		})
	}
}

// TestHandleValidatorAddedSharePoPBadRegistrationSignature checks that valid proofs don't excuse a bad
// owner:nonce signature σ: the event is malformed with today's signature error.
func TestHandleValidatorAddedSharePoPBadRegistrationSignature(t *testing.T) {
	ctx := context.Background()
	net := popTestNetwork()
	eh, ops, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)

	vd, err := createNewValidator(ops)
	require.NoError(t, err)
	event := validatorAddedEvent(t, vd, ops, testAddr, 1) // σ for nonce 1, the owner's next nonce is 0
	event.Shares = withPoP(t, vd, event, popRegistration(net, event, 0))
	inBlockAt(net, event, popTestForkEpoch, 0)

	// The proofs alone are valid for the expected registration.
	sd, err := sharepop.Parse(event.Shares, len(ops))
	require.NoError(t, err)
	require.NoError(t, sharepop.VerifyProofs(popRegistration(net, event, 0), event.OperatorIds, sd))

	txn := eh.nodeStorage.Begin()
	defer txn.Discard()
	_, err = handleValidatorAddedInBlock(ctx, eh, txn, event)
	requireRejected(t, eh, txn, event, err, 0, 1, ErrSignatureVerification)
	require.False(t, errors.Is(err, ErrSharePoPVerification))
}

// TestHandleValidatorAddedSharePoPInconsistentShares checks an event whose every proof is valid for its
// share key, but whose share keys don't reconstruct the validator key: the share public key validation
// rejects it, before the proofs are checked.
func TestHandleValidatorAddedSharePoPInconsistentShares(t *testing.T) {
	ctx := context.Background()
	net := popTestNetwork()
	eh, ops, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)

	splitValidator, err := createNewValidator(ops)
	require.NoError(t, err)
	const nonce = 0
	event := validatorAddedEvent(t, splitValidator, ops, testAddr, nonce)
	declareAnotherKey(event, nonce)
	event.Shares = withPoP(t, splitValidator, event, popRegistration(net, event, nonce))
	inBlockAt(net, event, popTestForkEpoch, 0)

	sd, err := sharepop.Parse(event.Shares, len(ops))
	require.NoError(t, err)
	require.NoError(t, sharepop.VerifyProofs(popRegistration(net, event, nonce), event.OperatorIds, sd), "every proof is valid")

	txn := eh.nodeStorage.Begin()
	defer txn.Discard()
	_, err = handleValidatorAddedInBlock(ctx, eh, txn, event)
	requireRejected(t, eh, txn, event, err, 0, 1, ssvtypes.ErrInvalidSharePublicKeys)
	require.False(t, errors.Is(err, ErrSharePoPVerification))
}

// TestHandleValidatorAddedLogsOwnValidator checks that each line the handler logs about a registration,
// accepted or rejected, has one own_validator field: whether this operator is in the event's committee.
func TestHandleValidatorAddedLogsOwnValidator(t *testing.T) {
	const nonce = 0
	net := popTestNetwork()

	tests := []struct {
		name string
		// prepare edits the event, which starts as a valid registration in the legacy layout.
		prepare  func(t *testing.T, vd *testValidatorData, event *contract.ContractValidatorAdded)
		accepted bool
		wantMsgs []string
	}{
		{
			name: "duplicated operator",
			prepare: func(_ *testing.T, _ *testValidatorData, event *contract.ContractValidatorAdded) {
				event.OperatorIds[len(event.OperatorIds)-1] = event.OperatorIds[len(event.OperatorIds)-2]
			},
			wantMsgs: []string{"malformed event: invalid operators"},
		},
		{
			name: "unknown operator",
			prepare: func(_ *testing.T, _ *testValidatorData, event *contract.ContractValidatorAdded) {
				event.OperatorIds[len(event.OperatorIds)-1] = 99
			},
			wantMsgs: []string{"malformed event: not all operators exist"},
		},
		{
			name:     "no proofs",
			prepare:  func(*testing.T, *testValidatorData, *contract.ContractValidatorAdded) {},
			wantMsgs: []string{"malformed event: share proof of possession is required"},
		},
		{
			name: "share keys of another validator key",
			prepare: func(t *testing.T, vd *testValidatorData, event *contract.ContractValidatorAdded) {
				declareAnotherKey(event, nonce)
				event.Shares = withPoP(t, vd, event, popRegistration(net, event, nonce))
			},
			wantMsgs: []string{"malformed event: invalid share public keys"},
		},
		{
			name: "proofs for another nonce",
			prepare: func(t *testing.T, vd *testValidatorData, event *contract.ContractValidatorAdded) {
				event.Shares = withPoP(t, vd, event, popRegistration(net, event, nonce+1))
			},
			wantMsgs: []string{"malformed event: share proof of possession failed"},
		},
		{
			name: "accepted",
			prepare: func(t *testing.T, vd *testValidatorData, event *contract.ContractValidatorAdded) {
				event.Shares = withPoP(t, vd, event, popRegistration(net, event, nonce))
			},
			accepted: true,
			wantMsgs: []string{"share proof of possession verified", "processed event"},
		},
	}

	for _, tc := range tests {
		for _, own := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/own=%v", tc.name, own), func(t *testing.T) {
				ctx := context.Background()
				// The handler runs as ops[0]: in the committee ops[:4], not in ops[1:].
				eh, ops := setupPoPCommittee(t, ctx, net, 5)
				committee := ops[1:]
				if own {
					committee = ops[:4]
				}
				logCore, logs := observer.New(zap.DebugLevel)
				eh.logger = zap.New(logCore)

				vd, err := createNewValidator(committee)
				require.NoError(t, err)
				event := validatorAddedEvent(t, vd, committee, testAddr, nonce)
				tc.prepare(t, vd, event)
				inBlockAt(net, event, popTestForkEpoch, 0)

				txn := eh.nodeStorage.Begin()
				defer txn.Discard()
				ownShare, err := handleValidatorAddedInBlock(ctx, eh, txn, event)
				if tc.accepted {
					requireAccepted(t, eh, txn, event, err)
					require.Equal(t, own, ownShare != nil)
				} else {
					requireRejected(t, eh, txn, event, err, 0, 1)
				}

				handlerLogs := logs.FilterField(fields.EventName(ValidatorAdded))
				for _, msg := range tc.wantMsgs {
					require.Equal(t, 1, handlerLogs.FilterMessage(msg).Len(), "%q must be logged once", msg)
				}
				for _, entry := range handlerLogs.All() {
					ownFields := 0
					for _, f := range entry.Context {
						if f.Key == "own_validator" {
							ownFields++
						}
					}
					require.Equal(t, 1, ownFields, "%q must have one own_validator field", entry.Message)
					require.Equal(t, own, entry.ContextMap()["own_validator"], entry.Message)
				}
			})
		}
	}
}

// TestHandleValidatorAddedSharePoPCommitteeSizes runs the fork rule through the handler for every
// committee size above 4.
func TestHandleValidatorAddedSharePoPCommitteeSizes(t *testing.T) {
	for _, n := range []uint64{7, 10, 13} {
		t.Run(strconv.FormatUint(n, 10), func(t *testing.T) {
			ctx := context.Background()
			net := popTestNetwork()
			eh, ops := setupPoPCommittee(t, ctx, net, n)

			txn := eh.nodeStorage.Begin()
			defer txn.Discard()

			// PoP after the fork: accepted.
			vd, err := createNewValidator(ops)
			require.NoError(t, err)
			event := popEvent(t, net, vd, ops, testAddr, 0)
			require.Len(t, event.Shares, sharepop.PoPLength(int(n)))
			inBlockAt(net, event, popTestForkEpoch, 0)
			ownShare, err := handleValidatorAddedInBlock(ctx, eh, txn, event)
			requireAccepted(t, eh, txn, event, err)
			require.NotNil(t, ownShare)
			requireAccounts(t, eh, 1)

			// Legacy after the fork: rejected.
			legacy, err := createNewValidator(ops)
			require.NoError(t, err)
			legacyEvent := validatorAddedEvent(t, legacy, ops, testAddr, 1)
			require.Len(t, legacyEvent.Shares, sharepop.LegacyLength(int(n)))
			inBlockAt(net, legacyEvent, popTestForkEpoch, 1)
			_, err = handleValidatorAddedInBlock(ctx, eh, txn, legacyEvent)
			requireRejected(t, eh, txn, legacyEvent, err, 1, 2, ErrSharePoPRequired)
		})
	}
}

// TestHandleValidatorAddedSharePoPSameBlock processes several registrations of one owner in one block
// and one transaction, as HandleBlockEventsStream does.
func TestHandleValidatorAddedSharePoPSameBlock(t *testing.T) {
	ctx := context.Background()
	net := popTestNetwork()

	t.Run("two valid registrations", func(t *testing.T) {
		eh, ops, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)
		txn := eh.nodeStorage.Begin()
		defer txn.Discard()

		for nonce := uint16(0); nonce < 2; nonce++ {
			vd, err := createNewValidator(ops)
			require.NoError(t, err)
			event := popEvent(t, net, vd, ops, testAddr, nonce)
			inBlockAt(net, event, popTestForkEpoch, 0)
			_, err = handleValidatorAddedInBlock(ctx, eh, txn, event)
			requireAccepted(t, eh, txn, event, err)
		}
		requireAccounts(t, eh, 2)
		next, err := eh.nodeStorage.GetNextNonce(txn, testAddr)
		require.NoError(t, err)
		require.EqualValues(t, 2, next)
	})

	t.Run("a rejected registration still uses its nonce", func(t *testing.T) {
		eh, ops, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)
		txn := eh.nodeStorage.Begin()
		defer txn.Discard()

		bad, err := createNewValidator(ops)
		require.NoError(t, err)
		badEvent := validatorAddedEvent(t, bad, ops, testAddr, 0)
		badEvent.Shares = withPoP(t, bad, badEvent, popRegistration(net, badEvent, 1)) // proofs for the wrong nonce
		inBlockAt(net, badEvent, popTestForkEpoch, 0)
		_, err = handleValidatorAddedInBlock(ctx, eh, txn, badEvent)
		requireRejected(t, eh, txn, badEvent, err, 0, 1, ErrSharePoPVerification)

		good, err := createNewValidator(ops)
		require.NoError(t, err)
		goodEvent := popEvent(t, net, good, ops, testAddr, 1)
		inBlockAt(net, goodEvent, popTestForkEpoch, 0)
		_, err = handleValidatorAddedInBlock(ctx, eh, txn, goodEvent)
		requireAccepted(t, eh, txn, goodEvent, err)
		requireAccounts(t, eh, 1)

		next, err := eh.nodeStorage.GetNextNonce(txn, testAddr)
		require.NoError(t, err)
		require.EqualValues(t, 2, next)
	})
}

// TestHandleValidatorAddedSharePoPNonceWrap checks that the PoP nonce follows the stored nonce, a uint16,
// across its wrap from 65535 to 0.
func TestHandleValidatorAddedSharePoPNonceWrap(t *testing.T) {
	ctx := context.Background()
	net := popTestNetwork()
	eh, ops, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)

	// The first bump stores 0, every later one adds 1: 65535 bumps store 65534, so the next nonce is
	// 65535. Batched in transactions to stay fast.
	const bumps = 65535
	const batch = 4096
	for done := 0; done < bumps; {
		txn := eh.nodeStorage.Begin()
		for i := 0; i < batch && done < bumps; i++ {
			require.NoError(t, eh.nodeStorage.BumpNonce(txn, testAddr))
			done++
		}
		require.NoError(t, txn.Commit())
	}
	next, err := eh.nodeStorage.GetNextNonce(nil, testAddr)
	require.NoError(t, err)
	require.EqualValues(t, 65535, next)

	txn := eh.nodeStorage.Begin()
	defer txn.Discard()

	for _, nonce := range []uint16{65535, 0} {
		vd, err := createNewValidator(ops)
		require.NoError(t, err)
		event := popEvent(t, net, vd, ops, testAddr, nonce)
		inBlockAt(net, event, popTestForkEpoch, 0)
		_, err = handleValidatorAddedInBlock(ctx, eh, txn, event)
		requireAccepted(t, eh, txn, event, err)
	}
	next, err = eh.nodeStorage.GetNextNonce(txn, testAddr)
	require.NoError(t, err)
	require.EqualValues(t, 1, next)
}

// TestHandleValidatorAddedSharePoPBeforeShareKeyUniqueness: a registration whose share key for one
// operator is already stored, and whose proofs don't verify, is rejected for the proofs, not for the
// reused key: the proofs are checked before the share-key uniqueness lookup.
func TestHandleValidatorAddedSharePoPBeforeShareKeyUniqueness(t *testing.T) {
	const sharedAt = 1 // the share of ops[1], not the node's own (ops[0])
	ctx := context.Background()
	net := popTestNetwork()
	eh, ops, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)
	first, second := newValidatorsSharingShareKey(t, ops, sharedAt, sharedAt)

	txn := eh.nodeStorage.Begin()
	defer txn.Discard()

	firstEvent := popEvent(t, net, first, ops, testAddr, 0)
	inBlockAt(net, firstEvent, popTestForkEpoch, 0)
	ownShare, err := handleValidatorAddedInBlock(ctx, eh, txn, firstEvent)
	requireAccepted(t, eh, txn, firstEvent, err)
	require.NotNil(t, ownShare)
	requireAccounts(t, eh, 1)

	otherOwner := ethcommon.HexToAddress("0x0000000000000000000000000000000000000002")
	secondEvent := validatorAddedEvent(t, second, ops, otherOwner, 0)
	secondEvent.Shares = withPoP(t, second, secondEvent, popRegistration(net, secondEvent, 1)) // proofs for the wrong nonce
	inBlockAt(net, secondEvent, popTestForkEpoch, 1)

	// The uniqueness lookup would match the stored key...
	secondShares, err := sharepop.Parse(secondEvent.Shares, len(secondEvent.OperatorIds))
	require.NoError(t, err)
	stored, found := eh.validatorUsingShareKey(secondEvent.OperatorIds[sharedAt], secondShares.SharePublicKeys[sharedAt])
	require.True(t, found)
	require.Equal(t, firstEvent.PublicKey, stored.ValidatorPubKey[:])

	// ...but the proofs are checked first.
	_, err = handleValidatorAddedInBlock(ctx, eh, txn, secondEvent)
	requireRejected(t, eh, txn, secondEvent, err, 1, 1, ErrSharePoPVerification, sharepop.ErrProof)
	require.False(t, errors.Is(err, ErrSharePubKeyInUse))
}

type fakeBlockTimeSource struct {
	timestamps map[ethcommon.Hash]uint64
	// failures is how many calls fail before the source answers.
	failures int
	// onCall runs at every call, before it answers.
	onCall func()
	calls  int
	// headerCalls counts HeaderByNumber calls, which all fail: no look-ahead gets anywhere.
	headerCalls int
}

func (f *fakeBlockTimeSource) HeaderByNumber(context.Context, *big.Int) (*ethtypes.Header, error) {
	f.headerCalls++
	return nil, errors.New("no headers")
}

func (f *fakeBlockTimeSource) BlockTimestamp(_ context.Context, _ uint64, hash ethcommon.Hash) (uint64, error) {
	f.calls++
	if f.onCall != nil {
		f.onCall()
	}
	if f.calls <= f.failures {
		return 0, fmt.Errorf("transient error %d", f.calls)
	}
	ts, ok := f.timestamps[hash]
	if !ok {
		return 0, errors.New("unknown block")
	}
	return ts, nil
}

func TestHandleValidatorAddedSharePoPBlockTimeSource(t *testing.T) {
	net := popTestNetwork()

	// newEvent returns a valid PoP registration at nonce in a block after the fork whose log carries no
	// timestamp, and that block's timestamp.
	newEvent := func(t *testing.T, ops []*testOperator, nonce uint16) (*contract.ContractValidatorAdded, uint64) {
		vd, err := createNewValidator(ops)
		require.NoError(t, err)
		event := popEvent(t, net, vd, ops, testAddr, nonce)
		inBlockAt(net, event, popTestForkEpoch, 0)
		ts := event.Raw.BlockTimestamp
		event.Raw.BlockTimestamp = 0
		return event, ts
	}

	requireNotMalformed := func(t *testing.T, err error) {
		t.Helper()
		require.Error(t, err)
		var malformed *MalformedEventError
		require.False(t, errors.As(err, &malformed), "an unknown block time must not burn the registration")
	}

	t.Run("no timestamp and no source stops sync, not malformed", func(t *testing.T) {
		ctx := context.Background()
		eh, ops, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)
		event, _ := newEvent(t, ops, 0)

		txn := eh.nodeStorage.Begin()
		defer txn.Discard()
		_, err := handleValidatorAddedInBlock(ctx, eh, txn, event)
		requireNotMalformed(t, err)
		require.ErrorIs(t, err, errNoBlockTimeSource)
	})

	t.Run("timestamp from the source", func(t *testing.T) {
		ctx := context.Background()
		eh, ops, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)
		event, ts := newEvent(t, ops, 0)
		src := &fakeBlockTimeSource{timestamps: map[ethcommon.Hash]uint64{event.Raw.BlockHash: ts}}
		eh.blockTimeSource = src

		txn := eh.nodeStorage.Begin()
		defer txn.Discard()
		ownShare, err := handleValidatorAddedInBlock(ctx, eh, txn, event)
		requireAccepted(t, eh, txn, event, err)
		require.NotNil(t, ownShare)
		require.Equal(t, 1, src.calls)
	})

	t.Run("transient source errors are retried", func(t *testing.T) {
		setBlockTimeRetry(t, time.Millisecond, time.Minute)
		for _, n := range []int{2, 8} {
			t.Run(fmt.Sprintf("succeeds at call %d", n), func(t *testing.T) {
				ctx := context.Background()
				eh, ops, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)
				event, ts := newEvent(t, ops, 0)
				src := &fakeBlockTimeSource{timestamps: map[ethcommon.Hash]uint64{event.Raw.BlockHash: ts}, failures: n - 1}
				eh.blockTimeSource = src

				txn := eh.nodeStorage.Begin()
				defer txn.Discard()
				_, err := handleValidatorAddedInBlock(ctx, eh, txn, event)
				requireAccepted(t, eh, txn, event, err)
				require.Equal(t, n, src.calls)
			})
		}
	})

	t.Run("persistent source error stops sync once the retry time is up, not malformed", func(t *testing.T) {
		setBlockTimeRetry(t, time.Millisecond, 40*time.Millisecond)
		ctx := context.Background()
		eh, ops, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)
		event, _ := newEvent(t, ops, 0)
		src := &fakeBlockTimeSource{failures: 1 << 30}
		eh.blockTimeSource = src

		txn := eh.nodeStorage.Begin()
		defer txn.Discard()
		start := time.Now()
		_, err := handleValidatorAddedInBlock(ctx, eh, txn, event)
		require.Less(t, time.Since(start), 5*time.Second, "the retries are bounded by the retry time")
		requireNotMalformed(t, err)
		require.Greater(t, src.calls, 2, "it retried")
		require.ErrorContains(t, err, fmt.Sprintf("transient error %d", src.calls), "the last attempt's error is reported")
		require.ErrorContains(t, err, fmt.Sprintf("after %d attempts", src.calls))
		_, saved := eh.nodeStorage.Shares().Get(txn, event.PublicKey)
		require.False(t, saved)
		requireAccounts(t, eh, 0)
	})

	t.Run("canceled context ends the retries", func(t *testing.T) {
		// A delay the test would notice: the cancellation must not wait for it.
		setBlockTimeRetry(t, time.Minute, time.Hour)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		eh, ops, _ := setupValidatorAddedTestWithNetwork(t, context.Background(), net)
		event, _ := newEvent(t, ops, 0)
		src := &fakeBlockTimeSource{failures: 1 << 30, onCall: cancel}
		eh.blockTimeSource = src

		txn := eh.nodeStorage.Begin()
		defer txn.Discard()
		start := time.Now()
		_, err := handleValidatorAddedInBlock(ctx, eh, txn, event)
		require.Less(t, time.Since(start), 30*time.Second)
		requireNotMalformed(t, err)
		require.ErrorIs(t, err, context.Canceled)
		require.Equal(t, 1, src.calls)
	})
}

// txnTrackingStorage counts the read-write transactions opened on the node storage and those still open.
type txnTrackingStorage struct {
	operatorstorage.Storage
	begun, open atomic.Int32
}

func (s *txnTrackingStorage) Begin() basedb.Txn {
	s.begun.Add(1)
	s.open.Add(1)
	return &trackedTxn{Txn: s.Storage.Begin(), s: s}
}

type trackedTxn struct {
	basedb.Txn
	s    *txnTrackingStorage
	done bool
}

func (t *trackedTxn) end() {
	if !t.done {
		t.done = true
		t.s.open.Add(-1)
	}
}

func (t *trackedTxn) Commit() error {
	t.end()
	return t.Txn.Commit()
}

func (t *trackedTxn) Discard() {
	t.end()
	t.Txn.Discard()
}

// txnCheckingBlockTimeSource fails the test if it is called while a transaction is open on storage.
type txnCheckingBlockTimeSource struct {
	t       *testing.T
	storage *txnTrackingStorage
	src     *fakeBlockTimeSource
}

func (s *txnCheckingBlockTimeSource) BlockTimestamp(ctx context.Context, number uint64, hash ethcommon.Hash) (uint64, error) {
	if open := s.storage.open.Load(); open != 0 {
		s.t.Errorf("block timestamp fetched with %d transaction(s) open", open)
	}
	return s.src.BlockTimestamp(ctx, number, hash)
}

func (s *txnCheckingBlockTimeSource) HeaderByNumber(ctx context.Context, number *big.Int) (*ethtypes.Header, error) {
	if open := s.storage.open.Load(); open != 0 {
		s.t.Errorf("header fetched with %d transaction(s) open", open)
	}
	return s.src.HeaderByNumber(ctx, number)
}

// validatorAddedLog returns event as the EL delivers it: a raw ValidatorAdded log in the block of
// event.Raw.
func validatorAddedLog(t *testing.T, event *contract.ContractValidatorAdded) ethtypes.Log {
	t.Helper()
	contractABI, err := contract.ContractMetaData.GetAbi()
	require.NoError(t, err)
	abiEvent := contractABI.Events[ValidatorAdded]
	cluster := contract.ISSVNetworkCoreCluster{Balance: big.NewInt(0)}
	data, err := abiEvent.Inputs.NonIndexed().Pack(event.OperatorIds, event.PublicKey, event.Shares, cluster)
	require.NoError(t, err)
	raw := event.Raw
	raw.Topics = []ethcommon.Hash{abiEvent.ID, ethcommon.BytesToHash(event.Owner.Bytes())}
	raw.Data = data
	return raw
}

// TestProcessBlockEventsPlacesBlockBeforeTxn checks that processBlockEvents places a block relative to
// the share PoP fork before it opens the block's transaction, once per block: the EL is never called,
// and never waited on, while a transaction is open.
func TestProcessBlockEventsPlacesBlockBeforeTxn(t *testing.T) {
	net := popTestNetwork()

	// setup returns a handler whose storage tracks transactions, and n valid PoP registrations at nonces
	// 0 to n-1 in one block after the fork whose logs carry no timestamp, with that block's timestamp.
	setup := func(t *testing.T, n int) (*EventHandler, *txnTrackingStorage, executionclient.BlockLogs, []*contract.ContractValidatorAdded, uint64) {
		eh, ops, _ := setupValidatorAddedTestWithNetwork(t, context.Background(), net)
		storage := &txnTrackingStorage{Storage: eh.nodeStorage}
		eh.nodeStorage = storage

		var block executionclient.BlockLogs
		events := make([]*contract.ContractValidatorAdded, 0, n)
		var ts uint64
		for nonce := range uint16(n) { // #nosec G115 -- test value
			vd, err := createNewValidator(ops)
			require.NoError(t, err)
			event := popEvent(t, net, vd, ops, testAddr, nonce)
			inBlockAt(net, event, popTestForkEpoch, 0)
			ts = event.Raw.BlockTimestamp
			event.Raw.BlockTimestamp = 0
			event.Raw.Index = uint(nonce)
			block.BlockNumber = event.Raw.BlockNumber
			block.Logs = append(block.Logs, validatorAddedLog(t, event))
			events = append(events, event)
		}
		return eh, storage, block, events, ts
	}

	t.Run("two registrations in one block: one fetch, no transaction open", func(t *testing.T) {
		eh, storage, block, events, ts := setup(t, 2)
		src := &fakeBlockTimeSource{timestamps: map[ethcommon.Hash]uint64{block.Logs[0].BlockHash: ts}}
		eh.blockTimeSource = &txnCheckingBlockTimeSource{t: t, storage: storage, src: src}

		_, err := eh.processBlockEvents(context.Background(), block)
		require.NoError(t, err)
		require.Equal(t, 1, src.calls, "one fetch for the block")
		require.EqualValues(t, 1, storage.begun.Load())
		require.Zero(t, storage.open.Load())
		for _, event := range events {
			_, saved := eh.nodeStorage.Shares().Get(nil, event.PublicKey)
			require.True(t, saved)
		}
		next, err := eh.nodeStorage.GetNextNonce(nil, testAddr)
		require.NoError(t, err)
		require.EqualValues(t, 2, next)
	})

	t.Run("transient errors are retried with no transaction open", func(t *testing.T) {
		setBlockTimeRetry(t, time.Millisecond, time.Minute)
		eh, storage, block, events, ts := setup(t, 1)
		src := &fakeBlockTimeSource{timestamps: map[ethcommon.Hash]uint64{block.Logs[0].BlockHash: ts}, failures: 3}
		eh.blockTimeSource = &txnCheckingBlockTimeSource{t: t, storage: storage, src: src}

		_, err := eh.processBlockEvents(context.Background(), block)
		require.NoError(t, err)
		require.Equal(t, 4, src.calls)
		_, saved := eh.nodeStorage.Shares().Get(nil, events[0].PublicKey)
		require.True(t, saved)
	})

	t.Run("a persistent failure stops at the block before any transaction", func(t *testing.T) {
		setBlockTimeRetry(t, time.Millisecond, 40*time.Millisecond)
		eh, storage, block, events, _ := setup(t, 1)
		src := &fakeBlockTimeSource{failures: 1 << 30}
		eh.blockTimeSource = &txnCheckingBlockTimeSource{t: t, storage: storage, src: src}

		_, err := eh.processBlockEvents(context.Background(), block)
		require.Error(t, err)
		var malformed *MalformedEventError
		require.False(t, errors.As(err, &malformed))
		require.ErrorContains(t, err, fmt.Sprintf("block %d", block.BlockNumber))
		require.Greater(t, src.calls, 1)
		require.Zero(t, storage.begun.Load(), "no transaction is opened for a block that can't be placed")
		_, saved := eh.nodeStorage.Shares().Get(nil, events[0].PublicKey)
		require.False(t, saved)
		next, err := eh.nodeStorage.GetNextNonce(nil, testAddr)
		require.NoError(t, err)
		require.Zero(t, next, "the nonce is not bumped")
		_, found, err := eh.nodeStorage.GetLastProcessedBlock(nil)
		require.NoError(t, err)
		require.False(t, found)
	})

	t.Run("a block without ValidatorAdded needs no timestamp", func(t *testing.T) {
		eh, _, _, _, _ := setup(t, 0)
		eh.blockTimeSource = failingBlockTimeSource{t}
		block := executionclient.BlockLogs{BlockNumber: 1020, Logs: []ethtypes.Log{{
			BlockNumber: 1020,
			BlockHash:   ethcommon.Hash{7},
			Topics:      []ethcommon.Hash{{0xde, 0xad}}, // not an SSV contract event
		}}}
		_, err := eh.processBlockEvents(context.Background(), block)
		require.NoError(t, err)
		_, err = eh.processBlockEvents(context.Background(), executionclient.BlockLogs{BlockNumber: 1021})
		require.NoError(t, err)
	})
}

// TestSharePoPActiveInBlockLogOrder checks that a block is placed by its ValidatorAdded log wherever
// that log is among the block's logs: the verdict covers the whole block, so stopping at the first
// log would place a block that starts with another event before the fork.
func TestSharePoPActiveInBlockLogOrder(t *testing.T) {
	ctx := context.Background()
	net := popTestNetwork()
	forkStart := uint64(net.EpochStartTime(popTestForkEpoch).Unix()) // #nosec G115 -- test value
	// Every block from 50 on is at or after the fork start, and the EL omits blockTimestamp.
	chain := newFakeChain(t, rand.New(rand.NewPCG(9, 10)), 200, 50, forkStart) // #nosec G404 -- test randomness
	other := func(number uint64) ethtypes.Log {
		return ethtypes.Log{BlockNumber: number, BlockHash: chainBlockHash(number), Topics: []ethcommon.Hash{{0xde, 0xad}}}
	}

	for _, tc := range []struct {
		name string
		logs []ethtypes.Log
		want bool
	}{
		{"another log first", []ethtypes.Log{other(60), validatorAddedTopicLog(t, 60)}, true},
		{"between other logs", []ethtypes.Log{other(61), other(61), validatorAddedTopicLog(t, 61), other(61)}, true},
		{"before the fork, another log first", []ethtypes.Log{other(40), validatorAddedTopicLog(t, 40)}, false},
		{"no ValidatorAdded log", []ethtypes.Log{other(62), other(62)}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eh, _, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)
			eh.blockTimeSource = chain
			got, err := eh.sharePoPActiveInBlock(ctx, executionclient.BlockLogs{BlockNumber: tc.logs[0].BlockNumber, Logs: tc.logs})
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestSharePoPActiveInBlockRequiresBlockHash checks that a ValidatorAdded contract log that does not
// name its block, or names another block than the log the block is placed by, fails the block. Placing
// it before the fork instead would give the whole block that verdict. Nothing is written: the nonce is
// not bumped and the block is not recorded as processed.
func TestSharePoPActiveInBlockRequiresBlockHash(t *testing.T) {
	ctx := context.Background()
	net := popTestNetwork()
	forkStart := uint64(net.EpochStartTime(popTestForkEpoch).Unix())            // #nosec G115 -- test value
	chain := newFakeChain(t, rand.New(rand.NewPCG(11, 12)), 200, 50, forkStart) // #nosec G404 -- test randomness

	hashless := validatorAddedTopicLog(t, 60)
	hashless.BlockHash = ethcommon.Hash{}
	foreign := validatorAddedTopicLog(t, 60)
	foreign.BlockHash = chainBlockHash(61)

	for _, tc := range []struct {
		name    string
		logs    []ethtypes.Log
		wantErr string
	}{
		{"the only log has no block hash", []ethtypes.Log{hashless}, errLogWithoutBlockHash.Error()},
		{"the first log has no block hash", []ethtypes.Log{hashless, validatorAddedTopicLog(t, 60)}, errLogWithoutBlockHash.Error()},
		{"a later log has no block hash", []ethtypes.Log{validatorAddedTopicLog(t, 60), hashless}, errLogWithoutBlockHash.Error()},
		{"a later log names another block", []ethtypes.Log{validatorAddedTopicLog(t, 60), foreign}, "logs of two blocks"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eh, _, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)
			eh.logger = zap.NewNop()
			eh.blockTimeSource = chain
			block := executionclient.BlockLogs{BlockNumber: 60, Logs: tc.logs}

			_, err := eh.sharePoPActiveInBlock(ctx, block)
			require.ErrorContains(t, err, tc.wantErr)

			_, err = eh.processBlockEvents(ctx, block)
			require.ErrorContains(t, err, tc.wantErr)
			var malformed *MalformedEventError
			require.False(t, errors.As(err, &malformed), "the block fails, the event is not skipped as malformed")
			_, found, err := eh.nodeStorage.GetLastProcessedBlock(nil)
			require.NoError(t, err)
			require.False(t, found, "the block must not be recorded as processed")
		})
	}

	t.Run("without a scheduled fork nothing is checked", func(t *testing.T) {
		unscheduled := popTestNetwork()
		unscheduled.SSV.Forks.Glamsterdam = nil
		eh, _, _ := setupValidatorAddedTestWithNetwork(t, ctx, unscheduled)
		eh.blockTimeSource = failingBlockTimeSource{t}
		got, err := eh.sharePoPActiveInBlock(ctx, executionclient.BlockLogs{BlockNumber: 60, Logs: []ethtypes.Log{hashless}})
		require.NoError(t, err)
		require.False(t, got)
	})
}

// fakeChain serves blocks 0 to head, with the given timestamps, like an EL that doesn't fill
// blockTimestamp on logs. It counts the requests.
type fakeChain struct {
	t          *testing.T
	timestamps []uint64 // by block number; the head is the last
	// byHash, byNumber and heads count BlockTimestamp, HeaderByNumber(n) and HeaderByNumber(nil).
	byHash, byNumber, heads int
	// highestByNumber is the highest block asked for by number.
	highestByNumber uint64
	// storage, if set, fails the test on a request made with a transaction open on it.
	storage *txnTrackingStorage
}

func chainBlockHash(number uint64) ethcommon.Hash {
	var hash ethcommon.Hash
	hash[0] = 0xc4
	binary.BigEndian.PutUint64(hash[24:], number)
	return hash
}

func (c *fakeChain) head() uint64 { return uint64(len(c.timestamps) - 1) }

func (c *fakeChain) requests() int { return c.byHash + c.byNumber + c.heads }

func (c *fakeChain) checkNoTxn() {
	if c.storage != nil {
		if open := c.storage.open.Load(); open != 0 {
			c.t.Errorf("EL request with %d transaction(s) open", open)
		}
	}
}

func (c *fakeChain) BlockTimestamp(_ context.Context, number uint64, hash ethcommon.Hash) (uint64, error) {
	c.checkNoTxn()
	c.byHash++
	if number > c.head() || hash != chainBlockHash(number) {
		return 0, fmt.Errorf("unknown block %d (%s)", number, hash)
	}
	return c.timestamps[number], nil
}

func (c *fakeChain) HeaderByNumber(_ context.Context, number *big.Int) (*ethtypes.Header, error) {
	c.checkNoTxn()
	n := c.head()
	if number == nil {
		c.heads++
	} else {
		c.byNumber++
		if !number.IsUint64() || number.Uint64() > n {
			return nil, fmt.Errorf("block %s not found", number)
		}
		n = number.Uint64()
		c.highestByNumber = max(c.highestByNumber, n)
	}
	return &ethtypes.Header{Number: new(big.Int).SetUint64(n), Time: c.timestamps[n]}, nil
}

// grow appends a block one slot after the head.
func (c *fakeChain) grow() {
	c.timestamps = append(c.timestamps, c.timestamps[len(c.timestamps)-1]+12)
}

// newFakeChain returns a chain of n blocks whose timestamps step by one to three slots (missed slots at
// random), shifted so that block anchor has timestamp at.
func newFakeChain(t *testing.T, rng *rand.Rand, n int, anchor int, at uint64) *fakeChain {
	timestamps := make([]uint64, n)
	for i := 1; i < n; i++ {
		timestamps[i] = timestamps[i-1] + 12*uint64(1+rng.IntN(3)) // #nosec G115 -- test value
	}
	shift := at - timestamps[anchor]
	for i := range timestamps {
		timestamps[i] += shift
	}
	return &fakeChain{t: t, timestamps: timestamps}
}

// validatorAddedTopicLog returns a ValidatorAdded log of block number on chain, without a block
// timestamp. Only its topic is real: it is enough to place the block, not to parse the event.
func validatorAddedTopicLog(t *testing.T, number uint64) ethtypes.Log {
	t.Helper()
	contractABI, err := contract.ContractMetaData.GetAbi()
	require.NoError(t, err)
	return ethtypes.Log{
		BlockNumber: number,
		BlockHash:   chainBlockHash(number),
		Topics:      []ethcommon.Hash{contractABI.Events[ValidatorAdded].ID, {}},
	}
}

// TestSharePoPForkBoundsResync resyncs a long history from an EL that doesn't fill blockTimestamp. The
// verdict of every block with a ValidatorAdded event must be the one its own timestamp gives (the
// per-block path), around the fork start to the second, while the EL is asked a bounded number of
// times instead of once per such block.
func TestSharePoPForkBoundsResync(t *testing.T) {
	net := popTestNetwork()
	forkStart := uint64(net.EpochStartTime(popTestForkEpoch).Unix()) // #nosec G115 -- test value
	require.False(t, net.SharePoPAtBlockTime(forkStart-1))
	require.True(t, net.SharePoPAtBlockTime(forkStart))

	const blocks = 50_000
	last := uint64(blocks - 1 - executionclient.FollowDistance) // the last block the node may process
	const forkBlock = 31_337

	tests := []struct {
		name string
		// chain returns the chain, and the first block at or after the fork start (blocks if none).
		chain func(rng *rand.Rand) (*fakeChain, uint64)
	}{
		{"fork at a block, one second after the previous one", func(rng *rand.Rand) (*fakeChain, uint64) {
			c := newFakeChain(t, rng, blocks, forkBlock, forkStart)
			c.timestamps[forkBlock-1] = forkStart - 1
			return c, forkBlock
		}},
		{"fork between two blocks", func(rng *rand.Rand) (*fakeChain, uint64) {
			c := newFakeChain(t, rng, blocks, forkBlock, forkStart+1)
			c.timestamps[forkBlock-1] = forkStart - 1
			return c, forkBlock
		}},
		{"fork right after the last processable block", func(rng *rand.Rand) (*fakeChain, uint64) {
			c := newFakeChain(t, rng, blocks, int(last), forkStart-1)
			return c, last + 1
		}},
		{"fork at the last processable block", func(rng *rand.Rand) (*fakeChain, uint64) {
			c := newFakeChain(t, rng, blocks, int(last), forkStart)
			return c, last
		}},
		{"fork before the first event", func(rng *rand.Rand) (*fakeChain, uint64) {
			return newFakeChain(t, rng, blocks, 1, forkStart), 1
		}},
		// The ongoing phase of this case stays before the fork, where each block runs a look-ahead.
		{"fork a day after the head", func(rng *rand.Rand) (*fakeChain, uint64) {
			return newFakeChain(t, rng, blocks, blocks-1, forkStart-24*60*60), blocks
		}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			chain, firstAfter := tc.chain(rand.New(rand.NewPCG(1, 2))) // #nosec G404 -- test randomness
			for n := uint64(1); n < uint64(len(chain.timestamps)); n++ {
				require.Less(t, chain.timestamps[n-1], chain.timestamps[n], "timestamps increase")
				require.Equal(t, n >= firstAfter, net.SharePoPAtBlockTime(chain.timestamps[n]), "block %d", n)
			}
			eh, _, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)
			eh.blockTimeSource = chain

			// Events in every fifth block and around the fork block.
			var eventBlocks []uint64
			for n := uint64(1); n <= last; n++ {
				if n%5 == 0 || (n+2 >= firstAfter && n <= firstAfter+2) {
					eventBlocks = append(eventBlocks, n)
				}
			}

			place := func(n uint64) {
				t.Helper()
				block := executionclient.BlockLogs{BlockNumber: n, Logs: []ethtypes.Log{validatorAddedTopicLog(t, n)}}
				got, err := eh.sharePoPActiveInBlock(ctx, block)
				require.NoError(t, err)
				require.Equal(t, net.SharePoPAtBlockTime(chain.timestamps[n]), got, "block %d", n)
			}
			for _, n := range eventBlocks {
				place(n)
			}
			// The head, the last block, the first event's block and a binary search between the two.
			maxRequests := 3 + bits.Len64(last)
			t.Logf("resync: %d blocks with events, %d EL requests (%d by hash, %d by number, %d heads), at most %d expected",
				len(eventBlocks), chain.requests(), chain.byHash, chain.byNumber, chain.heads, maxRequests)
			require.LessOrEqual(t, chain.requests(), maxRequests)
			require.Equal(t, 1, chain.byHash, "only the first event's block is fetched by hash")
			// Blocks above head - FollowDistance are not final for the node, and are never read by number.
			require.LessOrEqual(t, chain.highestByNumber, last)

			// Ongoing sync: the chain grows one block at a time, and the block FollowDistance deep has an
			// event. It costs at most one fetch per block, as without bounds, and a head request now and then.
			before, headsBefore := chain.requests(), chain.heads
			const ongoing = 4 * lookAheadMinBlocks
			for range ongoing {
				chain.grow()
				place(chain.head() - executionclient.FollowDistance)
				require.LessOrEqual(t, chain.highestByNumber, chain.head()-executionclient.FollowDistance)
			}
			require.LessOrEqual(t, chain.requests()-before, ongoing+ongoing/lookAheadMinBlocks+1)
			require.LessOrEqual(t, chain.heads-headsBefore, ongoing/lookAheadMinBlocks+1, "head requests are throttled")
		})
	}

	t.Run("through processBlockEvents, with no transaction open", func(t *testing.T) {
		ctx := context.Background()
		const blocks = 5_000
		chain := newFakeChain(t, rand.New(rand.NewPCG(3, 4)), blocks, 3_000, forkStart) // #nosec G404 -- test randomness
		eh, _, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)
		eh.logger = zap.NewNop() // the events don't parse: their data is empty
		storage := &txnTrackingStorage{Storage: eh.nodeStorage}
		eh.nodeStorage = storage
		chain.storage = storage
		eh.blockTimeSource = chain

		for n := uint64(1); n <= uint64(blocks)-1-executionclient.FollowDistance; n += 3 {
			block := executionclient.BlockLogs{BlockNumber: n, Logs: []ethtypes.Log{validatorAddedTopicLog(t, n)}}
			_, err := eh.processBlockEvents(ctx, block)
			require.NoError(t, err)
		}
		require.LessOrEqual(t, chain.requests(), 3+bits.Len64(blocks))
		require.Zero(t, storage.open.Load())
	})

	t.Run("a failing look-ahead falls back to fetching each block", func(t *testing.T) {
		ctx := context.Background()
		chain := newFakeChain(t, rand.New(rand.NewPCG(5, 6)), 1_000, 900, forkStart) // #nosec G404 -- test randomness
		eh, _, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)
		src := &headerlessChain{fakeChain: chain}
		eh.blockTimeSource = src

		var fetched int
		for n := uint64(10); n <= 990-executionclient.FollowDistance; n += 10 {
			got, err := eh.sharePoPActiveInBlock(ctx, executionclient.BlockLogs{BlockNumber: n, Logs: []ethtypes.Log{validatorAddedTopicLog(t, n)}})
			require.NoError(t, err)
			require.Equal(t, net.SharePoPAtBlockTime(chain.timestamps[n]), got, "block %d", n)
			fetched++
			if n >= 900 {
				break
			}
		}
		require.Equal(t, fetched, chain.byHash, "each block before the fork is fetched by hash, up to the first one after it")
	})
}

// flakyChain is a fakeChain whose EL fails the by-number header requests listed in failByNumber, counted
// from 1 in the order they are made.
type flakyChain struct {
	*fakeChain
	failByNumber map[int]bool
	asked        int
}

func (c *flakyChain) HeaderByNumber(ctx context.Context, number *big.Int) (*ethtypes.Header, error) {
	if number != nil {
		c.asked++
		if c.failByNumber[c.asked] {
			c.byNumber++
			return nil, errors.New("unavailable")
		}
	}
	return c.fakeChain.HeaderByNumber(ctx, number)
}

// A look-ahead that fails on a block read is not counted as done: the next one runs lookAheadMinBlocks
// blocks later and places the rest of the resync. Counting it as done would leave every later block with
// an event to its own fetch by hash, for the whole history.
func TestSharePoPForkLookAheadRetriesAfterFailedRead(t *testing.T) {
	net := popTestNetwork()
	forkStart := uint64(net.EpochStartTime(popTestForkEpoch).Unix()) // #nosec G115 -- test value
	const (
		blocks     = 50_000
		firstAfter = 31_337
		every      = 5
	)

	for name, failByNumber := range map[string]map[int]bool{
		"the probe of the last block fails":   {1: true},
		"a probe of the binary search fails":  {3: true},
		"the first two look-aheads both fail": {1: true, 2: true},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			chain := newFakeChain(t, rand.New(rand.NewPCG(7, 8)), blocks, firstAfter, forkStart) // #nosec G404 -- test randomness
			eh, _, _ := setupValidatorAddedTestWithNetwork(t, ctx, net)
			eh.blockTimeSource = &flakyChain{fakeChain: chain, failByNumber: failByNumber}

			for n := uint64(every); n <= chain.head()-executionclient.FollowDistance; n += every {
				got, err := eh.sharePoPActiveInBlock(ctx, executionclient.BlockLogs{BlockNumber: n, Logs: []ethtypes.Log{validatorAddedTopicLog(t, n)}})
				require.NoError(t, err)
				require.Equal(t, net.SharePoPAtBlockTime(chain.timestamps[n]), got, "block %d", n)
			}

			t.Logf("%d by hash, %d by number, %d heads", chain.byHash, chain.byNumber, chain.heads)
			// Each failed look-ahead leaves the blocks of the next lookAheadMinBlocks to their own fetch.
			perFailure := lookAheadMinBlocks/every + 1
			require.LessOrEqual(t, chain.byHash, 1+len(failByNumber)*perFailure)
			require.LessOrEqual(t, chain.byNumber, len(failByNumber)+2+bits.Len64(blocks))
			require.LessOrEqual(t, chain.heads, 1+len(failByNumber))
		})
	}
}

// headerlessChain is a fakeChain whose EL fails every header request.
type headerlessChain struct{ *fakeChain }

func (c *headerlessChain) HeaderByNumber(context.Context, *big.Int) (*ethtypes.Header, error) {
	c.heads++
	return nil, errors.New("unavailable")
}

// TestProcessBlockEventsRecordsForkSchedule checks that every processed block records the fork schedule
// it was processed under along with the last processed block, which the startup check relies on.
func TestProcessBlockEventsRecordsForkSchedule(t *testing.T) {
	for _, scheduled := range []bool{true, false} {
		t.Run(fmt.Sprintf("scheduled=%v", scheduled), func(t *testing.T) {
			net := popTestNetwork()
			if !scheduled {
				net.SSV.Forks.Glamsterdam = nil
			}
			eh, _, _ := setupValidatorAddedTestWithNetwork(t, context.Background(), net)

			for _, block := range []uint64{5, 9} {
				_, err := eh.processBlockEvents(context.Background(), executionclient.BlockLogs{BlockNumber: block})
				require.NoError(t, err)

				got, found, err := eh.nodeStorage.GetRegistryForkSchedule(nil)
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, block, got.LastProcessedBlock)
				if scheduled {
					require.NotNil(t, got.GlamsterdamEpoch)
					require.Equal(t, popTestForkEpoch, *got.GlamsterdamEpoch)
				} else {
					require.Nil(t, got.GlamsterdamEpoch)
				}
			}
		})
	}
}
