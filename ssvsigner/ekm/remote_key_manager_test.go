package ekm

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	bitfield "github.com/OffchainLabs/go-bitfield"
	eth2api "github.com/attestantio/go-eth2-client/api/v1"
	apiv1capella "github.com/attestantio/go-eth2-client/api/v1/capella"
	apiv1deneb "github.com/attestantio/go-eth2-client/api/v1/deneb"
	apiv1electra "github.com/attestantio/go-eth2-client/api/v1/electra"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/altair"
	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	"github.com/attestantio/go-eth2-client/spec/capella"
	"github.com/attestantio/go-eth2-client/spec/deneb"
	"github.com/attestantio/go-eth2-client/spec/electra"
	eth2gloas "github.com/attestantio/go-eth2-client/spec/gloas"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/holiman/uint256"
	slashingprotection "github.com/ssvlabs/eth2-key-manager/slashing_protection"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"github.com/ssvlabs/ssv-spec/types/testingutils"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/ssvlabs/ssv/ssvsigner"
	"github.com/ssvlabs/ssv/ssvsigner/internal/beacontest"
	"github.com/ssvlabs/ssv/ssvsigner/web3signer"
)

var testNetCfg = testBeaconConfig()

type RemoteKeyManagerTestSuite struct {
	suite.Suite
	client *MockRemoteSigner
	db     *MockDatabase
	logger *zap.Logger
}

func (s *RemoteKeyManagerTestSuite) SetupTest() {
	s.client = &MockRemoteSigner{}
	s.db = &MockDatabase{}

	logger, _ := zap.NewDevelopment()
	s.logger = logger.Named("test")
}

func (s *RemoteKeyManagerTestSuite) TestRemoteKeyManagerWithMockedOperatorKey() {
	mockSlashingProtector := &MockSlashingProtector{}

	rm := &RemoteKeyManager{
		logger:            s.logger,
		beaconConfig:      testNetCfg,
		genesisRoot:       testNetCfg.GenesisValidatorsRoot,
		signerClient:      s.client,
		getOperatorId:     func() spectypes.OperatorID { return 1 },
		operatorPubKey:    &MockOperatorPublicKey{},
		slashingProtector: mockSlashingProtector,
		signLocks:         map[signKey]*sync.RWMutex{},
	}

	pubKey := phase0.BLSPubKey{1, 2, 3}
	encShare := []byte("encrypted_share_data")

	mockSlashingProtector.On("BumpSlashingProtection", pubKey).Return(nil)

	s.client.On("AddValidators", mock.Anything, ssvsigner.ShareKeys{
		PubKey:           pubKey,
		EncryptedPrivKey: encShare,
	}).Return([]web3signer.Status{web3signer.StatusImported}, nil)

	err := rm.AddShare(s.T().Context(), encShare, pubKey)

	s.NoError(err)
	s.client.AssertExpectations(s.T())
	mockSlashingProtector.AssertExpectations(s.T())
}

func (s *RemoteKeyManagerTestSuite) TestRemoveShareWithMockedOperatorKey() {
	mockSlashingProtector := &MockSlashingProtector{}

	rm := &RemoteKeyManager{
		logger:            s.logger,
		beaconConfig:      testNetCfg,
		genesisRoot:       testNetCfg.GenesisValidatorsRoot,
		signerClient:      s.client,
		getOperatorId:     func() spectypes.OperatorID { return 1 },
		operatorPubKey:    &MockOperatorPublicKey{},
		slashingProtector: mockSlashingProtector,
		signLocks:         map[signKey]*sync.RWMutex{},
	}

	pubKey := phase0.BLSPubKey{1, 2, 3}

	s.client.On("RemoveValidators", mock.Anything, []phase0.BLSPubKey{pubKey}).Return([]web3signer.Status{web3signer.StatusDeleted}, nil)

	err := rm.RemoveShare(s.T().Context(), pubKey)

	s.NoError(err)
	s.client.AssertExpectations(s.T())
	mockSlashingProtector.AssertExpectations(s.T())
}

func (s *RemoteKeyManagerTestSuite) TestSignWithMockedOperatorKey() {
	rm := &RemoteKeyManager{
		logger:         s.logger,
		signerClient:   s.client,
		getOperatorId:  func() spectypes.OperatorID { return 1 },
		operatorPubKey: &MockOperatorPublicKey{},
		signLocks:      map[signKey]*sync.RWMutex{},
	}

	payload := []byte("message_to_sign")
	expectedSignature := []byte("signature")

	s.client.On("OperatorSign", mock.Anything, payload).Return(expectedSignature, nil)

	signature, err := rm.Sign(payload)

	s.NoError(err)
	s.Equal(expectedSignature, signature)
	s.client.AssertExpectations(s.T())
}

func (s *RemoteKeyManagerTestSuite) TestSignError() {
	mockRemoteSigner := new(MockRemoteSigner)
	mockOperatorPublicKey := new(MockOperatorPublicKey)
	mockSlashingProtector := new(MockSlashingProtector)

	rm := &RemoteKeyManager{
		logger:            s.logger,
		beaconConfig:      testNetCfg,
		genesisRoot:       testNetCfg.GenesisValidatorsRoot,
		signerClient:      mockRemoteSigner,
		slashingProtector: mockSlashingProtector,
		operatorPubKey:    mockOperatorPublicKey,
		getOperatorId:     func() spectypes.OperatorID { return 1 },
		signLocks:         map[signKey]*sync.RWMutex{},
	}

	message := []byte("test message to sign")

	expectedErr := errors.New("signature operation failed")

	mockRemoteSigner.On("OperatorSign", mock.Anything, message).Return(nil, expectedErr)

	_, err := rm.Sign(message)

	s.ErrorContains(err, "signature operation failed", "Error should contain the original message")

	mockRemoteSigner.AssertExpectations(s.T())
}

func (s *RemoteKeyManagerTestSuite) TestSignBeaconObjectWithMockedOperatorKey() {
	ctx := s.T().Context()

	mockSlashingProtector := &MockSlashingProtector{}

	rm := &RemoteKeyManager{
		logger:            s.logger,
		beaconConfig:      testNetCfg,
		genesisRoot:       testNetCfg.GenesisValidatorsRoot,
		signerClient:      s.client,
		getOperatorId:     func() spectypes.OperatorID { return 1 },
		operatorPubKey:    &MockOperatorPublicKey{},
		slashingProtector: mockSlashingProtector,
		signLocks:         map[signKey]*sync.RWMutex{},
	}

	slot := phase0.Slot(123)

	s.Run("SignAttestationData", func() {
		pubKey := phase0.BLSPubKey{1, 2, 3}
		attestationData := &phase0.AttestationData{
			Slot:            123,
			Index:           1,
			BeaconBlockRoot: phase0.Root{1, 2, 3},
			Source: &phase0.Checkpoint{
				Epoch: 10,
				Root:  phase0.Root{4, 5, 6},
			},
			Target: &phase0.Checkpoint{
				Epoch: 11,
				Root:  phase0.Root{7, 8, 9},
			},
		}

		mockSlashingProtector.On("IsAttestationSlashable", mock.Anything, attestationData).Return(nil)
		mockSlashingProtector.On("UpdateHighestAttestation", pubKey, attestationData).Return(nil)

		expectedSignature := phase0.BLSSignature{5, 6, 7}
		s.client.On("Sign", mock.Anything, pubKey, mock.Anything).Return(expectedSignature, nil)

		signature, root, err := rm.SignBeaconObject(ctx, attestationData, domainFor(spectypes.DomainAttester), pubKey, slot, spectypes.DomainAttester)

		s.NoError(err)
		s.NotNil(signature)
		s.NotEqual([32]byte{}, root)
		mockSlashingProtector.AssertExpectations(s.T())
		s.client.AssertExpectations(s.T())
	})

	s.Run("SignBeaconBlock (capella)", func() {
		pubKey := phase0.BLSPubKey{1, 2, 3}
		blindedBlock := &capella.BeaconBlock{
			Slot:          123,
			ProposerIndex: 1,
			ParentRoot:    phase0.Root{1, 2, 3},
			StateRoot:     phase0.Root{4, 5, 6},
			Body: &capella.BeaconBlockBody{
				ETH1Data: &phase0.ETH1Data{
					DepositRoot:  phase0.Root{1, 2, 3},
					DepositCount: 100,
					BlockHash:    bytes.Repeat([]byte{1, 2, 3, 4}, 8),
				},
				SyncAggregate: &altair.SyncAggregate{
					SyncCommitteeBits:      make([]byte, 64),
					SyncCommitteeSignature: phase0.BLSSignature{1, 2, 3},
				},
				ExecutionPayload: &capella.ExecutionPayload{
					ParentHash:    phase0.Hash32{1, 1, 1},
					FeeRecipient:  bellatrix.ExecutionAddress{2, 2, 2},
					StateRoot:     phase0.Root{3, 3, 3},
					ReceiptsRoot:  phase0.Root{4, 4, 4},
					LogsBloom:     [256]byte{5, 5, 5},
					PrevRandao:    [32]byte{6, 6, 6},
					BlockNumber:   1,
					GasLimit:      2,
					GasUsed:       3,
					Timestamp:     4,
					ExtraData:     []byte{7, 7, 7},
					BaseFeePerGas: uint256.NewInt(8).Bytes32(),
					BlockHash:     phase0.Hash32{9, 9, 9},
				},
			},
		}

		mockSlashingProtector.On("IsBeaconBlockSlashable", mock.Anything, blindedBlock.Slot).Return(nil)
		mockSlashingProtector.On("UpdateHighestProposal", pubKey, blindedBlock.Slot).Return(nil)

		expectedSignature := phase0.BLSSignature{5, 6, 7}
		s.client.On("Sign", mock.Anything, pubKey, mock.Anything).Return(expectedSignature, nil)

		signature, root, err := rm.SignBeaconObject(ctx, blindedBlock, domainFor(spectypes.DomainProposer), pubKey, slot, spectypes.DomainProposer)

		s.NoError(err)
		s.NotNil(signature)
		s.NotEqual([32]byte{}, root)
		mockSlashingProtector.AssertExpectations(s.T())
		s.client.AssertExpectations(s.T())
	})

	s.Run("SignBeaconBlock (deneb)", func() {
		pubKey := phase0.BLSPubKey{1, 2, 3}
		blindedBlock := &deneb.BeaconBlock{
			Slot:          123,
			ProposerIndex: 1,
			ParentRoot:    phase0.Root{1, 2, 3},
			StateRoot:     phase0.Root{4, 5, 6},
			Body: &deneb.BeaconBlockBody{
				ETH1Data: &phase0.ETH1Data{
					DepositRoot:  phase0.Root{1, 2, 3},
					DepositCount: 100,
					BlockHash:    bytes.Repeat([]byte{1, 2, 3, 4}, 8),
				},
				SyncAggregate: &altair.SyncAggregate{
					SyncCommitteeBits:      make([]byte, 64),
					SyncCommitteeSignature: phase0.BLSSignature{1, 2, 3},
				},
				ExecutionPayload: &deneb.ExecutionPayload{
					ParentHash:    phase0.Hash32{1, 1, 1},
					FeeRecipient:  bellatrix.ExecutionAddress{2, 2, 2},
					StateRoot:     phase0.Root{3, 3, 3},
					ReceiptsRoot:  phase0.Root{4, 4, 4},
					LogsBloom:     [256]byte{5, 5, 5},
					PrevRandao:    [32]byte{6, 6, 6},
					BlockNumber:   1,
					GasLimit:      2,
					GasUsed:       3,
					Timestamp:     4,
					ExtraData:     []byte{7, 7, 7},
					BaseFeePerGas: uint256.NewInt(8),
					BlockHash:     phase0.Hash32{9, 9, 9},
					BlobGasUsed:   12,
					ExcessBlobGas: 13,
				},
			},
		}

		mockSlashingProtector.On("IsBeaconBlockSlashable", mock.Anything, blindedBlock.Slot).Return(nil)
		mockSlashingProtector.On("UpdateHighestProposal", pubKey, blindedBlock.Slot).Return(nil)

		expectedSignature := phase0.BLSSignature{5, 6, 7}
		s.client.On("Sign", mock.Anything, pubKey, mock.Anything).Return(expectedSignature, nil)

		signature, root, err := rm.SignBeaconObject(ctx, blindedBlock, domainFor(spectypes.DomainProposer), pubKey, slot, spectypes.DomainProposer)

		s.NoError(err)
		s.NotNil(signature)
		s.NotEqual([32]byte{}, root)
		mockSlashingProtector.AssertExpectations(s.T())
		s.client.AssertExpectations(s.T())
	})

	s.Run("SignBeaconBlock (electra)", func() {
		pubKey := phase0.BLSPubKey{1, 2, 3}

		blindedBlock := &electra.BeaconBlock{
			Slot:          123,
			ProposerIndex: 1,
			ParentRoot:    phase0.Root{1, 2, 3},
			StateRoot:     phase0.Root{4, 5, 6},
			Body: &electra.BeaconBlockBody{
				ETH1Data: &phase0.ETH1Data{
					DepositRoot:  phase0.Root{1, 2, 3},
					DepositCount: 100,
					BlockHash:    bytes.Repeat([]byte{1, 2, 3, 4}, 8),
				},
				SyncAggregate: &altair.SyncAggregate{
					SyncCommitteeBits:      make([]byte, 64),
					SyncCommitteeSignature: phase0.BLSSignature{1, 2, 3},
				},
				ExecutionPayload: &deneb.ExecutionPayload{
					ParentHash:    phase0.Hash32{1, 1, 1},
					FeeRecipient:  bellatrix.ExecutionAddress{2, 2, 2},
					StateRoot:     phase0.Root{3, 3, 3},
					ReceiptsRoot:  phase0.Root{4, 4, 4},
					LogsBloom:     [256]byte{5, 5, 5},
					PrevRandao:    [32]byte{6, 6, 6},
					BlockNumber:   1,
					GasLimit:      2,
					GasUsed:       3,
					Timestamp:     4,
					ExtraData:     []byte{7, 7, 7},
					BaseFeePerGas: uint256.NewInt(8),
					BlockHash:     phase0.Hash32{9, 9, 9},
					BlobGasUsed:   12,
					ExcessBlobGas: 13,
				},
				ExecutionRequests: &electra.ExecutionRequests{
					Deposits: []*electra.DepositRequest{
						{
							Pubkey:                phase0.BLSPubKey{1, 2, 3},
							WithdrawalCredentials: bytes.Repeat([]byte{1, 2, 3, 4}, 8),
							Amount:                111,
							Signature:             phase0.BLSSignature{4, 5, 6},
							Index:                 1,
						},
					},
					Withdrawals: []*electra.WithdrawalRequest{
						{
							SourceAddress:   bellatrix.ExecutionAddress{1, 2, 3},
							ValidatorPubkey: phase0.BLSPubKey{4, 5, 6},
							Amount:          222,
						},
					},
					Consolidations: []*electra.ConsolidationRequest{
						{
							SourceAddress: bellatrix.ExecutionAddress{1, 2, 3},
							SourcePubkey:  phase0.BLSPubKey{4, 5, 6},
							TargetPubkey:  phase0.BLSPubKey{7, 8, 9},
						},
					},
				},
			},
		}

		mockSlashingProtector.On("IsBeaconBlockSlashable", mock.Anything, blindedBlock.Slot).Return(nil)
		mockSlashingProtector.On("UpdateHighestProposal", pubKey, blindedBlock.Slot).Return(nil)

		expectedSignature := phase0.BLSSignature{5, 6, 7}
		s.client.On("Sign", mock.Anything, pubKey, mock.Anything).Return(expectedSignature, nil)

		signature, root, err := rm.SignBeaconObject(ctx, blindedBlock, domainFor(spectypes.DomainProposer), pubKey, slot, spectypes.DomainProposer)

		s.NoError(err)
		s.NotNil(signature)
		s.NotEqual([32]byte{}, root)
		mockSlashingProtector.AssertExpectations(s.T())
		s.client.AssertExpectations(s.T())
	})

	s.Run("SignBlindedBeaconBlock (capella)", func() {
		pubKey := phase0.BLSPubKey{1, 2, 3}
		blindedBlock := &apiv1capella.BlindedBeaconBlock{
			Slot:          123,
			ProposerIndex: 1,
			ParentRoot:    phase0.Root{1, 2, 3},
			StateRoot:     phase0.Root{4, 5, 6},
			Body: &apiv1capella.BlindedBeaconBlockBody{
				ETH1Data: &phase0.ETH1Data{
					DepositRoot:  phase0.Root{1, 2, 3},
					DepositCount: 100,
					BlockHash:    bytes.Repeat([]byte{1, 2, 3, 4}, 8),
				},
				SyncAggregate: &altair.SyncAggregate{
					SyncCommitteeBits:      make([]byte, 64),
					SyncCommitteeSignature: phase0.BLSSignature{1, 2, 3},
				},
				ExecutionPayloadHeader: &capella.ExecutionPayloadHeader{
					ParentHash:       phase0.Hash32{1, 1, 1},
					FeeRecipient:     bellatrix.ExecutionAddress{2, 2, 2},
					StateRoot:        phase0.Root{3, 3, 3},
					ReceiptsRoot:     phase0.Root{4, 4, 4},
					LogsBloom:        [256]byte{5, 5, 5},
					PrevRandao:       [32]byte{6, 6, 6},
					BlockNumber:      1,
					GasLimit:         2,
					GasUsed:          3,
					Timestamp:        4,
					ExtraData:        []byte{7, 7, 7},
					BaseFeePerGas:    uint256.NewInt(8).Bytes32(),
					BlockHash:        phase0.Hash32{9, 9, 9},
					TransactionsRoot: phase0.Root{10, 10, 10},
					WithdrawalsRoot:  phase0.Root{11, 11, 11},
				},
			},
		}

		mockSlashingProtector.On("IsBeaconBlockSlashable", mock.Anything, blindedBlock.Slot).Return(nil)
		mockSlashingProtector.On("UpdateHighestProposal", pubKey, blindedBlock.Slot).Return(nil)

		expectedSignature := phase0.BLSSignature{5, 6, 7}
		s.client.On("Sign", mock.Anything, pubKey, mock.Anything).Return(expectedSignature, nil)

		signature, root, err := rm.SignBeaconObject(ctx, blindedBlock, domainFor(spectypes.DomainProposer), pubKey, slot, spectypes.DomainProposer)

		s.NoError(err)
		s.NotNil(signature)
		s.NotEqual([32]byte{}, root)
		mockSlashingProtector.AssertExpectations(s.T())
		s.client.AssertExpectations(s.T())
	})

	s.Run("SignBlindedBeaconBlock (deneb)", func() {
		pubKey := phase0.BLSPubKey{1, 2, 3}
		blindedBlock := &apiv1deneb.BlindedBeaconBlock{
			Slot:          123,
			ProposerIndex: 1,
			ParentRoot:    phase0.Root{1, 2, 3},
			StateRoot:     phase0.Root{4, 5, 6},
			Body: &apiv1deneb.BlindedBeaconBlockBody{
				ETH1Data: &phase0.ETH1Data{
					DepositRoot:  phase0.Root{1, 2, 3},
					DepositCount: 100,
					BlockHash:    bytes.Repeat([]byte{1, 2, 3, 4}, 8),
				},
				SyncAggregate: &altair.SyncAggregate{
					SyncCommitteeBits:      make([]byte, 64),
					SyncCommitteeSignature: phase0.BLSSignature{1, 2, 3},
				},
				ExecutionPayloadHeader: &deneb.ExecutionPayloadHeader{
					ParentHash:       phase0.Hash32{1, 1, 1},
					FeeRecipient:     bellatrix.ExecutionAddress{2, 2, 2},
					StateRoot:        phase0.Root{3, 3, 3},
					ReceiptsRoot:     phase0.Root{4, 4, 4},
					LogsBloom:        [256]byte{5, 5, 5},
					PrevRandao:       [32]byte{6, 6, 6},
					BlockNumber:      1,
					GasLimit:         2,
					GasUsed:          3,
					Timestamp:        4,
					ExtraData:        []byte{7, 7, 7},
					BaseFeePerGas:    uint256.NewInt(8),
					BlockHash:        phase0.Hash32{9, 9, 9},
					TransactionsRoot: phase0.Root{10, 10, 10},
					WithdrawalsRoot:  phase0.Root{11, 11, 11},
					BlobGasUsed:      12,
					ExcessBlobGas:    13,
				},
			},
		}

		mockSlashingProtector.On("IsBeaconBlockSlashable", mock.Anything, blindedBlock.Slot).Return(nil)
		mockSlashingProtector.On("UpdateHighestProposal", pubKey, blindedBlock.Slot).Return(nil)

		expectedSignature := phase0.BLSSignature{5, 6, 7}
		s.client.On("Sign", mock.Anything, pubKey, mock.Anything).Return(expectedSignature, nil)

		signature, root, err := rm.SignBeaconObject(ctx, blindedBlock, domainFor(spectypes.DomainProposer), pubKey, slot, spectypes.DomainProposer)

		s.NoError(err)
		s.NotNil(signature)
		s.NotEqual([32]byte{}, root)
		mockSlashingProtector.AssertExpectations(s.T())
		s.client.AssertExpectations(s.T())
	})

	s.Run("SignBlindedBeaconBlock (electra)", func() {
		pubKey := phase0.BLSPubKey{1, 2, 3}

		blindedBlock := &apiv1electra.BlindedBeaconBlock{
			Slot:          123,
			ProposerIndex: 1,
			ParentRoot:    phase0.Root{1, 2, 3},
			StateRoot:     phase0.Root{4, 5, 6},
			Body: &apiv1electra.BlindedBeaconBlockBody{
				ETH1Data: &phase0.ETH1Data{
					DepositRoot:  phase0.Root{1, 2, 3},
					DepositCount: 100,
					BlockHash:    bytes.Repeat([]byte{1, 2, 3, 4}, 8),
				},
				SyncAggregate: &altair.SyncAggregate{
					SyncCommitteeBits:      make([]byte, 64),
					SyncCommitteeSignature: phase0.BLSSignature{1, 2, 3},
				},
				ExecutionPayloadHeader: &deneb.ExecutionPayloadHeader{
					ParentHash:       phase0.Hash32{1, 1, 1},
					FeeRecipient:     bellatrix.ExecutionAddress{2, 2, 2},
					StateRoot:        phase0.Root{3, 3, 3},
					ReceiptsRoot:     phase0.Root{4, 4, 4},
					LogsBloom:        [256]byte{5, 5, 5},
					PrevRandao:       [32]byte{6, 6, 6},
					BlockNumber:      1,
					GasLimit:         2,
					GasUsed:          3,
					Timestamp:        4,
					ExtraData:        []byte{7, 7, 7},
					BaseFeePerGas:    uint256.NewInt(8),
					BlockHash:        phase0.Hash32{9, 9, 9},
					TransactionsRoot: phase0.Root{10, 10, 10},
					WithdrawalsRoot:  phase0.Root{11, 11, 11},
					BlobGasUsed:      12,
					ExcessBlobGas:    13,
				},
				ExecutionRequests: &electra.ExecutionRequests{
					Deposits: []*electra.DepositRequest{
						{
							Pubkey:                phase0.BLSPubKey{1, 2, 3},
							WithdrawalCredentials: bytes.Repeat([]byte{1, 2, 3, 4}, 8),
							Amount:                111,
							Signature:             phase0.BLSSignature{4, 5, 6},
							Index:                 1,
						},
					},
					Withdrawals: []*electra.WithdrawalRequest{
						{
							SourceAddress:   bellatrix.ExecutionAddress{1, 2, 3},
							ValidatorPubkey: phase0.BLSPubKey{4, 5, 6},
							Amount:          222,
						},
					},
					Consolidations: []*electra.ConsolidationRequest{
						{
							SourceAddress: bellatrix.ExecutionAddress{1, 2, 3},
							SourcePubkey:  phase0.BLSPubKey{4, 5, 6},
							TargetPubkey:  phase0.BLSPubKey{7, 8, 9},
						},
					},
				},
			},
		}

		mockSlashingProtector.On("IsBeaconBlockSlashable", mock.Anything, blindedBlock.Slot).Return(nil)
		mockSlashingProtector.On("UpdateHighestProposal", pubKey, blindedBlock.Slot).Return(nil)

		expectedSignature := phase0.BLSSignature{5, 6, 7}
		s.client.On("Sign", mock.Anything, pubKey, mock.Anything).Return(expectedSignature, nil)

		signature, root, err := rm.SignBeaconObject(ctx, blindedBlock, domainFor(spectypes.DomainProposer), pubKey, slot, spectypes.DomainProposer)

		s.NoError(err)
		s.NotNil(signature)
		s.NotEqual([32]byte{}, root)
		mockSlashingProtector.AssertExpectations(s.T())
		s.client.AssertExpectations(s.T())
	})
}

func (s *RemoteKeyManagerTestSuite) TestSignBeaconObjectErrorCases() {
	ctx := s.T().Context()

	slot := phase0.Slot(123)

	s.Run("RemoteSignerError", func() {
		clientMock := new(MockRemoteSigner)
		slashingMock := new(MockSlashingProtector)

		rmTest := &RemoteKeyManager{
			logger:            s.logger,
			beaconConfig:      testNetCfg,
			genesisRoot:       testNetCfg.GenesisValidatorsRoot,
			signerClient:      clientMock,
			getOperatorId:     func() spectypes.OperatorID { return 1 },
			operatorPubKey:    &MockOperatorPublicKey{},
			slashingProtector: slashingMock,
			signLocks:         map[signKey]*sync.RWMutex{},
		}

		pubKey := phase0.BLSPubKey{1, 2, 3}
		attestationData := &phase0.AttestationData{
			Slot:            123,
			Index:           1,
			BeaconBlockRoot: phase0.Root{1, 2, 3},
			Source: &phase0.Checkpoint{
				Epoch: 10,
				Root:  phase0.Root{4, 5, 6},
			},
			Target: &phase0.Checkpoint{
				Epoch: 11,
				Root:  phase0.Root{7, 8, 9},
			},
		}

		slashingMock.On("IsAttestationSlashable", mock.Anything, mock.Anything).Return(nil).Once()
		slashingMock.On("UpdateHighestAttestation", mock.Anything, mock.Anything).Return(nil).Once()
		clientMock.On("Sign", mock.Anything, mock.Anything, mock.Anything).Return(phase0.BLSSignature{}, errors.New("sign error")).Once()

		signature, root, err := rmTest.SignBeaconObject(ctx, attestationData, domainFor(spectypes.DomainAttester), pubKey, slot, spectypes.DomainAttester)

		s.ErrorContains(err, "remote signer")
		s.Nil(signature)
		s.Equal(phase0.Root{}, root)
	})

	s.Run("IsAttestationSlashableError", func() {
		clientMock := new(MockRemoteSigner)
		slashingMock := new(MockSlashingProtector)

		rmTest := &RemoteKeyManager{
			logger:            s.logger,
			beaconConfig:      testNetCfg,
			genesisRoot:       testNetCfg.GenesisValidatorsRoot,
			signerClient:      clientMock,
			getOperatorId:     func() spectypes.OperatorID { return 1 },
			operatorPubKey:    &MockOperatorPublicKey{},
			slashingProtector: slashingMock,
			signLocks:         map[signKey]*sync.RWMutex{},
		}

		pubKey := phase0.BLSPubKey{1, 2, 3}
		attestationData := &phase0.AttestationData{
			Slot:            123,
			Index:           1,
			BeaconBlockRoot: phase0.Root{1, 2, 3},
			Source: &phase0.Checkpoint{
				Epoch: 10,
				Root:  phase0.Root{4, 5, 6},
			},
			Target: &phase0.Checkpoint{
				Epoch: 11,
				Root:  phase0.Root{7, 8, 9},
			},
		}

		slashingMock.On("IsAttestationSlashable", mock.Anything, mock.Anything).Return(errors.New("test error (IsAttestationSlashable)")).Once()
		slashingMock.On("UpdateHighestAttestation", mock.Anything, mock.Anything).Return(nil).Once()
		clientMock.On("Sign", mock.Anything, mock.Anything, mock.Anything).Return([]byte{1, 2, 3}, nil).Once()

		signature, root, err := rmTest.SignBeaconObject(ctx, attestationData, domainFor(spectypes.DomainAttester), pubKey, slot, spectypes.DomainAttester)

		s.ErrorContains(err, "test error (IsAttestationSlashable)")
		s.Empty(signature)
		s.Equal(phase0.Root{}, root)
	})

	s.Run("UpdateHighestAttestationError", func() {
		clientMock := new(MockRemoteSigner)
		slashingMock := new(MockSlashingProtector)

		rmTest := &RemoteKeyManager{
			logger:            s.logger,
			beaconConfig:      testNetCfg,
			genesisRoot:       testNetCfg.GenesisValidatorsRoot,
			signerClient:      clientMock,
			getOperatorId:     func() spectypes.OperatorID { return 1 },
			operatorPubKey:    &MockOperatorPublicKey{},
			slashingProtector: slashingMock,
			signLocks:         map[signKey]*sync.RWMutex{},
		}

		pubKey := phase0.BLSPubKey{1, 2, 3}
		attestationData := &phase0.AttestationData{
			Slot:            123,
			Index:           1,
			BeaconBlockRoot: phase0.Root{1, 2, 3},
			Source: &phase0.Checkpoint{
				Epoch: 10,
				Root:  phase0.Root{4, 5, 6},
			},
			Target: &phase0.Checkpoint{
				Epoch: 11,
				Root:  phase0.Root{7, 8, 9},
			},
		}

		slashingMock.On("IsAttestationSlashable", mock.Anything, mock.Anything).Return(nil).Once()
		slashingMock.On("UpdateHighestAttestation", mock.Anything, mock.Anything).Return(errors.New("test error (UpdateHighestAttestation)")).Once()
		clientMock.On("Sign", mock.Anything, mock.Anything, mock.Anything).Return([]byte{1, 2, 3}, nil).Once()

		signature, root, err := rmTest.SignBeaconObject(ctx, attestationData, domainFor(spectypes.DomainAttester), pubKey, slot, spectypes.DomainAttester)

		s.ErrorContains(err, "test error (UpdateHighestAttestation)")
		s.Empty(signature)
		s.Equal(phase0.Root{}, root)
	})

	s.Run("IsBeaconBlockSlashable_Capella", func() {
		clientMock := new(MockRemoteSigner)
		slashingMock := new(MockSlashingProtector)

		rmTest := &RemoteKeyManager{
			logger:            s.logger,
			beaconConfig:      testNetCfg,
			genesisRoot:       testNetCfg.GenesisValidatorsRoot,
			signerClient:      clientMock,
			getOperatorId:     func() spectypes.OperatorID { return 1 },
			operatorPubKey:    &MockOperatorPublicKey{},
			slashingProtector: slashingMock,
			signLocks:         map[signKey]*sync.RWMutex{},
		}

		pubKey := phase0.BLSPubKey{1, 2, 3}
		blindedBlock := &apiv1capella.BlindedBeaconBlock{
			Slot:          123,
			ProposerIndex: 1,
			ParentRoot:    phase0.Root{1, 2, 3},
			StateRoot:     phase0.Root{4, 5, 6},
			Body: &apiv1capella.BlindedBeaconBlockBody{
				ETH1Data: &phase0.ETH1Data{
					DepositRoot:  phase0.Root{1, 2, 3},
					DepositCount: 100,
					BlockHash:    bytes.Repeat([]byte{1, 2, 3, 4}, 8),
				},
				SyncAggregate: &altair.SyncAggregate{
					SyncCommitteeBits:      make([]byte, 64),
					SyncCommitteeSignature: phase0.BLSSignature{1, 2, 3},
				},
				ExecutionPayloadHeader: &capella.ExecutionPayloadHeader{
					ParentHash:       phase0.Hash32{1, 1, 1},
					FeeRecipient:     bellatrix.ExecutionAddress{2, 2, 2},
					StateRoot:        phase0.Root{3, 3, 3},
					ReceiptsRoot:     phase0.Root{4, 4, 4},
					LogsBloom:        [256]byte{5, 5, 5},
					PrevRandao:       [32]byte{6, 6, 6},
					BlockNumber:      1,
					GasLimit:         2,
					GasUsed:          3,
					Timestamp:        4,
					ExtraData:        []byte{7, 7, 7},
					BaseFeePerGas:    uint256.NewInt(8).Bytes32(),
					BlockHash:        phase0.Hash32{9, 9, 9},
					TransactionsRoot: phase0.Root{10, 10, 10},
					WithdrawalsRoot:  phase0.Root{11, 11, 11},
				},
			},
		}

		slashingMock.On("IsBeaconBlockSlashable", mock.Anything, mock.Anything).Return(errors.New("test error (IsBeaconBlockSlashable)")).Once()
		slashingMock.On("UpdateHighestProposal", mock.Anything, mock.Anything).Return(nil).Once()
		clientMock.On("Sign", mock.Anything, mock.Anything, mock.Anything).Return([]byte{1, 2, 3}, nil).Once()

		signature, root, err := rmTest.SignBeaconObject(ctx, blindedBlock, domainFor(spectypes.DomainProposer), pubKey, slot, spectypes.DomainProposer)

		s.ErrorContains(err, "test error (IsBeaconBlockSlashable)")
		s.Empty(signature)
		s.Equal(phase0.Root{}, root)
	})

	s.Run("UpdateHighestProposal_Capella", func() {
		clientMock := new(MockRemoteSigner)
		slashingMock := new(MockSlashingProtector)

		rmTest := &RemoteKeyManager{
			logger:            s.logger,
			beaconConfig:      testNetCfg,
			genesisRoot:       testNetCfg.GenesisValidatorsRoot,
			signerClient:      clientMock,
			getOperatorId:     func() spectypes.OperatorID { return 1 },
			operatorPubKey:    &MockOperatorPublicKey{},
			slashingProtector: slashingMock,
			signLocks:         map[signKey]*sync.RWMutex{},
		}

		pubKey := phase0.BLSPubKey{1, 2, 3}
		blindedBlock := &apiv1capella.BlindedBeaconBlock{
			Slot:          123,
			ProposerIndex: 1,
			ParentRoot:    phase0.Root{1, 2, 3},
			StateRoot:     phase0.Root{4, 5, 6},
			Body: &apiv1capella.BlindedBeaconBlockBody{
				ETH1Data: &phase0.ETH1Data{
					DepositRoot:  phase0.Root{1, 2, 3},
					DepositCount: 100,
					BlockHash:    bytes.Repeat([]byte{1, 2, 3, 4}, 8),
				},
				SyncAggregate: &altair.SyncAggregate{
					SyncCommitteeBits:      make([]byte, 64),
					SyncCommitteeSignature: phase0.BLSSignature{1, 2, 3},
				},
				ExecutionPayloadHeader: &capella.ExecutionPayloadHeader{
					ParentHash:       phase0.Hash32{1, 1, 1},
					FeeRecipient:     bellatrix.ExecutionAddress{2, 2, 2},
					StateRoot:        phase0.Root{3, 3, 3},
					ReceiptsRoot:     phase0.Root{4, 4, 4},
					LogsBloom:        [256]byte{5, 5, 5},
					PrevRandao:       [32]byte{6, 6, 6},
					BlockNumber:      1,
					GasLimit:         2,
					GasUsed:          3,
					Timestamp:        4,
					ExtraData:        []byte{7, 7, 7},
					BaseFeePerGas:    uint256.NewInt(8).Bytes32(),
					BlockHash:        phase0.Hash32{9, 9, 9},
					TransactionsRoot: phase0.Root{10, 10, 10},
					WithdrawalsRoot:  phase0.Root{11, 11, 11},
				},
			},
		}

		slashingMock.On("IsBeaconBlockSlashable", mock.Anything, mock.Anything).Return(nil).Once()
		slashingMock.On("UpdateHighestProposal", mock.Anything, mock.Anything).Return(errors.New("test error (UpdateHighestProposal)")).Once()
		clientMock.On("Sign", mock.Anything, mock.Anything, mock.Anything).Return([]byte{1, 2, 3}, nil).Once()

		signature, root, err := rmTest.SignBeaconObject(ctx, blindedBlock, domainFor(spectypes.DomainProposer), pubKey, slot, spectypes.DomainProposer)

		s.ErrorContains(err, "test error (UpdateHighestProposal)")
		s.Empty(signature)
		s.Equal(phase0.Root{}, root)
	})

	s.Run("IsBeaconBlockSlashable_Deneb", func() {
		clientMock := new(MockRemoteSigner)
		slashingMock := new(MockSlashingProtector)

		rmTest := &RemoteKeyManager{
			logger:            s.logger,
			beaconConfig:      testNetCfg,
			genesisRoot:       testNetCfg.GenesisValidatorsRoot,
			signerClient:      clientMock,
			getOperatorId:     func() spectypes.OperatorID { return 1 },
			operatorPubKey:    &MockOperatorPublicKey{},
			slashingProtector: slashingMock,
			signLocks:         map[signKey]*sync.RWMutex{},
		}

		pubKey := phase0.BLSPubKey{1, 2, 3}
		blindedBlock := &apiv1deneb.BlindedBeaconBlock{
			Slot:          123,
			ProposerIndex: 1,
			ParentRoot:    phase0.Root{1, 2, 3},
			StateRoot:     phase0.Root{4, 5, 6},
			Body: &apiv1deneb.BlindedBeaconBlockBody{
				ETH1Data: &phase0.ETH1Data{
					DepositRoot:  phase0.Root{1, 2, 3},
					DepositCount: 100,
					BlockHash:    bytes.Repeat([]byte{1, 2, 3, 4}, 8),
				},
				SyncAggregate: &altair.SyncAggregate{
					SyncCommitteeBits:      make([]byte, 64),
					SyncCommitteeSignature: phase0.BLSSignature{1, 2, 3},
				},
				ExecutionPayloadHeader: &deneb.ExecutionPayloadHeader{
					ParentHash:       phase0.Hash32{1, 1, 1},
					FeeRecipient:     bellatrix.ExecutionAddress{2, 2, 2},
					StateRoot:        phase0.Root{3, 3, 3},
					ReceiptsRoot:     phase0.Root{4, 4, 4},
					LogsBloom:        [256]byte{5, 5, 5},
					PrevRandao:       [32]byte{6, 6, 6},
					BlockNumber:      1,
					GasLimit:         2,
					GasUsed:          3,
					Timestamp:        4,
					ExtraData:        []byte{7, 7, 7},
					BaseFeePerGas:    uint256.NewInt(8),
					BlockHash:        phase0.Hash32{9, 9, 9},
					TransactionsRoot: phase0.Root{10, 10, 10},
					WithdrawalsRoot:  phase0.Root{11, 11, 11},
					BlobGasUsed:      12,
					ExcessBlobGas:    13,
				},
			},
		}

		slashingMock.On("IsBeaconBlockSlashable", mock.Anything, mock.Anything).Return(errors.New("test error (IsBeaconBlockSlashable)")).Once()
		slashingMock.On("UpdateHighestProposal", mock.Anything, mock.Anything).Return(nil).Once()
		clientMock.On("Sign", mock.Anything, mock.Anything, mock.Anything).Return([]byte{1, 2, 3}, nil).Once()

		signature, root, err := rmTest.SignBeaconObject(ctx, blindedBlock, domainFor(spectypes.DomainProposer), pubKey, slot, spectypes.DomainProposer)

		s.ErrorContains(err, "test error (IsBeaconBlockSlashable)")
		s.Empty(signature)
		s.Equal(phase0.Root{}, root)
	})

	s.Run("UpdateHighestProposal_Deneb", func() {
		clientMock := new(MockRemoteSigner)
		slashingMock := new(MockSlashingProtector)

		rmTest := &RemoteKeyManager{
			logger:            s.logger,
			beaconConfig:      testNetCfg,
			genesisRoot:       testNetCfg.GenesisValidatorsRoot,
			signerClient:      clientMock,
			getOperatorId:     func() spectypes.OperatorID { return 1 },
			operatorPubKey:    &MockOperatorPublicKey{},
			slashingProtector: slashingMock,
			signLocks:         map[signKey]*sync.RWMutex{},
		}

		pubKey := phase0.BLSPubKey{1, 2, 3}
		blindedBlock := &apiv1deneb.BlindedBeaconBlock{
			Slot:          123,
			ProposerIndex: 1,
			ParentRoot:    phase0.Root{1, 2, 3},
			StateRoot:     phase0.Root{4, 5, 6},
			Body: &apiv1deneb.BlindedBeaconBlockBody{
				ETH1Data: &phase0.ETH1Data{
					DepositRoot:  phase0.Root{1, 2, 3},
					DepositCount: 100,
					BlockHash:    bytes.Repeat([]byte{1, 2, 3, 4}, 8),
				},
				SyncAggregate: &altair.SyncAggregate{
					SyncCommitteeBits:      make([]byte, 64),
					SyncCommitteeSignature: phase0.BLSSignature{1, 2, 3},
				},
				ExecutionPayloadHeader: &deneb.ExecutionPayloadHeader{
					ParentHash:       phase0.Hash32{1, 1, 1},
					FeeRecipient:     bellatrix.ExecutionAddress{2, 2, 2},
					StateRoot:        phase0.Root{3, 3, 3},
					ReceiptsRoot:     phase0.Root{4, 4, 4},
					LogsBloom:        [256]byte{5, 5, 5},
					PrevRandao:       [32]byte{6, 6, 6},
					BlockNumber:      1,
					GasLimit:         2,
					GasUsed:          3,
					Timestamp:        4,
					ExtraData:        []byte{7, 7, 7},
					BaseFeePerGas:    uint256.NewInt(8),
					BlockHash:        phase0.Hash32{9, 9, 9},
					TransactionsRoot: phase0.Root{10, 10, 10},
					WithdrawalsRoot:  phase0.Root{11, 11, 11},
					BlobGasUsed:      12,
					ExcessBlobGas:    13,
				},
			},
		}

		slashingMock.On("IsBeaconBlockSlashable", mock.Anything, mock.Anything).Return(nil).Once()
		slashingMock.On("UpdateHighestProposal", mock.Anything, mock.Anything).Return(errors.New("test error (UpdateHighestProposal)")).Once()
		clientMock.On("Sign", mock.Anything, mock.Anything, mock.Anything).Return([]byte{1, 2, 3}, nil).Once()

		signature, root, err := rmTest.SignBeaconObject(ctx, blindedBlock, domainFor(spectypes.DomainProposer), pubKey, slot, spectypes.DomainProposer)

		s.ErrorContains(err, "test error (UpdateHighestProposal)")
		s.Empty(signature)
		s.Equal(phase0.Root{}, root)
	})

	s.Run("IsBeaconBlockSlashable_Electra", func() {
		clientMock := new(MockRemoteSigner)
		slashingMock := new(MockSlashingProtector)

		rmTest := &RemoteKeyManager{
			logger:            s.logger,
			beaconConfig:      testNetCfg,
			genesisRoot:       testNetCfg.GenesisValidatorsRoot,
			signerClient:      clientMock,
			getOperatorId:     func() spectypes.OperatorID { return 1 },
			operatorPubKey:    &MockOperatorPublicKey{},
			slashingProtector: slashingMock,
			signLocks:         map[signKey]*sync.RWMutex{},
		}

		pubKey := phase0.BLSPubKey{1, 2, 3}
		blindedBlock := &apiv1electra.BlindedBeaconBlock{
			Slot:          123,
			ProposerIndex: 1,
			ParentRoot:    phase0.Root{1, 2, 3},
			StateRoot:     phase0.Root{4, 5, 6},
			Body: &apiv1electra.BlindedBeaconBlockBody{
				ETH1Data: &phase0.ETH1Data{
					DepositRoot:  phase0.Root{1, 2, 3},
					DepositCount: 100,
					BlockHash:    bytes.Repeat([]byte{1, 2, 3, 4}, 8),
				},
				SyncAggregate: &altair.SyncAggregate{
					SyncCommitteeBits:      make([]byte, 64),
					SyncCommitteeSignature: phase0.BLSSignature{1, 2, 3},
				},
				ExecutionPayloadHeader: &deneb.ExecutionPayloadHeader{
					ParentHash:       phase0.Hash32{1, 1, 1},
					FeeRecipient:     bellatrix.ExecutionAddress{2, 2, 2},
					StateRoot:        phase0.Root{3, 3, 3},
					ReceiptsRoot:     phase0.Root{4, 4, 4},
					LogsBloom:        [256]byte{5, 5, 5},
					PrevRandao:       [32]byte{6, 6, 6},
					BlockNumber:      1,
					GasLimit:         2,
					GasUsed:          3,
					Timestamp:        4,
					ExtraData:        []byte{7, 7, 7},
					BaseFeePerGas:    uint256.NewInt(8),
					BlockHash:        phase0.Hash32{9, 9, 9},
					TransactionsRoot: phase0.Root{10, 10, 10},
					WithdrawalsRoot:  phase0.Root{11, 11, 11},
					BlobGasUsed:      12,
					ExcessBlobGas:    13,
				},
				ExecutionRequests: &electra.ExecutionRequests{
					Deposits: []*electra.DepositRequest{
						{
							Pubkey:                phase0.BLSPubKey{1, 2, 3},
							WithdrawalCredentials: bytes.Repeat([]byte{1, 2, 3, 4}, 8),
							Amount:                111,
							Signature:             phase0.BLSSignature{4, 5, 6},
							Index:                 1,
						},
					},
					Withdrawals: []*electra.WithdrawalRequest{
						{
							SourceAddress:   bellatrix.ExecutionAddress{1, 2, 3},
							ValidatorPubkey: phase0.BLSPubKey{4, 5, 6},
							Amount:          222,
						},
					},
					Consolidations: []*electra.ConsolidationRequest{
						{
							SourceAddress: bellatrix.ExecutionAddress{1, 2, 3},
							SourcePubkey:  phase0.BLSPubKey{4, 5, 6},
							TargetPubkey:  phase0.BLSPubKey{7, 8, 9},
						},
					},
				},
			},
		}

		slashingMock.On("IsBeaconBlockSlashable", mock.Anything, mock.Anything).Return(errors.New("test error (IsBeaconBlockSlashable)")).Once()
		slashingMock.On("UpdateHighestProposal", mock.Anything, mock.Anything).Return(nil).Once()
		clientMock.On("Sign", mock.Anything, mock.Anything, mock.Anything).Return([]byte{1, 2, 3}, nil).Once()

		signature, root, err := rmTest.SignBeaconObject(ctx, blindedBlock, domainFor(spectypes.DomainProposer), pubKey, slot, spectypes.DomainProposer)

		s.ErrorContains(err, "test error (IsBeaconBlockSlashable)")
		s.Empty(signature)
		s.Equal(phase0.Root{}, root)
	})

	s.Run("UpdateHighestProposal_Electra", func() {
		clientMock := new(MockRemoteSigner)
		slashingMock := new(MockSlashingProtector)

		rmTest := &RemoteKeyManager{
			logger:            s.logger,
			beaconConfig:      testNetCfg,
			genesisRoot:       testNetCfg.GenesisValidatorsRoot,
			signerClient:      clientMock,
			getOperatorId:     func() spectypes.OperatorID { return 1 },
			operatorPubKey:    &MockOperatorPublicKey{},
			slashingProtector: slashingMock,
			signLocks:         map[signKey]*sync.RWMutex{},
		}

		pubKey := phase0.BLSPubKey{1, 2, 3}
		blindedBlock := &apiv1electra.BlindedBeaconBlock{
			Slot:          123,
			ProposerIndex: 1,
			ParentRoot:    phase0.Root{1, 2, 3},
			StateRoot:     phase0.Root{4, 5, 6},
			Body: &apiv1electra.BlindedBeaconBlockBody{
				ETH1Data: &phase0.ETH1Data{
					DepositRoot:  phase0.Root{1, 2, 3},
					DepositCount: 100,
					BlockHash:    bytes.Repeat([]byte{1, 2, 3, 4}, 8),
				},
				SyncAggregate: &altair.SyncAggregate{
					SyncCommitteeBits:      make([]byte, 64),
					SyncCommitteeSignature: phase0.BLSSignature{1, 2, 3},
				},
				ExecutionPayloadHeader: &deneb.ExecutionPayloadHeader{
					ParentHash:       phase0.Hash32{1, 1, 1},
					FeeRecipient:     bellatrix.ExecutionAddress{2, 2, 2},
					StateRoot:        phase0.Root{3, 3, 3},
					ReceiptsRoot:     phase0.Root{4, 4, 4},
					LogsBloom:        [256]byte{5, 5, 5},
					PrevRandao:       [32]byte{6, 6, 6},
					BlockNumber:      1,
					GasLimit:         2,
					GasUsed:          3,
					Timestamp:        4,
					ExtraData:        []byte{7, 7, 7},
					BaseFeePerGas:    uint256.NewInt(8),
					BlockHash:        phase0.Hash32{9, 9, 9},
					TransactionsRoot: phase0.Root{10, 10, 10},
					WithdrawalsRoot:  phase0.Root{11, 11, 11},
					BlobGasUsed:      12,
					ExcessBlobGas:    13,
				},
				ExecutionRequests: &electra.ExecutionRequests{
					Deposits: []*electra.DepositRequest{
						{
							Pubkey:                phase0.BLSPubKey{1, 2, 3},
							WithdrawalCredentials: bytes.Repeat([]byte{1, 2, 3, 4}, 8),
							Amount:                111,
							Signature:             phase0.BLSSignature{4, 5, 6},
							Index:                 1,
						},
					},
					Withdrawals: []*electra.WithdrawalRequest{
						{
							SourceAddress:   bellatrix.ExecutionAddress{1, 2, 3},
							ValidatorPubkey: phase0.BLSPubKey{4, 5, 6},
							Amount:          222,
						},
					},
					Consolidations: []*electra.ConsolidationRequest{
						{
							SourceAddress: bellatrix.ExecutionAddress{1, 2, 3},
							SourcePubkey:  phase0.BLSPubKey{4, 5, 6},
							TargetPubkey:  phase0.BLSPubKey{7, 8, 9},
						},
					},
				},
			},
		}

		slashingMock.On("IsBeaconBlockSlashable", mock.Anything, mock.Anything).Return(nil).Once()
		slashingMock.On("UpdateHighestProposal", mock.Anything, mock.Anything).Return(errors.New("test error (UpdateHighestProposal)")).Once()
		clientMock.On("Sign", mock.Anything, mock.Anything, mock.Anything).Return([]byte{1, 2, 3}, nil).Once()

		signature, root, err := rmTest.SignBeaconObject(ctx, blindedBlock, domainFor(spectypes.DomainProposer), pubKey, slot, spectypes.DomainProposer)

		s.ErrorContains(err, "test error (UpdateHighestProposal)")
		s.Empty(signature)
		s.Equal(phase0.Root{}, root)
	})
}

func (s *RemoteKeyManagerTestSuite) TestAddShareErrorCases() {
	s.Run("AddValidatorsError", func() {
		clientMock := new(MockRemoteSigner)
		slashingMock := new(MockSlashingProtector)

		rmTest := &RemoteKeyManager{
			logger:            s.logger,
			beaconConfig:      testNetCfg,
			genesisRoot:       testNetCfg.GenesisValidatorsRoot,
			signerClient:      clientMock,
			getOperatorId:     func() spectypes.OperatorID { return 1 },
			operatorPubKey:    &MockOperatorPublicKey{},
			slashingProtector: slashingMock,
			signLocks:         map[signKey]*sync.RWMutex{},
		}

		pubKey := phase0.BLSPubKey{1, 2, 3}
		encShare := []byte("encrypted_share_data")

		// Bump runs only after AddValidators succeeds, so a signer error means it is never called.
		clientMock.On("AddValidators", mock.Anything, ssvsigner.ShareKeys{
			PubKey:           pubKey,
			EncryptedPrivKey: encShare,
		}).Return([]web3signer.Status{web3signer.StatusImported}, errors.New("add validators error")).Once()

		err := rmTest.AddShare(s.T().Context(), encShare, pubKey)

		s.ErrorContains(err, "add validator")
		clientMock.AssertExpectations(s.T())
		slashingMock.AssertExpectations(s.T())
	})

	s.Run("ShareDecryptionError", func() {
		clientMock := new(MockRemoteSigner)
		slashingMock := new(MockSlashingProtector)

		rmTest := &RemoteKeyManager{
			logger:            s.logger,
			beaconConfig:      testNetCfg,
			genesisRoot:       testNetCfg.GenesisValidatorsRoot,
			signerClient:      clientMock,
			getOperatorId:     func() spectypes.OperatorID { return 1 },
			operatorPubKey:    &MockOperatorPublicKey{},
			slashingProtector: slashingMock,
			signLocks:         map[signKey]*sync.RWMutex{},
		}

		pubKey := phase0.BLSPubKey{1, 2, 3}
		encShare := []byte("encrypted_share_data")

		// The signer rejects a malformed share with a 422, which ssvsigner.Client surfaces
		// as a ShareDecryptionError. Bump runs only after a successful add, so it is never called.
		clientMock.On("AddValidators", mock.Anything, ssvsigner.ShareKeys{
			PubKey:           pubKey,
			EncryptedPrivKey: encShare,
		}).Return(nil, ssvsigner.ShareDecryptionError{
			Err: errors.New("decrypt: crypto/rsa: decryption error"),
		}).Once()

		err := rmTest.AddShare(s.T().Context(), encShare, pubKey)

		// AddShare must surface this as a ShareDecryptionError (through its fmt.Errorf wrap)
		// so the event handler classifies it as a malformed (skippable) event.
		var decErr ssvsigner.ShareDecryptionError
		s.ErrorAs(err, &decErr)
		clientMock.AssertExpectations(s.T())
		slashingMock.AssertExpectations(s.T())
	})

	s.Run("ShareDecryptionError from real client 422", func() {
		slashingMock := new(MockSlashingProtector)

		// Drive a real ssv-signer 422 (empty body) through the real client, exercising the
		// 422 -> ShareDecryptionError mapping and the AddShare wrap end to end (not a mock).
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusUnprocessableEntity)
		}))
		defer srv.Close()

		rmTest := &RemoteKeyManager{
			logger:            s.logger,
			beaconConfig:      testNetCfg,
			genesisRoot:       testNetCfg.GenesisValidatorsRoot,
			signerClient:      ssvsigner.NewClient(srv.URL),
			getOperatorId:     func() spectypes.OperatorID { return 1 },
			operatorPubKey:    &MockOperatorPublicKey{},
			slashingProtector: slashingMock,
			signLocks:         map[signKey]*sync.RWMutex{},
		}

		err := rmTest.AddShare(s.T().Context(), []byte("enc"), phase0.BLSPubKey{1, 2, 3})

		// AddShare must preserve the ShareDecryptionError and, per the validate-first order, never bump.
		var decErr ssvsigner.ShareDecryptionError
		s.ErrorAs(err, &decErr)
		slashingMock.AssertExpectations(s.T())
	})

	s.Run("BumpSlashingProtectionError", func() {
		clientMock := new(MockRemoteSigner)
		slashingMock := new(MockSlashingProtector)

		rmTest := &RemoteKeyManager{
			logger:            s.logger,
			beaconConfig:      testNetCfg,
			genesisRoot:       testNetCfg.GenesisValidatorsRoot,
			signerClient:      clientMock,
			getOperatorId:     func() spectypes.OperatorID { return 1 },
			operatorPubKey:    &MockOperatorPublicKey{},
			slashingProtector: slashingMock,
			signLocks:         map[signKey]*sync.RWMutex{},
		}

		pubKey := phase0.BLSPubKey{1, 2, 3}
		encShare := []byte("encrypted_share_data")

		// Bump runs only after AddValidators succeeds, so the signer call must succeed here even
		// though this case exercises the bump failure.
		clientMock.On("AddValidators", mock.Anything, ssvsigner.ShareKeys{
			PubKey:           pubKey,
			EncryptedPrivKey: encShare,
		}).Return([]web3signer.Status{web3signer.StatusImported}, nil).Once()

		slashingMock.On("BumpSlashingProtection", pubKey).Return(errors.New("bump slashing protection error")).Once()

		err := rmTest.AddShare(context.Background(), encShare, pubKey)

		s.ErrorContains(err, "could not bump slashing protection")
		clientMock.AssertExpectations(s.T())
		slashingMock.AssertExpectations(s.T())
	})

	s.Run("UnexpectedStatus", func() {
		clientMock := new(MockRemoteSigner)
		slashingMock := new(MockSlashingProtector)

		rmTest := &RemoteKeyManager{
			logger:            s.logger,
			beaconConfig:      testNetCfg,
			genesisRoot:       testNetCfg.GenesisValidatorsRoot,
			signerClient:      clientMock,
			getOperatorId:     func() spectypes.OperatorID { return 1 },
			operatorPubKey:    &MockOperatorPublicKey{},
			slashingProtector: slashingMock,
			signLocks:         map[signKey]*sync.RWMutex{},
		}

		pubKey := phase0.BLSPubKey{1, 2, 3}
		encShare := []byte("encrypted_share_data")

		// Bump runs only after all statuses are accepted, so an unexpected status means it is
		// never called.
		clientMock.On("AddValidators", mock.Anything, ssvsigner.ShareKeys{
			PubKey:           pubKey,
			EncryptedPrivKey: encShare,
		}).Return([]web3signer.Status{web3signer.StatusError}, nil).Once()

		err := rmTest.AddShare(s.T().Context(), encShare, pubKey)
		s.ErrorContains(err, "unexpected status")

		clientMock.AssertExpectations(s.T())
	})
}

func (s *RemoteKeyManagerTestSuite) TestRemoveShareErrorCases() {
	mockSlashingProtector := &MockSlashingProtector{}

	rm := &RemoteKeyManager{
		logger:            s.logger,
		beaconConfig:      testNetCfg,
		genesisRoot:       testNetCfg.GenesisValidatorsRoot,
		signerClient:      s.client,
		getOperatorId:     func() spectypes.OperatorID { return 1 },
		operatorPubKey:    &MockOperatorPublicKey{},
		slashingProtector: mockSlashingProtector,
		signLocks:         map[signKey]*sync.RWMutex{},
	}

	s.Run("RemoveValidatorsError", func() {
		pubKey := phase0.BLSPubKey{1, 2, 3}

		s.client.On("RemoveValidators", mock.Anything, []phase0.BLSPubKey{pubKey}).
			Return([]web3signer.Status{web3signer.StatusDeleted}, errors.New("remove validators error"))

		s.ErrorContains(rm.RemoveShare(s.T().Context(), pubKey), "remove validator")
		s.client.AssertExpectations(s.T())
	})

	s.Run("UnexpectedStatus", func() {
		clientMock := new(MockRemoteSigner)
		slashingMock := new(MockSlashingProtector)

		rmTest := &RemoteKeyManager{
			logger:            s.logger,
			beaconConfig:      testNetCfg,
			genesisRoot:       testNetCfg.GenesisValidatorsRoot,
			signerClient:      clientMock,
			getOperatorId:     func() spectypes.OperatorID { return 1 },
			operatorPubKey:    &MockOperatorPublicKey{},
			slashingProtector: slashingMock,
			signLocks:         map[signKey]*sync.RWMutex{},
		}

		pubKey := phase0.BLSPubKey{1, 2, 3}

		clientMock.On("RemoveValidators", mock.Anything, []phase0.BLSPubKey{pubKey}).
			Return([]web3signer.Status{web3signer.StatusError}, nil).Once()

		s.ErrorContains(rmTest.RemoveShare(s.T().Context(), pubKey), "unexpected status")
		clientMock.AssertExpectations(s.T())
		slashingMock.AssertExpectations(s.T())
	})
}

// TestRepeatedAddAndRemove covers a signer that already has the share to add, or no longer has the one to remove.
// That's normal when the node repeats a block, and for every share when it syncs the registry from scratch, so it
// is neither an error nor logged above debug level.
func (s *RemoteKeyManagerTestSuite) TestRepeatedAddAndRemove() {
	pubKey := phase0.BLSPubKey{1, 2, 3}

	s.Run("Add", func() {
		core, logs := observer.New(zap.InfoLevel)
		clientMock := new(MockRemoteSigner)
		slashingMock := new(MockSlashingProtector)
		rm := &RemoteKeyManager{
			logger:            zap.New(core),
			signerClient:      clientMock,
			slashingProtector: slashingMock,
			signLocks:         map[signKey]*sync.RWMutex{},
		}
		encShare := []byte("encrypted_share_data")

		clientMock.On("AddValidators", mock.Anything, ssvsigner.ShareKeys{
			PubKey:           pubKey,
			EncryptedPrivKey: encShare,
		}).Return([]web3signer.Status{web3signer.StatusDuplicated}, nil).Once()
		slashingMock.On("BumpSlashingProtection", pubKey).Return(nil).Once()

		s.NoError(rm.AddShare(s.T().Context(), encShare, pubKey))
		s.Empty(logs.All())
		clientMock.AssertExpectations(s.T())
		slashingMock.AssertExpectations(s.T())
	})

	for _, status := range []web3signer.Status{web3signer.StatusNotFound, web3signer.StatusNotActive} {
		s.Run("Remove "+string(status), func() {
			core, logs := observer.New(zap.InfoLevel)
			clientMock := new(MockRemoteSigner)
			rm := &RemoteKeyManager{logger: zap.New(core), signerClient: clientMock}

			clientMock.On("RemoveValidators", mock.Anything, []phase0.BLSPubKey{pubKey}).
				Return([]web3signer.Status{status}, nil).Once()

			s.NoError(rm.RemoveShare(s.T().Context(), pubKey))
			s.Empty(logs.All())
			clientMock.AssertExpectations(s.T())
		})
	}
}

func (s *RemoteKeyManagerTestSuite) TestRemoveLeftoverShares() {
	registered, leftover1, leftover2 := phase0.BLSPubKey{1}, phase0.BLSPubKey{2}, phase0.BLSPubKey{3}
	foreign := phase0.BLSPubKey{4} // in the remote signer, but not added by the key manager
	remoteKeys := []phase0.BLSPubKey{registered, leftover1, foreign, leftover2}

	// setup returns a key manager that added every share but foreign, with real slashing records. The mock
	// signer panics on a call that a test doesn't expect, such as the removal of another key.
	setup := func() (*RemoteKeyManager, *MockRemoteSigner, *storage) {
		db := newTestMemoryDB()
		s.T().Cleanup(func() { _ = db.Close() })
		signerStore := NewSignerStorage(db, testNetCfg.Name, s.logger).(*storage)

		client := new(MockRemoteSigner)
		rm := &RemoteKeyManager{
			logger:            s.logger,
			beaconConfig:      testNetCfg,
			signerClient:      client,
			slashingProtector: NewSlashingProtector(s.logger, testNetCfg, signerStore, slashingprotection.NewNormalProtection(signerStore)),
			signLocks:         map[signKey]*sync.RWMutex{},
		}
		for pubKey, status := range map[phase0.BLSPubKey]web3signer.Status{
			registered: web3signer.StatusImported,
			leftover1:  web3signer.StatusImported,
			leftover2:  web3signer.StatusDuplicated, // the signer kept the key when the node's database was wiped
		} {
			client.On("AddValidators", mock.Anything, ssvsigner.ShareKeys{PubKey: pubKey, EncryptedPrivKey: []byte{1}}).
				Return([]web3signer.Status{status}, nil).Once()
			s.Require().NoError(rm.AddShare(s.T().Context(), []byte{1}, pubKey))
		}
		return rm, client, signerStore
	}
	expectRemoval := func(client *MockRemoteSigner, pubKey phase0.BLSPubKey, status web3signer.Status) {
		client.On("RemoveValidators", mock.Anything, []phase0.BLSPubKey{pubKey}).
			Return([]web3signer.Status{status}, nil).Once()
	}

	s.Run("RemovesOnlyAddedAndUnregistered", func() {
		rm, client, signerStore := setup()
		client.On("ListValidators", mock.Anything).Return(remoteKeys, nil).Once()
		expectRemoval(client, leftover1, web3signer.StatusDeleted)
		expectRemoval(client, leftover2, web3signer.StatusDeleted)

		removed, err := rm.RemoveLeftoverShares(s.T().Context(), []phase0.BLSPubKey{registered})
		s.Require().NoError(err)
		s.Equal([]phase0.BLSPubKey{leftover1, leftover2}, removed)
		client.AssertExpectations(s.T())

		for _, pubKey := range removed {
			_, found, err := signerStore.RetrieveHighestAttestation(pubKey[:])
			s.Require().NoError(err)
			s.True(found, "the slashing records are kept")
		}
	})

	s.Run("NothingLeftOver", func() {
		rm, client, _ := setup()
		client.On("ListValidators", mock.Anything).Return([]phase0.BLSPubKey{registered, foreign}, nil).Once()

		removed, err := rm.RemoveLeftoverShares(s.T().Context(), []phase0.BLSPubKey{registered, leftover1})
		s.Require().NoError(err)
		s.Empty(removed)
		client.AssertExpectations(s.T())
	})

	s.Run("FailureDoesNotStopTheRest", func() {
		rm, client, _ := setup()
		client.On("ListValidators", mock.Anything).Return(remoteKeys, nil).Once()
		expectRemoval(client, leftover1, web3signer.StatusError)
		expectRemoval(client, leftover2, web3signer.StatusDeleted)

		removed, err := rm.RemoveLeftoverShares(s.T().Context(), []phase0.BLSPubKey{registered})
		s.Require().ErrorContains(err, "removed 1 of 2 leftover shares")
		s.Require().ErrorContains(err, leftover1.String())
		s.Equal([]phase0.BLSPubKey{leftover2}, removed)
		client.AssertExpectations(s.T())
	})

	s.Run("StopsWhenContextIsDone", func() {
		rm, client, _ := setup()
		ctx, cancel := context.WithCancel(s.T().Context())
		client.On("ListValidators", mock.Anything).Return(remoteKeys, nil).Once()
		// No removal of leftover2 is expected.
		client.On("RemoveValidators", mock.Anything, []phase0.BLSPubKey{leftover1}).
			Run(func(mock.Arguments) { cancel() }).
			Return(nil, context.Canceled).Once()

		removed, err := rm.RemoveLeftoverShares(ctx, []phase0.BLSPubKey{registered})
		s.Require().ErrorIs(err, context.Canceled)
		s.Empty(removed)
		client.AssertExpectations(s.T())
	})

	s.Run("ListError", func() {
		rm, client, _ := setup()
		client.On("ListValidators", mock.Anything).Return(nil, errors.New("signer is down")).Once()

		removed, err := rm.RemoveLeftoverShares(s.T().Context(), []phase0.BLSPubKey{registered})
		s.Require().ErrorContains(err, "signer is down")
		s.Empty(removed)
		client.AssertExpectations(s.T())
	})

	s.Run("UnreadableRecordRemovesNothing", func() {
		rm, client, signerStore := setup()
		client.On("ListValidators", mock.Anything).Return(remoteKeys, nil).Once()
		s.Require().NoError(signerStore.db.Set(nil, signerStore.objPrefix(highestAttPrefix), leftover2[:], []byte("not SSZ")))

		removed, err := rm.RemoveLeftoverShares(s.T().Context(), []phase0.BLSPubKey{registered})
		s.Require().ErrorContains(err, leftover2.String())
		s.Empty(removed)
		client.AssertExpectations(s.T())
	})
}

func (s *RemoteKeyManagerTestSuite) TestPublic() {
	mockOperatorPublicKey := new(MockOperatorPublicKey)

	rm := &RemoteKeyManager{
		operatorPubKey: mockOperatorPublicKey,
	}

	result := rm.Public()
	s.Equal(mockOperatorPublicKey, result)
}

func (s *RemoteKeyManagerTestSuite) TestGetOperatorID() {
	expectedOperatorID := spectypes.OperatorID(42)

	rm := &RemoteKeyManager{
		getOperatorId: func() spectypes.OperatorID { return expectedOperatorID },
	}

	result := rm.GetOperatorID()
	s.Equal(expectedOperatorID, result)
}

func (s *RemoteKeyManagerTestSuite) TestSignSSVMessage() {
	mockRemoteSigner := new(MockRemoteSigner)

	rm := &RemoteKeyManager{
		logger:        zap.NewNop(),
		beaconConfig:  testNetCfg,
		genesisRoot:   testNetCfg.GenesisValidatorsRoot,
		signerClient:  mockRemoteSigner,
		getOperatorId: func() spectypes.OperatorID { return 1 },
		signLocks:     map[signKey]*sync.RWMutex{},
	}

	message := &spectypes.SSVMessage{
		MsgType: spectypes.SSVPartialSignatureMsgType,
	}

	encodedMsg, err := message.Encode()
	s.NoError(err)

	expectedSignature := []byte("test_signature")

	mockRemoteSigner.On("OperatorSign", mock.Anything, encodedMsg).Return(expectedSignature, nil)

	signature, err := rm.SignSSVMessage(message)

	s.NoError(err)
	s.Equal(expectedSignature, signature)
	mockRemoteSigner.AssertExpectations(s.T())
}

func (s *RemoteKeyManagerTestSuite) TestSignSSVMessageErrors() {
	mockRemoteSigner := new(MockRemoteSigner)

	rm := &RemoteKeyManager{
		logger:       s.logger,
		signerClient: mockRemoteSigner,
	}

	message := &spectypes.SSVMessage{
		MsgType: spectypes.SSVPartialSignatureMsgType,
	}

	encodedMsg, err := message.Encode()
	s.NoError(err)

	signerError := errors.New("signer error")
	mockRemoteSigner.On("OperatorSign", mock.Anything, encodedMsg).Return(nil, signerError).Once()

	signature, err := rm.SignSSVMessage(message)

	s.Error(err)
	s.Equal(signerError, err)
	s.Nil(signature)

	mockRemoteSigner.AssertExpectations(s.T())
}

func (s *RemoteKeyManagerTestSuite) TestSignBeaconObjectAdditionalDomains() {
	ctx := s.T().Context()

	mockSlashingProtector := &MockSlashingProtector{}

	rm := &RemoteKeyManager{
		logger:            s.logger,
		beaconConfig:      testNetCfg,
		genesisRoot:       testNetCfg.GenesisValidatorsRoot,
		signerClient:      s.client,
		getOperatorId:     func() spectypes.OperatorID { return 1 },
		operatorPubKey:    &MockOperatorPublicKey{},
		slashingProtector: mockSlashingProtector,
		signLocks:         map[signKey]*sync.RWMutex{},
	}

	pubKey := phase0.BLSPubKey{1, 2, 3}
	expectedSignature := phase0.BLSSignature{5, 6, 7}
	slot := phase0.Slot(123)

	s.Run("SignVoluntaryExit", func() {
		// Use a post-Capella slot (epoch 6 = Fulu in the test config) so the current
		// fork differs from Capella — that difference is what makes the EIP-7044
		// pinning observable. Signing an exit must use the Capella fork regardless.
		exitSlot := phase0.Slot(6 * testNetCfg.SlotsPerEpoch)
		exitEpoch := testNetCfg.EstimatedEpochAtSlot(exitSlot)

		voluntaryExit := &phase0.VoluntaryExit{
			Epoch:          exitEpoch,
			ValidatorIndex: 456,
		}

		var capturedReq web3signer.SignRequest
		s.client.On("Sign", mock.Anything, pubKey, mock.Anything).
			Run(func(args mock.Arguments) {
				capturedReq = args.Get(2).(web3signer.SignRequest)
			}).
			Return(expectedSignature, nil).Once()

		signature, root, err := rm.SignBeaconObject(ctx, voluntaryExit, domainFor(spectypes.DomainVoluntaryExit), pubKey, exitSlot, spectypes.DomainVoluntaryExit)

		s.NoError(err)
		s.EqualValues(expectedSignature[:], signature)
		s.NotEqual([32]byte{}, root)

		// EIP-7044: the exit must be signed with the Capella fork, not the current one.
		s.Equal(web3signer.TypeVoluntaryExit, capturedReq.Type)
		s.Require().NotNil(capturedReq.ForkInfo.Fork)
		capellaFork, ok := testNetCfg.ForkAtVersion(spec.DataVersionCapella)
		s.Require().True(ok)
		s.Equal(capellaFork.CurrentVersion, capturedReq.ForkInfo.Fork.CurrentVersion)
		_, currentFork := testNetCfg.ForkAtEpoch(exitEpoch)
		s.NotEqual(currentFork.CurrentVersion, capturedReq.ForkInfo.Fork.CurrentVersion)

		s.client.AssertExpectations(s.T())
	})

	s.Run("SignValidatorRegistration", func() {
		// Validator registration uses the application-builder domain, fixed to the
		// genesis fork version regardless of the current fork. Use a post-genesis slot
		// (epoch 6 = Fulu in the test config) so the current fork differs from genesis;
		// the request must carry the pinned genesis fork and an empty genesis root.
		registrationSlot := phase0.Slot(6 * testNetCfg.SlotsPerEpoch)

		registration := &eth2api.ValidatorRegistration{
			FeeRecipient: bellatrix.ExecutionAddress{1, 2, 3},
			GasLimit:     30000000,
			Timestamp:    time.Unix(1700000000, 0),
			Pubkey:       pubKey,
		}

		var capturedReq web3signer.SignRequest
		s.client.On("Sign", mock.Anything, pubKey, mock.Anything).
			Run(func(args mock.Arguments) {
				capturedReq = args.Get(2).(web3signer.SignRequest)
			}).
			Return(expectedSignature, nil).Once()

		signature, root, err := rm.SignBeaconObject(ctx, registration, domainFor(spectypes.DomainApplicationBuilder), pubKey, registrationSlot, spectypes.DomainApplicationBuilder)

		s.NoError(err)
		s.EqualValues(expectedSignature[:], signature)
		s.NotEqual([32]byte{}, root)

		s.Equal(web3signer.TypeValidatorRegistration, capturedReq.Type)
		s.Require().NotNil(capturedReq.ForkInfo.Fork)
		genesisFork, ok := testNetCfg.ForkAtVersion(spec.DataVersionPhase0)
		s.Require().True(ok)
		s.Equal(genesisFork.CurrentVersion, capturedReq.ForkInfo.Fork.CurrentVersion)
		_, currentFork := testNetCfg.ForkAtEpoch(testNetCfg.EstimatedEpochAtSlot(registrationSlot))
		s.NotEqual(currentFork.CurrentVersion, capturedReq.ForkInfo.Fork.CurrentVersion)
		s.Equal(phase0.Root{}, capturedReq.ForkInfo.GenesisValidatorsRoot)

		s.client.AssertExpectations(s.T())
	})

	s.Run("SignSelectionProof", func() {
		signedSlot := spectypes.SSZUint64(123)

		s.client.On("Sign", mock.Anything, pubKey, mock.Anything).Return(expectedSignature, nil).Once()

		signature, root, err := rm.SignBeaconObject(ctx, signedSlot, domainFor(spectypes.DomainSelectionProof), pubKey, slot, spectypes.DomainSelectionProof)

		s.NoError(err)
		s.EqualValues(expectedSignature[:], signature)
		s.NotEqual([32]byte{}, root)
		s.client.AssertExpectations(s.T())
	})

	s.Run("SignSyncCommittee", func() {
		blockRoot := phase0.Root{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32}

		s.client.On("Sign", mock.Anything, pubKey, mock.Anything).Return(expectedSignature, nil).Once()

		signature, root, err := rm.SignBeaconObject(ctx, spectypes.SSZBytes(blockRoot[:]), domainFor(spectypes.DomainSyncCommittee), pubKey, slot, spectypes.DomainSyncCommittee)

		s.NoError(err)
		s.EqualValues(expectedSignature[:], signature)
		s.NotEqual([32]byte{}, root)
		s.client.AssertExpectations(s.T())
	})

	s.Run("SignSyncCommitteeSelectionProof", func() {
		selectionData := &altair.SyncAggregatorSelectionData{
			Slot:              123,
			SubcommitteeIndex: 456,
		}

		s.client.On("Sign", mock.Anything, pubKey, mock.Anything).Return(expectedSignature, nil).Once()

		signature, root, err := rm.SignBeaconObject(ctx, selectionData, domainFor(spectypes.DomainSyncCommitteeSelectionProof), pubKey, slot, spectypes.DomainSyncCommitteeSelectionProof)

		s.NoError(err)
		s.EqualValues(expectedSignature[:], signature)
		s.NotEqual([32]byte{}, root)
		s.client.AssertExpectations(s.T())
	})

	s.Run("InvalidDomainType", func() {
		signedSlot := spectypes.SSZUint64(123)
		unknownDomain := phase0.DomainType{255, 255, 255, 255}

		signature, root, err := rm.SignBeaconObject(ctx, signedSlot, domainFor(unknownDomain), pubKey, slot, unknownDomain)

		s.ErrorContains(err, "domain unknown")
		s.Nil(signature)
		s.Equal(phase0.Root{}, root)
	})
}

func (s *RemoteKeyManagerTestSuite) TestGetForkInfoUsesGloasForkOnGloasEpoch() {
	// testBeaconConfig tops out at Fulu (epoch 6); schedule a Gloas fork after it. On a Gloas epoch,
	// fork_info must carry the Gloas fork — sending the Fulu version would make Web3Signer derive the
	// wrong domain and reject/mis-sign every remote duty (RS-1).
	cfg := testBeaconConfig()
	const gloasEpoch = phase0.Epoch(7)
	gloasVersion := phase0.Version{7, 0, 0, 0}
	cfg.Forks[spec.DataVersionGloas] = phase0.Fork{
		Epoch:           gloasEpoch,
		PreviousVersion: phase0.Version{6, 0, 0, 0},
		CurrentVersion:  gloasVersion,
	}
	rm := &RemoteKeyManager{beaconConfig: cfg, genesisRoot: cfg.GenesisValidatorsRoot}

	gloasFI := rm.GetForkInfo(gloasEpoch)
	s.Require().NotNil(gloasFI.Fork)
	s.Equal(gloasVersion, gloasFI.Fork.CurrentVersion)
	version, gloasFork := cfg.ForkAtEpoch(gloasEpoch) // ForkAtEpoch resolves the scheduled Gloas fork itself
	s.Equal(spec.DataVersionGloas, version)
	s.Equal(*gloasFork, *gloasFI.Fork)
	s.Equal(cfg.GenesisValidatorsRoot, gloasFI.GenesisValidatorsRoot)

	// A pre-Gloas epoch is unaffected — still the current (Fulu) fork.
	fuluFI := rm.GetForkInfo(6)
	s.Require().NotNil(fuluFI.Fork)
	s.Equal(phase0.Version{6, 0, 0, 0}, fuluFI.Fork.CurrentVersion)
}

func (s *RemoteKeyManagerTestSuite) TestSignBeaconObjectGloasDomains() {
	ctx := s.T().Context()

	// testBeaconConfig tops out at Fulu (epoch 6); schedule Gloas after it.
	cfg := testBeaconConfig()
	const gloasEpoch = phase0.Epoch(7)
	gloasFork := phase0.Fork{
		Epoch:           gloasEpoch,
		PreviousVersion: phase0.Version{6, 0, 0, 0},
		CurrentVersion:  phase0.Version{7, 0, 0, 0},
	}
	cfg.Forks[spec.DataVersionGloas] = gloasFork
	gloasSlot := phase0.Slot(uint64(gloasEpoch) * cfg.SlotsPerEpoch)

	mockSlashingProtector := &MockSlashingProtector{}
	rm := &RemoteKeyManager{
		logger:            s.logger,
		beaconConfig:      cfg,
		genesisRoot:       cfg.GenesisValidatorsRoot,
		signerClient:      s.client,
		getOperatorId:     func() spectypes.OperatorID { return 1 },
		operatorPubKey:    &MockOperatorPublicKey{},
		slashingProtector: mockSlashingProtector,
		signLocks:         map[signKey]*sync.RWMutex{},
	}

	pubKey := phase0.BLSPubKey{1, 2, 3}
	expectedSignature := phase0.BLSSignature{5, 6, 7}
	gloasVersion := web3signer.DataVersion(spec.DataVersionGloas)

	// sign signs obj and returns the request the remote signer got, after checking that the returned and
	// sent signing roots are obj's under its domain.
	sign := func(obj spectypes.HashRoot, signatureDomain phase0.DomainType, slot phase0.Slot) web3signer.SignRequest {
		var captured web3signer.SignRequest
		s.client.On("Sign", mock.Anything, pubKey, mock.Anything).
			Run(func(args mock.Arguments) {
				captured = args.Get(2).(web3signer.SignRequest)
			}).
			Return(expectedSignature, nil).Once()

		domain := domainFor(signatureDomain)
		signature, root, err := rm.SignBeaconObject(ctx, obj, domain, pubKey, slot, signatureDomain)
		s.Require().NoError(err)
		s.EqualValues(expectedSignature[:], signature)

		wantRoot, err := spectypes.ComputeETHSigningRoot(obj, domain)
		s.Require().NoError(err)
		s.Equal(wantRoot, root)
		s.Equal(wantRoot, captured.SigningRoot)
		s.client.AssertExpectations(s.T())
		return captured
	}

	requireGloasForkInfo := func(req web3signer.SignRequest) {
		s.Require().NotNil(req.ForkInfo.Fork)
		s.Equal(gloasFork, *req.ForkInfo.Fork)
		s.Equal(cfg.GenesisValidatorsRoot, req.ForkInfo.GenesisValidatorsRoot)
	}

	s.Run("BeaconBlock", func() {
		block := beacontest.GloasBlock(gloasSlot, 1)
		mockSlashingProtector.On("IsBeaconBlockSlashable", pubKey, gloasSlot).Return(nil).Once()
		mockSlashingProtector.On("UpdateHighestProposal", pubKey, gloasSlot).Return(nil).Once()

		req := sign(block, spectypes.DomainProposer, gloasSlot)

		s.Equal(web3signer.TypeBlockV2, req.Type)
		s.Require().NotNil(req.BeaconBlock)
		s.Equal(gloasVersion, req.BeaconBlock.Version)
		blockRoot, err := block.HashTreeRoot()
		s.Require().NoError(err)
		headerRoot, err := req.BeaconBlock.BlockHeader.HashTreeRoot()
		s.Require().NoError(err)
		s.Equal(blockRoot, headerRoot)
		requireGloasForkInfo(req)
		mockSlashingProtector.AssertExpectations(s.T())
	})

	s.Run("AggregateAndProof", func() {
		aggregate := testingutils.TestingGloasAggregateAndProofV(5, spec.DataVersionGloas)

		req := sign(aggregate, spectypes.DomainAggregateAndProof, gloasSlot)

		s.Equal(web3signer.TypeAggregateAndProofV2, req.Type)
		s.Require().NotNil(req.AggregateAndProof)
		s.Same(aggregate, req.AggregateAndProof.Gloas)
		s.Nil(req.AggregateAndProof.Phase0)
		s.Nil(req.AggregateAndProof.Electra)
		requireGloasForkInfo(req)
	})

	s.Run("ElectraAggregateAndProofStaysLegacy", func() {
		aggregate := &electra.AggregateAndProof{
			AggregatorIndex: 5,
			Aggregate: &electra.Attestation{
				AggregationBits: bitfield.NewBitlist(8),
				Data: &phase0.AttestationData{
					Source: &phase0.Checkpoint{},
					Target: &phase0.Checkpoint{},
				},
				CommitteeBits: bitfield.NewBitvector64(),
			},
		}

		req := sign(aggregate, spectypes.DomainAggregateAndProof, gloasSlot-1)

		s.Equal(web3signer.TypeAggregateAndProof, req.Type)
		s.Require().NotNil(req.AggregateAndProof)
		s.Same(aggregate, req.AggregateAndProof.Electra)
	})

	s.Run("PayloadAttestation", func() {
		data := &eth2gloas.PayloadAttestationData{
			BeaconBlockRoot: phase0.Root{0x01},
			Slot:            gloasSlot,
			PayloadPresent:  true,
		}

		req := sign(data, spectypes.DomainPTCAttester, gloasSlot)

		s.Equal(web3signer.TypePayloadAttestationMessage, req.Type)
		s.Require().NotNil(req.PayloadAttestationMessage)
		s.Equal(gloasVersion, req.PayloadAttestationMessage.Version)
		s.Same(data, req.PayloadAttestationMessage.Data)
		requireGloasForkInfo(req)
	})

	s.Run("ProposerPreferences", func() {
		proposalSlot := gloasSlot + 3
		data := &eth2gloas.ProposerPreferences{
			DependentRoot:  phase0.Root{0x02},
			ProposalSlot:   proposalSlot,
			ValidatorIndex: 9,
			FeeRecipient:   bellatrix.ExecutionAddress{0x03},
			TargetGasLimit: 60_000_000,
		}

		req := sign(data, spectypes.DomainProposerPreferences, proposalSlot)

		s.Equal(web3signer.TypeProposerPreferences, req.Type)
		s.Require().NotNil(req.ProposerPreferences)
		s.Equal(gloasVersion, req.ProposerPreferences.Version)
		s.Same(data, req.ProposerPreferences.Data)
		requireGloasForkInfo(req)
	})

	s.Run("BuilderRequestAuth", func() {
		auth := &eth2gloas.BuilderRequestAuth{Data: []byte("builder.example"), Slot: gloasSlot + 1}

		req := sign(auth, spectypes.DomainBuilderRequestAuth, gloasSlot+1)

		s.Equal(web3signer.TypeBuilderRequestAuth, req.Type)
		s.Require().NotNil(req.BuilderRequestAuth)
		s.Equal(gloasVersion, req.BuilderRequestAuth.Version)
		s.Same(auth, req.BuilderRequestAuth.Data)

		// The request-auth domain is genesis-style, so fork_info is pinned to the genesis fork and a zero
		// genesis validators root, like a validator registration's.
		genesisFork, ok := cfg.ForkAtVersion(spec.DataVersionPhase0)
		s.Require().True(ok)
		s.Require().NotNil(req.ForkInfo.Fork)
		s.Equal(genesisFork, *req.ForkInfo.Fork)
		s.Equal(phase0.Root{}, req.ForkInfo.GenesisValidatorsRoot)
	})

	s.Run("ExecutionPayloadEnvelope", func() {
		// Never reaches the remote signer: it can't sign the blinded envelope.
		_, _, err := rm.SignBeaconObject(ctx, spectypes.SSZ32Bytes{0xee}, domainFor(spectypes.DomainBeaconBuilder), pubKey, gloasSlot, spectypes.DomainBeaconBuilder)

		s.ErrorIs(err, ErrEnvelopeSigningUnsupported)
	})

	s.Run("TypeCastErrors", func() {
		tests := []struct {
			domain phase0.DomainType
			err    string
		}{
			{spectypes.DomainPTCAttester, "could not cast obj to PayloadAttestationData"},
			{spectypes.DomainProposerPreferences, "could not cast obj to ProposerPreferences"},
			{spectypes.DomainBuilderRequestAuth, "could not cast obj to BuilderRequestAuth"},
		}
		for _, tt := range tests {
			_, _, err := rm.SignBeaconObject(ctx, &phase0.VoluntaryExit{}, domainFor(tt.domain), pubKey, gloasSlot, tt.domain)
			s.ErrorContains(err, tt.err)
		}
	})
}

func (s *RemoteKeyManagerTestSuite) TestSignBeaconObjectMoreDomains() {
	ctx := s.T().Context()

	mockSlashingProtector := &MockSlashingProtector{}

	rm := &RemoteKeyManager{
		logger:            s.logger,
		beaconConfig:      testNetCfg,
		genesisRoot:       testNetCfg.GenesisValidatorsRoot,
		signerClient:      s.client,
		getOperatorId:     func() spectypes.OperatorID { return 1 },
		operatorPubKey:    &MockOperatorPublicKey{},
		slashingProtector: mockSlashingProtector,
		signLocks:         map[signKey]*sync.RWMutex{},
	}

	pubKey := phase0.BLSPubKey{1, 2, 3}
	expectedSignature := phase0.BLSSignature{5, 6, 7}
	slot := phase0.Slot(123)

	s.Run("SignAggregateAndProofPhase0", func() {
		attestationData := &phase0.AttestationData{
			Slot:            123,
			Index:           4,
			BeaconBlockRoot: phase0.Root{1, 2, 3, 4},
			Source: &phase0.Checkpoint{
				Epoch: 10,
				Root:  phase0.Root{5, 6, 7, 8},
			},
			Target: &phase0.Checkpoint{
				Epoch: 11,
				Root:  phase0.Root{9, 10, 11, 12},
			},
		}

		attestation := &phase0.Attestation{
			AggregationBits: []byte{0x01},
			Data:            attestationData,
			Signature:       phase0.BLSSignature{1, 2, 3},
		}

		aggregateAndProof := &phase0.AggregateAndProof{
			AggregatorIndex: 789,
			SelectionProof:  phase0.BLSSignature{4, 5, 6},
			Aggregate:       attestation,
		}

		s.client.On("Sign", mock.Anything, pubKey, mock.Anything).Return(expectedSignature, nil).Once()

		signature, root, err := rm.SignBeaconObject(ctx, aggregateAndProof, domainFor(spectypes.DomainAggregateAndProof), pubKey, slot, spectypes.DomainAggregateAndProof)

		s.NoError(err)
		s.EqualValues(expectedSignature[:], signature)
		s.NotEqual([32]byte{}, root)
		s.client.AssertExpectations(s.T())
	})

	s.Run("SignAggregateAndProofElectra", func() {
		attestationData := &phase0.AttestationData{
			Slot:            123,
			Index:           4,
			BeaconBlockRoot: phase0.Root{1, 2, 3, 4},
			Source: &phase0.Checkpoint{
				Epoch: 10,
				Root:  phase0.Root{5, 6, 7, 8},
			},
			Target: &phase0.Checkpoint{
				Epoch: 11,
				Root:  phase0.Root{9, 10, 11, 12},
			},
		}

		attestation := &electra.Attestation{
			AggregationBits: []byte{0x01},
			Data:            attestationData,
			Signature:       phase0.BLSSignature{1, 2, 3},
			CommitteeBits:   bytes.Repeat([]byte{0}, 8),
		}

		aggregateAndProof := &electra.AggregateAndProof{
			AggregatorIndex: 789,
			SelectionProof:  phase0.BLSSignature{4, 5, 6},
			Aggregate:       attestation,
		}

		s.client.On("Sign", mock.Anything, pubKey, mock.Anything).Return(expectedSignature, nil).Once()

		signature, root, err := rm.SignBeaconObject(ctx, aggregateAndProof, domainFor(spectypes.DomainAggregateAndProof), pubKey, slot, spectypes.DomainAggregateAndProof)

		s.NoError(err)
		s.EqualValues(expectedSignature[:], signature)
		s.NotEqual([32]byte{}, root)
		s.client.AssertExpectations(s.T())
	})

	s.Run("SignRandao", func() {
		epoch := spectypes.SSZUint64(42)

		s.client.On("Sign", mock.Anything, pubKey, mock.Anything).Return(expectedSignature, nil).Once()

		signature, root, err := rm.SignBeaconObject(ctx, epoch, domainFor(spectypes.DomainRandao), pubKey, slot, spectypes.DomainRandao)

		s.NoError(err)
		s.EqualValues(expectedSignature[:], signature)
		s.NotEqual([32]byte{}, root)
		s.client.AssertExpectations(s.T())
	})

	s.Run("SignApplicationBuilder", func() {
		validatorReg := &eth2api.ValidatorRegistration{
			FeeRecipient: [20]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20},
			GasLimit:     1000000,
			Timestamp:    time.Unix(1234567890, 0),
			Pubkey:       phase0.BLSPubKey{1, 2, 3, 4, 5},
		}

		s.client.On("Sign", mock.Anything, pubKey, mock.Anything).Return(expectedSignature, nil).Once()

		signature, root, err := rm.SignBeaconObject(ctx, validatorReg, domainFor(spectypes.DomainApplicationBuilder), pubKey, slot, spectypes.DomainApplicationBuilder)

		s.NoError(err)
		s.EqualValues(expectedSignature[:], signature)
		s.NotEqual([32]byte{}, root)
		s.client.AssertExpectations(s.T())
	})

	s.Run("SignContributionAndProof", func() {
		contributionAndProof := &altair.ContributionAndProof{
			AggregatorIndex: 1,
			Contribution: &altair.SyncCommitteeContribution{
				Slot:              1,
				BeaconBlockRoot:   phase0.Root{1, 2, 3},
				SubcommitteeIndex: 2,
				AggregationBits:   bytes.Repeat([]byte{0x00}, 16),
				Signature:         phase0.BLSSignature{4, 5, 6},
			},
			SelectionProof: phase0.BLSSignature{1, 2, 3, 4, 5},
		}

		s.client.On("Sign", mock.Anything, pubKey, mock.Anything).Return(expectedSignature, nil).Once()

		signature, root, err := rm.SignBeaconObject(ctx, contributionAndProof, domainFor(spectypes.DomainContributionAndProof), pubKey, slot, spectypes.DomainContributionAndProof)

		s.NoError(err)
		s.EqualValues(expectedSignature[:], signature)
		s.NotEqual([32]byte{}, root)
		s.client.AssertExpectations(s.T())
	})
}

func (s *RemoteKeyManagerTestSuite) TestSignBeaconObjectTypeCastErrors() {
	ctx := s.T().Context()

	mockSlashingProtector := &MockSlashingProtector{}

	rm := &RemoteKeyManager{
		logger:            s.logger,
		beaconConfig:      testNetCfg,
		genesisRoot:       testNetCfg.GenesisValidatorsRoot,
		signerClient:      s.client,
		getOperatorId:     func() spectypes.OperatorID { return 1 },
		operatorPubKey:    &MockOperatorPublicKey{},
		slashingProtector: mockSlashingProtector,
		signLocks:         map[signKey]*sync.RWMutex{},
	}

	pubKey := phase0.BLSPubKey{1, 2, 3}
	slot := phase0.Slot(123)

	s.Run("AttesterTypeCastError", func() {
		wrongType := &phase0.VoluntaryExit{}

		_, _, err := rm.SignBeaconObject(ctx, wrongType, domainFor(spectypes.DomainAttester), pubKey, slot, spectypes.DomainAttester)

		s.ErrorContains(err, "could not cast obj to AttestationData")
	})

	s.Run("AggregateAndProofTypeCastError", func() {
		wrongType := &phase0.VoluntaryExit{}

		_, _, err := rm.SignBeaconObject(ctx, wrongType, domainFor(spectypes.DomainAggregateAndProof), pubKey, slot, spectypes.DomainAggregateAndProof)

		s.ErrorContains(err, "obj type is unknown")
	})

	s.Run("RandaoTypeCastError", func() {
		wrongType := &phase0.VoluntaryExit{}

		_, _, err := rm.SignBeaconObject(ctx, wrongType, domainFor(spectypes.DomainRandao), pubKey, slot, spectypes.DomainRandao)

		s.ErrorContains(err, "could not cast obj to SSZUint64")
	})

	s.Run("ApplicationBuilderTypeCastError", func() {
		wrongType := &phase0.VoluntaryExit{}

		_, _, err := rm.SignBeaconObject(ctx, wrongType, domainFor(spectypes.DomainApplicationBuilder), pubKey, slot, spectypes.DomainApplicationBuilder)

		s.ErrorContains(err, "could not cast obj to ValidatorRegistration")
	})

	s.Run("SignContributionAndProofTypeCastError", func() {
		wrongType := &phase0.VoluntaryExit{}

		_, _, err := rm.SignBeaconObject(ctx, wrongType, domainFor(spectypes.DomainContributionAndProof), pubKey, slot, spectypes.DomainContributionAndProof)

		s.ErrorContains(err, "could not cast obj to ContributionAndProof")
	})

	s.Run("SignSyncCommitteeSelectionProofTypeCastError", func() {
		wrongType := &phase0.VoluntaryExit{}

		_, _, err := rm.SignBeaconObject(ctx, wrongType, domainFor(spectypes.DomainSyncCommitteeSelectionProof), pubKey, slot, spectypes.DomainSyncCommitteeSelectionProof)

		s.ErrorContains(err, "could not cast obj to SyncAggregatorSelectionData")
	})

	s.Run("SignVoluntaryExitTypeCastError", func() {
		wrongType := spectypes.SSZUint64(1)

		_, _, err := rm.SignBeaconObject(ctx, wrongType, domainFor(spectypes.DomainVoluntaryExit), pubKey, slot, spectypes.DomainVoluntaryExit)

		s.ErrorContains(err, "could not cast obj to VoluntaryExit")
	})

	s.Run("SignSyncCommitteeTypeCastError", func() {
		wrongType := spectypes.SSZUint64(1)

		_, _, err := rm.SignBeaconObject(ctx, wrongType, domainFor(spectypes.DomainSyncCommittee), pubKey, slot, spectypes.DomainSyncCommittee)

		s.ErrorContains(err, "could not cast obj to SSZBytes")
	})

	s.Run("SignSelectionProofTypeCastError", func() {
		wrongType := &phase0.VoluntaryExit{}

		_, _, err := rm.SignBeaconObject(ctx, wrongType, domainFor(spectypes.DomainSelectionProof), pubKey, slot, spectypes.DomainSelectionProof)

		s.ErrorContains(err, "could not cast obj to SSZUint64")
	})

	s.Run("SignProposerTypeCastError", func() {
		wrongType := &phase0.VoluntaryExit{}

		_, _, err := rm.SignBeaconObject(ctx, wrongType, domainFor(spectypes.DomainProposer), pubKey, slot, spectypes.DomainProposer)
		s.ErrorContains(err, "obj type is unknown")
	})
}

func (s *RemoteKeyManagerTestSuite) TestNewRemoteKeyManager() {
	const sampleRSAPublicKey = `
-----BEGIN PUBLIC KEY-----
MIIBIjANBgkqhkiG9w0BAQEFAAOCAQ8AMIIBCgKCAQEArVzXJ1Xm3YIY8QYs2MFL
O/FY8M5BZ5GtCgFVdAkhDY2S3n6Q0X8gY9K+9YiQ6ZrLGfrbhUQ9D8q2JY9KZpQ1
X3sMfJ3TYIjdbq6KUZ0C8fLIft8E0qPMIYlGjjbYKjLC3MBq3Md0K9V7jW7NAjIe
A5CjGHlTlI5n8YUZBQhp2zKDHOFThq4Mh8BiWC5LdiJF1F4fW2JzruBHZMGxK4EX
E3y7OUL8IkYI3RFm7L4yx1M2FAhkQdqBP5LjCObTbk27R8nW5g4pvlrf9GPpDaV9
UH3pIsH5oiLqSi6q5Y4yAgL1MVzF3eeZ5kPVwLzopY6B4KjP2Lvb9Kbw5tz4gjx2
QwIDAQAB
-----END PUBLIC KEY-----
`

	pubKey := base64.StdEncoding.EncodeToString([]byte(sampleRSAPublicKey))
	s.client.On("OperatorIdentity", mock.Anything).Return(pubKey, nil)

	logger, _ := zap.NewDevelopment()

	getOperatorId := func() spectypes.OperatorID {
		return 42
	}

	_, err := NewRemoteKeyManager(
		s.T().Context(),
		logger,
		testNetCfg,
		s.client,
		s.db,
		getOperatorId,
	)

	s.NoError(err)

	s.client.AssertExpectations(s.T())
}

func (s *RemoteKeyManagerTestSuite) TestNewRemoteKeyManager_OperatorIdentity_WrongFormat() {
	invalidPubKey := "invalid-public-key-format"
	s.client.On("OperatorIdentity", mock.Anything).Return(invalidPubKey, nil)

	logger, _ := zap.NewDevelopment()

	getOperatorId := func() spectypes.OperatorID {
		return 42
	}

	_, err := NewRemoteKeyManager(
		s.T().Context(),
		logger,
		testNetCfg,
		s.client,
		s.db,
		getOperatorId,
	)

	s.ErrorContains(err, "extract operator public key")

	s.client.AssertExpectations(s.T())
}

func (s *RemoteKeyManagerTestSuite) TestNewRemoteKeyManager_OperatorIdentity_Error() {
	s.client.On("OperatorIdentity", mock.Anything).Return("", errors.New("err"))

	logger, _ := zap.NewDevelopment()

	getOperatorId := func() spectypes.OperatorID {
		return 42
	}

	_, err := NewRemoteKeyManager(
		s.T().Context(),
		logger,
		testNetCfg,
		s.client,
		s.db,
		getOperatorId,
	)

	s.ErrorContains(err, "get operator identity")

	s.client.AssertExpectations(s.T())
}

func TestRemoteKeyManagerTestSuite(t *testing.T) {
	suite.Run(t, new(RemoteKeyManagerTestSuite))
}
