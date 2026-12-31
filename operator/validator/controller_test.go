package validator

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"testing"
	"time"

	v1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/ethereum/go-ethereum/common"
	"github.com/herumi/bls-eth-go-binary/bls"
	"github.com/jellydator/ttlcache/v3"
	specqbft "github.com/ssvlabs/ssv-spec/qbft"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	spectestingutils "github.com/ssvlabs/ssv-spec/types/testingutils"
	"github.com/stretchr/testify/require"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/ekmadapter"
	"github.com/ssvlabs/ssv/ssvsigner/ekm"
	"github.com/ssvlabs/ssv/ssvsigner/keys"

	"github.com/ssvlabs/ssv/beacon/goclient"
	"github.com/ssvlabs/ssv/doppelganger"
	ibftstorage "github.com/ssvlabs/ssv/ibft/storage"
	"github.com/ssvlabs/ssv/network"
	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability/log"
	operatordatastore "github.com/ssvlabs/ssv/operator/datastore"
	"github.com/ssvlabs/ssv/operator/duties"
	"github.com/ssvlabs/ssv/operator/storage"
	"github.com/ssvlabs/ssv/operator/validator/metadata"
	"github.com/ssvlabs/ssv/operator/validator/mocks"
	"github.com/ssvlabs/ssv/operator/validators"
	"github.com/ssvlabs/ssv/protocol/v2/blockchain/beacon"
	"github.com/ssvlabs/ssv/protocol/v2/qbft"
	"github.com/ssvlabs/ssv/protocol/v2/qbft/roundtimer"
	"github.com/ssvlabs/ssv/protocol/v2/queue/worker"
	"github.com/ssvlabs/ssv/protocol/v2/ssv"
	"github.com/ssvlabs/ssv/protocol/v2/ssv/queue"
	"github.com/ssvlabs/ssv/protocol/v2/ssv/runner"
	"github.com/ssvlabs/ssv/protocol/v2/ssv/validator"
	protocoltesting "github.com/ssvlabs/ssv/protocol/v2/testing"
	"github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
	"github.com/ssvlabs/ssv/protocol/v2/types/ssvtestingutils"
	registrystorage "github.com/ssvlabs/ssv/registry/storage"
	storagemocks "github.com/ssvlabs/ssv/registry/storage/mocks"
	kv "github.com/ssvlabs/ssv/storage/badger"
	"github.com/ssvlabs/ssv/storage/basedb"
	"github.com/ssvlabs/ssv/utils/threshold"
)

var secretKeyStrings = []string{
	"3548db63ab5701878daf25fa877638dc7809778815b9d9ecd5369da33ca9e64f",
	"3648db63ab5701878daf25fa877638dc7809778815b9d9ecd5369da33ca9e64f",
	"3748db63ab5701878daf25fa877638dc7809778815b9d9ecd5369da33ca9e64f",
	"3848db63ab5701878daf25fa877638dc7809778815b9d9ecd5369da33ca9e64f",
}

// TODO: increase test coverage, add more tests, e.g.:
// 1. a validator with a non-empty share and empty metadata - test a scenario if we cannot get metadata from beacon node

type MockControllerOptions struct {
	network             P2PNetwork
	sharesStorage       SharesStorage
	beacon              beacon.BeaconNode
	validatorCommonOpts *validator.CommonOptions
	signer              ekm.BeaconSigner
	StorageMap          *ibftstorage.ParticipantStores
	validatorsMap       *validators.ValidatorsMap
	validatorStore      registrystorage.ValidatorStore
	operatorDataStore   operatordatastore.OperatorDataStore
	operatorStorage     registrystorage.Operators
	networkConfig       *networkconfig.Network
}

func TestNewController(t *testing.T) {
	operatorDataStore := operatordatastore.New(buildOperatorData(1, "67Ce5c69260bd819B4e0AD13f4b873074D479811"))

	operatorSigner, err := keys.GeneratePrivateKey()
	require.NoError(t, err)

	_, logger, _, network, _, bc := setupCommonTestComponents(t, operatorSigner)
	db, err := getBaseStorage(logger)
	require.NoError(t, err)

	registryStorage, newStorageErr := storage.NewNodeStorage(networkconfig.TestNetwork.Beacon, logger, db)
	require.NoError(t, newStorageErr)

	controllerOptions := ControllerOptions{
		NetworkConfig:     networkconfig.TestNetwork,
		Beacon:            bc,
		FullNode:          true,
		Network:           network,
		OperatorDataStore: operatorDataStore,
		OperatorSigner:    types.NewSsvOperatorSigner(operatorSigner, operatorDataStore.GetOperatorID),
		RegistryStorage:   registryStorage,
		Context:           t.Context(),
	}
	control := NewController(logger, controllerOptions)
	// NewController starts ttlcache cleanup goroutines; stop them so they don't leak across tests.
	defer control.Stop()
	require.IsType(t, &Controller{}, control)
}

// TestNewControllerPropagatesLegacyProposerRoundTimeout pins the ControllerOptions -> CommonOptions
// hop of the LegacyProposerRoundTimeout chain (SIP-102). That hop is a field-by-field struct copy, so
// a field dropped there is silently the default with every other test still green.
//
// The rest of the chain (CommonOptions -> Options -> NewValidator -> roundtimer.New) is covered by
// TestValidatorRoundTimerHonorsLegacyProposerRoundTimeout in protocol/v2/ssv/validator.
func TestNewControllerPropagatesLegacyProposerRoundTimeout(t *testing.T) {
	operatorDataStore := operatordatastore.New(buildOperatorData(1, "67Ce5c69260bd819B4e0AD13f4b873074D479811"))

	operatorSigner, err := keys.GeneratePrivateKey()
	require.NoError(t, err)

	_, logger, _, network, _, bc := setupCommonTestComponents(t, operatorSigner)
	db, err := getBaseStorage(logger)
	require.NoError(t, err)

	registryStorage, newStorageErr := storage.NewNodeStorage(networkconfig.TestNetwork.Beacon, logger, db)
	require.NoError(t, newStorageErr)

	controllerOptions := ControllerOptions{
		NetworkConfig:              networkconfig.TestNetwork,
		Beacon:                     bc,
		FullNode:                   true,
		Network:                    network,
		OperatorDataStore:          operatorDataStore,
		OperatorSigner:             types.NewSsvOperatorSigner(operatorSigner, operatorDataStore.GetOperatorID),
		RegistryStorage:            registryStorage,
		Context:                    t.Context(),
		LegacyProposerRoundTimeout: true,
	}
	control := NewController(logger, controllerOptions)
	// NewController starts ttlcache cleanup goroutines; stop them so they don't leak across tests.
	defer control.Stop()

	require.True(t, control.validatorCommonOpts.LegacyProposerRoundTimeout)
}

func TestNewControllerRouterConcurrencyOverride(t *testing.T) {
	operatorDataStore := operatordatastore.New(buildOperatorData(1, "67Ce5c69260bd819B4e0AD13f4b873074D479811"))

	operatorSigner, err := keys.GeneratePrivateKey()
	require.NoError(t, err)

	_, logger, _, network, _, bc := setupCommonTestComponents(t, operatorSigner)
	db, err := getBaseStorage(logger)
	require.NoError(t, err)

	registryStorage, newStorageErr := storage.NewNodeStorage(networkconfig.TestNetwork.Beacon, logger, db)
	require.NoError(t, newStorageErr)

	controllerOptions := ControllerOptions{
		NetworkConfig:        networkconfig.TestNetwork,
		Beacon:               bc,
		FullNode:             true,
		Network:              network,
		OperatorDataStore:    operatorDataStore,
		OperatorSigner:       types.NewSsvOperatorSigner(operatorSigner, operatorDataStore.GetOperatorID),
		RegistryStorage:      registryStorage,
		Context:              t.Context(),
		MsgRouterConcurrency: 24,
	}
	control := NewController(logger, controllerOptions)
	// NewController starts ttlcache cleanup goroutines; stop them so they don't leak across tests.
	defer control.Stop()
	require.Equal(t, 24, control.msgRouterConcurrency)
}

func TestSetupValidatorsExporter(t *testing.T) {
	logger := log.TestLogger(t)
	controllerOptions := MockControllerOptions{
		validatorCommonOpts: &validator.CommonOptions{
			ExporterMode: true,
		},
	}
	ctr := setupController(t, logger, controllerOptions)
	validatorsInitialized, err := ctr.InitValidators()
	require.NoError(t, err)
	require.Empty(t, validatorsInitialized)
}

func TestSetupRunnersExporter(t *testing.T) {
	runners, err := SetupRunners(
		t.Context(),
		&types.SSVShare{},
		nil,
		nil,
		nil,
		&validator.CommonOptions{
			ExporterMode: true,
		},
	)
	require.Nil(t, runners)
	require.ErrorContains(t, err, "cannot set up duty runners in exporter mode")
}

func TestSetupCommitteeRunnersExporter(t *testing.T) {
	committeeRunnerFunc := SetupCommitteeRunners(t.Context(), &validator.Options{
		CommonOptions: validator.CommonOptions{
			ExporterMode: true,
		},
	})

	runner, err := committeeRunnerFunc(&spectypes.CommitteeDuty{}, nil, nil, nil)
	require.Nil(t, runner)
	require.ErrorContains(t, err, "cannot set up committee runners in exporter mode")
}

func TestSetupCommitteeRunners(t *testing.T) {
	ctrl := gomock.NewController(t)
	mockBeaconNode := beacon.NewMockBeaconNode(ctrl)

	options := &validator.Options{
		CommonOptions: validator.CommonOptions{
			NetworkConfig: networkconfig.TestNetwork,
			Beacon:        mockBeaconNode,
		},
		Operator: &spectypes.CommitteeMember{},
	}

	committeeRunnerFunc := SetupCommitteeRunners(t.Context(), options)

	shares := map[phase0.ValidatorIndex]*spectypes.Share{
		0: {},
	}

	t.Run("CommitteeDuty builds a CommitteeRunner", func(t *testing.T) {
		r, err := committeeRunnerFunc(&spectypes.CommitteeDuty{}, shares, nil, nil)
		require.NoError(t, err)
		require.IsType(t, &runner.CommitteeRunner{}, r)
		// The committee's round cap is not below the cluster-wide cutoff, so its instances keep it.
		require.Equal(t, roundtimer.CutOffRound, r.(*runner.CommitteeRunner).QBFTController.GetConfig().GetCutOffRound())
	})

	t.Run("AggregatorCommitteeDuty builds an AggregatorCommitteeRunner", func(t *testing.T) {
		r, err := committeeRunnerFunc(&spectypes.AggregatorCommitteeDuty{}, shares, nil, nil)
		require.NoError(t, err)
		require.IsType(t, &runner.AggregatorCommitteeRunner{}, r)
	})

	t.Run("unsupported duty type errors", func(t *testing.T) {
		r, err := committeeRunnerFunc(&spectypes.ValidatorDuty{}, shares, nil, nil)
		require.Nil(t, r)
		require.ErrorContains(t, err, "unsupported committee duty type")
	})

	t.Run("no shares errors regardless of duty type", func(t *testing.T) {
		r, err := committeeRunnerFunc(&spectypes.CommitteeDuty{}, nil, nil, nil)
		require.Nil(t, r)
		require.ErrorContains(t, err, "no shares")

		r, err = committeeRunnerFunc(&spectypes.AggregatorCommitteeDuty{}, nil, nil, nil)
		require.Nil(t, r)
		require.ErrorContains(t, err, "no shares")
	})
}

func TestHandleNonCommitteeMessages_RoleGuard(t *testing.T) {
	logger := log.TestLogger(t)
	controllerOptions := MockControllerOptions{
		validatorCommonOpts: &validator.CommonOptions{},
	}
	ctr := setupController(t, logger, controllerOptions)

	newConsensusMsg := func(role spectypes.RunnerRole, body any) *queue.SSVMessage {
		return &queue.SSVMessage{
			SSVMessage: &spectypes.SSVMessage{
				MsgType: spectypes.SSVConsensusMsgType,
				MsgID:   ssvtestingutils.NewMsgID(spectypes.DomainType{}, make([]byte, 48), role),
			},
			Body: body,
		}
	}

	t.Run("roles without proposal-derived roots are ignored", func(t *testing.T) {
		msg := newConsensusMsg(types.RoleAggregator, &specqbft.Message{MsgType: specqbft.ProposalMsgType})

		// ncv is nil: if the role guard didn't short-circuit before touching ncv, this would panic.
		err := ctr.handleNonCommitteeMessages(t.Context(), msg, nil)
		require.NoError(t, err)
	})

	t.Run("proposer role with non-proposal consensus message is ignored", func(t *testing.T) {
		msg := newConsensusMsg(spectypes.RoleProposer, &specqbft.Message{MsgType: specqbft.CommitMsgType})

		err := ctr.handleNonCommitteeMessages(t.Context(), msg, nil)
		require.NoError(t, err)
	})

	t.Run("gloas proposer proposal teaches the observer its envelope root", func(t *testing.T) {
		// The envelope quorum riding the proposer's post-consensus packet is told apart from the block's
		// only if the proposal reached SaveRoots first.
		const slot = phase0.Slot(40)
		builderDomain := phase0.Domain{0x0b}
		beaconNode := beacon.NewMockBeaconNode(gomock.NewController(t))
		beaconNode.EXPECT().DomainData(gomock.Any(), gomock.Any(), phase0.DomainType(spectypes.DomainBeaconBuilder)).Return(builderDomain, nil)

		envelopeRoots := ttlcache.New(ttlcache.WithTTL[phase0.Root, struct{}](time.Hour))
		msg := newConsensusMsg(spectypes.RoleProposer, &specqbft.Message{MsgType: specqbft.ProposalMsgType, Height: specqbft.Height(slot)})
		ncv := validator.NewCommitteeObserver(msg.MsgID, validator.CommitteeObserverOptions{
			Logger:        logger,
			BeaconConfig:  networkconfig.TestNetworkWithGloas(0).Beacon,
			EnvelopeRoots: envelopeRoots,
			DomainCache:   validator.NewDomainCache(beaconNode, time.Hour),
		})

		proposal := &gloas.GloasProposalData{Block: gloas.TestingBeaconBlock(slot), PayloadRoot: phase0.Root{0x99}}
		dataSSZ, err := proposal.Encode()
		require.NoError(t, err)
		fullData, err := (&spectypes.ProposerConsensusData{
			Duty:    spectypes.ValidatorDuty{Type: spectypes.BNRoleProposer, Slot: slot, ValidatorIndex: 1},
			Version: networkconfig.DataVersionGloas,
			DataSSZ: dataSSZ,
		}).Encode()
		require.NoError(t, err)
		msg.SignedSSVMessage = &spectypes.SignedSSVMessage{FullData: fullData}

		require.NoError(t, ctr.handleNonCommitteeMessages(t.Context(), msg, ncv))

		envelope, err := proposal.DeriveBlindedEnvelope()
		require.NoError(t, err)
		envelopeRoot, err := spectypes.ComputeETHSigningRoot(envelope, builderDomain)
		require.NoError(t, err)
		require.True(t, envelopeRoots.Has(envelopeRoot))
	})

	t.Run("aggregator-committee role with non-proposal consensus message is ignored", func(t *testing.T) {
		msg := newConsensusMsg(spectypes.RoleAggregatorCommittee, &specqbft.Message{MsgType: specqbft.CommitMsgType})

		err := ctr.handleNonCommitteeMessages(t.Context(), msg, nil)
		require.NoError(t, err)
	})

	t.Run("committee role with non-proposal consensus message is ignored", func(t *testing.T) {
		msg := newConsensusMsg(spectypes.RoleCommittee, &specqbft.Message{MsgType: specqbft.CommitMsgType})

		err := ctr.handleNonCommitteeMessages(t.Context(), msg, nil)
		require.NoError(t, err)
	})

	t.Run("unrelated message types are ignored", func(t *testing.T) {
		msg := &queue.SSVMessage{
			SSVMessage: &spectypes.SSVMessage{
				MsgType: spectypes.DKGMsgType,
				MsgID:   ssvtestingutils.NewMsgID(spectypes.DomainType{}, make([]byte, 48), spectypes.RoleCommittee),
			},
		}

		err := ctr.handleNonCommitteeMessages(t.Context(), msg, nil)
		require.NoError(t, err)
	})
}

func TestExecuteDuty(t *testing.T) {
	t.Run("validator not found logs and returns without panicking", func(t *testing.T) {
		logger := log.TestLogger(t)
		controllerOptions := MockControllerOptions{
			validatorsMap:       validators.New(t.Context()),
			validatorCommonOpts: &validator.CommonOptions{},
		}
		ctr := setupController(t, logger, controllerOptions)

		// No validator registered for this pubkey. This also exercises the real
		// c.networkConfig.BooleForkAtSlot(duty.Slot) role computation (replacing the previous
		// hard-coded `false`) on the way to the early-return.
		duty := &spectypes.ValidatorDuty{
			Type:           spectypes.BNRoleAttester,
			PubKey:         phase0.BLSPubKey{1, 2, 3},
			Slot:           1,
			ValidatorIndex: 7,
		}
		ctr.ExecuteDuty(t.Context(), logger, duty)
	})
}

func TestExecuteCommitteeDuty(t *testing.T) {
	t.Run("committee not found logs and returns without panicking", func(t *testing.T) {
		logger := log.TestLogger(t)
		controllerOptions := MockControllerOptions{
			validatorsMap:       validators.New(t.Context()),
			validatorCommonOpts: &validator.CommonOptions{},
		}
		ctr := setupController(t, logger, controllerOptions)

		// No committee registered for this ID — must not panic despite the duty carrying no
		// runner-role information the caller can rely on ahead of time.
		ctr.ExecuteCommitteeDuty(t.Context(), logger, spectypes.CommitteeID{1, 2, 3}, &spectypes.CommitteeDuty{Slot: 1})
	})

	t.Run("committee found but duty preparation fails is handled without panicking", func(t *testing.T) {
		logger := log.TestLogger(t)
		vmap := validators.New(t.Context())
		controllerOptions := MockControllerOptions{
			validatorsMap:       vmap,
			validatorCommonOpts: &validator.CommonOptions{NetworkConfig: networkconfig.TestNetwork},
		}
		ctr := setupController(t, logger, controllerOptions)

		committeeID := spectypes.CommitteeID{9, 9, 9}
		cm := validator.NewCommittee(
			logger,
			networkconfig.TestNetwork,
			&spectypes.CommitteeMember{CommitteeID: committeeID, Committee: []*spectypes.Operator{{OperatorID: 1}}},
			nil, // CreateRunnerFn is never invoked: prepareDuty fails before createRunner runs.
			nil,
			nil,
		)
		vmap.PutCommittee(committeeID, cm)

		// An empty ValidatorDuties list makes the committee's StartDuty fail fast with
		// "no beacon duties" — this exercises ExecuteCommitteeDuty's new
		// duty.DutySlot()/RunnerRoleForDuty(duty, ...) plumbing (replacing the old
		// *spectypes.CommitteeDuty-only signature) down the error-handling path, without
		// needing a fully wired runner stack.
		ctr.ExecuteCommitteeDuty(t.Context(), logger, committeeID, &spectypes.CommitteeDuty{Slot: 1, ValidatorDuties: nil})
	})

	t.Run("aggregator-committee duty found but duty preparation fails is handled without panicking", func(t *testing.T) {
		logger := log.TestLogger(t)
		vmap := validators.New(t.Context())
		controllerOptions := MockControllerOptions{
			validatorsMap:       vmap,
			validatorCommonOpts: &validator.CommonOptions{NetworkConfig: networkconfig.TestNetwork},
		}
		ctr := setupController(t, logger, controllerOptions)

		committeeID := spectypes.CommitteeID{4, 5, 6}
		cm := validator.NewCommittee(
			logger,
			networkconfig.TestNetwork,
			&spectypes.CommitteeMember{CommitteeID: committeeID, Committee: []*spectypes.Operator{{OperatorID: 1}}},
			nil,
			nil,
			nil,
		)
		vmap.PutCommittee(committeeID, cm)

		// Same as above but for the new AggregatorCommitteeDuty type, so RunnerRoleForDuty
		// resolves to RoleAggregatorCommittee instead of RoleCommittee.
		ctr.ExecuteCommitteeDuty(t.Context(), logger, committeeID, &spectypes.AggregatorCommitteeDuty{Slot: 1, ValidatorDuties: nil})
	})
}

func TestHandleNonCommitteeMessages(t *testing.T) {
	logger := log.TestLogger(t)
	mockValidatorsMap := validators.New(t.Context())
	controllerOptions := MockControllerOptions{
		validatorsMap:       mockValidatorsMap,
		validatorCommonOpts: &validator.CommonOptions{},
	}
	ctr := setupController(t, logger, controllerOptions) // non-committee

	// Only exporter handles non-committee messages
	ctr.validatorCommonOpts.ExporterMode = true

	go ctr.handleRouterMessages()

	receivedMsgs := make(chan network.DecodedSSVMessage, 1)
	ctr.messageWorker.UseHandler(func(ctx context.Context, msg network.DecodedSSVMessage) error {
		receivedMsgs <- msg
		return nil
	})

	logger.Debug("starting to send messages")

	identifier := ssvtestingutils.NewMsgID(networkconfig.TestNetwork.DomainType, []byte("pk"), spectypes.RoleCommittee)

	ctr.messageRouter.Route(t.Context(), &queue.SSVMessage{
		SSVMessage: &spectypes.SSVMessage{
			MsgType: spectypes.SSVConsensusMsgType, // this message will be processed
			MsgID:   identifier,
			Data:    generateDecidedMessage(t, identifier),
		},
	})
	ctr.messageRouter.Route(t.Context(), &queue.SSVMessage{
		SSVMessage: &spectypes.SSVMessage{
			MsgType: spectypes.SSVConsensusMsgType, // this message will be processed
			MsgID:   identifier,
			Data:    generateChangeRoundMsg(t, identifier),
		},
	})
	ctr.messageRouter.Route(t.Context(), &queue.SSVMessage{
		SSVMessage: &spectypes.SSVMessage{
			MsgType: 12345, // this message will be skipped
			MsgID:   identifier,
			Data:    []byte("data"),
		},
	})
	ctr.messageRouter.Route(t.Context(), &queue.SSVMessage{
		SSVMessage: &spectypes.SSVMessage{
			MsgType: 123, // this message will be skipped
			MsgID:   identifier,
			Data:    []byte("data"),
		},
	})
	ctr.messageRouter.Route(t.Context(), &queue.SSVMessage{
		SSVMessage: &spectypes.SSVMessage{
			MsgType: spectypes.SSVPartialSignatureMsgType, // this message will be processed
			MsgID:   identifier,
			Data:    []byte("data2"),
		},
	})

	receivedMsgsCnt := 0
	timeout := time.After(30 * time.Second)
	for {
		select {
		case msg := <-receivedMsgs:
			logger.Debug("received message", zap.Any("msg", msg))
			receivedMsgsCnt++
			if receivedMsgsCnt == 3 {
				// Wait a bit and check in case there are unexpected messages still to come.
				time.Sleep(100 * time.Millisecond)
				require.Equal(t, 0, len(receivedMsgs), "unexpectedly received more than 3 messages")
				return
			}
		case <-timeout:
			require.Fail(t, "timed out waiting for all 3 messages to arrive")
		}
	}
}

func TestHandleWorkerMessagesUsesMessageTraceHandler(t *testing.T) {
	logger := log.TestLogger(t)
	ctr := setupController(t, logger, MockControllerOptions{
		validatorCommonOpts: &validator.CommonOptions{},
	})
	ctr.committeesObservers = ttlcache.New(
		ttlcache.WithTTL[spectypes.MessageID, *validator.CommitteeObserver](time.Minute),
	)

	sentinelErr := errors.New("message trace handler called")
	var calls int
	var gotCtx context.Context
	var gotMsg *queue.SSVMessage
	var gotVerifySig func(*spectypes.PartialSignatureMessages) error
	ctr.messageTraceHandler = func(ctx context.Context, msg *queue.SSVMessage, verifySig func(*spectypes.PartialSignatureMessages) error) error {
		calls++
		gotCtx = ctx
		gotMsg = msg
		gotVerifySig = verifySig
		return sentinelErr
	}

	msgID := ssvtestingutils.NewMsgID(networkconfig.TestNetwork.DomainType, []byte("pk"), spectypes.RoleCommittee)
	ssvMsg := &spectypes.SSVMessage{
		MsgType: spectypes.SSVPartialSignatureMsgType,
		MsgID:   msgID,
		Data:    []byte("invalid partial signature payload"),
	}
	msg := &queue.SSVMessage{
		SignedSSVMessage: &spectypes.SignedSSVMessage{SSVMessage: ssvMsg},
		SSVMessage:       ssvMsg,
	}

	err := ctr.handleWorkerMessages(t.Context(), msg)

	require.ErrorIs(t, err, sentinelErr)
	require.Equal(t, 1, calls)
	require.True(t, gotCtx == ctr.ctx)
	require.Same(t, msg, gotMsg)
	require.NotNil(t, gotVerifySig)
}

func TestSetupValidators(t *testing.T) {
	// Setup logger and mock controller
	logger := log.TestLogger(t)

	// Init global variables
	activationEpoch, exitEpoch := phase0.Epoch(1), goclient.FarFutureEpoch
	operatorIds := []uint64{1, 2, 3, 4}

	// Split a real validator key so that shares pass share public key validation.
	validatorPK, operators := buildValidCommittee(t, operatorIds)

	metadataLastMap := make(map[spectypes.ValidatorPK]time.Time)
	metadataLastMap[validatorPK] = time.Now()

	shareKey := operators[0].SharePubKey

	// A valid validator public key that the committee's shares don't reconstruct.
	otherValidatorPK, _ := buildValidCommittee(t, operatorIds)

	// A committee that reconstructs its validator public key, but whose operator 3 has a zero secret
	// share, so its share public key is the identity point.
	zeroShareValidatorPK, zeroShareOperators := buildCommitteeWithZeroShare(t, operatorIds, 3)
	require.Equal(t, append([]byte{0xc0}, make([]byte, 47)...), []byte(zeroShareOperators[2].SharePubKey))

	shareWithMetaData := &types.SSVShare{
		Share: spectypes.Share{
			ValidatorIndex:  1,
			Committee:       operators[:],
			ValidatorPubKey: validatorPK,
			SharePubKey:     shareKey,
		},
		Status:                    v1.ValidatorStateActiveOngoing,
		ActivationEpoch:           activationEpoch,
		ExitEpoch:                 exitEpoch,
		BeaconMetadataLastUpdated: time.Now(),
	}

	shareWithoutMetaData := &types.SSVShare{
		Share: spectypes.Share{
			Committee:       operators[:],
			ValidatorPubKey: validatorPK,
			SharePubKey:     shareKey,
		},
		OwnerAddress: common.BytesToAddress([]byte("62Ce5c69260bd819B4e0AD13f4b873074D479811")),
	}

	const (
		ownerAddr    = "67Ce5c69260bd819B4e0AD13f4b873074D479811"
		feeRecipient = "45E668aba4b7fc8761331EC3CE77584B7A99A51A"

		allErroredInitErr = "all 1 validators errored during initialization"
	)

	allOperatorData := []*registrystorage.OperatorData{
		buildOperatorData(1, ownerAddr),
		buildOperatorData(2, ownerAddr),
		buildOperatorData(3, ownerAddr),
		buildOperatorData(4, ownerAddr),
	}

	operatorDataStore := operatordatastore.New(buildOperatorData(1, ownerAddr))
	ownerAddressBytes := decodeHex(t, ownerAddr, "Failed to decode owner address")
	testValidator := setupTestValidator(t, createPubKey(byte('0')), ownerAddressBytes)

	opStorage, done := newOperatorStorageForTest(logger)
	defer done()

	testCases := []struct {
		bcMockTimes        int
		recipientFound     bool
		initedValidators   int
		initErr            string
		startedValidators  int
		startErrs          int
		name               string
		shares             []*types.SSVShare
		validatorStartFunc func(validator *validator.Validator) (bool, error)
		operatorData       []*registrystorage.OperatorData
	}{
		{
			name:              "setting fee recipient to storage data",
			shares:            []*types.SSVShare{shareWithMetaData, shareWithoutMetaData},
			recipientFound:    true,
			initedValidators:  1,
			initErr:           "",
			startedValidators: 1,
			startErrs:         0,
			bcMockTimes:       1,
			validatorStartFunc: func(validator *validator.Validator) (bool, error) {
				return true, nil
			},
			operatorData: allOperatorData,
		},
		{
			name:              "setting fee recipient to owner address",
			shares:            []*types.SSVShare{shareWithMetaData, shareWithoutMetaData},
			recipientFound:    false,
			initedValidators:  1,
			initErr:           "",
			startedValidators: 1,
			startErrs:         0,
			bcMockTimes:       1,
			validatorStartFunc: func(validator *validator.Validator) (bool, error) {
				return true, nil
			},
			operatorData: allOperatorData,
		},
		{
			name:              "start validator with metadata",
			shares:            []*types.SSVShare{shareWithMetaData},
			recipientFound:    false,
			initedValidators:  1,
			initErr:           "",
			startedValidators: 1,
			startErrs:         0,
			bcMockTimes:       0,
			validatorStartFunc: func(validator *validator.Validator) (bool, error) {
				return true, nil
			},
			operatorData: allOperatorData,
		},
		{
			name:              "start validator without validator metadata",
			bcMockTimes:       1,
			initedValidators:  0,
			initErr:           "",
			startedValidators: 0,
			startErrs:         0,
			recipientFound:    false,
			shares:            []*types.SSVShare{shareWithoutMetaData},
			validatorStartFunc: func(validator *validator.Validator) (bool, error) {
				return true, nil
			},
			operatorData: allOperatorData,
		},
		{
			name:              "failed to start validator",
			shares:            []*types.SSVShare{shareWithMetaData},
			recipientFound:    false,
			initedValidators:  1,
			initErr:           "",
			startedValidators: 0,
			startErrs:         1,
			bcMockTimes:       0,
			validatorStartFunc: func(validator *validator.Validator) (bool, error) {
				return true, errors.New("some error")
			},
			operatorData: allOperatorData,
		},
		{
			name: "operator data removed - enough for quorum committee members",
			shares: []*types.SSVShare{
				{
					Share: spectypes.Share{
						ValidatorIndex:  1,
						Committee:       operators[:],
						ValidatorPubKey: validatorPK,
						SharePubKey:     shareKey,
					},
					Status:                    v1.ValidatorStateActiveOngoing,
					ActivationEpoch:           activationEpoch,
					ExitEpoch:                 exitEpoch,
					BeaconMetadataLastUpdated: time.Now(),
				},
			},
			recipientFound:    false,
			initedValidators:  1,
			initErr:           "",
			startedValidators: 1,
			startErrs:         0,
			bcMockTimes:       0,
			validatorStartFunc: func(validator *validator.Validator) (bool, error) {
				return true, nil
			},
			operatorData: []*registrystorage.OperatorData{
				buildOperatorData(1, "67Ce5c69260bd819B4e0AD13f4b873074D479811"),
				buildOperatorData(2, "67Ce5c69260bd819B4e0AD13f4b873074D479812"),
				buildOperatorData(3, "67Ce5c69260bd819B4e0AD13f4b873074D479813"),
			},
		},
		{
			name: "share public keys do not reconstruct validator public key",
			shares: []*types.SSVShare{
				{
					Share: spectypes.Share{
						ValidatorIndex:  1,
						Committee:       operators[:],
						ValidatorPubKey: otherValidatorPK,
						SharePubKey:     shareKey,
					},
					Status:                    v1.ValidatorStateActiveOngoing,
					ActivationEpoch:           activationEpoch,
					ExitEpoch:                 exitEpoch,
					BeaconMetadataLastUpdated: time.Now(),
				},
			},
			recipientFound:    false,
			initedValidators:  0,
			initErr:           "",
			startedValidators: 0,
			startErrs:         0,
			bcMockTimes:       0,
			validatorStartFunc: func(validator *validator.Validator) (bool, error) {
				return true, nil
			},
			operatorData: allOperatorData,
		},
		{
			name: "committee has an identity share public key",
			shares: []*types.SSVShare{
				{
					Share: spectypes.Share{
						ValidatorIndex:  1,
						Committee:       zeroShareOperators,
						ValidatorPubKey: zeroShareValidatorPK,
						SharePubKey:     zeroShareOperators[0].SharePubKey,
					},
					Status:                    v1.ValidatorStateActiveOngoing,
					ActivationEpoch:           activationEpoch,
					ExitEpoch:                 exitEpoch,
					BeaconMetadataLastUpdated: time.Now(),
				},
			},
			recipientFound:    false,
			initedValidators:  0,
			initErr:           "",
			startedValidators: 0,
			startErrs:         0,
			bcMockTimes:       0,
			validatorStartFunc: func(validator *validator.Validator) (bool, error) {
				return true, nil
			},
			operatorData: allOperatorData,
		},
		{
			name: "operator data removed - not enough for quorum committee members",
			shares: []*types.SSVShare{
				{
					Share: spectypes.Share{
						ValidatorIndex:  1,
						Committee:       operators[:],
						ValidatorPubKey: validatorPK,
						SharePubKey:     shareKey,
					},
					Status:                    v1.ValidatorStateActiveOngoing,
					ActivationEpoch:           activationEpoch,
					ExitEpoch:                 exitEpoch,
					BeaconMetadataLastUpdated: time.Now(),
				},
			},
			recipientFound:    false,
			initedValidators:  0,
			initErr:           allErroredInitErr,
			startedValidators: 0,
			startErrs:         0,
			bcMockTimes:       0,
			validatorStartFunc: func(validator *validator.Validator) (bool, error) {
				return true, nil
			},
			operatorData: []*registrystorage.OperatorData{
				buildOperatorData(1, "67Ce5c69260bd819B4e0AD13f4b873074D479811"),
				buildOperatorData(2, "67Ce5c69260bd819B4e0AD13f4b873074D479812"),
			},
		},
		{
			// The invalid share is skipped and the other one fails (not enough operators for quorum),
			// so every share that could be initialized errored.
			name: "invalid share skipped and every other share errors",
			shares: []*types.SSVShare{
				{
					Share: spectypes.Share{
						ValidatorIndex:  1,
						Committee:       operators[:],
						ValidatorPubKey: otherValidatorPK,
						SharePubKey:     shareKey,
					},
					Status:                    v1.ValidatorStateActiveOngoing,
					ActivationEpoch:           activationEpoch,
					ExitEpoch:                 exitEpoch,
					BeaconMetadataLastUpdated: time.Now(),
				},
				{
					Share: spectypes.Share{
						ValidatorIndex:  2,
						Committee:       operators[:],
						ValidatorPubKey: validatorPK,
						SharePubKey:     shareKey,
					},
					Status:                    v1.ValidatorStateActiveOngoing,
					ActivationEpoch:           activationEpoch,
					ExitEpoch:                 exitEpoch,
					BeaconMetadataLastUpdated: time.Now(),
				},
			},
			recipientFound:    false,
			initedValidators:  0,
			initErr:           allErroredInitErr,
			startedValidators: 0,
			startErrs:         0,
			bcMockTimes:       0,
			validatorStartFunc: func(validator *validator.Validator) (bool, error) {
				return true, nil
			},
			operatorData: []*registrystorage.OperatorData{
				buildOperatorData(1, "67Ce5c69260bd819B4e0AD13f4b873074D479811"),
				buildOperatorData(2, "67Ce5c69260bd819B4e0AD13f4b873074D479812"),
			},
		},
		{
			// Same as above, but the invalid share has no metadata yet: it's still skipped as invalid,
			// not as missing metadata, so every other share errored.
			name: "invalid share without metadata skipped and every other share errors",
			shares: []*types.SSVShare{
				{
					Share: spectypes.Share{
						Committee:       operators[:],
						ValidatorPubKey: otherValidatorPK,
						SharePubKey:     shareKey,
					},
				},
				{
					Share: spectypes.Share{
						ValidatorIndex:  2,
						Committee:       operators[:],
						ValidatorPubKey: validatorPK,
						SharePubKey:     shareKey,
					},
					Status:                    v1.ValidatorStateActiveOngoing,
					ActivationEpoch:           activationEpoch,
					ExitEpoch:                 exitEpoch,
					BeaconMetadataLastUpdated: time.Now(),
				},
			},
			recipientFound:    false,
			initedValidators:  0,
			initErr:           allErroredInitErr,
			startedValidators: 0,
			startErrs:         0,
			bcMockTimes:       0,
			validatorStartFunc: func(validator *validator.Validator) (bool, error) {
				return true, nil
			},
			operatorData: []*registrystorage.OperatorData{
				buildOperatorData(1, "67Ce5c69260bd819B4e0AD13f4b873074D479811"),
				buildOperatorData(2, "67Ce5c69260bd819B4e0AD13f4b873074D479812"),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ctrl := gomock.NewController(t)
			defer ctrl.Finish()
			bc := beacon.NewMockBeaconNode(ctrl)
			storageMap := ibftstorage.NewStores()
			p2pNet := mocks.NewMockP2PNetwork(ctrl)
			sharesStorage := mocks.NewMockSharesStorage(ctrl)
			sharesStorage.EXPECT().Get(gomock.Any(), gomock.Any()).Return(shareWithMetaData, true).AnyTimes()
			sharesStorage.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any()).Return(tc.shares).AnyTimes()

			testValidatorsMap := map[spectypes.ValidatorPK]*validator.Validator{
				testValidator.Share.ValidatorPubKey: testValidator,
			}
			committeeMap := make(map[spectypes.CommitteeID]*validator.Committee)
			mockValidatorsMap := validators.New(t.Context(), validators.WithInitialState(testValidatorsMap, committeeMap))

			err := opStorage.DropOperators()
			require.NoError(t, err)
			for _, data := range tc.operatorData {
				_, err := opStorage.SaveOperatorData(nil, data)
				require.NoError(t, err)
			}

			// Set up the controller with mock data
			controllerOptions := MockControllerOptions{
				beacon:            bc,
				network:           p2pNet,
				networkConfig:     networkconfig.TestNetwork,
				sharesStorage:     sharesStorage,
				operatorDataStore: operatorDataStore,
				operatorStorage:   opStorage,
				validatorsMap:     mockValidatorsMap,
				validatorCommonOpts: &validator.CommonOptions{
					NetworkConfig: networkconfig.TestNetwork,
					Storage:       storageMap,
				},
			}

			ctr := setupController(t, logger, controllerOptions)
			ctr.validatorStartFunc = tc.validatorStartFunc

			initedValidators, err := ctr.InitValidators()
			if tc.initErr != "" {
				require.ErrorContains(t, err, tc.initErr)
			} else {
				require.NoError(t, err)
			}
			require.Len(t, initedValidators, tc.initedValidators, "%s", tc.name)

			started, errs := ctr.startValidators(initedValidators)
			require.Equal(t, tc.startErrs, len(errs), "%s", tc.name)
			require.Equal(t, tc.startedValidators, started, "%s", tc.name)
		})
	}
}

func TestGetValidator(t *testing.T) {
	// Setup logger and mock controller
	logger := log.TestLogger(t)

	// Initialize a test validator with the decoded owner address
	testValidator := &validator.Validator{
		Share: &types.SSVShare{},
	}

	testValidatorsMap := map[spectypes.ValidatorPK]*validator.Validator{
		createPubKey(byte('0')): testValidator,
	}
	mockValidatorsMap := validators.New(t.Context(), validators.WithInitialState(testValidatorsMap, nil))
	// Set up the controller with mock data
	controllerOptions := MockControllerOptions{
		validatorsMap: mockValidatorsMap,
	}
	ctr := setupController(t, logger, controllerOptions)

	// Execute the function under test and validate results
	_, found := ctr.GetValidator(createPubKey(byte('0')))
	require.True(t, found)
	_, found = ctr.GetValidator(createPubKey(byte('1')))
	require.False(t, found)
}

func TestGetValidatorStats(t *testing.T) {
	// Common setup
	logger := log.TestLogger(t)
	ctrl := gomock.NewController(t)
	bc := beacon.NewMockBeaconNode(ctrl)
	activationEpoch, exitEpoch := phase0.Epoch(1), goclient.FarFutureEpoch

	t.Run("Test with multiple operators", func(t *testing.T) {
		// Setup for this subtest
		operatorIds := []uint64{1, 2, 3}
		operators := make([]*spectypes.ShareMember, len(operatorIds))
		for i, id := range operatorIds {
			operators[i] = &spectypes.ShareMember{Signer: id}
		}

		// Create a sample SSVShare slice for this subtest
		sharesSlice := []*types.SSVShare{
			{
				Share: spectypes.Share{
					Committee: operators,
				},
				Status:          v1.ValidatorStateActiveOngoing,
				ActivationEpoch: activationEpoch,
				ExitEpoch:       exitEpoch,
			},
			{
				Share: spectypes.Share{
					Committee: operators[1:],
				},
				Status: v1.ValidatorStatePendingInitialized, // Some other status
			},
		}

		// Set up the controller with mock data for this subtest
		controllerOptions := MockControllerOptions{
			sharesStorage:     mockShares(sharesSlice),
			validatorsMap:     validators.New(t.Context()),
			operatorDataStore: operatordatastore.New(buildOperatorData(1, "67Ce5c69260bd819B4e0AD13f4b873074D479811")),
			beacon:            bc,
		}

		ctr := setupController(t, logger, controllerOptions)

		// Execute the function under test and validate results for this subtest
		allShares, activeShares, operatorShares, err := ctr.GetValidatorStats()
		require.NoError(t, err, "Failed to get validator stats")
		require.Equal(t, len(sharesSlice), int(allShares), "Unexpected total shares count")
		require.Equal(t, 1, int(activeShares), "Unexpected active shares count")
		require.Equal(t, 1, int(operatorShares), "Unexpected operator shares count")
	})

	t.Run("Test with single operator", func(t *testing.T) {
		// Setup for this subtest
		operatorIds := []uint64{1}
		operators := make([]*spectypes.ShareMember, len(operatorIds))
		for i, id := range operatorIds {
			operators[i] = &spectypes.ShareMember{Signer: id}
		}

		// Create a sample SSVShare slice for this subtest
		sharesSlice := []*types.SSVShare{
			{
				Share: spectypes.Share{
					Committee: operators,
				},
				Status: v1.ValidatorStateActiveOngoing,
			},
		}

		// Set up the controller with mock data for this subtest
		controllerOptions := MockControllerOptions{
			sharesStorage:     mockShares(sharesSlice),
			validatorsMap:     validators.New(t.Context()),
			operatorDataStore: operatordatastore.New(buildOperatorData(1, "67Ce5c69260bd819B4e0AD13f4b873074D479811")),
			beacon:            bc,
		}
		ctr := setupController(t, logger, controllerOptions)

		// Execute the function under test and validate results for this subtest
		allShares, activeShares, operatorShares, err := ctr.GetValidatorStats()
		require.NoError(t, err, "Failed to get validator stats")
		require.Equal(t, len(sharesSlice), int(allShares), "Unexpected total shares count")
		require.Equal(t, 1, int(activeShares), "Unexpected active shares count")
		require.Equal(t, 1, int(operatorShares), "Unexpected operator shares count")
	})

	t.Run("Test with no operators", func(t *testing.T) {
		// Create a sample SSVShare slice for this subtest
		sharesSlice := []*types.SSVShare{
			{
				Share: spectypes.Share{
					Committee: nil,
				},
				Status: v1.ValidatorStateActiveOngoing,
			},
		}

		// Set up the controller with mock data for this subtest
		controllerOptions := MockControllerOptions{
			sharesStorage:     mockShares(sharesSlice),
			validatorsMap:     validators.New(t.Context()),
			operatorDataStore: operatordatastore.New(buildOperatorData(1, "67Ce5c69260bd819B4e0AD13f4b873074D479811")),
			beacon:            bc,
		}
		ctr := setupController(t, logger, controllerOptions)

		// Execute the function under test and validate results for this subtest
		allShares, activeShares, operatorShares, err := ctr.GetValidatorStats()
		require.NoError(t, err, "Failed to get validator stats")
		require.Equal(t, len(sharesSlice), int(allShares), "Unexpected total shares count")
		require.Equal(t, 1, int(activeShares), "Unexpected active shares count")
		require.Equal(t, 0, int(operatorShares), "Unexpected operator shares count")
	})

	t.Run("Test with varying statuses", func(t *testing.T) {
		// Setup for this subtest
		operatorIds := []uint64{1}
		operators := make([]*spectypes.ShareMember, len(operatorIds))
		for i, id := range operatorIds {
			operators[i] = &spectypes.ShareMember{Signer: id}
		}

		// Create a sample SSVShare slice for this subtest
		sharesSlice := []*types.SSVShare{
			{
				Share: spectypes.Share{
					Committee: operators,
				},
				Status: v1.ValidatorStateActiveOngoing,
			},
			{
				Share: spectypes.Share{
					Committee: operators,
				},
				Status: v1.ValidatorStatePendingInitialized,
			},
		}

		// Set up the controller with mock data for this subtest
		controllerOptions := MockControllerOptions{
			sharesStorage:     mockShares(sharesSlice),
			validatorsMap:     validators.New(t.Context()),
			operatorDataStore: operatordatastore.New(buildOperatorData(1, "67Ce5c69260bd819B4e0AD13f4b873074D479811")),
			beacon:            bc,
		}
		ctr := setupController(t, logger, controllerOptions)

		// Execute the function under test and validate results for this subtest
		allShares, activeShares, operatorShares, err := ctr.GetValidatorStats()
		require.NoError(t, err, "Failed to get validator stats")
		require.Equal(t, len(sharesSlice), int(allShares), "Unexpected total shares count")
		require.Equal(t, 1, int(activeShares), "Unexpected active shares count")
		require.Equal(t, 2, int(operatorShares), "Unexpected operator shares count")
	})
}

func TestFeeRecipientChangeNotification(t *testing.T) {
	logger := log.TestLogger(t)

	t.Run("notifies on UpdateFeeRecipient", func(t *testing.T) {
		ownerAddressBytes := decodeHex(t, "67Ce5c69260bd819B4e0AD13f4b873074D479811", "owner address")
		newFeeRecipientBytes := decodeHex(t, "45E668aba4b7fc8761331EC3CE77584B7A99A51A", "new fee recipient")

		testValidator := setupTestValidator(t, createPubKey(byte('0')), ownerAddressBytes)
		testValidatorsMap := map[spectypes.ValidatorPK]*validator.Validator{
			testValidator.Share.ValidatorPubKey: testValidator,
		}
		mockValidatorsMap := validators.New(t.Context(), validators.WithInitialState(testValidatorsMap, nil))

		controllerOptions := MockControllerOptions{
			validatorsMap: mockValidatorsMap,
		}
		ctr := setupController(t, logger, controllerOptions)

		// Get the fee recipient change channel
		feeRecipientChangeCh := ctr.FeeRecipientChangeChan()

		// Also need to set up validator registration channel as UpdateFeeRecipient expects it
		validatorRegistrationCh := make(chan duties.RegistrationDescriptor, 1)
		ctr.validatorRegistrationCh = validatorRegistrationCh

		// Set up goroutine to listen for the notification before calling UpdateFeeRecipient
		notificationReceived := make(chan bool, 1)
		go func() {
			select {
			case <-feeRecipientChangeCh:
				notificationReceived <- true
			case <-time.After(time.Second):
				notificationReceived <- false
			}
		}()

		// Update fee recipient
		err := ctr.UpdateFeeRecipient(common.BytesToAddress(ownerAddressBytes), common.BytesToAddress(newFeeRecipientBytes), 1)
		require.NoError(t, err)

		// Verify notification was sent
		require.True(t, <-notificationReceived, "expected fee recipient change notification but didn't receive one")
	})
}

func TestUpdateFeeRecipient(t *testing.T) {
	// Setup logger for testing
	logger := log.TestLogger(t)

	ownerAddressBytes := decodeHex(t, "67Ce5c69260bd819B4e0AD13f4b873074D479811", "Failed to decode owner address")
	fakeOwnerAddressBytes := decodeHex(t, "61Ce5c69260bd819B4e0AD13f4b873074D479811", "Failed to decode fake owner address")
	secondFeeRecipientBytes := decodeHex(t, "45E668aba4b7fc8761331EC3CE77584B7A99A51A", "Failed to decode second fee recipient address")

	const blockNumber = uint64(2)

	t.Run("Test with right owner address", func(t *testing.T) {
		ctrl := gomock.NewController(t)
		defer ctrl.Finish()

		testValidator := setupTestValidator(t, createPubKey(byte('0')), ownerAddressBytes)

		testValidatorsMap := map[spectypes.ValidatorPK]*validator.Validator{
			testValidator.Share.ValidatorPubKey: testValidator,
		}
		mockValidatorsMap := validators.New(t.Context(), validators.WithInitialState(testValidatorsMap, nil))

		controllerOptions := MockControllerOptions{
			validatorsMap: mockValidatorsMap,
		}
		ctr := setupController(t, logger, controllerOptions)
		validatorRegistrationCh := make(chan duties.RegistrationDescriptor, 1)
		ctr.validatorRegistrationCh = validatorRegistrationCh

		err := ctr.UpdateFeeRecipient(common.BytesToAddress(ownerAddressBytes), common.BytesToAddress(secondFeeRecipientBytes), blockNumber)
		require.NoError(t, err, "Unexpected error while updating fee recipient with correct owner address")

		// Verify that a registration message was sent with the new fee recipient
		select {
		case regDescriptor := <-validatorRegistrationCh:
			require.Equal(t, testValidator.Share.ValidatorIndex, regDescriptor.ValidatorIndex)
			pkWant := phase0.BLSPubKey{}
			copy(pkWant[:], testValidator.Share.ValidatorPubKey[:])
			require.Equal(t, pkWant, regDescriptor.ValidatorPubkey)
			require.Equal(t, secondFeeRecipientBytes, regDescriptor.FeeRecipient)
			require.Equal(t, blockNumber, regDescriptor.BlockNumber)
		case <-time.After(time.Second):
			t.Fatal("Expected registration descriptor but got none")
		}
	})

	t.Run("Test with wrong owner address", func(t *testing.T) {
		testValidator := setupTestValidator(t, createPubKey(byte('0')), ownerAddressBytes)
		testValidatorsMap := map[spectypes.ValidatorPK]*validator.Validator{
			testValidator.Share.ValidatorPubKey: testValidator,
		}
		mockValidatorsMap := validators.New(t.Context(), validators.WithInitialState(testValidatorsMap, nil))
		controllerOptions := MockControllerOptions{validatorsMap: mockValidatorsMap}

		ctr := setupController(t, logger, controllerOptions)
		validatorRegistrationCh := make(chan duties.RegistrationDescriptor, 1)
		ctr.validatorRegistrationCh = validatorRegistrationCh

		err := ctr.UpdateFeeRecipient(common.BytesToAddress(fakeOwnerAddressBytes), common.BytesToAddress(secondFeeRecipientBytes), 1)
		require.NoError(t, err, "Unexpected error while updating fee recipient with incorrect owner address")

		// Verify that no registration message was sent because owner address doesn't match
		select {
		case <-validatorRegistrationCh:
			t.Fatal("Unexpected registration descriptor sent for wrong owner address")
		case <-time.After(100 * time.Millisecond):
			// Expected - no message should be sent
		}
	})
}

func setupController(t *testing.T, logger *zap.Logger, opts MockControllerOptions) Controller {
	// Default to test network config if not provided.
	if opts.networkConfig == nil {
		opts.networkConfig = networkconfig.TestNetwork
	}

	return Controller{
		logger:               logger,
		beacon:               opts.beacon,
		network:              opts.network,
		ibftStorageMap:       opts.StorageMap,
		operatorDataStore:    opts.operatorDataStore,
		sharesStorage:        opts.sharesStorage,
		operatorsStorage:     opts.operatorStorage,
		validatorsMap:        opts.validatorsMap,
		validatorStore:       opts.validatorStore,
		ctx:                  t.Context(),
		validatorCommonOpts:  opts.validatorCommonOpts,
		networkConfig:        opts.networkConfig,
		messageRouter:        newMessageRouter(logger),
		validatorsInitDone:   make(chan struct{}),
		indicesChangeCh:      make(chan struct{}, 32),
		feeRecipientChangeCh: make(chan struct{}, 1),
		messageWorker: worker.NewWorker(logger, &worker.Config{
			Ctx:          t.Context(),
			WorkersCount: 1,
			Buffer:       100,
		}),
	}
}

func generateChangeRoundMsg(t *testing.T, identifier spectypes.MessageID) []byte {
	msg := specqbft.Message{
		MsgType:    specqbft.RoundChangeMsgType,
		Height:     0,
		Round:      1,
		Identifier: identifier[:],
		Root:       [32]byte{1, 2, 3},
	}

	msgEncoded, err := msg.Encode()
	if err != nil {
		panic(err)
	}
	sig := append([]byte{1, 2, 3, 4}, make([]byte, 92)...)
	sm := &spectypes.SignedSSVMessage{
		SSVMessage: &spectypes.SSVMessage{
			MsgType: spectypes.SSVConsensusMsgType,
			MsgID:   spectypes.MessageID(msg.Identifier),
			Data:    msgEncoded,
		},
		FullData:    []byte{1, 2, 3, 4},
		Signatures:  append(make([][]byte, 0), sig),
		OperatorIDs: []spectypes.OperatorID{1, 2, 3},
	}
	res, err := sm.Encode()
	require.NoError(t, err)
	return res
}

func generateDecidedMessage(t *testing.T, identifier spectypes.MessageID) []byte {
	// sm := specqbft.SignedMessage{
	// 	Signature: append([]byte{1, 2, 3, 4}, make([]byte, 92)...),
	// 	Signers:   []spectypes.OperatorID{1, 2, 3},
	// 	Message: specqbft.Message{
	// 		MsgType:    specqbft.CommitMsgType,
	// 		Height:     0,
	// 		Round:      1,
	// 		Identifier: identifier[:],
	// 		Root:       [32]byte{1, 2, 3},
	// 	},
	// }

	msg := specqbft.Message{
		MsgType:    specqbft.CommitMsgType,
		Height:     0,
		Round:      1,
		Identifier: identifier[:],
		Root:       [32]byte{1, 2, 3},
	}
	msgEncoded, err := msg.Encode()
	if err != nil {
		panic(err)
	}
	sig := append([]byte{1, 2, 3, 4}, make([]byte, 92)...)
	sm := &spectypes.SignedSSVMessage{
		SSVMessage: &spectypes.SSVMessage{
			MsgType: spectypes.SSVConsensusMsgType,
			MsgID:   spectypes.MessageID(msg.Identifier),
			Data:    msgEncoded,
		},
		FullData:    []byte{1, 2, 3, 4},
		Signatures:  append(make([][]byte, 0), sig),
		OperatorIDs: []spectypes.OperatorID{1, 2, 3},
	}
	res, err := sm.Encode()
	require.NoError(t, err)
	return res
}

func setupTestValidator(t *testing.T, validatorPk spectypes.ValidatorPK, ownerAddressBytes []byte) *validator.Validator {
	return &validator.Validator{
		DutyRunners: runner.ValidatorDutyRunners{},

		Share: &types.SSVShare{
			Share: spectypes.Share{
				ValidatorPubKey: validatorPk,
			},
			OwnerAddress: common.BytesToAddress(ownerAddressBytes),
		},

		Queues: map[spectypes.RunnerRole]queue.Queue{
			types.RoleValidatorRegistration: queue.New(log.TestLogger(t), 1000),
		},
	}
}

func getBaseStorage(logger *zap.Logger) (basedb.Database, error) {
	return kv.NewInMemory(logger, basedb.Options{})
}

func decodeHex(t *testing.T, hexStr string, errMsg string) []byte {
	bytes, err := hex.DecodeString(hexStr)
	require.NoError(t, err, errMsg)
	return bytes
}

func buildOperatorData(id uint64, ownerAddress string) *registrystorage.OperatorData {
	return &registrystorage.OperatorData{
		ID:           id,
		PublicKey:    base64.StdEncoding.EncodeToString([]byte("samplePublicKey")),
		OwnerAddress: common.BytesToAddress([]byte(ownerAddress)),
	}
}

func createKey() ([]byte, error) {
	pubKey := make([]byte, 48)
	_, err := rand.Read(pubKey)
	if err != nil {
		fmt.Println("Error generating random bytes:", err)
		return nil, err
	}
	return pubKey, nil
}

func setupCommonTestComponents(t *testing.T, operatorPrivKey keys.OperatorPrivateKey) (*gomock.Controller, *zap.Logger, *mocks.MockSharesStorage, *mocks.MockP2PNetwork, ekm.KeyManager, *beacon.MockBeaconNode) {
	logger := log.TestLogger(t)
	ctrl := gomock.NewController(t)
	bc := beacon.NewMockBeaconNode(ctrl)
	p2pNet := mocks.NewMockP2PNetwork(ctrl)
	sharesStorage := mocks.NewMockSharesStorage(ctrl)

	db, err := getBaseStorage(logger)
	require.NoError(t, err)
	km, err := ekm.NewLocalKeyManager(logger, ekmadapter.NewDatabaseAdapter(db), networkconfig.TestNetwork.Beacon, operatorPrivKey)
	require.NoError(t, err)
	return ctrl, logger, sharesStorage, p2pNet, km, bc
}

func buildOperators(t *testing.T) []*spectypes.ShareMember {
	operatorIds := []uint64{1, 2, 3, 4}
	operators := make([]*spectypes.ShareMember, len(operatorIds))
	for i, id := range operatorIds {
		operatorKey, keyError := createKey()
		require.NoError(t, keyError)
		operators[i] = &spectypes.ShareMember{Signer: id, SharePubKey: operatorKey}
	}
	return operators
}

// buildValidCommittee splits a fresh validator key into shares for the given operators
// so that the resulting committee passes share public key validation.
func buildValidCommittee(t *testing.T, operatorIDs []uint64) (spectypes.ValidatorPK, []*spectypes.ShareMember) {
	threshold.Init()
	quorum, _ := types.ComputeQuorumAndPartialQuorum(uint64(len(operatorIDs)))
	poly := make([]bls.SecretKey, quorum)
	for i := range poly {
		poly[i].SetByCSPRNG()
	}

	committee := make([]*spectypes.ShareMember, len(operatorIDs))
	for i, id := range operatorIDs {
		var blsID bls.ID
		require.NoError(t, blsID.SetDecString(fmt.Sprintf("%d", id)))
		var share bls.SecretKey
		require.NoError(t, share.Set(poly, &blsID))
		committee[i] = &spectypes.ShareMember{Signer: id, SharePubKey: share.GetPublicKey().Serialize()}
	}
	return spectypes.ValidatorPK(poly[0].GetPublicKey().Serialize()), committee
}

// buildCommitteeWithZeroShare is buildValidCommittee with the polynomial f = (x - zeroAt) * g, g random
// of degree quorum-2: f still has degree quorum-1, but operator zeroAt's secret share is zero.
func buildCommitteeWithZeroShare(t *testing.T, operatorIDs []uint64, zeroAt uint64) (spectypes.ValidatorPK, []*spectypes.ShareMember) {
	threshold.Init()
	quorum, _ := types.ComputeQuorumAndPartialQuorum(uint64(len(operatorIDs)))
	g := make([]bls.Fr, quorum-1)
	for i := range g {
		g[i].SetByCSPRNG()
	}
	eval := func(x uint64) *bls.PublicKey {
		var fx, acc, z, d bls.Fr
		fx.SetInt64(int64(x))
		for i := len(g) - 1; i >= 0; i-- { // Horner
			bls.FrMul(&acc, &acc, &fx)
			bls.FrAdd(&acc, &acc, &g[i])
		}
		z.SetInt64(int64(zeroAt))
		bls.FrSub(&d, &fx, &z)
		bls.FrMul(&acc, &acc, &d)
		return bls.CastToSecretKey(&acc).GetPublicKey()
	}

	committee := make([]*spectypes.ShareMember, len(operatorIDs))
	for i, id := range operatorIDs {
		committee[i] = &spectypes.ShareMember{Signer: id, SharePubKey: eval(id).Serialize()}
	}
	return spectypes.ValidatorPK(eval(0).Serialize()), committee
}

func createPubKey(input byte) spectypes.ValidatorPK {
	var byteArray [48]byte
	for i := range byteArray {
		byteArray[i] = input
	}
	return byteArray
}

func newOperatorStorageForTest(logger *zap.Logger) (registrystorage.Operators, func()) {
	db, err := kv.NewInMemory(logger, basedb.Options{})
	if err != nil {
		return nil, func() {}
	}
	s, err := registrystorage.NewOperatorsStorage(logger, db, []byte("test"))
	if err != nil {
		return nil, func() {}
	}
	return s, func() {
		db.Close()
	}
}

func TestHandleMetadataUpdates(t *testing.T) {
	testCases := []struct {
		name                    string
		metadataBefore          beacon.ValidatorMetadataMap
		metadataAfter           beacon.ValidatorMetadataMap
		expectIndicesChange     bool
		invalidShares           bool
		mockSharesStorageExpect func(mockSharesStorage *mocks.MockSharesStorage)
	}{
		{
			name: "report indices change (Unknown → ActiveOngoing)",
			metadataBefore: beacon.ValidatorMetadataMap{
				spectypes.ValidatorPK{0x01}: {
					Status: v1.ValidatorStateUnknown,
				},
			},
			metadataAfter: beacon.ValidatorMetadataMap{
				spectypes.ValidatorPK{0x01}: {
					Index:  1,
					Status: v1.ValidatorStateActiveOngoing,
				},
			},
			expectIndicesChange: true,
		},
		{
			name: "report indices change (PendingQueued → ActiveOngoing)",
			metadataBefore: beacon.ValidatorMetadataMap{
				spectypes.ValidatorPK{0x01}: {
					Index:           1,
					Status:          v1.ValidatorStatePendingQueued,
					ActivationEpoch: goclient.FarFutureEpoch,
				},
			},
			metadataAfter: beacon.ValidatorMetadataMap{
				spectypes.ValidatorPK{0x01}: {
					Index:  1,
					Status: v1.ValidatorStateActiveOngoing,
				},
			},
			expectIndicesChange: false,
		},
		{
			name: "no report indices change (ActiveOngoing → ActiveOngoing)",
			metadataBefore: beacon.ValidatorMetadataMap{
				spectypes.ValidatorPK{0x01}: {
					Index:  1,
					Status: v1.ValidatorStateActiveOngoing,
				},
			},
			metadataAfter: beacon.ValidatorMetadataMap{
				spectypes.ValidatorPK{0x01}: {
					Index:  1,
					Status: v1.ValidatorStateActiveOngoing,
				},
			},
			expectIndicesChange: false,
		},
		{
			name: "no report indices change (ActiveOngoing → ActiveExiting)",
			metadataBefore: beacon.ValidatorMetadataMap{
				spectypes.ValidatorPK{0x01}: {
					Index:  1,
					Status: v1.ValidatorStateActiveOngoing,
				},
			},
			metadataAfter: beacon.ValidatorMetadataMap{
				spectypes.ValidatorPK{0x01}: {
					Index:  1,
					Status: v1.ValidatorStateActiveExiting,
				},
			},
			expectIndicesChange: false,
		},
		{
			name: "no report indices change (ActiveExiting → ExitedUnslashed)",
			metadataBefore: beacon.ValidatorMetadataMap{
				spectypes.ValidatorPK{0x01}: {
					Index:  1,
					Status: v1.ValidatorStateActiveExiting,
				},
			},
			metadataAfter: beacon.ValidatorMetadataMap{
				spectypes.ValidatorPK{0x01}: {
					Index:  1,
					Status: v1.ValidatorStateExitedUnslashed,
				},
			},
			expectIndicesChange: false,
		},
		{
			name: "no report indices change (ActiveOngoing → ActiveSlashed)",
			metadataBefore: beacon.ValidatorMetadataMap{
				spectypes.ValidatorPK{0x01}: {
					Index:  1,
					Status: v1.ValidatorStateActiveOngoing,
				},
			},
			metadataAfter: beacon.ValidatorMetadataMap{
				spectypes.ValidatorPK{0x01}: {
					Index:  1,
					Status: v1.ValidatorStateActiveSlashed,
				},
			},
			expectIndicesChange: false,
		},
		{
			name: "no report indices change - validator not found before starting (Unknown → ActiveOngoing)",
			metadataBefore: beacon.ValidatorMetadataMap{
				spectypes.ValidatorPK{0x01}: {
					Status: v1.ValidatorStateUnknown,
				},
			},
			metadataAfter: beacon.ValidatorMetadataMap{
				spectypes.ValidatorPK{0x01}: {
					Index:  1,
					Status: v1.ValidatorStateActiveOngoing,
				},
			},
			expectIndicesChange: false,
			mockSharesStorageExpect: func(mockSharesStorage *mocks.MockSharesStorage) {
				mockSharesStorage.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return([]*types.SSVShare{}).AnyTimes()
			},
		},
		{
			name: "no report indices change - invalid share is not started (Unknown → ActiveOngoing)",
			metadataBefore: beacon.ValidatorMetadataMap{
				spectypes.ValidatorPK{0x01}: {
					Status: v1.ValidatorStateUnknown,
				},
			},
			metadataAfter: beacon.ValidatorMetadataMap{
				spectypes.ValidatorPK{0x01}: {
					Index:  1,
					Status: v1.ValidatorStateActiveOngoing,
				},
			},
			expectIndicesChange: false,
			invalidShares:       true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			validatorCtrl, mockSharesStorage := prepareController(t)

			if tc.mockSharesStorageExpect != nil {
				tc.mockSharesStorageExpect(mockSharesStorage)
			} else {
				shares := make([]*types.SSVShare, 0, len(tc.metadataAfter))
				for _, metadata := range tc.metadataAfter {
					share := &types.SSVShare{}
					share.ValidatorPubKey, share.Committee = buildValidCommittee(t, []uint64{1, 2, 3, 4})
					if tc.invalidShares {
						// A valid validator public key that the committee's shares don't reconstruct.
						share.ValidatorPubKey, _ = buildValidCommittee(t, []uint64{1, 2, 3, 4})
					}
					share.SharePubKey = share.Committee[0].SharePubKey
					share.SetBeaconMetadata(metadata)
					shares = append(shares, share)
				}
				mockSharesStorage.EXPECT().List(gomock.Any(), gomock.Any(), gomock.Any(), gomock.Any()).Return(shares).AnyTimes()
			}

			syncBatch := metadata.SyncBatch{
				Before: tc.metadataBefore,
				After:  tc.metadataAfter,
			}

			var done <-chan struct{}

			if tc.expectIndicesChange {
				done = waitForIndicesChange(validatorCtrl.logger, validatorCtrl.indicesChangeCh, 400*time.Millisecond)
			} else {
				done = waitForNoAction(validatorCtrl.logger, validatorCtrl.indicesChangeCh, 400*time.Millisecond)
			}

			require.NoError(t, validatorCtrl.handleMetadataUpdate(validatorCtrl.ctx, syncBatch))
			<-done // Ensure the goroutine has completed before exiting the test
		})
	}
}

func waitForIndicesChange(logger *zap.Logger, indicesChange chan struct{}, timeout time.Duration) <-chan struct{} {
	done := make(chan struct{})

	go func() {
		defer close(done)
		select {
		case <-indicesChange:
			logger.Debug("indices change received")
		case <-time.After(timeout):
			panic("Timeout: no indices change received")
		}
	}()

	return done
}

func waitForNoAction(logger *zap.Logger, indicesChange chan struct{}, timeout time.Duration) <-chan struct{} {
	done := make(chan struct{})

	go func() {
		defer close(done)
		select {
		case <-indicesChange:
			panic("Unexpected indices change received")
		case <-time.After(timeout):
			logger.Debug("expected: no indices change received")
		}
	}()

	return done
}

func prepareController(t *testing.T) (*Controller, *mocks.MockSharesStorage) {
	ctrl := gomock.NewController(t)
	t.Cleanup(ctrl.Finish) // Ensures gomock is properly cleaned up after the test

	logger := log.TestLogger(t)
	ctx := t.Context()

	operators := buildOperators(t)
	operatorsStorage, done := newOperatorStorageForTest(logger)
	t.Cleanup(done)

	operatorDataStore := operatordatastore.New(buildOperatorData(operators[0].Signer, "ownerAddress1"))
	for i, operator := range operators {
		od := buildOperatorData(operator.Signer, fmt.Sprintf("ownerAddress%d", i))
		found, err := operatorsStorage.SaveOperatorData(nil, od)
		require.NoError(t, err)
		require.False(t, found)
	}

	mockSharesStorage := mocks.NewMockSharesStorage(ctrl)
	mockBeaconNode := beacon.NewMockBeaconNode(ctrl)
	mockValidatorsMap := validators.New(ctx)

	validatorCtrl := &Controller{
		ctx:                  ctx,
		beacon:               mockBeaconNode,
		logger:               logger,
		operatorDataStore:    operatorDataStore,
		operatorsStorage:     operatorsStorage,
		sharesStorage:        mockSharesStorage,
		validatorsMap:        mockValidatorsMap,
		networkConfig:        networkconfig.TestNetwork,
		indicesChangeCh:      make(chan struct{}, 1), // Buffered channel for each test
		feeRecipientChangeCh: make(chan struct{}, 1), // Prevent timeout path in tests that trigger metadata updates
		validatorCommonOpts: &validator.CommonOptions{
			NetworkConfig: networkconfig.TestNetwork,
		},
		validatorStartFunc: func(validator *validator.Validator) (bool, error) {
			return true, nil
		},
	}

	return validatorCtrl, mockSharesStorage
}

type mockShares []*types.SSVShare

func (m mockShares) Range(_ basedb.Reader, fn func(*types.SSVShare) bool) {
	for _, share := range m {
		if !fn(share) {
			break
		}
	}
}

func (m mockShares) Get(_ basedb.Reader, pubKey []byte) (*types.SSVShare, bool) {
	for _, share := range m {
		if bytes.Equal(share.SharePubKey, pubKey) {
			return share, true
		}
	}
	return nil, false
}

func (m mockShares) List(_ basedb.Reader, filters ...registrystorage.SharesFilter) []*types.SSVShare {
	return m
}
func (m mockShares) Save(_ basedb.ReadWriter, shares ...*types.SSVShare) error { return nil }
func (m mockShares) Delete(_ basedb.ReadWriter, pubKey []byte) error           { return nil }
func (m mockShares) Drop() error                                               { return nil }
func (m mockShares) UpdateValidatorsMetadata(metadataMap beacon.ValidatorMetadataMap) (beacon.ValidatorMetadataMap, error) {
	return nil, nil
}

func buildProposerFTestNetworkConfig(t *testing.T, booleForkEpoch phase0.Epoch) *networkconfig.Network {
	t.Helper()

	ssvCopy := *networkconfig.TestNetwork.SSV
	ssvCopy.Forks.Boole = booleForkEpoch

	netCfg := *networkconfig.TestNetwork
	netCfg.SSV = &ssvCopy
	return &netCfg
}

func buildProposerFTestCommittee() []*spectypes.Operator {
	return []*spectypes.Operator{
		{OperatorID: 1, SSVOperatorPubKey: []byte("op-1")},
		{OperatorID: 2, SSVOperatorPubKey: []byte("op-2")},
		{OperatorID: 3, SSVOperatorPubKey: []byte("op-3")},
		{OperatorID: 4, SSVOperatorPubKey: []byte("op-4")},
	}
}

func TestSetupRunnersProposerF(t *testing.T) {
	netCfg := buildProposerFTestNetworkConfig(t, phase0.Epoch(math.MaxUint64)) // pre-Boole-fork
	committee := buildProposerFTestCommittee()

	share := &types.SSVShare{
		Share: spectypes.Share{
			ValidatorIndex:  1,
			ValidatorPubKey: createPubKey(byte('1')),
			SharePubKey:     make([]byte, 48),
		},
	}
	operator := &spectypes.CommitteeMember{
		OperatorID: 1,
		Committee:  committee,
	}
	options := &validator.CommonOptions{
		NetworkConfig: netCfg,
	}

	runners, err := SetupRunners(t.Context(), share, operator, nil, nil, options)
	require.NoError(t, err)
	require.Contains(t, runners, types.RoleAggregator)

	aggregatorRunner, ok := runners[types.RoleAggregator].(*runner.AggregatorRunner)
	require.True(t, ok, "expected *runner.AggregatorRunner")
	require.NotNil(t, aggregatorRunner.QBFTController)

	proposerF := aggregatorRunner.QBFTController.GetConfig().GetProposerF()
	require.NotNil(t, proposerF)

	state := &specqbft.State{
		CommitteeMember: &spectypes.CommitteeMember{Committee: committee},
		Height:          specqbft.FirstHeight,
	}

	expected := qbft.Proposer(state.Height, specqbft.FirstRound, types.OperatorIDsFromOperators(committee), netCfg)
	require.Equal(t, expected, proposerF(state, specqbft.FirstRound))

	// A different round should be able to select a different proposer (round-robin).
	nextRound := specqbft.FirstRound + 1
	expectedNextRound := qbft.Proposer(state.Height, nextRound, types.OperatorIDsFromOperators(committee), netCfg)
	require.Equal(t, expectedNextRound, proposerF(state, nextRound))
}

func TestSetupRunnersProposerFPostBooleFork(t *testing.T) {
	netCfg := buildProposerFTestNetworkConfig(t, phase0.Epoch(0)) // post-Boole-fork from genesis
	committee := buildProposerFTestCommittee()

	share := &types.SSVShare{
		Share: spectypes.Share{
			ValidatorIndex:  1,
			ValidatorPubKey: createPubKey(byte('2')),
			SharePubKey:     make([]byte, 48),
		},
	}
	operator := &spectypes.CommitteeMember{
		OperatorID: 1,
		Committee:  committee,
	}
	options := &validator.CommonOptions{
		NetworkConfig: netCfg,
	}

	runners, err := SetupRunners(t.Context(), share, operator, nil, nil, options)
	require.NoError(t, err)

	// Post-Boole the standalone aggregator runner is not built (SetupRunners gates it behind
	// !BooleFork); the proposer runner exists in every fork and shares the same ProposerF closure.
	proposerRunner, ok := runners[spectypes.RoleProposer].(*runner.ProposerRunner)
	require.True(t, ok, "expected *runner.ProposerRunner")

	proposerF := proposerRunner.QBFTController.GetConfig().GetProposerF()

	// Pick a height whose slot lands well after genesis so BooleForkAtSlot is true.
	state := &specqbft.State{
		CommitteeMember: &spectypes.CommitteeMember{Committee: committee},
		Height:          specqbft.Height(netCfg.SlotsPerEpoch) * 10,
	}
	require.True(t, netCfg.BooleForkAtSlot(phase0.Slot(state.Height)), "expected height to be post-Boole-fork for this assertion to be meaningful")

	expected := qbft.Proposer(state.Height, specqbft.FirstRound, types.OperatorIDsFromOperators(committee), netCfg)
	require.Equal(t, expected, proposerF(state, specqbft.FirstRound))
}

// SetupRunners ties the proposer's and the aggregator's value checks to the runners it builds: once a runner has a
// duty, its value check rejects a value for another slot.
func TestSetupRunnersValueCheckRunningDutySlot(t *testing.T) {
	netCfg := buildProposerFTestNetworkConfig(t, phase0.Epoch(math.MaxUint64)) // pre-Boole-fork, so the aggregator runner is built too
	share := &types.SSVShare{
		Share: spectypes.Share{
			ValidatorIndex:  1,
			ValidatorPubKey: createPubKey(byte('3')),
			SharePubKey:     make([]byte, 48),
		},
	}
	operator := &spectypes.CommitteeMember{OperatorID: 1, Committee: buildProposerFTestCommittee()}
	runners, err := SetupRunners(t.Context(), share, operator, nil, nil, &validator.CommonOptions{NetworkConfig: netCfg})
	require.NoError(t, err)

	proposerRunner, ok := runners[spectypes.RoleProposer].(*runner.ProposerRunner)
	require.True(t, ok, "expected *runner.ProposerRunner")
	aggregatorRunner, ok := runners[types.RoleAggregator].(*runner.AggregatorRunner)
	require.True(t, ok, "expected *runner.AggregatorRunner")

	const runningSlot = phase0.Slot(100)
	for _, tc := range []struct {
		role       spectypes.BeaconRole
		baseRunner *runner.BaseRunner
		checkValue func([]byte) error
		code       int
	}{
		{spectypes.BNRoleProposer, proposerRunner.BaseRunner, proposerRunner.ValCheck.CheckValue, spectypes.ProposerDutySlotMismatchErrorCode},
		{spectypes.BNRoleAggregator, aggregatorRunner.BaseRunner, aggregatorRunner.ValCheck.CheckValue, spectypes.QBFTValueInvalidErrorCode},
	} {
		tc.baseRunner.State = runner.NewRunnerState(3, &spectypes.ValidatorDuty{Type: tc.role, Slot: runningSlot})
		value, err := (&spectypes.ProposerConsensusData{Duty: spectypes.ValidatorDuty{Type: tc.role, Slot: runningSlot + 1}}).Encode()
		require.NoError(t, err)

		var specErr *spectypes.Error
		require.ErrorAs(t, tc.checkValue(value), &specErr, "role %s", tc.role)
		require.Equal(t, tc.code, specErr.Code, "role %s", tc.role)
		require.ErrorContains(t, specErr, "does not match running duty slot", "role %s", tc.role)
	}
}

// TestSetupRunnersCutOffRoundPerRole pins that a runner's QBFT instances give up at the role's cutoff
// (roundtimer.CutOffRoundFor): right after the proposer's round cap, and at the cluster-wide CutOffRound
// for a role whose cap is not below it.
func TestSetupRunnersCutOffRoundPerRole(t *testing.T) {
	netCfg := buildProposerFTestNetworkConfig(t, phase0.Epoch(math.MaxUint64)) // pre-Boole-fork, so the aggregator runner is built too
	committee := buildProposerFTestCommittee()

	share := &types.SSVShare{
		Share: spectypes.Share{
			ValidatorIndex:  1,
			ValidatorPubKey: createPubKey(byte('3')),
			SharePubKey:     make([]byte, 48),
		},
	}
	operator := &spectypes.CommitteeMember{
		OperatorID: 1,
		Committee:  committee,
	}
	options := &validator.CommonOptions{
		NetworkConfig: netCfg,
	}

	runners, err := SetupRunners(t.Context(), share, operator, nil, nil, options)
	require.NoError(t, err)

	proposerRunner, ok := runners[spectypes.RoleProposer].(*runner.ProposerRunner)
	require.True(t, ok, "expected *runner.ProposerRunner")
	proposerCutOff := proposerRunner.QBFTController.GetConfig().GetCutOffRound()
	require.Equal(t, roundtimer.CutOffRoundFor(spectypes.RoleProposer), proposerCutOff)
	require.Equal(t, specqbft.Round(3), proposerCutOff, "proposer instances give up right after the proposer round cap of 2")

	aggregatorRunner, ok := runners[types.RoleAggregator].(*runner.AggregatorRunner)
	require.True(t, ok, "expected *runner.AggregatorRunner")
	require.Equal(t, roundtimer.CutOffRound, aggregatorRunner.QBFTController.GetConfig().GetCutOffRound())
}

// The PTC-attester and proposer-preferences runners exist only on a Gloas-scheduled network, already before the
// fork; a network whose Gloas fork is absent, or named but unscheduled (far-future), gets neither.
func TestSetupRunnersGloasRoles(t *testing.T) {
	tests := []struct {
		name   string
		netCfg *networkconfig.Network
		want   bool
	}{
		{"gloas absent", networkconfig.TestNetwork, false},
		{"gloas unscheduled", networkconfig.TestNetworkWithGloas(networkconfig.FarFutureEpoch), false},
		{"gloas scheduled, not yet active", networkconfig.TestNetworkWithGloas(networkconfig.TestNetwork.EstimatedCurrentEpoch() + 10), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			share := &types.SSVShare{Share: spectypes.Share{
				ValidatorIndex:  1,
				ValidatorPubKey: createPubKey(byte('1')),
				SharePubKey:     make([]byte, 48),
			}}
			operator := &spectypes.CommitteeMember{OperatorID: 1, Committee: buildProposerFTestCommittee()}

			runners, err := SetupRunners(t.Context(), share, operator, nil, nil, &validator.CommonOptions{NetworkConfig: tt.netCfg})
			require.NoError(t, err)
			require.Contains(t, runners, spectypes.RoleProposer)
			_, ptc := runners[spectypes.RolePTCAttester]
			_, preferences := runners[spectypes.RoleProposerPreferences]
			require.Equal(t, tt.want, ptc, "PTC attester runner")
			require.Equal(t, tt.want, preferences, "proposer preferences runner")
		})
	}
}

// unslashableSigner reports no block as slashable. The proposer value check calls no other signer method.
type unslashableSigner struct{ ekm.BeaconSigner }

func (unslashableSigner) IsBeaconBlockSlashable(phase0.BLSPubKey, phase0.Slot) error { return nil }

// feeRecipientAsk is one GetFeeRecipientAt call: whose fee recipient, as of which cutoff.
type feeRecipientAsk struct {
	owner  common.Address
	cutoff uint64
}

// recordingFeeRecipients answers every GetFeeRecipientAt call with addr, and records it.
type recordingFeeRecipients struct {
	addr bellatrix.ExecutionAddress
	asks []feeRecipientAsk
}

func (f *recordingFeeRecipients) GetFeeRecipientAt(owner common.Address, cutoff uint64) (bellatrix.ExecutionAddress, error) {
	f.asks = append(f.asks, feeRecipientAsk{owner: owner, cutoff: cutoff})
	return f.addr, nil
}

// noDependentRootBeacon has no proposer-duties dependent root, so a proposer-preferences duty stops right after
// reading its fee recipient.
type noDependentRootBeacon struct{ beacon.BeaconNode }

func (noDependentRootBeacon) ProposerDutiesDependentRoot(context.Context, phase0.Epoch) (phase0.Root, error) {
	return phase0.Root{}, errors.New("no dependent root")
}

func (noDependentRootBeacon) LastProposerDutiesDependentRoot(phase0.Epoch) (phase0.Root, bool) {
	return phase0.Root{}, false
}

// SetupRunners gives the proposer value check and the proposer preferences the same fee recipient: the share owner's
// as of the slot's cutoff (SIP #94 §5). An external Gloas bid paying it passes the check, one paying another address
// doesn't.
func TestSetupRunnersCutoffFeeRecipient(t *testing.T) {
	netCfg := networkconfig.TestNetworkWithGloas(0)
	const epoch = phase0.Epoch(3)
	slot := netCfg.FirstSlotAtEpoch(epoch) + 5
	owner := common.HexToAddress("0x00000000000000000000000000000000000000a1")
	recipients := &recordingFeeRecipients{addr: bellatrix.ExecutionAddress{0xb2}}

	share := &types.SSVShare{
		Share: spectypes.Share{
			ValidatorIndex:  1,
			ValidatorPubKey: createPubKey(byte('4')),
			SharePubKey:     make([]byte, 48),
		},
		OwnerAddress: owner,
	}
	operator := &spectypes.CommitteeMember{OperatorID: 1, Committee: buildProposerFTestCommittee()}
	options := &validator.CommonOptions{
		NetworkConfig: netCfg,
		Beacon:        noDependentRootBeacon{},
		Signer:        unslashableSigner{},
		FeeRecipients: recipients,
	}

	runners, err := SetupRunners(t.Context(), share, operator, nil, nil, options)
	require.NoError(t, err)
	proposerRunner, ok := runners[spectypes.RoleProposer].(*runner.ProposerRunner)
	require.True(t, ok, "expected *runner.ProposerRunner")

	externalBidPaying := func(addr bellatrix.ExecutionAddress) []byte {
		block := gloas.TestingBeaconBlock(slot)
		block.ProposerIndex = share.ValidatorIndex
		bid := block.Body.SignedExecutionPayloadBid.Message
		bid.BuilderIndex, bid.FeeRecipient = 3, addr
		dataSSZ, err := (&gloas.GloasProposalData{Block: block}).Encode()
		require.NoError(t, err)
		value, err := (&spectypes.ProposerConsensusData{
			Duty: spectypes.ValidatorDuty{
				Type:           spectypes.BNRoleProposer,
				PubKey:         phase0.BLSPubKey(share.ValidatorPubKey),
				ValidatorIndex: share.ValidatorIndex,
				Slot:           slot,
			},
			Version: networkconfig.DataVersionGloas,
			DataSSZ: dataSSZ,
		}).Encode()
		require.NoError(t, err)
		return value
	}

	require.NoError(t, proposerRunner.ValCheck.CheckValue(externalBidPaying(recipients.addr)))
	require.ErrorIs(t, proposerRunner.ValCheck.CheckValue(externalBidPaying(bellatrix.ExecutionAddress{0xc3})), ssv.ErrBidFeeRecipient)

	preferencesDuty := &spectypes.ValidatorDuty{
		Type:           spectypes.BNRoleProposerPreferences,
		PubKey:         phase0.BLSPubKey(share.ValidatorPubKey),
		ValidatorIndex: share.ValidatorIndex,
		Slot:           slot,
	}
	require.NoError(t, runners[spectypes.RoleProposerPreferences].StartNewDuty(t.Context(), zap.NewNop(), preferencesDuty, 3))

	cutoff := uint64(netCfg.EpochStartTime(epoch - 1).Unix()) // #nosec G115 -- genesis is after the Unix epoch
	ask := feeRecipientAsk{owner: owner, cutoff: cutoff}
	require.Equal(t, []feeRecipientAsk{ask, ask, ask}, recipients.asks, "two value checks, then the preferences")
}

// gasLimitRecordingSigner records the gas limit of each validator registration and proposer preference it is asked to
// sign, then refuses, which ends the duty.
type gasLimitRecordingSigner struct {
	ekm.BeaconSigner
	registrations []uint64
	preferences   []uint64
}

func (s *gasLimitRecordingSigner) SignBeaconObject(
	_ context.Context,
	obj spectypes.HashRoot,
	_ phase0.Domain,
	_ phase0.BLSPubKey,
	_ phase0.Slot,
	_ phase0.DomainType,
) (spectypes.Signature, phase0.Root, error) {
	switch o := obj.(type) {
	case *v1.ValidatorRegistration:
		s.registrations = append(s.registrations, o.GasLimit)
	case *gloas.ProposerPreferences:
		s.preferences = append(s.preferences, o.TargetGasLimit)
	}
	return nil, phase0.Root{}, errors.New("not signing")
}

// gasLimitTestBeacon serves what a validator-registration and a proposer-preferences duty read before signing.
type gasLimitTestBeacon struct{ beacon.BeaconNode }

func (gasLimitTestBeacon) DomainData(context.Context, phase0.Epoch, phase0.DomainType) (phase0.Domain, error) {
	return phase0.Domain{}, nil
}

func (gasLimitTestBeacon) ProposerDutiesDependentRoot(context.Context, phase0.Epoch) (phase0.Root, error) {
	return phase0.Root{0x01}, nil
}

// fixedFeeRecipientStore serves the same current fee recipient for every validator.
type fixedFeeRecipientStore struct{ registrystorage.ValidatorStore }

func (fixedFeeRecipientStore) GetFeeRecipient(spectypes.ValidatorPK) (bellatrix.ExecutionAddress, error) {
	return bellatrix.ExecutionAddress{0xb2}, nil
}

// emptySigner signs every object with an empty signature, and reports no block as slashable.
type emptySigner struct{ unslashableSigner }

func (emptySigner) SignBeaconObject(
	context.Context,
	spectypes.HashRoot,
	phase0.Domain,
	phase0.BLSPubKey,
	phase0.Slot,
	phase0.DomainType,
) (spectypes.Signature, phase0.Root, error) {
	return make(spectypes.Signature, phase0.SignatureLength), phase0.Root{}, nil
}

// selfBuildBeacon answers every Gloas produce with a self-build whose payload pays feeRecipient, and records the
// address each request names.
type selfBuildBeacon struct {
	beacon.BeaconNode
	feeRecipient bellatrix.ExecutionAddress
	requested    []*bellatrix.ExecutionAddress
}

func (b *selfBuildBeacon) GetGloasBeaconBlock(_ context.Context, slot phase0.Slot, _, _ []byte, _ *gloas.ProduceBuilderConfig, requested *bellatrix.ExecutionAddress) (*gloas.ProducedBlock, error) {
	b.requested = append(b.requested, requested)
	return &gloas.ProducedBlock{
		Block: gloas.TestingBeaconBlock(slot),
		Envelope: &gloas.ProducedEnvelope{
			Envelope: &gloas.ExecutionPayloadEnvelope{Payload: &gloas.ExecutionPayload{FeeRecipient: b.feeRecipient}},
		},
	}, nil
}

// SetupRunners gives the proposer runner both addresses a Gloas self-build may pay: the owner's fee recipient as of the
// slot's cutoff, which the block request names, and the current one. A self-build paying neither is logged with both,
// and still proposed.
func TestSetupRunnersSelfBuildFeeRecipient(t *testing.T) {
	netCfg := networkconfig.TestNetworkWithGloas(0)
	duty := ssvtestingutils.TestingProposerDutyV(networkconfig.DataVersionGloas)
	keySet := spectestingutils.Testing4SharesSet()
	owner := common.HexToAddress("0x00000000000000000000000000000000000000a1")
	share := &types.SSVShare{Share: *spectestingutils.TestingShare(keySet, spectestingutils.TestingValidatorIndex), OwnerAddress: owner}
	atCutoff, paid := bellatrix.ExecutionAddress{0xa1}, bellatrix.ExecutionAddress{0xc3}
	recipients := &recordingFeeRecipients{addr: atCutoff}
	beaconNode := &selfBuildBeacon{BeaconNode: protocoltesting.NewTestingBeaconNodeWrapped(), feeRecipient: paid}
	options := &validator.CommonOptions{
		NetworkConfig:       netCfg,
		Network:             protocoltesting.NewTestingNetwork(1, keySet.OperatorKeys[1]),
		Beacon:              beaconNode,
		Signer:              emptySigner{},
		OperatorSigner:      spectestingutils.NewOperatorSigner(keySet, 1),
		DoppelgangerHandler: doppelganger.NoOpHandler{},
		FeeRecipients:       recipients,
	}

	runners, err := SetupRunners(t.Context(), share, spectestingutils.TestingCommitteeMember(keySet), nil, fixedFeeRecipientStore{}, options)
	require.NoError(t, err)
	proposerRunner, ok := runners[spectypes.RoleProposer].(*runner.ProposerRunner)
	require.True(t, ok, "expected *runner.ProposerRunner")
	proposerRunner.SetQBFTRoundTimerF(func(context.Context, *zap.Logger, phase0.Slot) ssv.QBFTRoundTimer {
		return roundtimer.NewTestingTimer()
	})

	core, logs := observer.New(zapcore.WarnLevel)
	logger := zap.New(core)
	require.NoError(t, proposerRunner.StartNewDuty(t.Context(), logger, duty, keySet.Threshold))
	for operatorID := spectypes.OperatorID(1); operatorID <= keySet.Threshold; operatorID++ {
		msg := ssvtestingutils.PreConsensusRandaoMsgV(keySet.Shares[operatorID], operatorID, networkconfig.DataVersionGloas)
		require.NoError(t, proposerRunner.ProcessPreConsensus(t.Context(), logger, msg))
	}

	require.NotNil(t, proposerRunner.State.RunningInstance, "no instance started")
	cutoff := netCfg.ProposerPreferencesFeeRecipientCutoff(netCfg.EstimatedEpochAtSlot(duty.Slot))
	require.Equal(t, []feeRecipientAsk{{owner: owner, cutoff: cutoff}}, recipients.asks)
	require.Equal(t, []*bellatrix.ExecutionAddress{&atCutoff}, beaconNode.requested)
	current, err := fixedFeeRecipientStore{}.GetFeeRecipient(share.ValidatorPubKey)
	require.NoError(t, err)
	warned := logs.FilterMessageSnippet("fee recipient").All()
	require.Len(t, warned, 1)
	require.Equal(t, fmt.Sprintf("%x", paid), warned[0].ContextMap()["fee_recipient"])
	require.Equal(t, fmt.Sprintf("%x", []bellatrix.ExecutionAddress{atCutoff, current}), warned[0].ContextMap()["expected_fee_recipients"])
}

// SetupRunners gives each side of the Gloas fork its own gas-limit setting: validator registrations sign
// ExperimentalGasLimit, proposer preferences ExperimentalGasLimitEPBS, and neither reaches the other. Unset, both sign
// DefaultGasLimit (the test network has no gas-limit schedule).
func TestSetupRunnersGasLimitPerFork(t *testing.T) {
	const gloasEpoch = phase0.Epoch(10)
	netCfg := networkconfig.TestNetworkWithGloas(gloasEpoch)
	require.Empty(t, netCfg.GasLimitSchedule, "the default fallback below assumes no schedule")
	lastPreGloasSlot := netCfg.FirstSlotAtEpoch(gloasEpoch) - 1
	firstGloasSlot := netCfg.FirstSlotAtEpoch(gloasEpoch)

	tests := map[string]struct {
		gasLimit, gasLimitEPBS            uint64
		wantRegistration, wantPreferences uint64
	}{
		"neither set":         {wantRegistration: runner.DefaultGasLimit, wantPreferences: runner.DefaultGasLimit},
		"both set":            {gasLimit: 60_000_000, gasLimitEPBS: 120_000_000, wantRegistration: 60_000_000, wantPreferences: 120_000_000},
		"only the pre-Gloas":  {gasLimit: 60_000_000, wantRegistration: 60_000_000, wantPreferences: runner.DefaultGasLimit},
		"only the post-Gloas": {gasLimitEPBS: 120_000_000, wantRegistration: runner.DefaultGasLimit, wantPreferences: 120_000_000},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			share := &types.SSVShare{
				Share: spectypes.Share{
					ValidatorIndex:  1,
					ValidatorPubKey: createPubKey(byte('5')),
					SharePubKey:     make([]byte, 48),
				},
			}
			operator := &spectypes.CommitteeMember{OperatorID: 1, Committee: buildProposerFTestCommittee()}
			signer := &gasLimitRecordingSigner{}
			options := &validator.CommonOptions{
				NetworkConfig: netCfg,
				Beacon:        gasLimitTestBeacon{},
				Signer:        signer,
				FeeRecipients: &recordingFeeRecipients{addr: bellatrix.ExecutionAddress{0xb2}},
				GasLimit:      tt.gasLimit,
				GasLimitEPBS:  tt.gasLimitEPBS,
			}

			runners, err := SetupRunners(t.Context(), share, operator, nil, fixedFeeRecipientStore{}, options)
			require.NoError(t, err)

			duty := func(role spectypes.BeaconRole, slot phase0.Slot) *spectypes.ValidatorDuty {
				return &spectypes.ValidatorDuty{
					Type:           role,
					PubKey:         phase0.BLSPubKey(share.ValidatorPubKey),
					ValidatorIndex: share.ValidatorIndex,
					Slot:           slot,
				}
			}
			// Both duties fail at the signer's refusal; only what they asked it to sign matters.
			_ = runners[types.RoleValidatorRegistration].StartNewDuty(t.Context(), zap.NewNop(),
				duty(types.BNRoleValidatorRegistration, lastPreGloasSlot), 3)
			_ = runners[spectypes.RoleProposerPreferences].StartNewDuty(t.Context(), zap.NewNop(),
				duty(spectypes.BNRoleProposerPreferences, firstGloasSlot), 3)

			require.Equal(t, []uint64{tt.wantRegistration}, signer.registrations, "validator registration")
			require.Equal(t, []uint64{tt.wantPreferences}, signer.preferences, "proposer preferences")
		})
	}
}

func TestSetupCommitteeRunnersProposerF(t *testing.T) {
	netCfg := buildProposerFTestNetworkConfig(t, phase0.Epoch(math.MaxUint64)) // pre-Boole-fork
	committee := buildProposerFTestCommittee()

	options := &validator.Options{
		CommonOptions: validator.CommonOptions{
			NetworkConfig: netCfg,
		},
		Operator: &spectypes.CommitteeMember{
			OperatorID: 1,
			Committee:  committee,
		},
	}

	committeeRunnerFunc := SetupCommitteeRunners(t.Context(), options)

	shareMap := map[phase0.ValidatorIndex]*spectypes.Share{
		1: {ValidatorIndex: 1},
	}
	r, err := committeeRunnerFunc(&spectypes.CommitteeDuty{}, shareMap, nil, nil)
	require.NoError(t, err)
	crunner, ok := r.(*runner.CommitteeRunner)
	require.True(t, ok, "expected *runner.CommitteeRunner")
	require.NotNil(t, crunner.QBFTController)

	proposerF := crunner.QBFTController.GetConfig().GetProposerF()
	require.NotNil(t, proposerF)

	state := &specqbft.State{
		CommitteeMember: &spectypes.CommitteeMember{Committee: committee},
		Height:          specqbft.FirstHeight,
	}

	expected := qbft.Proposer(state.Height, specqbft.FirstRound, types.OperatorIDsFromOperators(committee), netCfg)
	require.Equal(t, expected, proposerF(state, specqbft.FirstRound))

	// A different round should be able to select a different proposer (round-robin).
	nextRound := specqbft.FirstRound + 1
	expectedNextRound := qbft.Proposer(state.Height, nextRound, types.OperatorIDsFromOperators(committee), netCfg)
	require.Equal(t, expectedNextRound, proposerF(state, nextRound))
}

// A message routed to one of our own validators that has no running local instance is dropped by
// design, but must leave a diagnosable debug line — a one-shot broadcast lost there (e.g. a §5
// proposer-preferences partial racing validator startup) has no redelivery. Foreign-validator
// messages from shared subnets stay silent.
func TestHandleRouterMessages_LogsOwnValidatorDrop(t *testing.T) {
	core, observed := observer.New(zapcore.DebugLevel)
	logger := zap.New(core)
	const dropSnippet = "dropping message for own validator with no running instance"

	ctrl := gomock.NewController(t)
	ownOperatorID := spectypes.OperatorID(1)

	ownPK := bytes.Repeat([]byte{0xaa}, 48)
	foreignPK := bytes.Repeat([]byte{0xbb}, 48)
	unknownPK := bytes.Repeat([]byte{0xcc}, 48)

	shareFor := func(signer spectypes.OperatorID) *types.SSVShare {
		return &types.SSVShare{Share: spectypes.Share{Committee: []*spectypes.ShareMember{{Signer: signer}}}}
	}
	validatorStore := storagemocks.NewMockValidatorStore(ctrl)
	validatorStore.EXPECT().Validator(gomock.Any()).DoAndReturn(func(pk []byte) (*types.SSVShare, bool) {
		switch {
		case bytes.Equal(pk, ownPK):
			return shareFor(ownOperatorID), true // ours, instance not started
		case bytes.Equal(pk, foreignPK):
			return shareFor(99), true // another operator's validator (shared subnet)
		default:
			return nil, false
		}
	}).AnyTimes()

	ctr := setupController(t, logger, MockControllerOptions{
		validatorsMap:       validators.New(t.Context()), // empty: no started instances
		validatorStore:      validatorStore,
		operatorDataStore:   operatordatastore.New(buildOperatorData(ownOperatorID, "67Ce5c69260bd819B4e0AD13f4b873074D479811")),
		validatorCommonOpts: &validator.CommonOptions{}, // exporter disabled: the fall-through branch
	})
	go ctr.handleRouterMessages()

	route := func(pk []byte, body any) {
		msgID := ssvtestingutils.NewMsgID(networkconfig.TestNetwork.DomainType, pk, spectypes.RoleProposerPreferences)
		ctr.messageRouter.Route(t.Context(), &queue.SSVMessage{
			SSVMessage: &spectypes.SSVMessage{MsgType: spectypes.SSVPartialSignatureMsgType, MsgID: msgID, Data: []byte("data")},
			Body:       body,
		})
	}

	// Foreign and unknown validators first, own validator last: the router loop is FIFO, so once the
	// own-validator line appears, the silent cases have already been processed.
	route(foreignPK, nil)
	route(unknownPK, nil)
	route(ownPK, &spectypes.PartialSignatureMessages{Slot: 42, Messages: []*spectypes.PartialSignatureMessage{{Signer: 2}}})

	require.Eventually(t, func() bool {
		return observed.FilterMessageSnippet(dropSnippet).Len() == 1
	}, time.Second, 5*time.Millisecond, "own-validator drop must be logged")

	entries := observed.FilterMessageSnippet(dropSnippet).All()
	require.Len(t, entries, 1, "foreign/unknown validator drops must stay silent")
	fieldsByKey := entries[0].ContextMap()
	require.EqualValues(t, 42, fieldsByKey["slot"], "partial-sig drops carry the slot")
	require.EqualValues(t, 2, fieldsByKey["signer"])
}
