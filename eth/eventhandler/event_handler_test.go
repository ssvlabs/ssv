package eventhandler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	eth2apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethclient/simulated"
	"github.com/herumi/bls-eth-go-binary/bls"
	ekmcore "github.com/ssvlabs/eth2-key-manager/core"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/ekmadapter"
	"github.com/ssvlabs/ssv/ssvsigner/ekm"
	"github.com/ssvlabs/ssv/ssvsigner/keys"

	"github.com/ssvlabs/ssv/beacon/goclient"
	"github.com/ssvlabs/ssv/doppelganger"
	"github.com/ssvlabs/ssv/eth/contract"
	"github.com/ssvlabs/ssv/eth/eventhandler/mocks"
	"github.com/ssvlabs/ssv/eth/eventparser"
	"github.com/ssvlabs/ssv/eth/executionclient"
	"github.com/ssvlabs/ssv/eth/simulator"
	"github.com/ssvlabs/ssv/eth/simulator/simcontract"
	ibftstorage "github.com/ssvlabs/ssv/ibft/storage"
	"github.com/ssvlabs/ssv/networkconfig"
	operatordatastore "github.com/ssvlabs/ssv/operator/datastore"
	operatorstorage "github.com/ssvlabs/ssv/operator/storage"
	"github.com/ssvlabs/ssv/operator/validator"
	"github.com/ssvlabs/ssv/operator/validators"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	registrystorage "github.com/ssvlabs/ssv/registry/storage"
	kv "github.com/ssvlabs/ssv/storage/badger"
	"github.com/ssvlabs/ssv/storage/basedb"
	"github.com/ssvlabs/ssv/utils/threshold"
)

var (
	// testKey is a private key to use for funding a tester account.
	testKey, _ = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
	// testAddr is the Ethereum address of the tester account.
	testAddr = crypto.PubkeyToAddress(testKey.PublicKey)
)

func TestHandleBlockEventsStream(t *testing.T) {
	logger, err := zap.NewDevelopment()
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	operatorsCount := uint64(0)
	// Create operators rsa keys
	ops, err := createOperators(4, operatorsCount)
	require.NoError(t, err)
	operatorsCount += uint64(len(ops))

	beaconConfigVarEpoch := *networkconfig.TestNetwork.Beacon
	beaconConfigVarEpoch.GenesisTime = time.Now().Add(-32 * beaconConfigVarEpoch.SlotDuration)

	netCfgVarEpoch := &networkconfig.Network{
		Beacon: &beaconConfigVarEpoch,
		SSV:    networkconfig.TestNetwork.SSV,
	}

	eh, _, err := setupEventHandler(t, ctx, logger, netCfgVarEpoch, ops[0], false)
	require.NoError(t, err)

	// Just creating one more key -> address for testing
	wrongPk, err := crypto.HexToECDSA("42e14d227125f411d6d3285bb4a2e07c2dba2e210bd2f3f4e2a36633bd61bfe6")
	require.NoError(t, err)
	testAddr2 := crypto.PubkeyToAddress(wrongPk.PublicKey)

	testAddresses := make([]*ethcommon.Address, 2)
	testAddresses[0] = &testAddr
	testAddresses[1] = &testAddr2

	// Adding testAddresses to the genesis block mostly to specify some balances for them
	sim := simTestBackend(testAddresses)

	// Create JSON-RPC handler
	rpcServer, _ := sim.Node().RPCHandler()
	// Expose handler on a test server with ws open
	httpsrv := httptest.NewServer(rpcServer.WebsocketHandler([]string{"*"}))
	defer rpcServer.Stop()
	defer httpsrv.Close()
	addr := "ws:" + strings.TrimPrefix(httpsrv.URL, "http:")

	parsed, _ := abi.JSON(strings.NewReader(simcontract.SimcontractMetaData.ABI))
	auth, _ := bind.NewKeyedTransactorWithChainID(testKey, big.NewInt(1337))
	contractAddr, _, _, err := bind.DeployContract(auth, parsed, ethcommon.FromHex(simcontract.SimcontractMetaData.Bin), sim.Client())
	if err != nil {
		t.Errorf("deploying contract: %v", err)
	}
	sim.Commit()

	// Check contract code at the simulated blockchain
	contractCode, err := sim.Client().CodeAt(ctx, contractAddr, nil)
	if err != nil {
		t.Errorf("getting contract code: %v", err)
	}
	require.NotEmpty(t, contractCode)

	// Create a client and connect to the simulator
	client, err := executionclient.New(ctx, addr, contractAddr, executionclient.WithLogger(logger))
	require.NoError(t, err)

	contractFilterer, err := client.Filterer()
	require.NoError(t, err)

	err = client.Healthy(ctx)
	require.NoError(t, err)

	// nextEventBlock returns the logs from the most recently committed block as
	// a BlockLogs ready to feed into HandleBlockEventsStream. It bypasses the EL
	// log stream (FollowDistance lag, websocket round-trips) — this test
	// exercises the handler, not streaming, and the original WithFollowDistance(0)
	// shortcut had the same effect. Going direct also keeps the test
	// wall-clock tight so the slot-equality assertions further down don't race
	// past slot boundaries.
	nextEventBlock := func() executionclient.BlockLogs {
		header, err := client.HeaderByNumber(ctx, nil)
		require.NoError(t, err)
		blockNumber := header.Number.Uint64()
		blockLogs, err := client.FilterLogs(ctx, ethereum.FilterQuery{
			Addresses: []ethcommon.Address{contractAddr},
			FromBlock: new(big.Int).SetUint64(blockNumber),
			ToBlock:   new(big.Int).SetUint64(blockNumber),
		})
		require.NoError(t, err)
		return executionclient.BlockLogs{
			BlockNumber: blockNumber,
			Logs:        blockLogs,
		}
	}

	boundContract, err := simcontract.NewSimcontract(contractAddr, sim.Client())
	require.NoError(t, err)

	// Generate a new validator
	validatorData1, err := createNewValidator(ops)
	require.NoError(t, err)
	sharesData1, err := generateSharesData(validatorData1, ops, testAddr, 0)
	require.NoError(t, err)

	// Create another validator. We'll create the shares later in the tests
	validatorData2, err := createNewValidator(ops)
	require.NoError(t, err)

	validatorData3, err := createNewValidator(ops)
	require.NoError(t, err)
	sharesData3, err := generateSharesData(validatorData3, ops, testAddr, 3)
	require.NoError(t, err)

	blockNum := uint64(0x1)
	netCfgVarEpoch.GenesisTime = time.Now().Add(-100 * netCfgVarEpoch.SlotDuration)

	// Slot window during which validator 3's slashing-protection data was stamped
	// (captured around the event processing that writes it); later subtests assert
	// against this window instead of re-reading the wall clock, which can cross a
	// slot boundary between stamp and assertion.
	var validator3StampedFrom, validator3StampedTo phase0.Slot

	t.Run("test OperatorAdded event handle", func(t *testing.T) {
		for _, op := range ops {
			encodedPubKey, err := op.privateKey.Public().Base64()
			require.NoError(t, err)

			// Call the contract method
			packedOperatorPubKey, err := eventparser.PackOperatorPublicKey(encodedPubKey)
			require.NoError(t, err)
			_, err = boundContract.RegisterOperator(auth, packedOperatorPubKey, big.NewInt(100_000_000))
			require.NoError(t, err)
		}
		sim.Commit()

		block := nextEventBlock()
		require.Equal(t, ethcommon.HexToHash("0xd839f31c14bd632f424e307b36abff63ca33684f77f28e35dc13718ef338f7f4"), block.Logs[0].Topics[0])

		eventsCh := make(chan executionclient.BlockLogs)
		go func() {
			defer close(eventsCh)
			eventsCh <- block
		}()

		// Check that there is no registered operators
		operators, err := eh.nodeStorage.ListOperators(nil, 0, 0)
		require.NoError(t, err)
		require.Equal(t, 0, len(operators))

		// Handle the event
		lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
		require.Equal(t, blockNum+1, lastProcessedBlock)
		require.NoError(t, err)
		blockNum++

		// Check storage for the new operators
		operators, err = eh.nodeStorage.ListOperators(nil, 0, 0)
		require.NoError(t, err)
		require.Equal(t, len(ops), len(operators))

		// Check if operators in the storage have same attributes
		for i, log := range block.Logs {
			operatorAddedEvent, err := contractFilterer.ParseOperatorAdded(log)
			require.NoError(t, err)

			data, _, err := eh.nodeStorage.GetOperatorData(nil, operatorAddedEvent.OperatorId)
			require.NoError(t, err)
			require.Equal(t, operatorAddedEvent.OperatorId, data.ID)
			require.Equal(t, operatorAddedEvent.Owner, data.OwnerAddress)

			encodedPubKey, err := ops[i].privateKey.Public().Base64()
			require.NoError(t, err)

			require.Equal(t, encodedPubKey, data.PublicKey)
		}
	})

	t.Run("test OperatorAdded event fails for malformed event data", func(t *testing.T) {
		t.Run("test OperatorAdded event handle with the same pubkey, but with a different id", func(t *testing.T) {
			op := &testOperator{}
			op.privateKey = ops[2].privateKey
			op.id = 8

			encodedPubKey, err := op.privateKey.Public().Base64()
			require.NoError(t, err)

			operators, err := eh.nodeStorage.ListOperators(nil, 0, 0)
			require.NoError(t, err)
			require.Equal(t, len(ops), len(operators))

			err = eh.handleOperatorAdded(nil, &contract.ContractOperatorAdded{
				OperatorId: op.id,
				Owner:      testAddr,
				PublicKey:  []byte(encodedPubKey),
			})
			require.ErrorContains(t, err, "operator public key already exists")

			// check no operators were added
			operators, err = eh.nodeStorage.ListOperators(nil, 0, 0)
			require.NoError(t, err)
			require.Equal(t, len(ops), len(operators))
		})
		t.Run("test OperatorAdded event handle with existing id and new pubkey", func(t *testing.T) {
			privateKey, err := keys.GeneratePrivateKey()
			require.NoError(t, err)

			op := &testOperator{}
			op.id = ops[2].id
			op.privateKey = privateKey

			encodedPubKey, err := op.privateKey.Public().Base64()
			require.NoError(t, err)

			operators, err := eh.nodeStorage.ListOperators(nil, 0, 0)
			require.NoError(t, err)
			require.Equal(t, len(ops), len(operators))

			err = eh.handleOperatorAdded(nil, &contract.ContractOperatorAdded{
				OperatorId: op.id,
				Owner:      testAddr,
				PublicKey:  []byte(encodedPubKey),
			})
			require.ErrorContains(t, err, "operator ID already exists")

			// check no operators were added
			operators, err = eh.nodeStorage.ListOperators(nil, 0, 0)
			require.NoError(t, err)
			require.Equal(t, len(ops), len(operators))
		})
	})

	// Receive event, unmarshall, parse, check parse event is not nil or with an error,
	// public key is correct, owner is correct, operator ids are correct, shares are correct
	// slashing protection data is correct
	t.Run("test ValidatorAdded event handle", func(t *testing.T) {
		nonce, err := eh.nodeStorage.GetNextNonce(nil, testAddr)
		require.NoError(t, err)
		require.Equal(t, registrystorage.Nonce(0), nonce)

		// Call the contract method
		_, err = boundContract.RegisterValidator(
			auth,
			validatorData1.masterPubKey.Serialize(),
			[]uint64{1, 2, 3, 4},
			sharesData1,
			big.NewInt(100_000_000),
			simcontract.CallableCluster{
				ValidatorCount:  1,
				NetworkFeeIndex: 1,
				Index:           1,
				Active:          true,
				Balance:         big.NewInt(100_000_000),
			})
		require.NoError(t, err)
		sim.Commit()

		block := nextEventBlock()
		require.Equal(t, ethcommon.HexToHash("0x48a3ea0796746043948f6341d17ff8200937b99262a0b48c2663b951ed7114e5"), block.Logs[0].Topics[0])

		eventsCh := make(chan executionclient.BlockLogs)
		go func() {
			defer close(eventsCh)
			eventsCh <- block
		}()

		lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
		require.NoError(t, err)
		require.Equal(t, blockNum+1, lastProcessedBlock)
		blockNum++

		requireKeyManagerDataToExist(t, eh, 1, validatorData1)

		// Check that validator was registered
		shares := eh.nodeStorage.Shares().List(nil)
		require.Equal(t, 1, len(shares))
		// Check the nonce was bumped
		nonce, err = eh.nodeStorage.GetNextNonce(nil, testAddr)
		require.NoError(t, err)
		require.Equal(t, registrystorage.Nonce(1), nonce)

		sharesData2, err := generateSharesData(validatorData2, ops, testAddr, 2)
		require.NoError(t, err)

		// SharesData length is incorrect. Nonce is bumped; Validator wasn't added
		// slashing protection data is not added
		t.Run("test nonce bumping even for incorrect sharesData length", func(t *testing.T) {
			// changing the length
			malformedSharesData := sharesData2[:len(sharesData2)-1]

			// Call the contract method
			_, err = boundContract.RegisterValidator(
				auth,
				validatorData2.masterPubKey.Serialize(),
				[]uint64{1, 2, 3, 4},
				malformedSharesData,
				big.NewInt(100_000_000),
				simcontract.CallableCluster{
					ValidatorCount:  1,
					NetworkFeeIndex: 1,
					Index:           2,
					Active:          true,
					Balance:         big.NewInt(100_000_000),
				})
			require.NoError(t, err)
			sim.Commit()

			block = nextEventBlock()
			require.Equal(t, ethcommon.HexToHash("0x48a3ea0796746043948f6341d17ff8200937b99262a0b48c2663b951ed7114e5"), block.Logs[0].Topics[0])

			eventsCh = make(chan executionclient.BlockLogs)
			go func() {
				defer close(eventsCh)
				eventsCh <- block
			}()

			lastProcessedBlock, _, err = eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
			require.NoError(t, err)
			require.Equal(t, blockNum+1, lastProcessedBlock)
			blockNum++

			requireKeyManagerDataToNotExist(t, eh, 1, validatorData2)

			// Check that validator was not registered,
			shares = eh.nodeStorage.Shares().List(nil)
			require.Equal(t, 1, len(shares))
			// but nonce was bumped even the event is malformed!
			nonce, err = eh.nodeStorage.GetNextNonce(nil, testAddr)
			require.NoError(t, err)
			require.Equal(t, registrystorage.Nonce(2), nonce)
		})

		// Length of the shares []byte is correct; nonce is bumped; validator is added
		// slashing protection data is correct
		t.Run("test validator 1 doesnt check validator's 4 share", func(t *testing.T) {
			malformedSharesData := sharesData2[:]
			// Corrupt the encrypted last share key of the 4th operator
			malformedSharesData[len(malformedSharesData)-1] ^= 1

			// Call the contract method
			_, err = boundContract.RegisterValidator(
				auth,
				validatorData2.masterPubKey.Serialize(),
				[]uint64{1, 2, 3, 4},
				malformedSharesData,
				big.NewInt(100_000_000),
				simcontract.CallableCluster{
					ValidatorCount:  1,
					NetworkFeeIndex: 1,
					Index:           2,
					Active:          true,
					Balance:         big.NewInt(100_000_000),
				})
			require.NoError(t, err)
			sim.Commit()

			block = nextEventBlock()
			require.Equal(t, ethcommon.HexToHash("0x48a3ea0796746043948f6341d17ff8200937b99262a0b48c2663b951ed7114e5"), block.Logs[0].Topics[0])

			eventsCh = make(chan executionclient.BlockLogs)
			go func() {
				defer close(eventsCh)
				eventsCh <- block
			}()

			lastProcessedBlock, _, err = eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
			require.NoError(t, err)
			require.Equal(t, blockNum+1, lastProcessedBlock)
			blockNum++

			requireKeyManagerDataToExist(t, eh, 2, validatorData2)

			// Check that validator was registered for op1,
			shares = eh.nodeStorage.Shares().List(nil)
			require.Equal(t, 2, len(shares))
			// and nonce was bumped
			nonce, err = eh.nodeStorage.GetNextNonce(nil, testAddr)
			require.NoError(t, err)
			require.Equal(t, registrystorage.Nonce(3), nonce)
		})

		// Share for 1st operator is malformed; check nonce is bumped correctly; validator wasn't added
		// slashing protection data is not added
		t.Run("test malformed ValidatorAdded and nonce is bumped", func(t *testing.T) {
			malformedSharesData := sharesData3[:]

			operatorCount := len(ops)
			signatureOffset := phase0.SignatureLength
			pubKeysOffset := phase0.PublicKeyLength*operatorCount + signatureOffset

			// Corrupt the encrypted share key of the operator 1
			malformedSharesData[pubKeysOffset+encryptedKeyLength-1] ^= 1

			// Call the contract method
			_, err = boundContract.RegisterValidator(
				auth,
				validatorData3.masterPubKey.Serialize(),
				[]uint64{1, 2, 3, 4},
				malformedSharesData,
				big.NewInt(100_000_000),
				simcontract.CallableCluster{
					ValidatorCount:  1,
					NetworkFeeIndex: 1,
					Index:           2,
					Active:          true,
					Balance:         big.NewInt(100_000_000),
				})
			require.NoError(t, err)
			sim.Commit()

			block = nextEventBlock()
			require.Equal(t, ethcommon.HexToHash("0x48a3ea0796746043948f6341d17ff8200937b99262a0b48c2663b951ed7114e5"), block.Logs[0].Topics[0])

			eventsCh = make(chan executionclient.BlockLogs)
			go func() {
				defer close(eventsCh)
				eventsCh <- block
			}()

			lastProcessedBlock, _, err = eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
			require.NoError(t, err)
			require.Equal(t, blockNum+1, lastProcessedBlock)
			blockNum++

			requireKeyManagerDataToNotExist(t, eh, 2, validatorData3)

			// Check that validator was not registered
			shares = eh.nodeStorage.Shares().List(nil)
			require.Equal(t, 2, len(shares))
			// and nonce was bumped
			nonce, err = eh.nodeStorage.GetNextNonce(nil, testAddr)
			require.NoError(t, err)
			require.Equal(t, registrystorage.Nonce(4), nonce)
		})

		// Correct event; check nonce is bumped correctly; validator is added
		// slashing protection data is correct
		t.Run("test correct ValidatorAdded again and nonce is bumped", func(t *testing.T) {
			// regenerate with updated nonce
			sharesData3, err = generateSharesData(validatorData3, ops, testAddr, 4)
			require.NoError(t, err)
			// Call the contract method
			_, err = boundContract.RegisterValidator(
				auth,
				validatorData3.masterPubKey.Serialize(),
				[]uint64{1, 2, 3, 4},
				sharesData3,
				big.NewInt(100_000_000),
				simcontract.CallableCluster{
					ValidatorCount:  1,
					NetworkFeeIndex: 1,
					Index:           2,
					Active:          true,
					Balance:         big.NewInt(100_000_000),
				})
			require.NoError(t, err)
			sim.Commit()

			block = nextEventBlock()
			require.Equal(t, ethcommon.HexToHash("0x48a3ea0796746043948f6341d17ff8200937b99262a0b48c2663b951ed7114e5"), block.Logs[0].Topics[0])

			eventsCh = make(chan executionclient.BlockLogs)
			go func() {
				defer close(eventsCh)
				eventsCh <- block
			}()

			validator3StampedFrom = netCfgVarEpoch.EstimatedCurrentSlot()
			lastProcessedBlock, _, err = eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
			require.NoError(t, err)
			require.Equal(t, blockNum+1, lastProcessedBlock)
			blockNum++
			validator3StampedTo = netCfgVarEpoch.EstimatedCurrentSlot()

			requireKeyManagerDataToExist(t, eh, 3, validatorData3)

			// Check that validator was registered
			shares = eh.nodeStorage.Shares().List(nil)
			require.Equal(t, 3, len(shares))
			// and nonce was bumped
			nonce, err = eh.nodeStorage.GetNextNonce(nil, testAddr)
			require.NoError(t, err)
			require.Equal(t, registrystorage.Nonce(5), nonce)
		})

		t.Run("test correct ValidatorAdded again and nonce is bumped with another owner", func(t *testing.T) {
			validatorData4, err := createNewValidator(ops)
			require.NoError(t, err)
			authTestAddr2, _ := bind.NewKeyedTransactorWithChainID(wrongPk, big.NewInt(1337))

			sharesData4, err := generateSharesData(validatorData4, ops, testAddr2, 0)
			require.NoError(t, err)
			// Call the contract method
			_, err = boundContract.RegisterValidator(
				authTestAddr2,
				validatorData4.masterPubKey.Serialize(),
				[]uint64{1, 2, 3, 4},
				sharesData4,
				big.NewInt(100_000_000),
				simcontract.CallableCluster{
					ValidatorCount:  1,
					NetworkFeeIndex: 1,
					Index:           2,
					Active:          true,
					Balance:         big.NewInt(100_000_000),
				})
			require.NoError(t, err)
			sim.Commit()

			block = nextEventBlock()
			require.Equal(t, ethcommon.HexToHash("0x48a3ea0796746043948f6341d17ff8200937b99262a0b48c2663b951ed7114e5"), block.Logs[0].Topics[0])

			eventsCh = make(chan executionclient.BlockLogs)
			go func() {
				defer close(eventsCh)
				eventsCh <- block
			}()

			lastProcessedBlock, _, err = eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
			require.NoError(t, err)
			require.Equal(t, blockNum+1, lastProcessedBlock)
			blockNum++

			requireKeyManagerDataToExist(t, eh, 4, validatorData4)

			// Check that validator was registered
			shares = eh.nodeStorage.Shares().List(nil)
			require.Equal(t, 4, len(shares))
			// and nonce was bumped
			nonce, err = eh.nodeStorage.GetNextNonce(nil, testAddr2)
			require.NoError(t, err)
			// Check that nonces are not intertwined between different owner accounts!
			require.Equal(t, registrystorage.Nonce(1), nonce)
		})
	})

	t.Run("test ValidatorExited event handling", func(t *testing.T) {
		// Must throw error "malformed event: could not find validator share"
		t.Run("ValidatorExited incorrect event public key", func(t *testing.T) {
			pk := validatorData1.masterPubKey.Serialize()
			// Corrupt the public key
			pk[len(pk)-1] ^= 1

			_, err = boundContract.ExitValidator(
				auth,
				pk,
				[]uint64{1, 2, 3, 4},
			)
			require.NoError(t, err)
			sim.Commit()

			block := nextEventBlock()
			require.Equal(t, ethcommon.HexToHash("0xb4b20ffb2eb1f020be3df600b2287914f50c07003526d3a9d89a9dd12351828c"), block.Logs[0].Topics[0])

			eventsCh := make(chan executionclient.BlockLogs)
			go func() {
				defer close(eventsCh)
				eventsCh <- block
			}()

			lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
			require.Equal(t, blockNum+1, lastProcessedBlock)
			require.NoError(t, err)
			blockNum++
		})

		t.Run("ValidatorExited incorrect owner address", func(t *testing.T) {
			wrongAuth, _ := bind.NewKeyedTransactorWithChainID(wrongPk, big.NewInt(1337))

			_, err = boundContract.ExitValidator(
				wrongAuth,
				validatorData1.masterPubKey.Serialize(),
				[]uint64{1, 2, 3, 4},
			)
			require.NoError(t, err)
			sim.Commit()

			block := nextEventBlock()
			require.Equal(t, ethcommon.HexToHash("0xb4b20ffb2eb1f020be3df600b2287914f50c07003526d3a9d89a9dd12351828c"), block.Logs[0].Topics[0])

			eventsCh := make(chan executionclient.BlockLogs)
			go func() {
				defer close(eventsCh)
				eventsCh <- block
			}()

			lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
			require.Equal(t, blockNum+1, lastProcessedBlock)
			require.NoError(t, err)
			blockNum++
		})

		// Receive event, unmarshall, parse, check parse event is not nil or with an error,
		// public key is correct, owner is correct, operator ids are correct
		t.Run("ValidatorExited happy flow", func(t *testing.T) {
			valPubKey := validatorData1.masterPubKey.Serialize()
			// Check the validator's shares are present in the state before removing
			valShare, exists := eh.nodeStorage.Shares().Get(nil, valPubKey)
			require.True(t, exists)
			require.NotNil(t, valShare)
			valShare.ValidatorIndex = 1
			valShare.ActivationEpoch = 0
			valShare.ExitEpoch = goclient.FarFutureEpoch
			valShare.Status = eth2apiv1.ValidatorStateActiveOngoing
			err := eh.nodeStorage.Shares().Save(nil, valShare)
			require.NoError(t, err)
			requireKeyManagerDataToExist(t, eh, 4, validatorData1)

			_, err = boundContract.ExitValidator(
				auth,
				validatorData1.masterPubKey.Serialize(),
				[]uint64{1, 2, 3, 4},
			)
			require.NoError(t, err)
			sim.Commit()

			block := nextEventBlock()
			require.Equal(t, ethcommon.HexToHash("0xb4b20ffb2eb1f020be3df600b2287914f50c07003526d3a9d89a9dd12351828c"), block.Logs[0].Topics[0])

			eventsCh := make(chan executionclient.BlockLogs)
			go func() {
				defer close(eventsCh)
				eventsCh <- block
			}()

			lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
			require.Equal(t, blockNum+1, lastProcessedBlock)
			require.NoError(t, err)
			blockNum++

			// Check the validator is in the validator shares storage.
			shares := eh.nodeStorage.Shares().List(nil)
			require.Equal(t, 4, len(shares))
			valShare, exists = eh.nodeStorage.Shares().Get(nil, valPubKey)
			require.True(t, exists)
			require.NotNil(t, valShare)
		})
	})

	t.Run("test ValidatorRemoved event handling", func(t *testing.T) {
		// Must throw error "malformed event: could not find validator share"
		t.Run("ValidatorRemoved incorrect event public key", func(t *testing.T) {
			pk := validatorData1.masterPubKey.Serialize()
			// Corrupt the public key
			pk[len(pk)-1] ^= 1

			_, err = boundContract.RemoveValidator(
				auth,
				pk,
				[]uint64{1, 2, 3, 4},
				simcontract.CallableCluster{
					ValidatorCount:  1,
					NetworkFeeIndex: 1,
					Index:           2,
					Active:          true,
					Balance:         big.NewInt(100_000_000),
				})
			require.NoError(t, err)
			sim.Commit()

			block := nextEventBlock()
			require.Equal(t, ethcommon.HexToHash("0xccf4370403e5fbbde0cd3f13426479dcd8a5916b05db424b7a2c04978cf8ce6e"), block.Logs[0].Topics[0])

			eventsCh := make(chan executionclient.BlockLogs)
			go func() {
				defer close(eventsCh)
				eventsCh <- block
			}()

			lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
			require.Equal(t, blockNum+1, lastProcessedBlock)
			require.NoError(t, err)
			blockNum++

			// Check the validator's shares are still present in the state after incorrect ValidatorRemoved event
			valShare, exists := eh.nodeStorage.Shares().Get(nil, validatorData1.masterPubKey.Serialize())
			require.True(t, exists)
			require.NotNil(t, valShare)
		})

		t.Run("ValidatorRemoved incorrect owner address", func(t *testing.T) {
			wrongAuth, _ := bind.NewKeyedTransactorWithChainID(wrongPk, big.NewInt(1337))

			_, err = boundContract.RemoveValidator(
				wrongAuth,
				validatorData1.masterPubKey.Serialize(),
				[]uint64{1, 2, 3, 4},
				simcontract.CallableCluster{
					ValidatorCount:  1,
					NetworkFeeIndex: 1,
					Index:           2,
					Active:          true,
					Balance:         big.NewInt(100_000_000),
				})
			require.NoError(t, err)
			sim.Commit()

			block := nextEventBlock()
			require.Equal(t, ethcommon.HexToHash("0xccf4370403e5fbbde0cd3f13426479dcd8a5916b05db424b7a2c04978cf8ce6e"), block.Logs[0].Topics[0])

			eventsCh := make(chan executionclient.BlockLogs)
			go func() {
				defer close(eventsCh)
				eventsCh <- block
			}()

			lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
			require.Equal(t, blockNum+1, lastProcessedBlock)
			require.NoError(t, err)
			blockNum++

			// Check the validator's shares are still present in the state after incorrect ValidatorRemoved event
			valShare, exists := eh.nodeStorage.Shares().Get(nil, validatorData1.masterPubKey.Serialize())
			require.True(t, exists)
			require.NotNil(t, valShare)
		})

		// Receive event, unmarshall, parse, check parse event is not nil or with an error,
		// public key is correct, owner is correct, operator ids are correct
		// event handler's own operator is responsible for removed validator
		t.Run("ValidatorRemoved happy flow", func(t *testing.T) {
			valPubKey := validatorData1.masterPubKey.Serialize()
			// Check the validator's shares are present in the state before removing
			valShare, exists := eh.nodeStorage.Shares().Get(nil, valPubKey)
			require.True(t, exists)
			require.NotNil(t, valShare)
			requireKeyManagerDataToExist(t, eh, 4, validatorData1)

			_, err = boundContract.RemoveValidator(
				auth,
				validatorData1.masterPubKey.Serialize(),
				[]uint64{1, 2, 3, 4},
				simcontract.CallableCluster{
					ValidatorCount:  1,
					NetworkFeeIndex: 1,
					Index:           2,
					Active:          true,
					Balance:         big.NewInt(100_000_000),
				})
			require.NoError(t, err)
			sim.Commit()

			block := nextEventBlock()
			require.Equal(t, ethcommon.HexToHash("0xccf4370403e5fbbde0cd3f13426479dcd8a5916b05db424b7a2c04978cf8ce6e"), block.Logs[0].Topics[0])

			eventsCh := make(chan executionclient.BlockLogs)
			go func() {
				defer close(eventsCh)
				eventsCh <- block
			}()

			lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
			require.Equal(t, blockNum+1, lastProcessedBlock)
			require.NoError(t, err)
			blockNum++

			// Check the validator was removed from the validator shares storage.
			shares := eh.nodeStorage.Shares().List(nil)
			require.Equal(t, 3, len(shares))
			valShare, exists = eh.nodeStorage.Shares().Get(nil, valPubKey)
			require.False(t, exists)
			require.Nil(t, valShare)
			requireShareRemovedButSlashingDataKept(t, eh, 3, validatorData1)
		})
	})

	// Receive event, unmarshall, parse, check parse event is not nil or with an error, owner is correct, operator ids are correct
	// slashing protection data is not deleted
	t.Run("test ClusterLiquidated event handle", func(t *testing.T) {
		_, err = boundContract.Liquidate(
			auth,
			testAddr,
			[]uint64{1, 2, 3, 4},
			simcontract.CallableCluster{
				ValidatorCount:  1,
				NetworkFeeIndex: 1,
				Index:           1,
				Active:          true,
				Balance:         big.NewInt(100_000_000),
			})
		require.NoError(t, err)
		sim.Commit()

		block := nextEventBlock()
		require.Equal(t, ethcommon.HexToHash("0x1fce24c373e07f89214e9187598635036111dbb363e99f4ce498488cdc66e688"), block.Logs[0].Topics[0])

		eventsCh := make(chan executionclient.BlockLogs)
		go func() {
			defer close(eventsCh)
			eventsCh <- block
		}()

		// Using validator 2 because we've removed validator 1 in ValidatorRemoved tests. This one has to be in the state
		valPubKey := validatorData2.masterPubKey.Serialize()

		share, exists := eh.nodeStorage.Shares().Get(nil, valPubKey)
		require.True(t, exists)
		require.NotNil(t, share)
		require.False(t, share.Liquidated)

		lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
		require.Equal(t, blockNum+1, lastProcessedBlock)
		require.NoError(t, err)
		blockNum++

		share, exists = eh.nodeStorage.Shares().Get(nil, valPubKey)
		require.True(t, exists)
		require.NotNil(t, share)
		require.True(t, share.Liquidated)
		// check that slashing data was not deleted
		sharePubKey := validatorData3.operatorsShares[0].sec.GetPublicKey().Serialize()
		highestAttestation, found, err := eh.keyManager.(*ekm.LocalKeyManager).RetrieveHighestAttestation(phase0.BLSPubKey(sharePubKey))
		require.NoError(t, err)
		require.True(t, found)
		require.NotNil(t, highestAttestation)

		highestProposal, found, err := eh.keyManager.(*ekm.LocalKeyManager).RetrieveHighestProposal(phase0.BLSPubKey(sharePubKey))
		require.NoError(t, err)
		require.True(t, found)
		// The window was stamped back in the "ValidatorAdded again and nonce is bumped" subtest;
		// liquidation must not touch the slashing-protection data, so it must still fall inside it.
		requireSlashingProtectionStampInWindow(t, netCfgVarEpoch, highestAttestation, highestProposal, validator3StampedFrom, validator3StampedTo)
	})

	// Receive event, unmarshall, parse, check parse event is not nil or with an error, owner is correct, operator ids are correct
	// **  storedEpoch = max(nextEpoch, storedEpoch)  **
	// Validate that slashing protection data stored epoch is nextEpoch and NOT storedEpoch
	t.Run("test ClusterReactivated event handle", func(t *testing.T) {
		_, err = boundContract.Reactivate(
			auth,
			[]uint64{1, 2, 3, 4},
			big.NewInt(100_000_000),
			simcontract.CallableCluster{
				ValidatorCount:  1,
				NetworkFeeIndex: 1,
				Index:           1,
				Active:          true,
				Balance:         big.NewInt(100_000_000),
			})
		require.NoError(t, err)
		sim.Commit()

		block := nextEventBlock()
		require.Equal(t, ethcommon.HexToHash("0xc803f8c01343fcdaf32068f4c283951623ef2b3fa0c547551931356f456b6859"), block.Logs[0].Topics[0])

		eventsCh := make(chan executionclient.BlockLogs)
		go func() {
			defer close(eventsCh)
			eventsCh <- block
		}()

		netCfgVarEpoch.GenesisTime = time.Now().Add(-1000 * netCfgVarEpoch.SlotDuration)

		stampedFrom := netCfgVarEpoch.EstimatedCurrentSlot()
		lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
		require.Equal(t, blockNum+1, lastProcessedBlock)
		require.NoError(t, err)
		stampedTo := netCfgVarEpoch.EstimatedCurrentSlot()

		// check that slashing data was bumped
		sharePubKey := validatorData3.operatorsShares[0].sec.GetPublicKey().Serialize()
		highestAttestation, found, err := eh.keyManager.(*ekm.LocalKeyManager).RetrieveHighestAttestation(phase0.BLSPubKey(sharePubKey))
		require.NoError(t, err)
		require.True(t, found)
		require.NotNil(t, highestAttestation)

		highestProposal, found, err := eh.keyManager.(*ekm.LocalKeyManager).RetrieveHighestProposal(phase0.BLSPubKey(sharePubKey))
		require.NoError(t, err)
		require.True(t, found)
		requireSlashingProtectionStampInWindow(t, netCfgVarEpoch, highestAttestation, highestProposal, stampedFrom, stampedTo)

		blockNum++
	})

	// Liquidated event is far in the future
	// in order to simulate stored far in the future slashing protection data
	t.Run("test ClusterLiquidated event handle - far in the future", func(t *testing.T) {
		_, err = boundContract.Liquidate(
			auth,
			testAddr,
			[]uint64{1, 2, 3, 4},
			simcontract.CallableCluster{
				ValidatorCount:  1,
				NetworkFeeIndex: 1,
				Index:           1,
				Active:          true,
				Balance:         big.NewInt(100_000_000),
			})
		require.NoError(t, err)
		sim.Commit()

		block := nextEventBlock()
		require.Equal(t, ethcommon.HexToHash("0x1fce24c373e07f89214e9187598635036111dbb363e99f4ce498488cdc66e688"), block.Logs[0].Topics[0])

		eventsCh := make(chan executionclient.BlockLogs)
		go func() {
			defer close(eventsCh)
			eventsCh <- block
		}()

		lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
		require.Equal(t, blockNum+1, lastProcessedBlock)
		require.NoError(t, err)
		blockNum++
	})

	// Reactivate event
	// **  storedEpoch = max(nextEpoch, storedEpoch)  **
	// Validate that slashing protection data stored epoch is storedEpoch and NOT nextEpoch
	t.Run("test ClusterReactivated event handle - far in the future", func(t *testing.T) {
		_, err = boundContract.Reactivate(
			auth,
			[]uint64{1, 2, 3, 4},
			big.NewInt(100_000_000),
			simcontract.CallableCluster{
				ValidatorCount:  1,
				NetworkFeeIndex: 1,
				Index:           1,
				Active:          true,
				Balance:         big.NewInt(100_000_000),
			})
		require.NoError(t, err)
		sim.Commit()

		block := nextEventBlock()
		require.Equal(t, ethcommon.HexToHash("0xc803f8c01343fcdaf32068f4c283951623ef2b3fa0c547551931356f456b6859"), block.Logs[0].Topics[0])

		eventsCh := make(chan executionclient.BlockLogs)
		go func() {
			defer close(eventsCh)
			eventsCh <- block
		}()

		// Using validator 2 because we've removed validator 1 in ValidatorRemoved tests
		valPubKey := validatorData2.masterPubKey.Serialize()

		share, exists := eh.nodeStorage.Shares().Get(nil, valPubKey)
		require.True(t, exists)
		require.NotNil(t, share)
		require.True(t, share.Liquidated)
		netCfgVarEpoch.GenesisTime = time.Now().Add(-100 * netCfgVarEpoch.SlotDuration)

		lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
		require.Equal(t, blockNum+1, lastProcessedBlock)
		require.NoError(t, err)

		// check that slashing data is greater than current epoch
		sharePubKey := validatorData3.operatorsShares[0].sec.GetPublicKey().Serialize()
		highestAttestation, found, err := eh.keyManager.(*ekm.LocalKeyManager).RetrieveHighestAttestation(phase0.BLSPubKey(sharePubKey))
		require.NoError(t, err)
		require.True(t, found)
		require.NotNil(t, highestAttestation)
		require.Greater(t, highestAttestation.Source.Epoch, netCfgVarEpoch.EstimatedEpochAtSlot(netCfgVarEpoch.EstimatedCurrentSlot())-1)
		require.Greater(t, highestAttestation.Target.Epoch, netCfgVarEpoch.EstimatedEpochAtSlot(netCfgVarEpoch.EstimatedCurrentSlot()))

		highestProposal, found, err := eh.keyManager.(*ekm.LocalKeyManager).RetrieveHighestProposal(phase0.BLSPubKey(sharePubKey))
		require.NoError(t, err)
		require.True(t, found)
		require.Greater(t, highestProposal, netCfgVarEpoch.EstimatedCurrentSlot())

		blockNum++

		share, exists = eh.nodeStorage.Shares().Get(nil, valPubKey)
		require.True(t, exists)
		require.NotNil(t, share)
		require.False(t, share.Liquidated)
	})

	// Receive event, unmarshall, parse, check parse event is not nil or with an error, owner is correct, fee recipient is correct
	t.Run("test FeeRecipientAddressUpdated event handle", func(t *testing.T) {
		_, err = boundContract.SetFeeRecipientAddress(
			auth,
			testAddr2,
		)
		require.NoError(t, err)
		sim.Commit()

		block := nextEventBlock()
		require.Equal(t, ethcommon.HexToHash("0x259235c230d57def1521657e7c7951d3b385e76193378bc87ef6b56bc2ec3548"), block.Logs[0].Topics[0])

		eventsCh := make(chan executionclient.BlockLogs)
		go func() {
			defer close(eventsCh)
			eventsCh <- block
		}()

		lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
		require.Equal(t, blockNum+1, lastProcessedBlock)
		require.NoError(t, err)
		blockNum++
		// Check if the fee recipient was updated
		feeRecipient, err := eh.nodeStorage.GetFeeRecipient(testAddr)
		require.NoError(t, err)
		require.Equal(t, testAddr2.Bytes(), feeRecipient[:])

		// The change is recorded at its block's timestamp (SIP-94 §5): a cutoff before the block still
		// reads the earlier value, the owner's own address.
		header, err := client.HeaderByNumber(ctx, new(big.Int).SetUint64(block.BlockNumber))
		require.NoError(t, err)
		eh.nodeStorage.SetFeeRecipientEventCoverage(header.Time + 1)
		feeRecipient, err = eh.nodeStorage.GetFeeRecipientAt(testAddr, header.Time)
		require.NoError(t, err)
		require.Equal(t, testAddr2.Bytes(), feeRecipient[:])
		feeRecipient, err = eh.nodeStorage.GetFeeRecipientAt(testAddr, header.Time-1)
		require.NoError(t, err)
		require.Equal(t, testAddr.Bytes(), feeRecipient[:])
	})

	// DO / UNDO in one block tests
	t.Run("test DO / UNDO in one block", func(t *testing.T) {
		t.Run("test OperatorAdded + OperatorRemoved events handling", func(t *testing.T) {
			// There are 5 ops before the test running
			// Check that there is no registered operators
			operators, err := eh.nodeStorage.ListOperators(nil, 0, 0)
			require.NoError(t, err)
			require.Equal(t, operatorsCount, uint64(len(operators)))

			tmpOps, err := createOperators(1, operatorsCount)
			require.NoError(t, err)
			operatorsCount++
			op := tmpOps[0]

			encodedPubKey, err := op.privateKey.Public().Base64()
			require.NoError(t, err)

			// Call the RegisterOperator contract method
			packedOperatorPubKey, err := eventparser.PackOperatorPublicKey(encodedPubKey)
			require.NoError(t, err)
			_, err = boundContract.RegisterOperator(auth, packedOperatorPubKey, big.NewInt(100_000_000))
			require.NoError(t, err)

			// Call the OperatorRemoved contract method
			_, err = boundContract.RemoveOperator(auth, op.id)
			require.NoError(t, err)

			sim.Commit()

			block := nextEventBlock()
			require.Equal(t, ethcommon.HexToHash("0xd839f31c14bd632f424e307b36abff63ca33684f77f28e35dc13718ef338f7f4"), block.Logs[0].Topics[0])
			require.Equal(t, ethcommon.HexToHash("0x0e0ba6c2b04de36d6d509ec5bd155c43a9fe862f8052096dd54f3902a74cca3e"), block.Logs[1].Topics[0])

			eventsCh := make(chan executionclient.BlockLogs)
			go func() {
				defer close(eventsCh)
				eventsCh <- block
			}()

			// Handle the event
			lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
			require.Equal(t, blockNum+1, lastProcessedBlock)
			require.NoError(t, err)
			blockNum++

			// #TODO: Fails until we fix the OperatorAdded: handlers.go #108
			// Check storage for the new operators
			//operators, err = eh.nodeStorage.ListOperators(nil, 0, 0)
			//require.NoError(t, err)
			//require.Equal(t, operatorsCount-1, uint64(len(operators)))
			//
			//_, found, err := eh.nodeStorage.GetOperatorData(nil, op.id)
			//require.NoError(t, err)
			//require.False(t, found)
		})

		t.Run("test ValidatorAdded + ValidatorRemoved events handling", func(t *testing.T) {
			shares := eh.nodeStorage.Shares().List(nil)
			sharesCountBeforeTest := len(shares)

			validatorData4, err := createNewValidator(ops)
			require.NoError(t, err)

			currentNonce, err := eh.nodeStorage.GetNextNonce(nil, testAddr)
			require.NoError(t, err)

			sharesData4, err := generateSharesData(validatorData4, ops, testAddr, int(currentNonce))
			require.NoError(t, err)

			valPubKey := validatorData4.masterPubKey.Serialize()
			valShare, exists := eh.nodeStorage.Shares().Get(nil, valPubKey)
			require.False(t, exists)
			require.Nil(t, valShare)

			// Call the contract method
			_, err = boundContract.RegisterValidator(
				auth,
				validatorData4.masterPubKey.Serialize(),
				[]uint64{1, 2, 3, 4},
				sharesData4,
				big.NewInt(100_000_000),
				simcontract.CallableCluster{
					ValidatorCount:  1,
					NetworkFeeIndex: 1,
					Index:           2,
					Active:          true,
					Balance:         big.NewInt(100_000_000),
				})
			require.NoError(t, err)

			_, err = boundContract.RemoveValidator(
				auth,
				valPubKey,
				[]uint64{1, 2, 3, 4},
				simcontract.CallableCluster{
					ValidatorCount:  1,
					NetworkFeeIndex: 1,
					Index:           2,
					Active:          true,
					Balance:         big.NewInt(100_000_000),
				})

			require.NoError(t, err)

			sim.Commit()

			block := nextEventBlock()
			require.Equal(t, ethcommon.HexToHash("0x48a3ea0796746043948f6341d17ff8200937b99262a0b48c2663b951ed7114e5"), block.Logs[0].Topics[0])
			require.Equal(t, ethcommon.HexToHash("0xccf4370403e5fbbde0cd3f13426479dcd8a5916b05db424b7a2c04978cf8ce6e"), block.Logs[1].Topics[0])

			eventsCh := make(chan executionclient.BlockLogs)
			go func() {
				defer close(eventsCh)
				eventsCh <- block
			}()

			lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
			require.Equal(t, blockNum+1, lastProcessedBlock)
			require.NoError(t, err)
			blockNum++

			valShare, exists = eh.nodeStorage.Shares().Get(nil, valPubKey)
			require.False(t, exists)
			require.Nil(t, valShare)

			// Check that validator was registered
			shares = eh.nodeStorage.Shares().List(nil)
			require.Equal(t, sharesCountBeforeTest, len(shares))
			// and nonce was bumped
			nonce, err := eh.nodeStorage.GetNextNonce(nil, testAddr)
			require.NoError(t, err)
			require.Equal(t, currentNonce+1, nonce)
		})

		t.Run("test ClusterLiquidated + ClusterReactivated events handling", func(t *testing.T) {
			// Using validator 2 because we've removed validator 1 in ValidatorRemoved tests
			valPubKey := validatorData2.masterPubKey.Serialize()
			share, exists := eh.nodeStorage.Shares().Get(nil, valPubKey)
			require.True(t, exists)
			require.NotNil(t, share)
			require.False(t, share.Liquidated)
			_, err = boundContract.Liquidate(
				auth,
				testAddr,
				[]uint64{1, 2, 3, 4},
				simcontract.CallableCluster{
					ValidatorCount:  1,
					NetworkFeeIndex: 1,
					Index:           1,
					Active:          true,
					Balance:         big.NewInt(100_000_000),
				})
			require.NoError(t, err)

			_, err = boundContract.Reactivate(
				auth,
				[]uint64{1, 2, 3, 4},
				big.NewInt(100_000_000),
				simcontract.CallableCluster{
					ValidatorCount:  1,
					NetworkFeeIndex: 1,
					Index:           1,
					Active:          true,
					Balance:         big.NewInt(100_000_000),
				})
			require.NoError(t, err)

			sim.Commit()

			block := nextEventBlock()
			require.Equal(t, ethcommon.HexToHash("0x1fce24c373e07f89214e9187598635036111dbb363e99f4ce498488cdc66e688"), block.Logs[0].Topics[0])
			require.Equal(t, ethcommon.HexToHash("0xc803f8c01343fcdaf32068f4c283951623ef2b3fa0c547551931356f456b6859"), block.Logs[1].Topics[0])

			eventsCh := make(chan executionclient.BlockLogs)
			go func() {
				defer close(eventsCh)
				eventsCh <- block
			}()

			lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
			require.Equal(t, blockNum+1, lastProcessedBlock)
			require.NoError(t, err)
			blockNum++

			share, exists = eh.nodeStorage.Shares().Get(nil, valPubKey)
			require.True(t, exists)
			require.NotNil(t, share)
			require.False(t, share.Liquidated)
		})
	})

	t.Run("test OperatorRemoved event handle", func(t *testing.T) {
		// Should return MalformedEventError and no changes to the state
		t.Run("test OperatorRemoved incorrect operator ID", func(t *testing.T) {
			// Call the contract method
			_, err = boundContract.RemoveOperator(auth, 100500)
			require.NoError(t, err)
			sim.Commit()

			block := nextEventBlock()
			require.Equal(t, ethcommon.HexToHash("0x0e0ba6c2b04de36d6d509ec5bd155c43a9fe862f8052096dd54f3902a74cca3e"), block.Logs[0].Topics[0])

			eventsCh := make(chan executionclient.BlockLogs)
			go func() {
				defer close(eventsCh)
				eventsCh <- block
			}()

			// Check that there is 1 registered operator
			operators, err := eh.nodeStorage.ListOperators(nil, 0, 0)
			require.NoError(t, err)
			require.Equal(t, len(ops), len(operators))

			// Handle the event
			lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
			require.Equal(t, blockNum+1, lastProcessedBlock)
			require.NoError(t, err)
			blockNum++

			// Check if the operator wasn't removed successfully
			operators, err = eh.nodeStorage.ListOperators(nil, 0, 0)
			require.NoError(t, err)
			require.Equal(t, len(ops), len(operators))
		})

		// Receive event, unmarshall, parse, check parse event is not nil or with error, operator id is correct
		t.Run("test OperatorRemoved happy flow", func(t *testing.T) {
			// Prepare a new operator to remove it later in this test
			op, err := createOperators(1, operatorsCount)
			require.NoError(t, err)
			operatorsCount++

			encodedPubKey, err := op[0].privateKey.Public().Base64()
			require.NoError(t, err)

			// Call the contract method
			packedOperatorPubKey, err := eventparser.PackOperatorPublicKey(encodedPubKey)
			require.NoError(t, err)
			_, err = boundContract.RegisterOperator(auth, packedOperatorPubKey, big.NewInt(100_000_000))
			require.NoError(t, err)

			sim.Commit()

			block := nextEventBlock()
			require.Equal(t, ethcommon.HexToHash("0xd839f31c14bd632f424e307b36abff63ca33684f77f28e35dc13718ef338f7f4"), block.Logs[0].Topics[0])

			eventsCh := make(chan executionclient.BlockLogs)
			go func() {
				defer close(eventsCh)
				eventsCh <- block
			}()

			// Check that there is no registered operators
			operators, err := eh.nodeStorage.ListOperators(nil, 0, 0)
			require.NoError(t, err)
			require.Equal(t, len(ops), len(operators))

			// Handle OperatorAdded event
			lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
			require.Equal(t, blockNum+1, lastProcessedBlock)
			require.NoError(t, err)
			blockNum++
			// Check storage for the new operator
			operators, err = eh.nodeStorage.ListOperators(nil, 0, 0)
			require.NoError(t, err)
			require.Equal(t, len(ops)+1, len(operators))

			// Now start the OperatorRemoved event handling
			// Call the contract method
			_, err = boundContract.RemoveOperator(auth, 4)
			require.NoError(t, err)
			sim.Commit()

			block = nextEventBlock()
			require.Equal(t, ethcommon.HexToHash("0x0e0ba6c2b04de36d6d509ec5bd155c43a9fe862f8052096dd54f3902a74cca3e"), block.Logs[0].Topics[0])

			eventsCh = make(chan executionclient.BlockLogs)
			go func() {
				defer close(eventsCh)
				eventsCh <- block
			}()

			operators, err = eh.nodeStorage.ListOperators(nil, 0, 0)
			require.NoError(t, err)
			require.Equal(t, len(ops)+1, len(operators))

			// Handle OperatorRemoved event
			lastProcessedBlock, _, err = eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
			require.Equal(t, blockNum+1, lastProcessedBlock)
			require.NoError(t, err)
			blockNum++

			// List operators and check that the operator was removed
			operators, err = eh.nodeStorage.ListOperators(nil, 0, 0)
			require.NoError(t, err)
			require.Equal(t, len(ops), len(operators))

			// Check that the operator was removed
			_, found, err := eh.nodeStorage.GetOperatorData(nil, 4)
			require.NoError(t, err)
			require.False(t, found)
		})
	})
}

func TestHandleBlockEventsStreamReturnsErrInferiorBlock(t *testing.T) {
	logger, err := zap.NewDevelopment()
	require.NoError(t, err)

	ctx := t.Context()
	ops, err := createOperators(1, 0)
	require.NoError(t, err)

	eh, _, err := setupEventHandler(t, ctx, logger, networkconfig.TestNetwork, ops[0], false)
	require.NoError(t, err)

	err = eh.nodeStorage.SaveLastProcessedBlock(nil, big.NewInt(10))
	require.NoError(t, err)

	eventsCh := make(chan executionclient.BlockLogs)
	go func() {
		defer close(eventsCh)
		eventsCh <- executionclient.BlockLogs{BlockNumber: 9}
	}()

	lastProcessedBlock, progressed, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
	require.ErrorIs(t, err, ErrInferiorBlock)
	require.Zero(t, lastProcessedBlock)
	require.False(t, progressed)

	storedLastProcessedBlock, found, err := eh.nodeStorage.GetLastProcessedBlock(nil)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, uint64(10), storedLastProcessedBlock.Uint64())
}

// TestHandleBlockEventsStreamRecordsLogIDs verifies the optimistic historical path (a non-nil
// journalFrom) persists the verifier's bookkeeping: an unverified range spanning journalFrom..lastBlock,
// and per-block log IDs for each non-empty block (empty progression blocks get none — the
// verifier reads their absence as "no logs there").
func TestHandleBlockEventsStreamRecordsLogIDs(t *testing.T) {
	logger, err := zap.NewDevelopment()
	require.NoError(t, err)

	ctx := t.Context()
	ops, err := createOperators(1, 0)
	require.NoError(t, err)

	eh, _, err := setupEventHandler(t, ctx, logger, networkconfig.TestNetwork, ops[0], false)
	require.NoError(t, err)

	// Unknown topics are fine: they parse to no task without error, and a log's ID is its
	// (TxIndex, Index) regardless of the event type.
	withLogs := executionclient.BlockLogs{
		BlockNumber: 10,
		Logs: []ethtypes.Log{
			{BlockNumber: 10, TxIndex: 0, Index: 0, Topics: []ethcommon.Hash{{0x1}}},
			{BlockNumber: 10, TxIndex: 1, Index: 3, Topics: []ethcommon.Hash{{0x2}}},
		},
	}
	empty := executionclient.BlockLogs{BlockNumber: 11}

	eventsCh := make(chan executionclient.BlockLogs, 2)
	eventsCh <- withLogs
	eventsCh <- empty
	close(eventsCh)

	journalFrom := uint64(10)
	lastProcessedBlock, progressed, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, &journalFrom)
	require.NoError(t, err)
	require.True(t, progressed)
	require.Equal(t, uint64(11), lastProcessedBlock)

	// The unverified range spans journalFrom..last block, cursor at the start.
	ranges, err := eh.nodeStorage.ListUnverifiedRanges(nil)
	require.NoError(t, err)
	require.Equal(t, []operatorstorage.UnverifiedRange{{From: journalFrom, To: 11, Cursor: journalFrom}}, ranges)

	got, found, err := eh.nodeStorage.GetBlockLogIDs(nil, 10)
	require.NoError(t, err)
	require.True(t, found)
	ids, err := executionclient.DecodeLogIDs(got)
	require.NoError(t, err)
	require.Equal(t, []executionclient.LogID{{TxIndex: 0, Index: 0}, {TxIndex: 1, Index: 3}}, ids)

	_, found, err = eh.nodeStorage.GetBlockLogIDs(nil, 11)
	require.NoError(t, err)
	require.False(t, found)
}

// TestHandleBlockEventsStreamRecordsUnsettledBlocks verifies that a block the inline verification
// couldn't settle is processed as empty and recorded as unsettled in the marker's transaction, on
// paths that journal nothing else (streaming and verified resyncs pass a nil journalFrom).
func TestHandleBlockEventsStreamRecordsUnsettledBlocks(t *testing.T) {
	logger, err := zap.NewDevelopment()
	require.NoError(t, err)

	ctx := t.Context()
	ops, err := createOperators(1, 0)
	require.NoError(t, err)

	eh, _, err := setupEventHandler(t, ctx, logger, networkconfig.TestNetwork, ops[0], false)
	require.NoError(t, err)

	eventsCh := make(chan executionclient.BlockLogs, 2)
	eventsCh <- executionclient.BlockLogs{BlockNumber: 10, Unsettled: true}
	eventsCh <- executionclient.BlockLogs{BlockNumber: 11}
	close(eventsCh)

	lastProcessedBlock, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
	require.NoError(t, err)
	require.Equal(t, uint64(11), lastProcessedBlock)

	unsettled, err := eh.nodeStorage.ListUnsettledBlocks(nil)
	require.NoError(t, err)
	require.Equal(t, []uint64{10}, unsettled)

	ranges, err := eh.nodeStorage.ListUnverifiedRanges(nil)
	require.NoError(t, err)
	require.Empty(t, ranges, "an inline path journals no range")
}

// TestHandleBlockEventsStreamJournalsRangeOnFailure verifies the crash-atomicity property: the
// unverified range is extended in the same transaction that advances the marker, so even when
// the stream aborts mid-way the completed prefix is still journalled for verification (it can't
// be silently skipped).
func TestHandleBlockEventsStreamJournalsRangeOnFailure(t *testing.T) {
	logger, err := zap.NewDevelopment()
	require.NoError(t, err)

	ctx := t.Context()
	ops, err := createOperators(1, 0)
	require.NoError(t, err)

	eh, _, err := setupEventHandler(t, ctx, logger, networkconfig.TestNetwork, ops[0], false)
	require.NoError(t, err)

	// Blocks 10 and 11 process fine; the second block 11 is inferior (<= marker) and aborts the
	// stream with an error, standing in for a crash partway through.
	eventsCh := make(chan executionclient.BlockLogs, 3)
	eventsCh <- executionclient.BlockLogs{BlockNumber: 10}
	eventsCh <- executionclient.BlockLogs{BlockNumber: 11}
	eventsCh <- executionclient.BlockLogs{BlockNumber: 11}
	close(eventsCh)

	journalFrom := uint64(10)
	_, _, err = eh.HandleBlockEventsStream(ctx, eventsCh, false, &journalFrom)
	require.ErrorIs(t, err, ErrInferiorBlock)

	// The range covers exactly the successfully-processed prefix [10, 11].
	ranges, err := eh.nodeStorage.ListUnverifiedRanges(nil)
	require.NoError(t, err)
	require.Equal(t, []operatorstorage.UnverifiedRange{{From: journalFrom, To: 11, Cursor: journalFrom}}, ranges)
}

// TestHandleBlockEventsStreamJournalsFromBlockZero verifies journalFrom is honored as a pointer,
// not a 0-sentinel: an offset-0 sync (RegistrySyncOffset == 0) still journals rather than
// silently disabling verification.
func TestHandleBlockEventsStreamJournalsFromBlockZero(t *testing.T) {
	logger, err := zap.NewDevelopment()
	require.NoError(t, err)

	ctx := t.Context()
	ops, err := createOperators(1, 0)
	require.NoError(t, err)

	eh, _, err := setupEventHandler(t, ctx, logger, networkconfig.TestNetwork, ops[0], false)
	require.NoError(t, err)

	eventsCh := make(chan executionclient.BlockLogs, 1)
	eventsCh <- executionclient.BlockLogs{
		BlockNumber: 5,
		Logs:        []ethtypes.Log{{BlockNumber: 5, TxIndex: 0, Index: 0, Topics: []ethcommon.Hash{{0x1}}}},
	}
	close(eventsCh)

	journalFrom := uint64(0)
	_, _, err = eh.HandleBlockEventsStream(ctx, eventsCh, false, &journalFrom)
	require.NoError(t, err)

	// The range is journalled starting at block 0, and the block's log IDs are recorded.
	ranges, err := eh.nodeStorage.ListUnverifiedRanges(nil)
	require.NoError(t, err)
	require.Equal(t, []operatorstorage.UnverifiedRange{{From: 0, To: 5, Cursor: 0}}, ranges)

	_, found, err := eh.nodeStorage.GetBlockLogIDs(nil, 5)
	require.NoError(t, err)
	require.True(t, found)
}

func setupEventHandler(
	t *testing.T,
	ctx context.Context,
	logger *zap.Logger,
	network *networkconfig.Network,
	operator *testOperator,
	useMockCtrl bool,
) (*EventHandler, *mocks.MockTaskExecutor, error) {
	db, err := kv.NewInMemory(logger, basedb.Options{
		Ctx: ctx,
	})
	require.NoError(t, err)

	return setupEventHandlerWithDB(t, ctx, logger, network, operator, useMockCtrl, db)
}

func setupEventHandlerWithDB(
	t *testing.T,
	ctx context.Context,
	logger *zap.Logger,
	network *networkconfig.Network,
	operator *testOperator,
	useMockCtrl bool,
	db basedb.Database,
) (*EventHandler, *mocks.MockTaskExecutor, error) {
	storageMap := ibftstorage.NewStores()
	nodeStorage, operatorData := setupOperatorStorage(logger, db, operator)

	operatorDataStore := operatordatastore.New(operatorData)

	keyManager, err := ekm.NewLocalKeyManager(logger, ekmadapter.NewDatabaseAdapter(db), network.Beacon, operator.privateKey)
	if err != nil {
		return nil, nil, err
	}

	dgHandler := doppelganger.NoOpHandler{}

	if useMockCtrl {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		tExecutor := mocks.NewMockTaskExecutor(ctrl)

		contractFilterer, err := contract.NewContractFilterer(ethcommon.Address{}, nil)
		require.NoError(t, err)

		parser, err := eventparser.New(contractFilterer)
		require.NoError(t, err)

		eh, err := New(
			nodeStorage,
			parser,
			tExecutor,
			network,
			operatorDataStore,
			keyManager,
			dgHandler,
			WithFullNode(),
			WithLogger(logger),
		)
		if err != nil {
			return nil, nil, err
		}

		return eh, tExecutor, nil
	}

	validatorCtrl := validator.NewController(logger, validator.ControllerOptions{
		Context:           ctx,
		NetworkConfig:     network,
		DB:                db,
		RegistryStorage:   nodeStorage,
		BeaconSigner:      keyManager,
		StorageMap:        storageMap,
		OperatorDataStore: operatorDataStore,
		ValidatorsMap:     validators.New(ctx),
	})
	// NewController starts ttlcache cleanup goroutines; stop them so they don't leak across tests.
	t.Cleanup(validatorCtrl.Stop)

	contractFilterer, err := contract.NewContractFilterer(ethcommon.Address{}, nil)
	require.NoError(t, err)

	parser, err := eventparser.New(contractFilterer)
	require.NoError(t, err)

	eh, err := New(
		nodeStorage,
		parser,
		validatorCtrl,
		network,
		operatorDataStore,
		keyManager,
		dgHandler,
		WithFullNode(),
		WithLogger(logger))
	if err != nil {
		return nil, nil, err
	}
	return eh, nil, nil
}

func setupOperatorStorage(logger *zap.Logger, db basedb.Database, operator *testOperator) (operatorstorage.Storage, *registrystorage.OperatorData) {
	if operator == nil || operator.privateKey == nil {
		logger.Fatal("empty test operator (or empty private key) was passed")
	}

	nodeStorage, err := operatorstorage.NewNodeStorage(networkconfig.TestNetwork.Beacon, logger, db)
	if err != nil {
		logger.Fatal("failed to create node storage", zap.Error(err))
	}

	encodedPubKey, err := operator.privateKey.Public().Base64()
	if err != nil {
		logger.Fatal("failed to encode operator public key", zap.Error(err))
	}

	operatorData, found, err := nodeStorage.GetOperatorDataByPubKey(nil, encodedPubKey)
	if err != nil {
		logger.Fatal("couldn't get operator data by public key", zap.Error(err))
	}

	if !found {
		operatorData = &registrystorage.OperatorData{
			PublicKey:    encodedPubKey,
			ID:           operator.id,
			OwnerAddress: testAddr,
		}
	}

	return nodeStorage, operatorData
}

func unmarshalLog(t *testing.T, rawOperatorAdded string) ethtypes.Log {
	var vLogOperatorAdded ethtypes.Log
	err := json.Unmarshal([]byte(rawOperatorAdded), &vLogOperatorAdded)
	require.NoError(t, err)
	contractAbi, err := abi.JSON(strings.NewReader(contract.ContractMetaData.ABI))
	require.NoError(t, err)
	require.NotNil(t, contractAbi)
	return vLogOperatorAdded
}

func simTestBackend(testAddresses []*ethcommon.Address) *simulator.Backend {
	genesis := ethtypes.GenesisAlloc{}

	for _, testAddr := range testAddresses {
		genesis[*testAddr] = ethtypes.Account{Balance: big.NewInt(10000000000000000)}
	}

	return simulator.NewBackend(
		genesis, simulated.WithBlockGasLimit(50_000_000),
	)
}

func TestCreatingSharesData(t *testing.T) {
	owner := testAddr
	nonce := 0
	ops, err := createOperators(4, 1)
	require.NoError(t, err)

	validatorData, err := createNewValidator(ops)
	require.NoError(t, err)

	// TODO: maybe we can merge createNewValidator and generateSharesData
	sharesData, err := generateSharesData(validatorData, ops, owner, nonce)
	require.NoError(t, err)

	operatorCount := len(ops)
	signatureOffset := phase0.SignatureLength
	pubKeysOffset := phase0.PublicKeyLength*operatorCount + signatureOffset
	sharesExpectedLength := encryptedKeyLength*operatorCount + pubKeysOffset

	require.Len(t, sharesData, sharesExpectedLength)

	signature := sharesData[:signatureOffset]

	err = verifySignature(signature, owner, validatorData.masterPubKey.Serialize(), registrystorage.Nonce(nonce))
	require.NoError(t, err)

	sharePublicKeys := splitBytes(sharesData[signatureOffset:pubKeysOffset], phase0.PublicKeyLength)
	encryptedKeys := splitBytes(sharesData[pubKeysOffset:], len(sharesData[pubKeysOffset:])/operatorCount)

	for i, encryptedKey := range encryptedKeys {
		decryptedSharePrivateKey, err := ops[i].privateKey.Decrypt(encryptedKey)
		require.NoError(t, err)

		share := &bls.SecretKey{}
		require.NoError(t, share.SetHexString(string(decryptedSharePrivateKey)))

		require.Equal(t, validatorData.operatorsShares[i].sec.SerializeToHexStr(), string(decryptedSharePrivateKey))
		require.Equal(t, validatorData.operatorsShares[i].pub.Serialize(), sharePublicKeys[i])
		require.Equal(t, share.GetPublicKey().Serialize(), sharePublicKeys[i])
	}
}

type testValidatorData struct {
	masterKey       *bls.SecretKey
	masterPubKey    *bls.PublicKey
	operatorsShares []*testShare
}

type testOperator struct {
	id         uint64
	privateKey keys.OperatorPrivateKey
}

type testShare struct {
	opId uint64
	sec  *bls.SecretKey
	pub  *bls.PublicKey
}

func shareExist(accounts []ekmcore.ValidatorAccount, sharePubKey []byte) bool {
	for _, acc := range accounts {
		if bytes.Equal(acc.ValidatorPublicKey(), sharePubKey) {
			return true
		}
	}
	return false
}

// createNewValidator returns a fresh validator key split over ops by a polynomial of degree quorum-1, the
// split that ValidateSharePublicKeys accepts for any valid committee size.
func createNewValidator(ops []*testOperator) (*testValidatorData, error) {
	threshold.Init()

	quorum, _ := ssvtypes.ComputeQuorumAndPartialQuorum(uint64(len(ops)))
	poly := make([]bls.SecretKey, quorum)
	for i := range poly {
		poly[i].SetByCSPRNG()
	}
	return splitByPolynomial(poly, ops)
}

// splitByPolynomial returns the validator whose key is poly's free coefficient and whose share for each
// operator is poly at the operator's ID.
func splitByPolynomial(poly []bls.SecretKey, ops []*testOperator) (*testValidatorData, error) {
	vd := &testValidatorData{masterKey: &poly[0], masterPubKey: poly[0].GetPublicKey()}
	for _, op := range ops {
		var id bls.ID
		if err := id.SetDecString(strconv.FormatUint(op.id, 10)); err != nil {
			return nil, err
		}
		sec := &bls.SecretKey{}
		if err := sec.Set(poly, &id); err != nil {
			return nil, err
		}
		vd.operatorsShares = append(vd.operatorsShares, &testShare{opId: op.id, sec: sec, pub: sec.GetPublicKey()})
	}
	return vd, nil
}

func createOperators(num uint64, idOffset uint64) ([]*testOperator, error) {
	testOps := make([]*testOperator, num)

	for i := uint64(1); i <= num; i++ {
		privateKey, err := keys.GeneratePrivateKey()
		if err != nil {
			return nil, err
		}

		testOps[i-1] = &testOperator{
			id:         idOffset + i,
			privateKey: privateKey,
		}
	}

	return testOps, nil
}

func generateSharesData(validatorData *testValidatorData, operators []*testOperator, owner ethcommon.Address, nonce int) ([]byte, error) {
	var pubKeys []byte
	var encryptedShares []byte

	for i, op := range operators {
		rawShare := validatorData.operatorsShares[i].sec.SerializeToHexStr()
		cipherText, err := op.privateKey.Public().Encrypt([]byte(rawShare))
		if err != nil {
			return nil, fmt.Errorf("can't encrypt share: %w", err)
		}

		// check that we encrypt right
		decryptedSharePrivateKey, err := op.privateKey.Decrypt(cipherText)
		if err != nil {
			return nil, err
		}

		shareSecret := &bls.SecretKey{}
		if err = shareSecret.SetHexString(string(decryptedSharePrivateKey)); err != nil {
			return nil, err
		}

		pubKeys = append(pubKeys, validatorData.operatorsShares[i].pub.Serialize()...)
		encryptedShares = append(encryptedShares, cipherText...)
	}

	toSign := fmt.Sprintf("%s:%d", owner.String(), nonce)
	msgHash := crypto.Keccak256([]byte(toSign))
	signed := validatorData.masterKey.Sign(string(msgHash))
	sig := signed.Serialize()

	if !signed.VerifyByte(validatorData.masterPubKey, msgHash) {
		return nil, errors.New("can't sign correctly")
	}

	sharesData := append(pubKeys, encryptedShares...)
	sharesDataSigned := append(sig, sharesData...)

	return sharesDataSigned, nil
}

// requireSlashingProtectionStampInWindow asserts the stored slashing-protection data was
// stamped from a slot within [from, to] — the wall-clock window captured around the event
// processing that wrote it. Comparing against the clock re-read at assertion time is racy:
// a slot boundary crossing in between fails exact-equality checks spuriously.
func requireSlashingProtectionStampInWindow(t *testing.T, netCfg *networkconfig.Network, highestAttestation *phase0.AttestationData, highestProposal phase0.Slot, from, to phase0.Slot) {
	fromEpoch := netCfg.EstimatedEpochAtSlot(from)
	toEpoch := netCfg.EstimatedEpochAtSlot(to)

	require.GreaterOrEqual(t, highestAttestation.Target.Epoch, fromEpoch)
	require.LessOrEqual(t, highestAttestation.Target.Epoch, toEpoch)
	require.Equal(t, highestAttestation.Source.Epoch+1, highestAttestation.Target.Epoch)
	require.GreaterOrEqual(t, highestProposal, from)
	require.LessOrEqual(t, highestProposal, to)
}

// requireKeyManagerData checks the key manager's view of one share: whether its account is present
// (among expectedAccounts in total) and whether its slashing records are present.
func requireKeyManagerData(t *testing.T, eh *EventHandler, expectedAccounts int, validatorData *testValidatorData, accountPresent, recordsPresent bool) {
	t.Helper()
	sharePubKey := validatorData.operatorsShares[0].sec.GetPublicKey().Serialize()
	accounts, err := eh.keyManager.(*ekm.LocalKeyManager).ListAccounts()
	require.NoError(t, err)
	require.Equal(t, expectedAccounts, len(accounts))
	require.Equal(t, accountPresent, shareExist(accounts, sharePubKey))

	highestAttestation, found, err := eh.keyManager.(*ekm.LocalKeyManager).RetrieveHighestAttestation(phase0.BLSPubKey(sharePubKey))
	require.NoError(t, err)
	require.Equal(t, recordsPresent, found)
	require.Equal(t, recordsPresent, highestAttestation != nil)

	_, found, err = eh.keyManager.(*ekm.LocalKeyManager).RetrieveHighestProposal(phase0.BLSPubKey(sharePubKey))
	require.NoError(t, err)
	require.Equal(t, recordsPresent, found)
}

// requireKeyManagerDataToExist requires the share's account and records, as after it was added.
func requireKeyManagerDataToExist(t *testing.T, eh *EventHandler, expectedAccounts int, validatorData *testValidatorData) {
	t.Helper()
	requireKeyManagerData(t, eh, expectedAccounts, validatorData, true, true)
}

// requireKeyManagerDataToNotExist requires neither, as for a share that was never added (malformed
// event).
func requireKeyManagerDataToNotExist(t *testing.T, eh *EventHandler, expectedAccounts int, validatorData *testValidatorData) {
	t.Helper()
	requireKeyManagerData(t, eh, expectedAccounts, validatorData, false, false)
}

// requireShareRemovedButSlashingDataKept requires the records but not the account, as after the share
// was removed (see ekm.KeyManager.RemoveShare).
func requireShareRemovedButSlashingDataKept(t *testing.T, eh *EventHandler, expectedAccounts int, validatorData *testValidatorData) {
	t.Helper()
	requireKeyManagerData(t, eh, expectedAccounts, validatorData, false, true)
}

// Processing a block moves the fee recipient event coverage to the block's timestamp, and a
// FeeRecipientAddressUpdated event is recorded at it. The handler looks no timestamp up: the execution client
// delivers the logs with it.
func TestFeeRecipientEventTimestamps(t *testing.T) {
	logger, err := zap.NewDevelopment()
	require.NoError(t, err)

	ctx := t.Context()
	ops, err := createOperators(1, 0)
	require.NoError(t, err)

	eh, _, err := setupEventHandler(t, ctx, logger, networkconfig.TestNetwork, ops[0], false)
	require.NoError(t, err)

	owner := ethcommon.HexToAddress("0x1111111111111111111111111111111111111111")
	recipientA := ethcommon.HexToAddress("0x000000000000000000000000000000000000000a")
	recipientB := ethcommon.HexToAddress("0x000000000000000000000000000000000000000b")
	contractABI, err := contract.ContractMetaData.GetAbi()
	require.NoError(t, err)
	feeRecipientLog := func(blockNumber uint64, recipient ethcommon.Address) ethtypes.Log {
		abiEvent := contractABI.Events[FeeRecipientAddressUpdated]
		data, err := abiEvent.Inputs.NonIndexed().Pack(recipient)
		require.NoError(t, err)
		return ethtypes.Log{
			BlockNumber: blockNumber,
			Topics:      []ethcommon.Hash{abiEvent.ID, ethcommon.BytesToHash(owner.Bytes())},
			Data:        data,
		}
	}
	process := func(blocks ...executionclient.BlockLogs) error {
		eventsCh := make(chan executionclient.BlockLogs, len(blocks))
		for _, block := range blocks {
			eventsCh <- block
		}
		close(eventsCh)
		_, _, err := eh.HandleBlockEventsStream(ctx, eventsCh, false, nil)
		return err
	}

	// A block without a timestamp leaves the coverage unknown.
	require.NoError(t, process(executionclient.BlockLogs{BlockNumber: 10}))
	require.Zero(t, eh.nodeStorage.FeeRecipientEventCoverage())

	// The block's timestamp is used for its events, and becomes the coverage.
	require.NoError(t, process(executionclient.BlockLogs{
		BlockNumber: 11,
		Timestamp:   1_100,
		Logs:        []ethtypes.Log{feeRecipientLog(11, recipientA)},
	}))
	require.Equal(t, uint64(1_100), eh.nodeStorage.FeeRecipientEventCoverage())

	// A log that carries its own timestamp keeps it.
	logB := feeRecipientLog(12, recipientB)
	logB.BlockTimestamp = 1_200
	require.NoError(t, process(executionclient.BlockLogs{
		BlockNumber: 12,
		Timestamp:   1_200,
		Logs:        []ethtypes.Log{logB},
	}))

	eh.nodeStorage.SetFeeRecipientEventCoverage(2_000)
	for cutoff, want := range map[uint64]ethcommon.Address{
		1_099: owner,
		1_100: recipientA,
		1_199: recipientA,
		1_200: recipientB,
	} {
		got, err := eh.nodeStorage.GetFeeRecipientAt(owner, cutoff)
		require.NoError(t, err)
		require.Equal(t, want.Bytes(), got[:], "cutoff %d", cutoff)
	}

	// No timestamp on the block or the log (the execution client fills it in, so this is a local event): the
	// change is recorded without one, and counts as made at the owner's last known change.
	require.NoError(t, process(executionclient.BlockLogs{
		BlockNumber: 13,
		Logs:        []ethtypes.Log{feeRecipientLog(13, recipientA)},
	}))
	got, err := eh.nodeStorage.GetFeeRecipientAt(owner, 1_200)
	require.NoError(t, err)
	require.Equal(t, recipientA.Bytes(), got[:])
	require.Equal(t, uint64(2_000), eh.nodeStorage.FeeRecipientEventCoverage())
}
