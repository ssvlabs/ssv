package validation

import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	mathrand "math/rand"
	"slices"
	"testing"
	"time"

	eth2apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/herumi/bls-eth-go-binary/bls"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	pspb "github.com/libp2p/go-libp2p-pubsub/pb"
	"github.com/libp2p/go-libp2p/core/peer"
	libp2ptest "github.com/libp2p/go-libp2p/core/test"
	"github.com/stretchr/testify/require"
	eth2types "github.com/wealdtech/go-eth2-types/v2"
	"go.uber.org/mock/gomock"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest"
	"go.uber.org/zap/zaptest/observer"

	specqbft "github.com/ssvlabs/ssv-spec/qbft"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	spectestingutils "github.com/ssvlabs/ssv-spec/types/testingutils"

	"github.com/ssvlabs/ssv/beacon/goclient"
	"github.com/ssvlabs/ssv/message/signatureverifier"
	"github.com/ssvlabs/ssv/network/commons"
	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/operator/duties/dutystore"
	"github.com/ssvlabs/ssv/operator/storage"
	"github.com/ssvlabs/ssv/protocol/v2/message"
	"github.com/ssvlabs/ssv/protocol/v2/qbft"
	"github.com/ssvlabs/ssv/protocol/v2/qbft/roundtimer"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/ssvtestingutils"
	registrystorage "github.com/ssvlabs/ssv/registry/storage"
	"github.com/ssvlabs/ssv/registry/storage/mocks"
	"github.com/ssvlabs/ssv/ssvsigner/keys/rsaencryption"
	kv "github.com/ssvlabs/ssv/storage/badger"
	"github.com/ssvlabs/ssv/storage/basedb"
)

func PartialMsgTypeToString(mt spectypes.PartialSigMsgType) string {
	switch mt {
	case spectypes.PostConsensusPartialSig:
		return "PostConsensusPartialSig"
	case spectypes.RandaoPartialSig:
		return "RandaoPartialSig"
	case ssvtypes.SelectionProofPartialSig:
		return "SelectionProofPartialSig"
	case ssvtypes.ContributionProofs:
		return "ContributionProofs"
	case ssvtypes.ValidatorRegistrationPartialSig:
		return "ValidatorRegistrationPartialSig"
	case spectypes.VoluntaryExitPartialSig:
		return "VoluntaryExitPartialSig"
	case spectypes.AggregatorCommitteePartialSig:
		return "AggregatorCommitteePartialSig"
	case spectypes.PTCAttesterPartialSig:
		return "PTCAttesterPartialSig"
	case spectypes.ProposerPreferencesPartialSig:
		return "ProposerPreferencesPartialSig"
	case spectypes.RequestAuthPartialSig:
		return "RequestAuthPartialSig"
	default:
		return fmt.Sprintf("unknown(%d)", mt)
	}
}

func Test_ValidateSSVMessage(t *testing.T) {
	ctrl := gomock.NewController(t)

	logger := zaptest.NewLogger(t)
	db, err := kv.NewInMemory(logger, basedb.Options{})
	require.NoError(t, err)

	ns, err := storage.NewNodeStorage(networkconfig.TestNetwork.Beacon, logger, db)
	require.NoError(t, err)

	// Pin the base config explicitly pre-fork rather than relying on TestNetwork's default:
	// the fixtures below hand-craft Alan topics/domains, and the post-fork side is covered by
	// dedicated postBooleCfg subtests — so the suite stays deterministic under the
	// SSV_TEST_BOOLE_FORK=post CI matrix, which flips the global TestNetwork.
	preBooleSSV := *networkconfig.TestNetwork.SSV
	preBooleSSV.Forks = networkconfig.SSVForks{Boole: phase0.Epoch(math.MaxUint64)}
	netCfg := &networkconfig.Network{Beacon: networkconfig.TestNetwork.Beacon, SSV: &preBooleSSV}

	ks := spectestingutils.Testing4SharesSet()
	shares := generateShares(t, ks, ns, netCfg)

	dutyStore := dutystore.New()
	validatorStore := mocks.NewMockValidatorStore(ctrl)
	operators := mocks.NewMockOperators(ctrl)

	committee := slices.Collect(maps.Keys(ks.Shares))
	slices.Sort(committee)

	committeeID := shares.active.CommitteeID()

	validatorStore.EXPECT().Committee(gomock.Any()).DoAndReturn(func(id spectypes.CommitteeID) (*registrystorage.Committee, bool) {
		if id == committeeID {
			share1 := cloneSSVShare(t, shares.active)
			share2 := cloneSSVShare(t, share1)
			share2.ValidatorIndex = share1.ValidatorIndex + 1
			share3 := cloneSSVShare(t, share2)
			share3.ValidatorIndex = share2.ValidatorIndex + 1

			return &registrystorage.Committee{
				ID:        id,
				Operators: committee,
				Shares: []*ssvtypes.SSVShare{
					share1,
					share2,
					share3,
				},
				Indices: []phase0.ValidatorIndex{
					share1.ValidatorIndex,
					share2.ValidatorIndex,
					share3.ValidatorIndex,
				},
			}, true
		}

		return nil, false
	}).AnyTimes()

	validatorStore.EXPECT().Validator(gomock.Any()).DoAndReturn(func(pubKey []byte) (*ssvtypes.SSVShare, bool) {
		for _, share := range []*ssvtypes.SSVShare{
			shares.active,
			shares.liquidated,
			shares.inactive,
			shares.nonUpdatedMetadata,
			shares.nonUpdatedMetadataFutureEpoch,
			shares.noMetadata,
		} {
			if bytes.Equal(share.ValidatorPubKey[:], pubKey) {
				return share, true
			}
		}
		return nil, false
	}).AnyTimes()

	for _, id := range []spectypes.OperatorID{1, 2, 3, 4, 5} {
		operators.EXPECT().
			OperatorsExist(gomock.Any(), []spectypes.OperatorID{id}).
			Return(true, nil).
			AnyTimes()
	}

	signatureVerifier := signatureverifier.NewMockSignatureVerifier(ctrl)
	signatureVerifier.EXPECT().VerifySignature(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	wrongSignatureVerifier := signatureverifier.NewMockSignatureVerifier(ctrl)
	wrongSignatureVerifier.EXPECT().VerifySignature(gomock.Any(), gomock.Any(), gomock.Any()).Return(fmt.Errorf("test")).AnyTimes()

	// realSignatureVerifier verifies RSA signatures against the operators' public keys in ns.
	realSignatureVerifier := signatureverifier.NewSignatureVerifier(ns)
	for id, sk := range ks.OperatorKeys {
		pubKey, err := rsaencryption.PublicKeyToBase64PEM(&sk.PublicKey)
		require.NoError(t, err)
		_, err = ns.SaveOperatorData(nil, &registrystorage.OperatorData{ID: id, PublicKey: pubKey})
		require.NoError(t, err)
	}

	committeeRole := spectypes.RoleCommittee
	nonCommitteeRole := ssvtypes.RoleAggregator

	encodedCommitteeID := append(bytes.Repeat([]byte{0}, 16), committeeID[:]...)
	committeeIdentifier := ssvtestingutils.NewMsgID(netCfg.DomainType, encodedCommitteeID, committeeRole)
	nonCommitteeIdentifier := ssvtestingutils.NewMsgID(netCfg.DomainType, ks.ValidatorPK.Serialize(), nonCommitteeRole)

	peerID, err := libp2ptest.RandPeerID()
	require.NoError(t, err)

	t.Run("committee message ID padding", func(t *testing.T) {
		for _, paddingByte := range []int{0, 15} {
			t.Run(fmt.Sprintf("byte %d", paddingByte), func(t *testing.T) {
				validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)
				slot := netCfg.FirstSlotAtEpoch(1)
				paddedID := committeeIdentifier
				paddedID[8+paddingByte] = 1
				msg := generateSignedMessage(ks, paddedID, slot)

				encoded, err := msg.Encode()
				require.NoError(t, err)
				topic := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
				result := validator.Validate(t.Context(), peerID, &pubsub.Message{Message: &pspb.Message{Data: encoded, Topic: &topic}})
				// Ignored, not rejected, while older nodes still relay padded messages.
				require.Equal(t, pubsub.ValidationIgnore, result)
				require.Zero(t, validator.states.Len())
				require.Zero(t, validator.validationLockCache.Len())

				_, err = validator.handleSignedSSVMessage(t.Context(), msg, topic, peerID, netCfg.SlotStartTime(slot))
				require.ErrorIs(t, err, ErrMsgIDPadding)
			})
		}

		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)
		slot := netCfg.FirstSlotAtEpoch(1)
		msg := generateSignedMessage(ks, committeeIdentifier, slot)
		committeeInfo, err := validator.getCommitteeAndValidatorIndices(committeeIdentifier)
		require.NoError(t, err)
		_, err = validator.handleSignedSSVMessage(t.Context(), msg, expectedCommitteeTopic(netCfg, committeeInfo, slot), peerID, netCfg.SlotStartTime(slot))
		require.NoError(t, err)
	})

	t.Run("padding variants do not grow caches", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)
		slot := netCfg.FirstSlotAtEpoch(1)
		for i := byte(1); i <= 100; i++ {
			msg := generateSignedMessage(ks, committeeIdentifier, slot)
			msg.SSVMessage.MsgID[8] = i
			_, err := validator.handleSignedSSVMessage(t.Context(), msg, "", peerID, netCfg.SlotStartTime(slot))
			require.ErrorIs(t, err, ErrMsgIDPadding)
		}
		require.Zero(t, validator.states.Len())
		require.Zero(t, validator.validationLockCache.Len())
	})

	t.Run("padded prepare is ignored and leaves prepare dedup unchanged", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)
		slot := netCfg.FirstSlotAtEpoch(1)
		topic := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		prepare := func(id spectypes.MessageID) *spectypes.SignedSSVMessage {
			msg := generateSignedMessage(ks, id, slot, func(message *specqbft.Message) { message.MsgType = specqbft.PrepareMsgType })
			msg.FullData = nil
			return msg
		}

		first := prepare(committeeIdentifier)
		_, err := validator.handleSignedSSVMessage(t.Context(), first, topic, peerID, netCfg.SlotStartTime(slot))
		require.NoError(t, err)
		paddedID := committeeIdentifier
		paddedID[8] = 1
		_, err = validator.handleSignedSSVMessage(t.Context(), prepare(paddedID), topic, peerID, netCfg.SlotStartTime(slot))
		require.ErrorIs(t, err, ErrMsgIDPadding)
		_, err = validator.handleSignedSSVMessage(t.Context(), prepare(committeeIdentifier), topic, peerID, netCfg.SlotStartTime(slot))
		require.ErrorIs(t, err, ErrDuplicatedMessage)
	})

	// The switch to the gossip message id v2, end to end in the validator: a peer delivers a prepare before
	// this node's switch, and the same bytes again after it. Within the fork epoch the second copy is
	// ignored. From the next epoch it is rejected, like any same-peer duplicate.
	t.Run("same-peer duplicate after the msg id switch is ignored for the fork epoch", func(t *testing.T) {
		forkEpoch := phase0.Epoch(1)
		forkSSV := *netCfg.SSV
		forkSSV.Forks.Glamsterdam = &networkconfig.GlamsterdamFork{Epoch: forkEpoch}
		forkCfg := &networkconfig.Network{Beacon: netCfg.Beacon, SSV: &forkSSV}
		validator := New(forkCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := forkCfg.FirstSlotAtEpoch(forkEpoch)
		forkStart := forkCfg.SlotStartTime(slot)
		topic := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		prepare := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) { message.MsgType = specqbft.PrepareMsgType })
		prepare.FullData = nil

		// Received a moment before the switch, by this node's clock.
		_, err := validator.handleSignedSSVMessage(t.Context(), prepare, topic, peerID, forkStart.Add(-time.Millisecond))
		require.NoError(t, err)

		for _, at := range []time.Time{forkStart.Add(time.Second), forkStart.Add(forkCfg.SlotDuration)} {
			_, err = validator.handleSignedSSVMessage(t.Context(), prepare, topic, peerID, at)
			require.ErrorIs(t, err, ErrDuplicatedMessage)
			var valErr Error
			require.ErrorAs(t, err, &valErr)
			require.True(t, valErr.Reject(), "the same peer's duplicate is a reject")
			require.Equal(t, pubsub.ValidationIgnore, validator.handleValidationError(t.Context(), peerID, topic, nil, err, at))
			// The same error once the fork epoch is over.
			nextEpoch := forkStart.Add(forkCfg.EpochDuration())
			require.Equal(t, pubsub.ValidationReject, validator.handleValidationError(t.Context(), peerID, topic, nil, err, nextEpoch))
		}
	})

	t.Run("state allocated only after signature verification", func(t *testing.T) {
		calls := 0
		verifier := signatureverifier.NewMockSignatureVerifier(ctrl)
		verifier.EXPECT().VerifySignature(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(spectypes.OperatorID, *spectypes.SSVMessage, []byte) error {
			calls++
			if calls == 1 {
				return errors.New("garbage signature")
			}
			return nil
		}).Times(2)
		validator := New(netCfg, validatorStore, operators, dutyStore, verifier).(*messageValidator)
		slot := netCfg.FirstSlotAtEpoch(1)
		topic := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		msg := generateSignedMessage(ks, committeeIdentifier, slot)

		_, err := validator.handleSignedSSVMessage(t.Context(), msg, topic, peerID, netCfg.SlotStartTime(slot))
		require.ErrorIs(t, err, ErrSignatureVerification)
		require.Zero(t, validator.states.Len())
		_, err = validator.handleSignedSSVMessage(t.Context(), msg, topic, peerID, netCfg.SlotStartTime(slot))
		require.NoError(t, err)
		require.Equal(t, 1, validator.states.Len())
	})

	// Post-fork (Boole) receive-side acceptance: a copy of TestNetwork with the Boole fork
	// active from genesis. Exercises validateTopicAtSlot/validateDomainAtSlot on the Boole path.
	postBooleSSV := *netCfg.SSV
	postBooleSSV.Forks = networkconfig.SSVForks{Boole: 0}
	postBooleCfg := &networkconfig.Network{Beacon: netCfg.Beacon, SSV: &postBooleSSV}

	t.Run("aggregator committee partial signature message ID padding", func(t *testing.T) {
		slot := phase0.Slot(spectestingutils.TestingDutySlot)
		build := func(msgID spectypes.MessageID) *spectypes.SignedSSVMessage {
			messages := ssvtestingutils.PostConsensusAggregatorMsg(ks.Shares[1], 1, spec.DataVersionPhase0)
			messages.Type = spectypes.AggregatorCommitteePartialSig
			encodedMessages, err := messages.Encode()
			require.NoError(t, err)
			return spectestingutils.SignedSSVMessageWithSigner(1, ks.OperatorKeys[1], &spectypes.SSVMessage{
				MsgType: spectypes.SSVPartialSignatureMsgType,
				MsgID:   msgID,
				Data:    encodedMessages,
			})
		}
		msgID := ssvtestingutils.NewMsgID(postBooleCfg.DomainTypeAtSlot(slot), encodedCommitteeID, spectypes.RoleAggregatorCommittee)

		validator := New(postBooleCfg, validatorStore, operators, dutystore.New(), signatureVerifier).(*messageValidator)
		committeeInfo, err := validator.getCommitteeAndValidatorIndices(msgID)
		require.NoError(t, err)
		topic := expectedCommitteeTopic(postBooleCfg, committeeInfo, slot)
		receivedAt := postBooleCfg.SlotStartTime(slot)

		for _, paddingByte := range []int{0, 15} {
			paddedID := msgID
			paddedID[8+paddingByte] = 1
			_, err := validator.handleSignedSSVMessage(t.Context(), build(paddedID), topic, peerID, receivedAt)
			require.ErrorIs(t, err, ErrMsgIDPadding)

			encoded, err := build(paddedID).Encode()
			require.NoError(t, err)
			result := validator.Validate(t.Context(), peerID, &pubsub.Message{Message: &pspb.Message{Data: encoded, Topic: &topic}})
			require.Equal(t, pubsub.ValidationIgnore, result)
		}
		require.Zero(t, validator.states.Len())
		require.Zero(t, validator.validationLockCache.Len())

		_, err = validator.handleSignedSSVMessage(t.Context(), build(msgID), topic, peerID, receivedAt)
		require.NoError(t, err)
	})

	t.Run("message on the wrong topic creates no validation lock", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)
		slot := netCfg.FirstSlotAtEpoch(1)
		receivedAt := netCfg.SlotStartTime(slot)
		committeeInfo, err := validator.getCommitteeAndValidatorIndices(committeeIdentifier)
		require.NoError(t, err)

		_, err = validator.handleSignedSSVMessage(t.Context(), generateSignedMessage(ks, committeeIdentifier, slot), "wrong topic", peerID, receivedAt)
		require.ErrorIs(t, err, ErrIncorrectTopic)

		messages := ssvtestingutils.PostConsensusAttestationMsg(ks.Shares[1], 1, spec.DataVersionPhase0)
		messages.Slot = slot
		encodedMessages, err := messages.Encode()
		require.NoError(t, err)
		partialSig := spectestingutils.SignedSSVMessageWithSigner(1, ks.OperatorKeys[1], &spectypes.SSVMessage{
			MsgType: spectypes.SSVPartialSignatureMsgType,
			MsgID:   committeeIdentifier,
			Data:    encodedMessages,
		})
		_, err = validator.handleSignedSSVMessage(t.Context(), partialSig, "wrong topic", peerID, receivedAt)
		require.ErrorIs(t, err, ErrIncorrectTopic)

		require.Zero(t, validator.validationLockCache.Len())

		// The same message on its own topic takes the lock.
		topic := expectedCommitteeTopic(netCfg, committeeInfo, slot)
		_, err = validator.handleSignedSSVMessage(t.Context(), generateSignedMessage(ks, committeeIdentifier, slot), topic, peerID, receivedAt)
		require.NoError(t, err)
		require.Equal(t, 1, validator.validationLockCache.Len())
	})

	t.Run("message failing a domain, role or semantic check creates no validation lock", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)
		slot := netCfg.FirstSlotAtEpoch(1) // pre-fork
		receivedAt := netCfg.SlotStartTime(slot)
		topic := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		partialSig := func(msgID spectypes.MessageID, sigType spectypes.PartialSigMsgType) *spectypes.SignedSSVMessage {
			messages := ssvtestingutils.PostConsensusAttestationMsg(ks.Shares[1], 1, spec.DataVersionPhase0)
			messages.Slot = slot
			messages.Type = sigType
			encodedMessages, err := messages.Encode()
			require.NoError(t, err)
			return spectestingutils.SignedSSVMessageWithSigner(1, ks.OperatorKeys[1], &spectypes.SSVMessage{
				MsgType: spectypes.SSVPartialSignatureMsgType,
				MsgID:   msgID,
				Data:    encodedMessages,
			})
		}
		booleDomainID := ssvtestingutils.NewMsgID(netCfg.NextDomainType, encodedCommitteeID, committeeRole)
		aggregatorCommitteeID := ssvtestingutils.NewMsgID(netCfg.DomainType, encodedCommitteeID, spectypes.RoleAggregatorCommittee)

		for name, tc := range map[string]struct {
			msg  *spectypes.SignedSSVMessage
			want error
		}{
			"consensus, wrong domain for the slot":  {generateSignedMessage(ks, booleDomainID, slot), ErrWrongDomain},
			"partial, wrong domain for the slot":    {partialSig(booleDomainID, spectypes.PostConsensusPartialSig), ErrWrongDomain},
			"consensus, role not valid at the slot": {generateSignedMessage(ks, aggregatorCommitteeID, slot), ErrInvalidRole},
			"partial, role not valid at the slot":   {partialSig(aggregatorCommitteeID, spectypes.PostConsensusPartialSig), ErrInvalidRole},
			"consensus, zero round": {generateSignedMessage(ks, committeeIdentifier, slot, func(m *specqbft.Message) {
				m.Round = specqbft.NoRound
			}), ErrZeroRound},
			"partial, type does not match the role": {partialSig(committeeIdentifier, spectypes.RandaoPartialSig), ErrPartialSignatureTypeRoleMismatch},
		} {
			_, err := validator.handleSignedSSVMessage(t.Context(), tc.msg, topic, peerID, receivedAt)
			require.ErrorIs(t, err, tc.want, name)
			require.Zero(t, validator.validationLockCache.Len(), name)
		}
	})

	t.Run("validation holds the lock of its message ID", func(t *testing.T) {
		slot := netCfg.FirstSlotAtEpoch(1)
		receivedAt := netCfg.SlotStartTime(slot)
		topic := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])

		messages := ssvtestingutils.PostConsensusAttestationMsg(ks.Shares[1], 1, spec.DataVersionPhase0)
		messages.Slot = slot
		encodedMessages, err := messages.Encode()
		require.NoError(t, err)
		partialSig := spectestingutils.SignedSSVMessageWithSigner(1, ks.OperatorKeys[1], &spectypes.SSVMessage{
			MsgType: spectypes.SSVPartialSignatureMsgType,
			MsgID:   committeeIdentifier,
			Data:    encodedMessages,
		})

		for name, msg := range map[string]*spectypes.SignedSSVMessage{
			"consensus": generateSignedMessage(ks, committeeIdentifier, slot),
			"partial":   partialSig,
		} {
			t.Run(name, func(t *testing.T) {
				var validator *messageValidator
				// Signature verification runs with the lock held.
				verifier := signatureverifier.NewMockSignatureVerifier(ctrl)
				verifier.EXPECT().VerifySignature(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(spectypes.OperatorID, *spectypes.SSVMessage, []byte) error {
					if mu := validator.getValidationLock(committeeIdentifier); mu.TryLock() {
						mu.Unlock()
						return errors.New("validation lock is not held during signature verification")
					}
					return nil
				}).MinTimes(1)
				validator = New(netCfg, validatorStore, operators, dutyStore, verifier).(*messageValidator)
				validationMu := validator.getValidationLock(committeeIdentifier)
				validationMu.Lock()
				done := make(chan error, 1)
				go func() {
					_, err := validator.handleSignedSSVMessage(t.Context(), msg, topic, peerID, receivedAt)
					done <- err
				}()
				select {
				case err := <-done:
					validationMu.Unlock()
					t.Fatalf("validation finished while the lock was held: %v", err)
				case <-time.After(150 * time.Millisecond):
				}
				validationMu.Unlock()
				select {
				case err := <-done:
					require.NoError(t, err)
				case <-time.After(2 * time.Second):
					t.Fatal("validation did not finish after the lock was released")
				}
			})

			t.Run(name+", canceled ctx does not wait for the lock", func(t *testing.T) {
				validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)
				committeeInfo, err := validator.getCommitteeAndValidatorIndices(committeeIdentifier)
				require.NoError(t, err)
				validationMu := validator.getValidationLock(committeeIdentifier)
				validationMu.Lock()
				defer validationMu.Unlock()
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				done := make(chan error, 1)
				go func() {
					var err error
					if msg.SSVMessage.MsgType == spectypes.SSVConsensusMsgType {
						_, err = validator.validateConsensusMessage(ctx, msg, committeeInfo, topic, peerID, receivedAt)
					} else {
						_, err = validator.validatePartialSignatureMessage(ctx, msg, committeeInfo, topic, peerID, receivedAt)
					}
					done <- err
				}()
				select {
				case err := <-done:
					require.ErrorIs(t, err, context.Canceled)
				case <-time.After(2 * time.Second):
					t.Fatal("validation waited on the lock with a canceled ctx")
				}
			})
		}
	})

	// A cached state belongs to one committee. When the committee behind the message ID changes, the old
	// state is replaced, but only by a message whose signature verifies. (Seeded under a committee key
	// for brevity; in production only validator-role keys can see their committee change.)
	t.Run("committee change replaces the cached state only after signature verification", func(t *testing.T) {
		calls := 0
		verifier := signatureverifier.NewMockSignatureVerifier(ctrl)
		verifier.EXPECT().VerifySignature(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(func(spectypes.OperatorID, *spectypes.SSVMessage, []byte) error {
			calls++
			if calls == 1 {
				return errors.New("garbage signature")
			}
			return nil
		}).Times(2)
		validator := New(netCfg, validatorStore, operators, dutyStore, verifier).(*messageValidator)
		slot := netCfg.FirstSlotAtEpoch(1)
		receivedAt := netCfg.SlotStartTime(slot)
		topic := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		msg := generateSignedMessage(ks, committeeIdentifier, slot)

		stale := validator.validatorState(committeeIdentifier, CommitteeInfo{
			committeeID: spectypes.CommitteeID{0xff},
			committee:   []spectypes.OperatorID{5, 6, 7, 8},
		})

		_, err := validator.handleSignedSSVMessage(t.Context(), msg, topic, peerID, receivedAt)
		require.ErrorIs(t, err, ErrSignatureVerification)
		require.Same(t, stale, validator.states.Get(committeeIdentifier).Value(), "a failed signature keeps the old state")

		_, err = validator.handleSignedSSVMessage(t.Context(), msg, topic, peerID, receivedAt)
		require.NoError(t, err)
		fresh := validator.states.Get(committeeIdentifier).Value()
		require.NotSame(t, stale, fresh, "a verified message replaces the old state")
		require.Equal(t, committeeID, fresh.committeeID)
		require.Nil(t, stale.operators[0], "the verified message is recorded in the new state, not the old one")
		require.NotNil(t, fresh.operators[0])
	})

	t.Run("committee consensus accepted on boole topic post-fork", func(t *testing.T) {
		validator := New(postBooleCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := postBooleCfg.FirstSlotAtEpoch(1)
		booleIdentifier := ssvtestingutils.NewMsgID(postBooleCfg.DomainTypeAtSlot(slot), encodedCommitteeID, committeeRole)
		signedSSVMessage := buildBooleProposal(postBooleCfg, ks, committee, booleIdentifier, slot)

		committeeInfo, err := validator.getCommitteeAndValidatorIndices(signedSSVMessage.SSVMessage.GetID())
		require.NoError(t, err)
		booleTopic := expectedCommitteeTopic(postBooleCfg, committeeInfo, slot)

		receivedAt := postBooleCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, booleTopic, peerID, receivedAt)
		require.NoError(t, err)
	})

	t.Run("committee consensus rejected on alan topic post-fork", func(t *testing.T) {
		validator := New(postBooleCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := postBooleCfg.FirstSlotAtEpoch(1)
		booleIdentifier := ssvtestingutils.NewMsgID(postBooleCfg.DomainTypeAtSlot(slot), encodedCommitteeID, committeeRole)
		signedSSVMessage := generateSignedMessage(ks, booleIdentifier, slot)

		// Alan topic on a post-fork slot must be rejected.
		alanTopic := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		receivedAt := postBooleCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, alanTopic, peerID, receivedAt)
		require.ErrorIs(t, err, ErrIncorrectTopic)
	})

	t.Run("committee consensus rejected on wrong-subnet boole topic post-fork", func(t *testing.T) {
		validator := New(postBooleCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := postBooleCfg.FirstSlotAtEpoch(1)
		booleIdentifier := ssvtestingutils.NewMsgID(postBooleCfg.DomainTypeAtSlot(slot), encodedCommitteeID, committeeRole)
		signedSSVMessage := buildBooleProposal(postBooleCfg, ks, committee, booleIdentifier, slot)

		committeeInfo, err := validator.getCommitteeAndValidatorIndices(signedSSVMessage.SSVMessage.GetID())
		require.NoError(t, err)

		// Same fork's topic scheme (Boole), but the wrong subnet number: must still be rejected.
		wrongSubnet := (committeeInfo.subnet + 1) % commons.SubnetsCount
		wrongSubnetTopic := commons.BooleTopic(postBooleCfg.SSV.Name, wrongSubnet)

		receivedAt := postBooleCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, wrongSubnetTopic, peerID, receivedAt)
		require.ErrorIs(t, err, ErrIncorrectTopic)
	})

	t.Run("committee consensus rejected on boole topic pre-fork", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1) // pre-fork (default TestNetwork Boole=MaxUint64)
		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)

		committeeInfo, err := validator.getCommitteeAndValidatorIndices(signedSSVMessage.SSVMessage.GetID())
		require.NoError(t, err)

		// A Boole-fork topic on a pre-fork slot must be rejected, even though it's a
		// well-formed topic for this same committee (just for the wrong fork).
		booleTopic := commons.BooleTopic(netCfg.SSV.Name, committeeInfo.subnet)
		receivedAt := netCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, booleTopic, peerID, receivedAt)
		require.ErrorIs(t, err, ErrIncorrectTopic)
	})

	t.Run("committee consensus rejected with alan domain post-fork", func(t *testing.T) {
		validator := New(postBooleCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := postBooleCfg.FirstSlotAtEpoch(1)
		// Alan (current) domain on a post-fork slot: passes the pre-decode allowlist but must be
		// rejected by the slot-exact domain check.
		alanDomainIdentifier := ssvtestingutils.NewMsgID(postBooleCfg.DomainType, encodedCommitteeID, committeeRole)
		signedSSVMessage := generateSignedMessage(ks, alanDomainIdentifier, slot)

		committeeInfo, err := validator.getCommitteeAndValidatorIndices(signedSSVMessage.SSVMessage.GetID())
		require.NoError(t, err)
		booleTopic := commons.BooleTopic(postBooleCfg.SSV.Name, commons.BooleCommitteeSubnet(committeeInfo.committee))

		receivedAt := postBooleCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, booleTopic, peerID, receivedAt)
		require.ErrorIs(t, err, ErrWrongDomain)
	})

	t.Run("committee consensus rejected with boole domain pre-fork", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1) // pre-fork (default TestNetwork Boole=MaxUint64)
		// Boole (next) domain on a pre-fork slot: passes the pre-decode allowlist but must be
		// rejected by the slot-exact domain check.
		booleDomainIdentifier := ssvtestingutils.NewMsgID(netCfg.NextDomainType, encodedCommitteeID, committeeRole)
		signedSSVMessage := generateSignedMessage(ks, booleDomainIdentifier, slot)

		alanTopic := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		receivedAt := netCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, alanTopic, peerID, receivedAt)
		require.ErrorIs(t, err, ErrWrongDomain)
	})

	// Message validation happy flow, messages are not ignored or rejected and there are no errors
	t.Run("happy flow", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(t.Context(), signedSSVMessage, topicID, peerID, receivedAt)
		require.NoError(t, err)
	})

	t.Run("ctx deadline exceeded bails before signature verify", func(t *testing.T) {
		noCallSignatureVerifier := signatureverifier.NewMockSignatureVerifier(ctrl)
		noCallSignatureVerifier.EXPECT().VerifySignature(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

		validator := New(netCfg, validatorStore, operators, dutyStore, noCallSignatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)

		committeeInfo, err := validator.getCommitteeAndValidatorIndices(signedSSVMessage.SSVMessage.GetID())
		require.NoError(t, err)

		receivedAt := netCfg.SlotStartTime(slot)

		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()

		topic := expectedCommitteeTopic(netCfg, committeeInfo, slot)
		_, err = validator.validateConsensusMessage(ctx, signedSSVMessage, committeeInfo, topic, peerID, receivedAt)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("partial ctx deadline exceeded bails before signature verify", func(t *testing.T) {
		noCallSignatureVerifier := signatureverifier.NewMockSignatureVerifier(ctrl)
		noCallSignatureVerifier.EXPECT().VerifySignature(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

		validator := New(netCfg, validatorStore, operators, dutyStore, noCallSignatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		ssvMessage := spectestingutils.SSVMsgAggregator(nil, ssvtestingutils.PostConsensusAggregatorMsg(ks.Shares[1], 1, spec.DataVersionPhase0))
		ssvMessage.MsgID = committeeIdentifier
		signedSSVMessage := spectestingutils.SignPartialSigSSVMessage(ks, ssvMessage)

		committeeInfo, err := validator.getCommitteeAndValidatorIndices(signedSSVMessage.SSVMessage.GetID())
		require.NoError(t, err)

		receivedAt := netCfg.SlotStartTime(slot)

		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()

		topic := expectedCommitteeTopic(netCfg, committeeInfo, slot)
		_, err = validator.validatePartialSignatureMessage(ctx, signedSSVMessage, committeeInfo, topic, peerID, receivedAt)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("ctx cancellation bails before waiting on validation lock", func(t *testing.T) {
		localCtrl := gomock.NewController(t)

		share1 := cloneSSVShare(t, shares.active)
		share2 := cloneSSVShare(t, share1)
		share2.ValidatorIndex = share1.ValidatorIndex + 1
		share3 := cloneSSVShare(t, share2)
		share3.ValidatorIndex = share2.ValidatorIndex + 1

		localValidatorStore := mocks.NewMockValidatorStore(localCtrl)
		localValidatorStore.EXPECT().Committee(committeeID).Return(&registrystorage.Committee{
			ID:        committeeID,
			Operators: committee,
			Shares: []*ssvtypes.SSVShare{
				share1,
				share2,
				share3,
			},
			Indices: []phase0.ValidatorIndex{
				share1.ValidatorIndex,
				share2.ValidatorIndex,
				share3.ValidatorIndex,
			},
		}, true)

		localOperators := mocks.NewMockOperators(localCtrl)
		ctx, cancel := context.WithCancel(t.Context())
		localOperators.EXPECT().
			OperatorsExist(gomock.Any(), []spectypes.OperatorID{1}).
			DoAndReturn(func(_ basedb.Reader, _ []spectypes.OperatorID) (bool, error) {
				cancel()
				return true, nil
			})

		noCallSignatureVerifier := signatureverifier.NewMockSignatureVerifier(localCtrl)
		noCallSignatureVerifier.EXPECT().VerifySignature(gomock.Any(), gomock.Any(), gomock.Any()).Times(0)

		validator := New(netCfg, localValidatorStore, localOperators, dutyStore, noCallSignatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)
		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])

		validationMu := validator.getValidationLock(signedSSVMessage.SSVMessage.GetID())
		validationMu.Lock()
		defer validationMu.Unlock()

		errCh := make(chan error, 1)
		go func() {
			_, err := validator.handleSignedSSVMessage(ctx, signedSSVMessage, topicID, peerID, receivedAt)
			errCh <- err
		}()

		select {
		case err := <-errCh:
			require.ErrorIs(t, err, context.Canceled)
		case <-time.After(250 * time.Millisecond):
			t.Fatal("timed out waiting for validation to return before acquiring the lock")
		}
	})

	// Make sure messages are incremented and throw an ignore message if more than 1 for a commit
	t.Run("message counts", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		height := specqbft.Height(slot)

		committeeInfo := CommitteeInfo{
			committeeID: committeeID,
			committee:   committee,
		}
		state := validator.validatorState(committeeIdentifier, committeeInfo)
		for i := range committee {
			signerState := state.OperatorState(i)
			require.NotNil(t, signerState)
		}

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)

		receivedAt := netCfg.SlotStartTime(slot)

		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.NoError(t, err)

		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrDuplicatedMessage.Error())

		operatorState := state.OperatorState(0)
		require.NotNil(t, operatorState)

		storedState := operatorState.GetSignerStateForSlot(slot)
		require.NotNil(t, storedState)
		require.EqualValues(t, height, storedState.Slot)
		require.EqualValues(t, 1, storedState.Round)
		require.EqualValues(t, SeenMsgTypes{v: 0b10}, storedState.Peers[peerID].SeenMsgTypes)
		require.EqualValues(t, SeenMsgTypes{v: 0b10}, storedState.World.SeenMsgTypes)
		for i := 1; i < len(committee); i++ {
			require.NotNil(t, state.OperatorState(i))
		}

		signedSSVMessage = generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.Round = 2
			message.MsgType = specqbft.PrepareMsgType
		})
		signedSSVMessage.FullData = nil

		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.NoError(t, err)

		storedState = operatorState.GetSignerStateForSlot(slot)
		require.NotNil(t, storedState)
		require.EqualValues(t, height, storedState.Slot)
		require.EqualValues(t, 2, storedState.Round)
		require.EqualValues(t, SeenMsgTypes{v: 0b100}, storedState.Peers[peerID].SeenMsgTypes)
		require.EqualValues(t, SeenMsgTypes{v: 0b100}, storedState.World.SeenMsgTypes)

		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrDuplicatedMessage.Error())

		signedSSVMessage = generateSignedMessage(ks, committeeIdentifier, slot+1, func(message *specqbft.Message) {
			message.MsgType = specqbft.CommitMsgType
		})
		signedSSVMessage.FullData = nil
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt.Add(netCfg.SlotDuration))
		require.NoError(t, err)

		storedState = operatorState.GetSignerStateForSlot(phase0.Slot(height) + 1)
		require.NotNil(t, storedState)
		require.EqualValues(t, 1, storedState.Round)
		require.EqualValues(t, SeenMsgTypes{v: 0b1000}, storedState.Peers[peerID].SeenMsgTypes)
		require.EqualValues(t, SeenMsgTypes{v: 0b1000}, storedState.World.SeenMsgTypes)

		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt.Add(netCfg.SlotDuration))
		require.ErrorContains(t, err, ErrDuplicatedMessage.Error())

		signedSSVMessage = generateMultiSignedMessage(ks, committeeIdentifier, slot+1)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt.Add(netCfg.SlotDuration))
		require.NoError(t, err)
		require.NotNil(t, operatorState)
		require.EqualValues(t, 1, storedState.Round)
		require.EqualValues(t, SeenMsgTypes{v: 0b1000}, storedState.Peers[peerID].SeenMsgTypes)
		require.EqualValues(t, SeenMsgTypes{v: 0b1000}, storedState.World.SeenMsgTypes)
	})

	// Send a pubsub message with no data should cause an error
	t.Run("pubsub message has no data", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		pmsg := &pubsub.Message{}

		receivedAt := netCfg.SlotStartTime(slot)
		_, err := validator.handlePubsubMessage(context.Background(), pmsg, receivedAt)

		require.ErrorIs(t, err, ErrPubSubMessageHasNoData)
	})

	// Send a pubsub message where there is too much data should cause an error
	t.Run("pubsub data too big", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		topic := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		msgSize := MaxEncodedMsgSize + 1

		pmsg := &pubsub.Message{
			Message: &pspb.Message{
				Data:  bytes.Repeat([]byte{1}, msgSize),
				Topic: &topic,
				From:  []byte("16Uiu2HAkyWQyCb6reWXGQeBUt9EXArk6h3aq3PsFMwLNq3pPGH1r"),
			},
		}

		receivedAt := netCfg.SlotStartTime(slot)
		_, err = validator.handlePubsubMessage(context.Background(), pmsg, receivedAt)

		e := ErrPubSubDataTooBig
		e.got = msgSize
		require.ErrorIs(t, err, e)
	})

	// Send a malformed pubsub message (empty message) should return an error
	t.Run("empty pubsub message", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		topic := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		pmsg := &pubsub.Message{
			Message: &pspb.Message{
				Data:  bytes.Repeat([]byte{1}, 500),
				Topic: &topic,
				From:  []byte("16Uiu2HAkyWQyCb6reWXGQeBUt9EXArk6h3aq3PsFMwLNq3pPGH1r"),
			},
		}

		receivedAt := netCfg.SlotStartTime(slot)
		_, err = validator.handlePubsubMessage(context.Background(), pmsg, receivedAt)

		require.ErrorContains(t, err, ErrMalformedPubSubMessage.Error())
	})

	// Send a message with incorrect data (unable to decode incorrect message type)
	t.Run("bad data format", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)
		signedSSVMessage.SSVMessage.Data = bytes.Repeat([]byte{1}, 500)

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)

		require.ErrorContains(t, err, ErrUndecodableMessageData.Error())
	})

	// Send a message with no data should return an error
	t.Run("no data", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)
		signedSSVMessage.SSVMessage.Data = []byte{}

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrEmptyData)

		signedSSVMessage.SSVMessage.Data = nil
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrEmptyData)
	})

	// Send a message where there is too much data should cause an error
	t.Run("data too big", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)

		tooBigMsgSize := maxPayloadDataSize * 2
		signedSSVMessage.SSVMessage.Data = bytes.Repeat([]byte{1}, tooBigMsgSize)

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)

		expectedErr := ErrSSVDataTooBig
		expectedErr.got = tooBigMsgSize
		expectedErr.want = maxPayloadDataSize
		require.ErrorIs(t, err, expectedErr)
	})

	// Send exact allowed data size amount but with invalid data (fails to decode)
	t.Run("data size borderline / malformed message", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)
		// This message is a consensus message, so its own type-specific size limit
		// (maxEncodedConsensusMsgSize) applies before the generic maxPayloadDataSize check.
		signedSSVMessage.SSVMessage.Data = bytes.Repeat([]byte{1}, maxEncodedConsensusMsgSize)

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)

		require.ErrorContains(t, err, ErrUndecodableMessageData.Error())
	})

	// Send an invalid SSV message type returns an error
	t.Run("invalid SSV message type", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)
		signedSSVMessage.SSVMessage.MsgType = math.MaxUint64

		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, time.Now())
		require.ErrorContains(t, err, ErrUnknownSSVMessageType.Error())
	})

	// Generate random validator and validate it is unknown to the network
	t.Run("unknown validator", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		sk, err := eth2types.GenerateBLSPrivateKey()
		require.NoError(t, err)

		unknown := ssvtestingutils.NewMsgID(netCfg.DomainType, sk.PublicKey().Marshal(), nonCommitteeRole)
		signedSSVMessage := generateSignedMessage(ks, unknown, slot)

		_, exists := validatorStore.Validator(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID())
		require.False(t, exists)

		topicID := commons.CommitteeTopicID(shares.active.CommitteeID())[0]
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, time.Now())
		expectedErr := ErrUnknownValidator
		expectedErr.got = hex.EncodeToString(sk.PublicKey().Marshal())
		require.ErrorIs(t, err, expectedErr)
	})

	// Generate random committee ID and validate it is unknown to the network
	t.Run("unknown committee ID", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		unknownCommitteeID := append(bytes.Repeat([]byte{0}, 16), bytes.Repeat([]byte{1}, 32)...)
		unknownIdentifier := ssvtestingutils.NewMsgID(netCfg.DomainType, unknownCommitteeID, committeeRole)
		signedSSVMessage := generateSignedMessage(ks, unknownIdentifier, slot)

		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, time.Now())
		expectedErr := ErrNonExistentCommitteeID
		expectedErr.got = hex.EncodeToString(unknownCommitteeID[16:])
		require.ErrorIs(t, err, expectedErr)
	})

	// Make sure messages are dropped if on the incorrect network
	t.Run("wrong domain", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		wrongDomain := spectypes.DomainType{math.MaxUint8, math.MaxUint8, math.MaxUint8, math.MaxUint8}
		badIdentifier := ssvtestingutils.NewMsgID(wrongDomain, encodedCommitteeID, committeeRole)
		signedSSVMessage := generateSignedMessage(ks, badIdentifier, slot)

		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		receivedAt := netCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		expectedErr := ErrWrongDomain
		expectedErr.got = hex.EncodeToString(wrongDomain[:])
		domain := netCfg.DomainType
		expectedErr.want = hex.EncodeToString(domain[:])
		require.ErrorIs(t, err, expectedErr)
	})

	// Send message with a value that refers to a non-existent role
	t.Run("invalid role", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		// A role outside the union of all forks' valid roles is rejected by the fork-independent
		// validRoleUnion check in validateSSVMessage (the per-slot validRoleAtSlot narrows valid
		// roles by fork later). A real validator pubkey is used as the executor ID here; the unknown
		// -executor-ID variant is covered by the regression subtest below.
		badIdentifier := ssvtestingutils.NewMsgID(netCfg.DomainType, shares.active.ValidatorPubKey[:], math.MaxInt32)
		signedSSVMessage := generateSignedMessage(ks, badIdentifier, slot)

		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		receivedAt := netCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrInvalidRole)
	})

	// Regression: an out-of-union role with an UNKNOWN executor ID must still be Rejected, not
	// degrade to ErrUnknownValidator (Ignore). validateSSVMessage's fork-independent role check runs
	// before the executor ID is resolved to a validator, so the unknown ID never gets a say.
	t.Run("invalid role with unknown executor id", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		unknownExecutorID := bytes.Repeat([]byte{0xAB}, 48)
		badIdentifier := ssvtestingutils.NewMsgID(netCfg.DomainType, unknownExecutorID, math.MaxInt32)
		signedSSVMessage := generateSignedMessage(ks, badIdentifier, slot)

		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		receivedAt := netCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrInvalidRole)
	})

	// Pre-fork, RoleAggregatorCommittee is not yet a valid role (AC only exists post-Boole).
	t.Run("aggregator committee pre-fork", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		badIdentifier := ssvtestingutils.NewMsgID(netCfg.DomainType, encodedCommitteeID, spectypes.RoleAggregatorCommittee)
		signedSSVMessage := generateSignedMessage(ks, badIdentifier, slot)

		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		receivedAt := netCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrInvalidRole)
	})

	// Post-fork, the old (pre-Boole) RoleAggregator is superseded by RoleAggregatorCommittee.
	t.Run("aggregator post-fork", func(t *testing.T) {
		validator := New(postBooleCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := postBooleCfg.FirstSlotAtEpoch(1)

		badIdentifier := ssvtestingutils.NewMsgID(postBooleCfg.DomainTypeAtSlot(slot), shares.active.ValidatorPubKey[:], ssvtypes.RoleAggregator)
		// Leader-signed so the subtest keeps asserting the role rejection even if the
		// validation order between the role and leader checks ever changes.
		signedSSVMessage := buildBooleProposal(postBooleCfg, ks, committee, badIdentifier, slot)

		committeeInfo, err := validator.getCommitteeAndValidatorIndices(signedSSVMessage.SSVMessage.GetID())
		require.NoError(t, err)
		booleTopic := expectedCommitteeTopic(postBooleCfg, committeeInfo, slot)

		receivedAt := postBooleCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, booleTopic, peerID, receivedAt)
		require.ErrorIs(t, err, ErrInvalidRole)
	})

	// Post-fork, the old (pre-Boole) RoleSyncCommitteeContribution is likewise invalid.
	t.Run("sync committee contribution post-fork", func(t *testing.T) {
		validator := New(postBooleCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := postBooleCfg.FirstSlotAtEpoch(1)

		badIdentifier := ssvtestingutils.NewMsgID(postBooleCfg.DomainTypeAtSlot(slot), shares.active.ValidatorPubKey[:], ssvtypes.RoleSyncCommitteeContribution)
		// Leader-signed for the same reason as the aggregator post-fork subtest above.
		signedSSVMessage := buildBooleProposal(postBooleCfg, ks, committee, badIdentifier, slot)

		committeeInfo, err := validator.getCommitteeAndValidatorIndices(signedSSVMessage.SSVMessage.GetID())
		require.NoError(t, err)
		booleTopic := expectedCommitteeTopic(postBooleCfg, committeeInfo, slot)

		receivedAt := postBooleCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, booleTopic, peerID, receivedAt)
		require.ErrorIs(t, err, ErrInvalidRole)
	})

	// The non-committee (per-validator) path also now takes share.BooleCommitteeSubnet()/
	// AlanCommitteeSubnet() for its CommitteeInfo (see getCommitteeAndValidatorIndices), so it
	// needs the same topic-quadrant coverage as the committee-role path above. RoleProposer is
	// used because it's valid at any slot pre- and post-fork (validRoleAtSlot), unlike
	// RoleAggregator/RoleSyncCommitteeContribution which are pre-fork only.
	t.Run("non-committee role accepted on boole topic post-fork", func(t *testing.T) {
		slot := postBooleCfg.FirstSlotAtEpoch(1)
		epoch := postBooleCfg.EstimatedEpochAtSlot(slot)

		// RoleProposer requires a registered proposer duty (validateBeaconDuty), unlike the
		// committee-role subtests above.
		ds := dutystore.New()
		ds.Proposer.Set(epoch, []dutystore.StoreDuty[eth2apiv1.ProposerDuty]{
			{Slot: slot, ValidatorIndex: shares.active.ValidatorIndex, Duty: &eth2apiv1.ProposerDuty{}, InCommittee: true},
		})
		validator := New(postBooleCfg, validatorStore, operators, ds, signatureVerifier).(*messageValidator)

		proposerIdentifier := ssvtestingutils.NewMsgID(postBooleCfg.DomainTypeAtSlot(slot), shares.active.ValidatorPubKey[:], spectypes.RoleProposer)
		signedSSVMessage := buildBooleProposal(postBooleCfg, ks, committee, proposerIdentifier, slot)

		committeeInfo, err := validator.getCommitteeAndValidatorIndices(signedSSVMessage.SSVMessage.GetID())
		require.NoError(t, err)
		booleTopic := expectedCommitteeTopic(postBooleCfg, committeeInfo, slot)

		receivedAt := postBooleCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, booleTopic, peerID, receivedAt)
		require.NoError(t, err)
	})

	t.Run("non-committee role rejected on alan topic post-fork", func(t *testing.T) {
		validator := New(postBooleCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := postBooleCfg.FirstSlotAtEpoch(1)
		proposerIdentifier := ssvtestingutils.NewMsgID(postBooleCfg.DomainTypeAtSlot(slot), shares.active.ValidatorPubKey[:], spectypes.RoleProposer)
		signedSSVMessage := buildBooleProposal(postBooleCfg, ks, committee, proposerIdentifier, slot)

		alanTopic := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		receivedAt := postBooleCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, alanTopic, peerID, receivedAt)
		require.ErrorIs(t, err, ErrIncorrectTopic)
	})

	t.Run("non-committee role accepted on alan topic pre-fork", func(t *testing.T) {
		slot := netCfg.FirstSlotAtEpoch(1)
		epoch := netCfg.EstimatedEpochAtSlot(slot)

		// RoleProposer requires a registered proposer duty (validateBeaconDuty), unlike the
		// committee-role subtests above.
		ds := dutystore.New()
		ds.Proposer.Set(epoch, []dutystore.StoreDuty[eth2apiv1.ProposerDuty]{
			{Slot: slot, ValidatorIndex: shares.active.ValidatorIndex, Duty: &eth2apiv1.ProposerDuty{}, InCommittee: true},
		})
		validator := New(netCfg, validatorStore, operators, ds, signatureVerifier).(*messageValidator)

		proposerIdentifier := ssvtestingutils.NewMsgID(netCfg.DomainType, shares.active.ValidatorPubKey[:], spectypes.RoleProposer)
		signedSSVMessage := generateSignedMessage(ks, proposerIdentifier, slot)

		committeeInfo, err := validator.getCommitteeAndValidatorIndices(signedSSVMessage.SSVMessage.GetID())
		require.NoError(t, err)
		alanTopic := expectedCommitteeTopic(netCfg, committeeInfo, slot)

		receivedAt := netCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, alanTopic, peerID, receivedAt)
		require.NoError(t, err)
	})

	t.Run("non-committee role rejected on boole topic pre-fork", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		proposerIdentifier := ssvtestingutils.NewMsgID(netCfg.DomainType, shares.active.ValidatorPubKey[:], spectypes.RoleProposer)
		signedSSVMessage := generateSignedMessage(ks, proposerIdentifier, slot)

		committeeInfo, err := validator.getCommitteeAndValidatorIndices(signedSSVMessage.SSVMessage.GetID())
		require.NoError(t, err)
		booleTopic := commons.BooleTopic(netCfg.SSV.Name, committeeInfo.subnet)

		receivedAt := netCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, booleTopic, peerID, receivedAt)
		require.ErrorIs(t, err, ErrIncorrectTopic)
	})

	// Perform validator registration or voluntary exit with a consensus type message will give an error
	t.Run("unexpected consensus message", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		badIdentifier := ssvtestingutils.NewMsgID(netCfg.DomainType, shares.active.ValidatorPubKey[:], ssvtypes.RoleValidatorRegistration)
		signedSSVMessage := generateSignedMessage(ks, badIdentifier, slot)

		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		receivedAt := netCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		expectedErr := ErrUnexpectedConsensusMessage
		expectedErr.got = ssvtypes.RunnerRoleToString(ssvtypes.RoleValidatorRegistration)
		require.ErrorIs(t, err, expectedErr)
		require.ErrorContains(t, err, expectedErr.Error()) // names the role, which the spec calls UNDEFINED

		badIdentifier = ssvtestingutils.NewMsgID(netCfg.DomainType, shares.active.ValidatorPubKey[:], spectypes.RoleVoluntaryExit)
		signedSSVMessage = generateSignedMessage(ks, badIdentifier, slot)

		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		expectedErr.got = ssvtypes.RunnerRoleToString(spectypes.RoleVoluntaryExit)
		require.ErrorIs(t, err, expectedErr)
		require.ErrorContains(t, err, expectedErr.Error())
	})

	// Ignore messages related to a validator that is liquidated
	t.Run("liquidated validator", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		liquidatedIdentifier := ssvtestingutils.NewMsgID(netCfg.DomainType, shares.liquidated.ValidatorPubKey[:], nonCommitteeRole)
		signedSSVMessage := generateSignedMessage(ks, liquidatedIdentifier, slot)

		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		receivedAt := netCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		expectedErr := ErrValidatorLiquidated
		require.ErrorIs(t, err, expectedErr)
	})

	// Ignore messages related to a validator with unknown state
	t.Run("unknown state validator", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		inactiveIdentifier := ssvtestingutils.NewMsgID(netCfg.DomainType, shares.inactive.ValidatorPubKey[:], nonCommitteeRole)
		signedSSVMessage := generateSignedMessage(ks, inactiveIdentifier, slot)

		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		receivedAt := netCfg.SlotStartTime(slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		expectedErr := ErrNoShareMetadata
		require.ErrorIs(t, err, expectedErr)
	})

	// Ignore messages related to a validator that is in pending queued state
	t.Run("pending queued state validator", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		nonUpdatedMetadataFutureEpochIdentifier := ssvtestingutils.NewMsgID(netCfg.DomainType, shares.nonUpdatedMetadataFutureEpoch.ValidatorPubKey[:], nonCommitteeRole)
		signedSSVMessage := generateSignedMessage(ks, nonUpdatedMetadataFutureEpochIdentifier, slot)

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		expectedErr := ErrValidatorNotAttesting
		expectedErr.got = eth2apiv1.ValidatorStatePendingQueued.String()
		require.ErrorIs(t, err, expectedErr)
	})

	// Don't ignore messages related to a validator that is in pending queued state (in case metadata is not updated),
	// but it is active (activation epoch <= current epoch)
	t.Run("active validator with pending queued state", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.EstimatedCurrentSlot()

		nonUpdatedMetadataIdentifier := ssvtestingutils.NewMsgID(netCfg.DomainType, shares.nonUpdatedMetadata.ValidatorPubKey[:], nonCommitteeRole)
		qbftMessage := &specqbft.Message{
			MsgType:    specqbft.ProposalMsgType,
			Height:     specqbft.Height(slot),
			Round:      specqbft.FirstRound,
			Identifier: nonUpdatedMetadataIdentifier[:],
			Root:       sha256.Sum256(spectestingutils.TestingQBFTFullData),

			RoundChangeJustification: [][]byte{},
			PrepareJustification:     [][]byte{},
		}

		leader := qbft.Proposer(specqbft.Height(slot), specqbft.FirstRound, committee, netCfg)
		signedSSVMessage := spectestingutils.SignQBFTMsg(ks.OperatorKeys[leader], leader, qbftMessage)
		signedSSVMessage.FullData = spectestingutils.TestingQBFTFullData

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.NoError(t, err)
	})

	// Unable to process a message with a validator that is not on the network
	t.Run("no share metadata", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		noMetadataIdentifier := ssvtestingutils.NewMsgID(netCfg.DomainType, shares.noMetadata.ValidatorPubKey[:], nonCommitteeRole)
		signedSSVMessage := generateSignedMessage(ks, noMetadataIdentifier, slot)

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrNoShareMetadata)
	})

	// Receive error if more than 2 attestation duties in an epoch
	t.Run("too many duties", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		epoch := phase0.Epoch(1)
		slot := netCfg.FirstSlotAtEpoch(epoch)

		dutyStore.Proposer.Set(epoch, []dutystore.StoreDuty[eth2apiv1.ProposerDuty]{
			{Slot: slot, ValidatorIndex: shares.active.ValidatorIndex, Duty: &eth2apiv1.ProposerDuty{}, InCommittee: true},
			{Slot: slot + 4, ValidatorIndex: shares.active.ValidatorIndex, Duty: &eth2apiv1.ProposerDuty{}, InCommittee: true},
			{Slot: slot + 8, ValidatorIndex: shares.active.ValidatorIndex, Duty: &eth2apiv1.ProposerDuty{}, InCommittee: true},
		})

		role := ssvtypes.RoleAggregator
		identifier := ssvtestingutils.NewMsgID(netCfg.DomainType, ks.ValidatorPK.Serialize(), role)
		signedSSVMessage := generateSignedMessage(ks, identifier, slot)

		// First duty.
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, netCfg.SlotStartTime(slot))
		require.NoError(t, err)

		// Second duty.
		signedSSVMessage = generateSignedMessage(ks, identifier, slot+4)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, netCfg.SlotStartTime(slot+4))
		require.NoError(t, err)

		// Third duty (exceeds the limit).
		signedSSVMessage = generateSignedMessage(ks, identifier, slot+8)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, netCfg.SlotStartTime(slot+8))
		require.ErrorIs(t, err, ErrTooManyDutiesPerEpoch)
	})

	// Throw error if getting a message for proposal and see there is no message from beacon
	t.Run("no proposal duties", func(t *testing.T) {
		const epoch = 1
		slot := netCfg.FirstSlotAtEpoch(epoch)

		ds := dutystore.New()
		ds.Proposer.Set(epoch, []dutystore.StoreDuty[eth2apiv1.ProposerDuty]{
			{Slot: slot, ValidatorIndex: shares.active.ValidatorIndex + 1, Duty: &eth2apiv1.ProposerDuty{}, InCommittee: true},
		})
		validator := New(netCfg, validatorStore, operators, ds, signatureVerifier).(*messageValidator)

		identifier := ssvtestingutils.NewMsgID(netCfg.DomainType, ks.ValidatorPK.Serialize(), spectypes.RoleProposer)
		signedSSVMessage := generateSignedMessage(ks, identifier, slot)

		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, netCfg.SlotStartTime(slot))
		require.ErrorContains(t, err, ErrNoDuty.Error())

		ds = dutystore.New()
		ds.Proposer.Set(epoch, []dutystore.StoreDuty[eth2apiv1.ProposerDuty]{
			{Slot: slot, ValidatorIndex: shares.active.ValidatorIndex, Duty: &eth2apiv1.ProposerDuty{}, InCommittee: true},
		})
		validator = New(netCfg, validatorStore, operators, ds, signatureVerifier).(*messageValidator)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, netCfg.SlotStartTime(slot))
		require.NoError(t, err)
	})

	const epoch1 = 1

	beaconConfigEpoch1 := *networkconfig.TestNetwork.Beacon
	beaconConfigEpoch1.GenesisTime = time.Now().Add(-epoch1 * beaconConfigEpoch1.EpochDuration())

	netCfgEpoch1 := &networkconfig.Network{
		Beacon: &beaconConfigEpoch1,
		SSV:    &preBooleSSV, // same explicit pre-fork pin as netCfg
	}

	t.Run("accept pre-consensus randao message when epoch duties are not set", func(t *testing.T) {
		ds := dutystore.New()

		validator := New(netCfgEpoch1, validatorStore, operators, ds, signatureVerifier).(*messageValidator)

		messages := generateRandaoMsg(ks.Shares[1], 1, netCfgEpoch1.EstimatedCurrentEpoch(), netCfgEpoch1.EstimatedCurrentSlot())
		encodedMessages, err := messages.Encode()
		require.NoError(t, err)

		dutyExecutorID := shares.active.ValidatorPubKey[:]
		ssvMessage := &spectypes.SSVMessage{
			MsgType: spectypes.SSVPartialSignatureMsgType,
			MsgID:   ssvtestingutils.NewMsgID(netCfgEpoch1.DomainType, dutyExecutorID, spectypes.RoleProposer),
			Data:    encodedMessages,
		}

		signedSSVMessage := spectestingutils.SignedSSVMessageWithSigner(1, ks.OperatorKeys[1], ssvMessage)

		receivedAt := netCfgEpoch1.SlotStartTime(netCfgEpoch1.EstimatedCurrentSlot())
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])

		require.False(t, ds.Proposer.IsEpochSet(netCfgEpoch1.EstimatedCurrentEpoch()))

		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.NoError(t, err)
	})

	// A message whose operator signature does not verify costs the node no per-operator state: the checks
	// before verification read that state without allocating it, and it is allocated only once a verified
	// message is recorded. An unauthenticated peer could otherwise have the node allocate the role's
	// per-signer ring — 66 slots for proposer preferences — for every signer of every validator it names.
	t.Run("unverified message allocates no per-operator state", func(t *testing.T) {
		ds := dutystore.New()
		messages := generateRandaoMsg(ks.Shares[1], 1, netCfgEpoch1.EstimatedCurrentEpoch(), netCfgEpoch1.EstimatedCurrentSlot())
		encodedMessages, err := messages.Encode()
		require.NoError(t, err)
		ssvMessage := &spectypes.SSVMessage{
			MsgType: spectypes.SSVPartialSignatureMsgType,
			MsgID:   ssvtestingutils.NewMsgID(netCfgEpoch1.DomainType, shares.active.ValidatorPubKey[:], spectypes.RoleProposer),
			Data:    encodedMessages,
		}
		signedSSVMessage := spectestingutils.SignedSSVMessageWithSigner(1, ks.OperatorKeys[1], ssvMessage)
		receivedAt := netCfgEpoch1.SlotStartTime(netCfgEpoch1.EstimatedCurrentSlot())
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])

		rejecting := New(netCfgEpoch1, validatorStore, operators, ds, wrongSignatureVerifier).(*messageValidator)
		_, err = rejecting.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrSignatureVerification.Error())
		require.Nil(t, rejecting.states.Get(ssvMessage.MsgID), "no validator state before a verified message")

		accepting := New(netCfgEpoch1, validatorStore, operators, ds, signatureVerifier).(*messageValidator)
		_, err = accepting.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.NoError(t, err)
		require.NotNil(t, accepting.states.Get(ssvMessage.MsgID).Value().operators[0], "the verified signer's state is allocated")

		cachedVerifier := signatureverifier.NewMockSignatureVerifier(ctrl)
		cachedVerifier.EXPECT().VerifySignature(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
			func(operatorID spectypes.OperatorID, _ *spectypes.SSVMessage, _ []byte) error {
				if operatorID == 2 {
					return errors.New("garbage signature")
				}
				return nil
			},
		).Times(2)
		cached := New(netCfgEpoch1, validatorStore, operators, ds, cachedVerifier).(*messageValidator)
		_, err = cached.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.NoError(t, err)

		messagesB := generateRandaoMsg(ks.Shares[2], 2, netCfgEpoch1.EstimatedCurrentEpoch(), netCfgEpoch1.EstimatedCurrentSlot())
		encodedMessagesB, err := messagesB.Encode()
		require.NoError(t, err)
		ssvMessageB := &spectypes.SSVMessage{MsgType: spectypes.SSVPartialSignatureMsgType, MsgID: ssvMessage.MsgID, Data: encodedMessagesB}
		signedSSVMessageB := spectestingutils.SignedSSVMessageWithSigner(2, ks.OperatorKeys[2], ssvMessageB)
		_, err = cached.handleSignedSSVMessage(context.Background(), signedSSVMessageB, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrSignatureVerification)

		committeeInfo, err := cached.getCommitteeAndValidatorIndices(ssvMessage.MsgID)
		require.NoError(t, err)
		require.Nil(t, cached.states.Get(ssvMessage.MsgID).Value().operators[committeeInfo.signerIndex(2)])
	})

	// The same holds for a consensus message: the QBFT checks before verification read the signer's state
	// without allocating it.
	t.Run("unverified consensus message allocates no per-operator state", func(t *testing.T) {
		slot := netCfg.FirstSlotAtEpoch(1)
		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)
		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])

		rejecting := New(netCfg, validatorStore, operators, dutyStore, wrongSignatureVerifier).(*messageValidator)
		_, err := rejecting.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrSignatureVerification.Error())
		require.Nil(t, rejecting.states.Get(committeeIdentifier), "no committee state before a verified message")

		accepting := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)
		_, err = accepting.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.NoError(t, err)
		require.NotNil(t, accepting.states.Get(committeeIdentifier).Value().operators[0], "the verified signer's state is allocated")

		cachedVerifier := signatureverifier.NewMockSignatureVerifier(ctrl)
		cachedVerifier.EXPECT().VerifySignature(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
			func(operatorID spectypes.OperatorID, _ *spectypes.SSVMessage, _ []byte) error {
				if operatorID == 2 {
					return errors.New("garbage signature")
				}
				return nil
			},
		).Times(2)
		cached := New(netCfg, validatorStore, operators, dutyStore, cachedVerifier).(*messageValidator)
		prepareA := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.MsgType = specqbft.PrepareMsgType
		})
		prepareA.FullData = nil
		_, err = cached.handleSignedSSVMessage(context.Background(), prepareA, topicID, peerID, receivedAt)
		require.NoError(t, err)

		prepareB := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.MsgType = specqbft.PrepareMsgType
		})
		prepareB = spectestingutils.SignedSSVMessageWithSigner(2, ks.OperatorKeys[2], prepareB.SSVMessage)
		_, err = cached.handleSignedSSVMessage(context.Background(), prepareB, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrSignatureVerification)

		committeeInfo, err := cached.getCommitteeAndValidatorIndices(committeeIdentifier)
		require.NoError(t, err)
		require.Nil(t, cached.states.Get(committeeIdentifier).Value().operators[committeeInfo.signerIndex(2)])
	})

	t.Run("reject pre-consensus randao message when epoch duties are set", func(t *testing.T) {
		ds := dutystore.New()
		ds.Proposer.Set(netCfgEpoch1.EstimatedCurrentEpoch(), make([]dutystore.StoreDuty[eth2apiv1.ProposerDuty], 0))

		validator := New(netCfgEpoch1, validatorStore, operators, ds, signatureVerifier).(*messageValidator)

		messages := generateRandaoMsg(ks.Shares[1], 1, netCfgEpoch1.EstimatedCurrentEpoch(), netCfgEpoch1.EstimatedCurrentSlot())
		encodedMessages, err := messages.Encode()
		require.NoError(t, err)

		dutyExecutorID := shares.active.ValidatorPubKey[:]
		ssvMessage := &spectypes.SSVMessage{
			MsgType: spectypes.SSVPartialSignatureMsgType,
			MsgID:   ssvtestingutils.NewMsgID(netCfgEpoch1.DomainType, dutyExecutorID, spectypes.RoleProposer),
			Data:    encodedMessages,
		}

		signedSSVMessage := spectestingutils.SignedSSVMessageWithSigner(1, ks.OperatorKeys[1], ssvMessage)

		receivedAt := netCfgEpoch1.SlotStartTime(netCfgEpoch1.EstimatedCurrentSlot())
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])

		require.True(t, ds.Proposer.IsEpochSet(netCfgEpoch1.EstimatedCurrentEpoch()))

		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrNoDuty.Error())
	})

	// A node without duty data (e.g. a standard-mode exporter, which runs no duty scheduler) accepts every message of a
	// proposal or sync committee contribution duty, in any slot. Once the epoch and period are fetched without the
	// duty, it ignores them.
	t.Run("proposer and sync committee contribution messages without duty data", func(t *testing.T) {
		const slot = spectestingutils.TestingDutySlot // not an epoch's first slot
		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])

		messages := map[string]*spectypes.SignedSSVMessage{}
		for role, msgTypes := range map[spectypes.RunnerRole][]spectypes.PartialSigMsgType{
			spectypes.RoleProposer:                 {spectypes.RandaoPartialSig, spectypes.PostConsensusPartialSig},
			ssvtypes.RoleSyncCommitteeContribution: {ssvtypes.ContributionProofs, spectypes.PostConsensusPartialSig},
		} {
			identifier := ssvtestingutils.NewMsgID(netCfg.DomainType, shares.active.ValidatorPubKey[:], role)
			for _, msgType := range msgTypes {
				partialSigMessages := ssvtestingutils.PostConsensusAggregatorMsg(ks.Shares[1], 1, spec.DataVersionPhase0)
				partialSigMessages.Type = msgType
				encoded, err := partialSigMessages.Encode()
				require.NoError(t, err)
				ssvMessage := &spectypes.SSVMessage{MsgType: spectypes.SSVPartialSignatureMsgType, MsgID: identifier, Data: encoded}
				name := fmt.Sprintf("%v/%v", message.RunnerRoleToString(role), PartialMsgTypeToString(msgType))
				messages[name] = spectestingutils.SignedSSVMessageWithSigner(1, ks.OperatorKeys[1], ssvMessage)
			}

			prepare := generateSignedMessage(ks, identifier, slot, func(qbftMessage *specqbft.Message) {
				qbftMessage.MsgType = specqbft.PrepareMsgType
			})
			prepare.FullData = nil // a prepare carries no full data
			messages[fmt.Sprintf("%v/prepare", message.RunnerRoleToString(role))] = prepare
		}

		for name, signedSSVMessage := range messages {
			t.Run(name, func(t *testing.T) {
				withoutDutyData := New(netCfg, validatorStore, operators, dutystore.New(), signatureVerifier).(*messageValidator)
				_, err := withoutDutyData.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
				require.NoError(t, err)

				ds := dutystore.New()
				ds.Proposer.Set(spectestingutils.TestingDutyEpoch, nil)
				ds.SyncCommittee.Set(netCfg.EstimatedSyncCommitteePeriodAtEpoch(spectestingutils.TestingDutyEpoch), nil)
				withoutDuty := New(netCfg, validatorStore, operators, ds, signatureVerifier).(*messageValidator)
				_, err = withoutDuty.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
				require.ErrorIs(t, err, ErrNoDuty)
			})
		}
	})

	// Without sync committee duties, a node can't rule out a member giving a small committee a duty in every slot, so
	// it accepts the committee's duties past 2 per validator in an epoch. Once the period is fetched without a member,
	// that limit holds.
	t.Run("committee duties past 2 per validator without sync committee data", func(t *testing.T) {
		testCommittee, ok := validatorStore.Committee(committeeID)
		require.True(t, ok)
		attestationLimit := 2 * len(testCommittee.Indices)
		require.Less(t, attestationLimit, int(netCfg.SlotsPerEpoch))

		epoch := phase0.Epoch(1)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		// sendDuties sends one duty in each of the epoch's first attestationLimit+1 slots.
		sendDuties := func(ds *dutystore.Store) error {
			validator := New(netCfg, validatorStore, operators, ds, signatureVerifier).(*messageValidator)
			for i := range attestationLimit + 1 {
				slot := netCfg.FirstSlotAtEpoch(epoch) + phase0.Slot(i)
				prepare := generateSignedMessage(ks, committeeIdentifier, slot, func(qbftMessage *specqbft.Message) {
					qbftMessage.MsgType = specqbft.PrepareMsgType
				})
				prepare.FullData = nil // a prepare carries no full data
				if _, err := validator.handleSignedSSVMessage(context.Background(), prepare, topicID, peerID, netCfg.SlotStartTime(slot)); err != nil {
					return fmt.Errorf("duty %d: %w", i+1, err)
				}
			}
			return nil
		}

		require.NoError(t, sendDuties(dutystore.New()))

		ds := dutystore.New()
		ds.SyncCommittee.Set(netCfg.EstimatedSyncCommitteePeriodAtEpoch(epoch), nil)
		require.ErrorIs(t, sendDuties(ds), ErrTooManyDutiesPerEpoch)
	})

	// Issue #3026: a RANDAO partial arriving a little before its slot — a transient clock error on the
	// sender's slot tick — is accepted and left to the duty queue rather than dropped, as the
	// pre-consensus round is never re-sent; beyond the margin it is still early.
	t.Run("pre-consensus randao message before the slot", func(t *testing.T) {
		slot := netCfg.FirstSlotAtEpoch(1)
		epoch := netCfg.EstimatedEpochAtSlot(slot)

		ds := dutystore.New()
		ds.Proposer.Set(epoch, []dutystore.StoreDuty[eth2apiv1.ProposerDuty]{
			{Slot: slot, ValidatorIndex: shares.active.ValidatorIndex, Duty: &eth2apiv1.ProposerDuty{}, InCommittee: true},
		})

		messages := generateRandaoMsg(ks.Shares[1], 1, epoch, slot)
		encodedMessages, err := messages.Encode()
		require.NoError(t, err)
		ssvMessage := &spectypes.SSVMessage{
			MsgType: spectypes.SSVPartialSignatureMsgType,
			MsgID:   ssvtestingutils.NewMsgID(netCfg.DomainType, shares.active.ValidatorPubKey[:], spectypes.RoleProposer),
			Data:    encodedMessages,
		}
		signedSSVMessage := spectestingutils.SignedSSVMessageWithSigner(1, ks.OperatorKeys[1], ssvMessage)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])

		t.Run("within the margin is accepted", func(t *testing.T) {
			validator := New(netCfg, validatorStore, operators, ds, signatureVerifier).(*messageValidator)
			receivedAt := netCfg.SlotStartTime(slot).Add(-(clockErrorTolerance + earlyMessageMargin))
			_, err := validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
			require.NoError(t, err)
		})

		t.Run("beyond the margin is early", func(t *testing.T) {
			validator := New(netCfg, validatorStore, operators, ds, signatureVerifier).(*messageValidator)
			receivedAt := netCfg.SlotStartTime(slot).Add(-(clockErrorTolerance + earlyMessageMargin + time.Millisecond))
			_, err := validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
			require.ErrorContains(t, err, ErrEarlySlotMessage.Error())
		})
	})

	//// Get error when receiving a message with more partial signatures than the SSZ max
	t.Run("partial message too big", func(t *testing.T) {
		// slot := netCfg.FirstSlotAtEpoch(1)
		msg := ssvtestingutils.PostConsensusAttestationMsg(ks.Shares[1], 1, spec.DataVersionPhase0)
		for i := 0; i < 5048; i++ {
			msg.Messages = append(msg.Messages, msg.Messages[0])
		}

		_, err := msg.Encode()
		require.ErrorContains(t, err, "max expected 5048 and 5049 found")
	})

	// Get error when receiving message from operator who is not affiliated with the validator
	t.Run("signer ID not in committee", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.EstimatedCurrentSlot()

		qbftMessage := &specqbft.Message{
			MsgType:    specqbft.ProposalMsgType,
			Height:     specqbft.Height(slot),
			Round:      specqbft.FirstRound,
			Identifier: committeeIdentifier[:],
			Root:       sha256.Sum256(spectestingutils.TestingQBFTFullData),

			RoundChangeJustification: [][]byte{},
			PrepareJustification:     [][]byte{},
		}

		signedSSVMessage := spectestingutils.SignQBFTMsg(ks.OperatorKeys[1], 5, qbftMessage)
		signedSSVMessage.FullData = spectestingutils.TestingQBFTFullData

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrSignerNotInCommittee.Error())
	})

	// Get error when receiving message from operator who is non-existent (operator id 0)
	t.Run("partial zero signer ID", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		msg := spectestingutils.SignPartialSigSSVMessage(ks, spectestingutils.SSVMsgAggregator(nil, ssvtestingutils.PostConsensusAggregatorMsg(ks.Shares[1], 1, spec.DataVersionPhase0)))
		msg.OperatorIDs = []spectypes.OperatorID{0}

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), msg, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrZeroSigner)
	})

	// Get error when receiving partial signature message from operator who is the incorrect signer
	t.Run("partial inconsistent signer ID", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		ssvMessage := spectestingutils.SSVMsgAggregator(nil, ssvtestingutils.PostConsensusAggregatorMsg(ks.Shares[1], 1, spec.DataVersionPhase0))
		ssvMessage.MsgID = committeeIdentifier
		partialSigSSVMessage := spectestingutils.SignPartialSigSSVMessage(ks, ssvMessage)
		partialSigSSVMessage.OperatorIDs = []spectypes.OperatorID{2}

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), partialSigSSVMessage, topicID, peerID, receivedAt)
		expectedErr := ErrInconsistentSigners
		expectedErr.got = spectypes.OperatorID(2)
		expectedErr.want = spectypes.OperatorID(1)
		require.ErrorIs(t, err, expectedErr)
	})

	// Receive error when "partialSignatureMessages" does not contain any "partialSignatureMessage"
	t.Run("no partial signature messages", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		messages := ssvtestingutils.PostConsensusAggregatorMsg(ks.Shares[1], 1, spec.DataVersionPhase0)
		messages.Messages = nil
		ssvMessage := spectestingutils.SSVMsgAggregator(nil, messages)
		ssvMessage.MsgID = committeeIdentifier
		signedSSVMessage := spectestingutils.SignedSSVMessageWithSigner(1, ks.OperatorKeys[1], ssvMessage)

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrNoMessagesInPartialSigMessage)
	})

	// Receive error when the partial RSA signature message is not enough bytes
	t.Run("partial wrong RSA signature size", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		partialSigSSVMessage := spectestingutils.SignPartialSigSSVMessage(ks, spectestingutils.SSVMsgAggregator(nil, ssvtestingutils.PostConsensusAggregatorMsg(ks.Shares[1], 1, spec.DataVersionPhase0)))
		partialSigSSVMessage.Signatures = [][]byte{{1}}

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), partialSigSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrWrongRSASignatureSize.Error())
	})

	// Run partial message type validation tests
	t.Run("partial message type validation", func(t *testing.T) {
		// Check happy flow of a duty for each committeeRole
		t.Run("valid", func(t *testing.T) {
			tests := map[spectypes.RunnerRole][]spectypes.PartialSigMsgType{
				spectypes.RoleCommittee:                {spectypes.PostConsensusPartialSig},
				ssvtypes.RoleAggregator:                {spectypes.PostConsensusPartialSig, ssvtypes.SelectionProofPartialSig},
				spectypes.RoleProposer:                 {spectypes.PostConsensusPartialSig, spectypes.RandaoPartialSig},
				ssvtypes.RoleSyncCommitteeContribution: {spectypes.PostConsensusPartialSig, ssvtypes.ContributionProofs},
				ssvtypes.RoleValidatorRegistration:     {ssvtypes.ValidatorRegistrationPartialSig},
				spectypes.RoleVoluntaryExit:            {spectypes.VoluntaryExitPartialSig},
			}

			for role, msgTypes := range tests {
				for _, msgType := range msgTypes {
					subtestName := fmt.Sprintf("%v/%v", message.RunnerRoleToString(role), PartialMsgTypeToString(msgType))
					t.Run(subtestName, func(t *testing.T) {
						ds := dutystore.New()
						ds.Proposer.Set(spectestingutils.TestingDutyEpoch, []dutystore.StoreDuty[eth2apiv1.ProposerDuty]{
							{Slot: spectestingutils.TestingDutySlot, ValidatorIndex: shares.active.ValidatorIndex, Duty: &eth2apiv1.ProposerDuty{}, InCommittee: true},
						})
						ds.SyncCommittee.Set(0, []dutystore.StoreSyncCommitteeDuty{
							{ValidatorIndex: shares.active.ValidatorIndex, Duty: &eth2apiv1.SyncCommitteeDuty{}, InCommittee: true},
						})
						ds.VoluntaryExit.AddDuty(spectestingutils.TestingDutySlot, phase0.BLSPubKey(shares.active.ValidatorPubKey))

						validator := New(netCfg, validatorStore, operators, ds, signatureVerifier).(*messageValidator)

						messages := ssvtestingutils.PostConsensusAggregatorMsg(ks.Shares[1], 1, spec.DataVersionPhase0)
						messages.Type = msgType

						encodedMessages, err := messages.Encode()
						require.NoError(t, err)

						dutyExecutorID := shares.active.ValidatorPubKey[:]
						if validator.committeeRole(role) {
							dutyExecutorID = encodedCommitteeID
						}
						ssvMessage := &spectypes.SSVMessage{
							MsgType: spectypes.SSVPartialSignatureMsgType,
							MsgID:   ssvtestingutils.NewMsgID(netCfg.DomainType, dutyExecutorID, role),
							Data:    encodedMessages,
						}

						signedSSVMessage := spectestingutils.SignedSSVMessageWithSigner(1, ks.OperatorKeys[1], ssvMessage)

						receivedAt := netCfg.SlotStartTime(spectestingutils.TestingDutySlot)

						topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])

						_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
						require.NoError(t, err)
					})
				}
			}
		})

		// Get error when receiving a message with an incorrect message type
		t.Run("invalid message type", func(t *testing.T) {
			validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

			messages := ssvtestingutils.PostConsensusAggregatorMsg(ks.Shares[1], 1, spec.DataVersionPhase0)
			messages.Type = math.MaxUint64

			encodedMessages, err := messages.Encode()
			require.NoError(t, err)

			ssvMessage := &spectypes.SSVMessage{
				MsgType: spectypes.SSVPartialSignatureMsgType,
				MsgID:   committeeIdentifier,
				Data:    encodedMessages,
			}

			signedSSVMessage := spectestingutils.SignedSSVMessageWithSigner(1, ks.OperatorKeys[1], ssvMessage)

			receivedAt := netCfg.SlotStartTime(spectestingutils.TestingDutySlot)
			topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
			_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
			require.ErrorContains(t, err, ErrInvalidPartialSignatureType.Error())
		})

		// Get error when sending an unexpected message type for the required duty (sending randao for attestor duty)
		t.Run("mismatch", func(t *testing.T) {
			tests := map[spectypes.RunnerRole][]spectypes.PartialSigMsgType{
				spectypes.RoleCommittee:                {spectypes.RandaoPartialSig, ssvtypes.SelectionProofPartialSig, ssvtypes.ContributionProofs, ssvtypes.ValidatorRegistrationPartialSig},
				ssvtypes.RoleAggregator:                {spectypes.RandaoPartialSig, ssvtypes.ContributionProofs, ssvtypes.ValidatorRegistrationPartialSig},
				spectypes.RoleProposer:                 {ssvtypes.SelectionProofPartialSig, ssvtypes.ContributionProofs, ssvtypes.ValidatorRegistrationPartialSig},
				ssvtypes.RoleSyncCommitteeContribution: {spectypes.RandaoPartialSig, ssvtypes.SelectionProofPartialSig, ssvtypes.ValidatorRegistrationPartialSig},
				ssvtypes.RoleValidatorRegistration:     {spectypes.PostConsensusPartialSig, spectypes.RandaoPartialSig, ssvtypes.SelectionProofPartialSig, ssvtypes.ContributionProofs},
				spectypes.RoleVoluntaryExit:            {spectypes.PostConsensusPartialSig, spectypes.RandaoPartialSig, ssvtypes.SelectionProofPartialSig, ssvtypes.ContributionProofs},
			}

			for role, msgTypes := range tests {
				for _, msgType := range msgTypes {
					subtestName := fmt.Sprintf("%v/%v", message.RunnerRoleToString(role), PartialMsgTypeToString(msgType))
					t.Run(subtestName, func(t *testing.T) {
						ds := dutystore.New()
						ds.Proposer.Set(spectestingutils.TestingDutyEpoch, []dutystore.StoreDuty[eth2apiv1.ProposerDuty]{
							{Slot: spectestingutils.TestingDutySlot, ValidatorIndex: shares.active.ValidatorIndex, Duty: &eth2apiv1.ProposerDuty{}, InCommittee: true},
						})
						ds.SyncCommittee.Set(0, []dutystore.StoreSyncCommitteeDuty{
							{ValidatorIndex: shares.active.ValidatorIndex, Duty: &eth2apiv1.SyncCommitteeDuty{}, InCommittee: true},
						})

						validator := New(netCfg, validatorStore, operators, ds, signatureVerifier).(*messageValidator)

						messages := ssvtestingutils.PostConsensusAggregatorMsg(ks.Shares[1], 1, spec.DataVersionPhase0)
						messages.Type = msgType

						encodedMessages, err := messages.Encode()
						require.NoError(t, err)

						dutyExecutorID := shares.active.ValidatorPubKey[:]
						if validator.committeeRole(role) {
							dutyExecutorID = encodedCommitteeID
						}
						ssvMessage := &spectypes.SSVMessage{
							MsgType: spectypes.SSVPartialSignatureMsgType,
							MsgID:   ssvtestingutils.NewMsgID(netCfg.DomainType, dutyExecutorID, role),
							Data:    encodedMessages,
						}

						signedSSVMessage := spectestingutils.SignedSSVMessageWithSigner(1, ks.OperatorKeys[1], ssvMessage)

						receivedAt := netCfg.SlotStartTime(spectestingutils.TestingDutySlot)
						topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
						t.Log(signedSSVMessage.SSVMessage.MsgID.GetDomain())
						_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
						require.ErrorContains(t, err, ErrPartialSignatureTypeRoleMismatch.Error())
					})
				}
			}
		})

		// IGNORE or REJECT duplicate messages depending on which peers they come from
		t.Run("duplicate messages", func(t *testing.T) {
			tests := map[spectypes.RunnerRole][]spectypes.PartialSigMsgType{
				spectypes.RoleCommittee:                {spectypes.PostConsensusPartialSig},
				ssvtypes.RoleAggregator:                {spectypes.PostConsensusPartialSig, ssvtypes.SelectionProofPartialSig},
				spectypes.RoleProposer:                 {spectypes.PostConsensusPartialSig, spectypes.RandaoPartialSig},
				ssvtypes.RoleSyncCommitteeContribution: {spectypes.PostConsensusPartialSig, ssvtypes.ContributionProofs},
				ssvtypes.RoleValidatorRegistration:     {ssvtypes.ValidatorRegistrationPartialSig},
				spectypes.RoleVoluntaryExit:            {spectypes.VoluntaryExitPartialSig},
			}

			for role, msgTypes := range tests {
				for _, msgType := range msgTypes {
					subtestName := fmt.Sprintf("%v/%v", message.RunnerRoleToString(role), PartialMsgTypeToString(msgType))
					t.Run(subtestName, func(t *testing.T) {
						ds := dutystore.New()
						ds.Proposer.Set(spectestingutils.TestingDutyEpoch, []dutystore.StoreDuty[eth2apiv1.ProposerDuty]{
							{Slot: spectestingutils.TestingDutySlot, ValidatorIndex: shares.active.ValidatorIndex, Duty: &eth2apiv1.ProposerDuty{}, InCommittee: true},
						})
						ds.SyncCommittee.Set(0, []dutystore.StoreSyncCommitteeDuty{
							{ValidatorIndex: shares.active.ValidatorIndex, Duty: &eth2apiv1.SyncCommitteeDuty{}, InCommittee: true},
						})
						ds.VoluntaryExit.AddDuty(spectestingutils.TestingDutySlot, phase0.BLSPubKey(shares.active.ValidatorPubKey))

						validator := New(netCfg, validatorStore, operators, ds, signatureVerifier).(*messageValidator)

						messages := ssvtestingutils.PostConsensusAggregatorMsg(ks.Shares[1], 1, spec.DataVersionPhase0)
						messages.Type = msgType

						encodedMessages, err := messages.Encode()
						require.NoError(t, err)

						dutyExecutorID := shares.active.ValidatorPubKey[:]
						if validator.committeeRole(role) {
							dutyExecutorID = encodedCommitteeID
						}
						ssvMessage := &spectypes.SSVMessage{
							MsgType: spectypes.SSVPartialSignatureMsgType,
							MsgID:   ssvtestingutils.NewMsgID(netCfg.DomainType, dutyExecutorID, role),
							Data:    encodedMessages,
						}

						signedSSVMessage := spectestingutils.SignedSSVMessageWithSigner(1, ks.OperatorKeys[1], ssvMessage)

						receivedAt := netCfg.SlotStartTime(spectestingutils.TestingDutySlot)

						topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])

						_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
						require.NoError(t, err)

						var valErr Error

						// REJECT a duplicate message from the same peer
						_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
						require.ErrorIs(t, err, ErrTooManyPartialSigMessage)
						require.True(t, errors.As(err, &valErr))
						require.True(t, valErr.reject)

						// IGNORE a duplicate message from another peer
						anotherPeerID, err := libp2ptest.RandPeerID()
						require.NoError(t, err)
						_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, anotherPeerID, receivedAt)
						require.ErrorIs(t, err, ErrTooManyPartialSigMessage)
						require.True(t, errors.As(err, &valErr))
						require.False(t, valErr.reject)
					})
				}
			}

			// RoleAggregatorCommittee only exists post-fork, so it runs against the post-Boole
			// config with its pre-consensus AggregatorCommitteePartialSig type.
			subtestName := fmt.Sprintf("%v/%v", message.RunnerRoleToString(spectypes.RoleAggregatorCommittee), PartialMsgTypeToString(spectypes.AggregatorCommitteePartialSig))
			t.Run(subtestName, func(t *testing.T) {
				validator := New(postBooleCfg, validatorStore, operators, dutystore.New(), signatureVerifier).(*messageValidator)

				slot := phase0.Slot(spectestingutils.TestingDutySlot)
				messages := ssvtestingutils.PostConsensusAggregatorMsg(ks.Shares[1], 1, spec.DataVersionPhase0)
				messages.Type = spectypes.AggregatorCommitteePartialSig

				encodedMessages, err := messages.Encode()
				require.NoError(t, err)

				ssvMessage := &spectypes.SSVMessage{
					MsgType: spectypes.SSVPartialSignatureMsgType,
					MsgID:   ssvtestingutils.NewMsgID(postBooleCfg.DomainTypeAtSlot(slot), encodedCommitteeID, spectypes.RoleAggregatorCommittee),
					Data:    encodedMessages,
				}

				signedSSVMessage := spectestingutils.SignedSSVMessageWithSigner(1, ks.OperatorKeys[1], ssvMessage)

				committeeInfo, err := validator.getCommitteeAndValidatorIndices(ssvMessage.GetID())
				require.NoError(t, err)
				booleTopic := expectedCommitteeTopic(postBooleCfg, committeeInfo, slot)

				receivedAt := postBooleCfg.SlotStartTime(slot)

				_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, booleTopic, peerID, receivedAt)
				require.NoError(t, err)

				var valErr Error

				// REJECT a duplicate message from the same peer
				_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, booleTopic, peerID, receivedAt)
				require.ErrorIs(t, err, ErrTooManyPartialSigMessage)
				require.True(t, errors.As(err, &valErr))
				require.True(t, valErr.reject)

				// IGNORE a duplicate message from another peer
				anotherPeerID, err := libp2ptest.RandPeerID()
				require.NoError(t, err)
				_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, booleTopic, anotherPeerID, receivedAt)
				require.ErrorIs(t, err, ErrTooManyPartialSigMessage)
				require.True(t, errors.As(err, &valErr))
				require.False(t, valErr.reject)
			})
		})
	})

	// Get error when receiving QBFT message with an invalid type
	t.Run("invalid QBFT message type", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.MsgType = math.MaxUint64
		})

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		expectedErr := ErrUnknownQBFTMessageType
		require.ErrorIs(t, err, expectedErr)
	})

	// Get error when receiving an incorrect signature size (too small)
	t.Run("wrong signature size", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)
		signedSSVMessage.Signatures = [][]byte{{0x1}}

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrWrongRSASignatureSize.Error())
	})

	// Get error when receiving a message with an empty list of signers
	t.Run("no signers", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)
		signedSSVMessage.OperatorIDs = nil

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrNoSigners)
	})

	// Get error when receiving a message with more signers than committee size.
	// It tests ErrMoreSignersThanCommitteeSize from knowledge base.
	t.Run("more signers than committee size", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)
		signedSSVMessage.OperatorIDs = []spectypes.OperatorID{1, 2, 3, 4, 5}
		signedSSVMessage.Signatures = [][]byte{
			signedSSVMessage.Signatures[0],
			signedSSVMessage.Signatures[0],
			signedSSVMessage.Signatures[0],
			signedSSVMessage.Signatures[0],
			signedSSVMessage.Signatures[0],
		}

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrSignerNotInCommittee.Error())
	})

	// Get error when receiving a consensus message with zero signer
	t.Run("consensus zero signer", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)
		signedSSVMessage.OperatorIDs = []spectypes.OperatorID{0}

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrZeroSigner)
	})

	// Get error when receiving a message with duplicated signers
	t.Run("non unique signer", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		signedSSVMessage := generateMultiSignedMessage(ks, committeeIdentifier, slot)
		signedSSVMessage.OperatorIDs = []spectypes.OperatorID{1, 2, 2}

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrDuplicatedSigner)
	})

	// Get error when receiving a message with an operator that does not exist and has not been removed
	t.Run("operator exists and not removed", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		err := validator.validateSignerIsKnown(1)
		require.NoError(t, err)
	})

	// Get error when receiving a message with an operator that does not exist but has been removed
	t.Run("operator exists but removed", func(t *testing.T) {
		// Configure mock to return false for operator 999, simulating a removed operator
		operators.EXPECT().OperatorsExist(gomock.Any(), []spectypes.OperatorID{999}).Return(false, nil)

		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)
		err := validator.validateSignerIsKnown(999)
		expectedErr := ErrUnknownOperator
		expectedErr.got = spectypes.OperatorID(999)

		require.ErrorIs(t, err, expectedErr)
	})

	// Get error when receiving a message with an operator and there is an error during operator validation
	t.Run("error during operator validation", func(t *testing.T) {
		// Configure mock to return an error when checking if operator 6 exists (1-5 are already in the store)
		// This simulates a storage or network error during validation
		operators.EXPECT().
			OperatorsExist(gomock.Any(), []spectypes.OperatorID{6}).
			Return(false, fmt.Errorf("validation error"))

		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)
		err := validator.validateSignerIsKnown(6)
		expectedErr := ErrOperatorValidation
		expectedErr.got = spectypes.OperatorID(6)

		require.ErrorIs(t, err, expectedErr)
	})

	// Test that validateSignedSSVMessage returns the error from validateSignerIsKnown
	// when the error is not ErrUnknownOperator
	t.Run("signer exists error propagation", func(t *testing.T) {
		localCtrl := gomock.NewController(t)
		localMockOperators := mocks.NewMockOperators(localCtrl)

		localMockOperators.EXPECT().
			OperatorsExist(gomock.Any(), []spectypes.OperatorID{1}).
			Return(true, nil).
			AnyTimes()
		localMockOperators.EXPECT().
			OperatorsExist(gomock.Any(), []spectypes.OperatorID{2}).
			Return(true, nil).
			AnyTimes()

		// For operator 3, return an error other than ErrUnknownOperator
		// This simulates a database error or other validation failure
		customErr := fmt.Errorf("custom validation error")

		localMockOperators.EXPECT().
			OperatorsExist(gomock.Any(), []spectypes.OperatorID{3}).
			Return(false, customErr).
			AnyTimes()

		localValidator := New(netCfg, validatorStore, localMockOperators, dutyStore, signatureVerifier).(*messageValidator)

		testMsg := &spectypes.SignedSSVMessage{
			OperatorIDs: []spectypes.OperatorID{1, 2, 3},
			Signatures: [][]byte{
				bytes.Repeat([]byte{1}, rsaSignatureSize),
				bytes.Repeat([]byte{2}, rsaSignatureSize),
				bytes.Repeat([]byte{3}, rsaSignatureSize),
			},
			SSVMessage: &spectypes.SSVMessage{
				MsgType: spectypes.SSVConsensusMsgType,
				MsgID:   committeeIdentifier,
				Data:    []byte{1, 2, 3},
			},
		}

		// Validate the message - should return an error since operator 3 returns a non-ErrUnknownOperator error
		err := localValidator.validateSignedSSVMessage(testMsg)

		require.Error(t, err)

		// Verify that the error is an ErrOperatorValidation error and has operator ID 3
		var valErr Error
		require.True(t, errors.As(err, &valErr))
		require.Equal(t, valErr.got, spectypes.OperatorID(3))
		require.Equal(t, valErr.text, ErrOperatorValidation.text)
	})

	// Get error when receiving a message with non-sorted signers
	t.Run("signers not sorted", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		signedSSVMessage := generateMultiSignedMessage(ks, committeeIdentifier, slot)
		signedSSVMessage.OperatorIDs = []spectypes.OperatorID{3, 2, 1}

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrSignersNotSorted)
	})

	// Get error when receiving message with different amount of signers and signatures
	t.Run("wrong signers/signatures length", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		signedSSVMessage := generateMultiSignedMessage(ks, committeeIdentifier, slot)
		signedSSVMessage.OperatorIDs = committee

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)

		require.ErrorContains(t, err, ErrSignersAndSignaturesWithDifferentLength.Error())
	})

	// Get error when receiving message from less than quorum size amount of signers
	t.Run("decided too few signers", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		signedSSVMessage := generateMultiSignedMessage(ks, committeeIdentifier, slot)
		signedSSVMessage.OperatorIDs = []spectypes.OperatorID{1, 2}
		signedSSVMessage.Signatures = signedSSVMessage.Signatures[:2]

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)

		require.ErrorContains(t, err, ErrDecidedNotEnoughSigners.Error())
	})

	// Get error when receiving a non decided message with multiple signers
	t.Run("non decided with multiple signers", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		signedSSVMessage := generateMultiSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.MsgType = specqbft.ProposalMsgType
		})

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)

		expectedErr := ErrNonDecidedWithMultipleSigners
		expectedErr.got = 3
		require.ErrorIs(t, err, expectedErr)
	})

	// Send late message for all roles and receive late message error
	t.Run("late message", func(t *testing.T) {
		const epoch = 1
		slot := netCfg.FirstSlotAtEpoch(epoch)

		ds := dutystore.New()
		ds.Proposer.Set(epoch, []dutystore.StoreDuty[eth2apiv1.ProposerDuty]{
			{Slot: slot, ValidatorIndex: shares.active.ValidatorIndex, Duty: &eth2apiv1.ProposerDuty{}, InCommittee: true},
		})
		ds.SyncCommittee.Set(0, []dutystore.StoreSyncCommitteeDuty{
			{ValidatorIndex: shares.active.ValidatorIndex, Duty: &eth2apiv1.SyncCommitteeDuty{}, InCommittee: true},
		})

		validator := New(netCfg, validatorStore, operators, ds, signatureVerifier).(*messageValidator)

		tests := map[spectypes.RunnerRole]time.Time{
			spectypes.RoleCommittee:                netCfg.SlotStartTime(slot + 35),
			ssvtypes.RoleAggregator:                netCfg.SlotStartTime(slot + 35),
			spectypes.RoleProposer:                 netCfg.SlotStartTime(slot + 4),
			ssvtypes.RoleSyncCommitteeContribution: netCfg.SlotStartTime(slot + 4),
		}

		for role, receivedAt := range tests {
			t.Run(message.RunnerRoleToString(role), func(t *testing.T) {
				dutyExecutorID := shares.active.ValidatorPubKey[:]
				if validator.committeeRole(role) {
					dutyExecutorID = encodedCommitteeID
				}

				msgID := ssvtestingutils.NewMsgID(netCfg.DomainType, dutyExecutorID, role)
				signedSSVMessage := generateSignedMessage(ks, msgID, slot)

				topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
				_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
				require.ErrorContains(t, err, ErrLateSlotMessage.Error())
			})
		}

		t.Run(message.RunnerRoleToString(spectypes.RoleAggregatorCommittee), func(t *testing.T) {
			postBooleValidator := New(postBooleCfg, validatorStore, operators, ds, signatureVerifier).(*messageValidator)
			acSlot := postBooleCfg.FirstSlotAtEpoch(epoch)

			msgID := ssvtestingutils.NewMsgID(postBooleCfg.DomainTypeAtSlot(acSlot), encodedCommitteeID, spectypes.RoleAggregatorCommittee)
			signedSSVMessage := buildBooleProposal(postBooleCfg, ks, committee, msgID, acSlot)

			committeeInfo, err := postBooleValidator.getCommitteeAndValidatorIndices(signedSSVMessage.SSVMessage.GetID())
			require.NoError(t, err)
			booleTopic := expectedCommitteeTopic(postBooleCfg, committeeInfo, acSlot)

			receivedAt := postBooleCfg.SlotStartTime(acSlot + 35)
			_, err = postBooleValidator.handleSignedSSVMessage(context.Background(), signedSSVMessage, booleTopic, peerID, receivedAt)
			require.ErrorContains(t, err, ErrLateSlotMessage.Error())
		})
	})

	// A message a whole slot ahead of its duty is early; one within the early margin (issue #3026) is
	// accepted and waits in the slot's queue for the local duty to start.
	t.Run("early message", func(t *testing.T) {
		slot := netCfg.FirstSlotAtEpoch(1)
		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])

		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, netCfg.SlotStartTime(slot-1))
		require.ErrorContains(t, err, ErrEarlySlotMessage.Error())

		validator = New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)
		receivedAt := netCfg.SlotStartTime(slot).Add(-(clockErrorTolerance + earlyMessageMargin))
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.NoError(t, err)
	})

	// Send message from non-leader acting as a leader should receive an error
	t.Run("not a leader", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)
		signedSSVMessage.OperatorIDs = []spectypes.OperatorID{2}

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrSignerNotLeader.Error())
	})

	// Send wrong size of data (8 bytes) for a prepare justification message should receive an error
	t.Run("malformed prepare justification", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.PrepareJustification = [][]byte{{1}}
		})
		signedSSVMessage.OperatorIDs = []spectypes.OperatorID{2}

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)

		require.ErrorContains(t, err, ErrMalformedPrepareJustifications.Error())
	})

	// Send prepare justification message without a proposal message should receive an error
	t.Run("non-proposal with prepare justification", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.PrepareJustification = spectestingutils.MarshalJustifications([]*spectypes.SignedSSVMessage{
				generateSignedMessage(ks, committeeIdentifier, slot, func(justMsg *specqbft.Message) {
					justMsg.MsgType = specqbft.RoundChangeMsgType
				}),
			})
			message.MsgType = specqbft.PrepareMsgType
		})
		signedSSVMessage.FullData = nil

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)

		require.ErrorContains(t, err, ErrUnexpectedPrepareJustifications.Error())
	})

	// Send round change justification message without a proposal message should receive an error
	t.Run("non-proposal with round change justification", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.RoundChangeJustification = spectestingutils.MarshalJustifications([]*spectypes.SignedSSVMessage{
				generateSignedMessage(ks, committeeIdentifier, slot, func(justMsg *specqbft.Message) {
					justMsg.MsgType = specqbft.PrepareMsgType
				}),
			})
			message.MsgType = specqbft.PrepareMsgType
		})
		signedSSVMessage.FullData = nil

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)

		require.ErrorContains(t, err, ErrUnexpectedRoundChangeJustifications.Error())
	})

	// Send round change justification message with a malformed message (1 byte) should receive an error
	t.Run("malformed round change justification", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.RoundChangeJustification = [][]byte{{1}}
		})
		signedSSVMessage.FullData = nil

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)

		require.ErrorContains(t, err, ErrMalformedRoundChangeJustifications.Error())
	})

	// A justification is embedded without full data (ssv-spec#673). One that carries it is ignored, not rejected,
	// until all nodes enforce the rule, and only once every rejecting rule has passed: a message that breaks one is
	// rejected as it would be without the full data.
	t.Run("justification with full data", func(t *testing.T) {
		slot := netCfg.FirstSlotAtEpoch(1)

		withFullData := func(msgType specqbft.MessageType) []byte {
			justification := generateSignedMessage(ks, committeeIdentifier, slot, func(justMsg *specqbft.Message) {
				justMsg.MsgType = msgType
			})
			encoded, err := justification.MarshalSSZ() // keeps the full data MarshalJustifications strips
			require.NoError(t, err)
			return encoded
		}
		prepare := withFullData(specqbft.PrepareMsgType)
		roundChange := withFullData(specqbft.RoundChangeMsgType)
		malformed := []byte{1}

		tests := []struct {
			name                     string
			msgType                  specqbft.MessageType
			prepareJustification     [][]byte
			roundChangeJustification [][]byte
			want                     Error
		}{
			{
				name:                 "proposal with a prepare justification",
				msgType:              specqbft.ProposalMsgType,
				prepareJustification: [][]byte{prepare},
				want:                 ErrJustificationWithFullData,
			},
			{
				name:                     "proposal with a round change justification",
				msgType:                  specqbft.ProposalMsgType,
				roundChangeJustification: [][]byte{roundChange},
				want:                     ErrJustificationWithFullData,
			},
			{
				name:                 "prepare with a prepare justification",
				msgType:              specqbft.PrepareMsgType,
				prepareJustification: [][]byte{prepare},
				want:                 ErrUnexpectedPrepareJustifications,
			},
			{
				name:                     "commit with a round change justification",
				msgType:                  specqbft.CommitMsgType,
				roundChangeJustification: [][]byte{roundChange},
				want:                     ErrUnexpectedRoundChangeJustifications,
			},
			{
				name:                 "proposal with a malformed prepare justification after it",
				msgType:              specqbft.ProposalMsgType,
				prepareJustification: [][]byte{prepare, malformed},
				want:                 ErrMalformedPrepareJustifications,
			},
			{
				name:                     "proposal with a malformed round change justification",
				msgType:                  specqbft.ProposalMsgType,
				prepareJustification:     [][]byte{prepare},
				roundChangeJustification: [][]byte{malformed},
				want:                     ErrMalformedRoundChangeJustifications,
			},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

				signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
					message.MsgType = tc.msgType
					message.PrepareJustification = tc.prepareJustification
					message.RoundChangeJustification = tc.roundChangeJustification
				})
				if tc.msgType != specqbft.ProposalMsgType {
					signedSSVMessage.FullData = nil // else ErrPrepareOrCommitWithFullData rejects it first
				}

				receivedAt := netCfg.SlotStartTime(slot)
				topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
				_, err := validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)

				require.ErrorIs(t, err, tc.want)
				var valErr Error
				require.True(t, errors.As(err, &valErr))
				require.Equal(t, tc.want.Reject(), valErr.Reject())
			})
		}
	})

	// Send message root hash that doesn't match the expected root hash should receive an error
	t.Run("wrong root hash", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)
		signedSSVMessage.FullData = []byte{1}

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)

		expectedErr := ErrInvalidHash
		require.ErrorIs(t, err, expectedErr)
	})

	// Receive proposal from same operator twice with different messages (same round) should receive an error
	t.Run("double proposal with different data", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.NoError(t, err)

		anotherFullData := []byte{1}
		signedSSVMessage = generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.Root = qbft.HashDataRoot(anotherFullData)
		})
		signedSSVMessage.FullData = anotherFullData

		var valErr Error

		// REJECT a duplicate message from the same peer
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrDifferentProposalData)
		require.True(t, errors.As(err, &valErr))
		require.True(t, valErr.reject)

		// IGNORE a duplicate message from another peer
		anotherPeerID, err := libp2ptest.RandPeerID()
		require.NoError(t, err)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, anotherPeerID, receivedAt)
		require.ErrorIs(t, err, ErrDifferentProposalData)
		require.True(t, errors.As(err, &valErr))
		require.False(t, valErr.reject)
	})

	// Receive prepare from same operator twice with different messages (same round) should receive an error
	t.Run("double prepare", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		identifier := ssvtestingutils.NewMsgID(netCfg.DomainType, ks.ValidatorPK.Serialize(), spectypes.RoleProposer)
		signedSSVMessage := generateSignedMessage(ks, identifier, slot, func(message *specqbft.Message) {
			message.MsgType = specqbft.PrepareMsgType
		})
		signedSSVMessage.FullData = nil

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.NoError(t, err)

		var valErr Error

		// REJECT a duplicate message from the same peer
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		expectedErr := ErrDuplicatedMessage
		expectedErr.got = "prepare, having prepare"
		require.ErrorIs(t, err, expectedErr)
		require.True(t, errors.As(err, &valErr))
		require.True(t, valErr.reject)

		// IGNORE a duplicate message from another peer
		anotherPeerID, err := libp2ptest.RandPeerID()
		require.NoError(t, err)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, anotherPeerID, receivedAt)
		expectedErr = ErrDuplicatedMessage
		expectedErr.got = "prepare, having prepare"
		require.ErrorIs(t, err, expectedErr)
		require.True(t, errors.As(err, &valErr))
		require.False(t, valErr.reject)
	})

	// Receive commit from same operator twice with different messages (same round) should receive an error
	t.Run("double commit", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.MsgType = specqbft.CommitMsgType
		})
		signedSSVMessage.FullData = nil

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.NoError(t, err)

		var valErr Error

		// REJECT a duplicate message from the same peer
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		expectedErr := ErrDuplicatedMessage
		expectedErr.got = "commit, having commit"
		require.ErrorIs(t, err, expectedErr)
		require.True(t, errors.As(err, &valErr))
		require.True(t, valErr.reject)

		// IGNORE a duplicate message from another peer
		anotherPeerID, err := libp2ptest.RandPeerID()
		require.NoError(t, err)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, anotherPeerID, receivedAt)
		expectedErr = ErrDuplicatedMessage
		expectedErr.got = "commit, having commit"
		require.ErrorIs(t, err, expectedErr)
		require.True(t, errors.As(err, &valErr))
		require.False(t, valErr.reject)
	})

	// Receive round change from same operator twice with different messages (same round) should receive an error
	t.Run("double round change", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.MsgType = specqbft.RoundChangeMsgType
		})
		signedSSVMessage.FullData = nil

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.NoError(t, err)

		var valErr Error

		// REJECT a duplicate message from the same peer
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		expectedErr := ErrDuplicatedMessage
		expectedErr.got = "round change, having round change"
		require.ErrorIs(t, err, expectedErr)
		require.True(t, errors.As(err, &valErr))
		require.True(t, valErr.reject)

		// IGNORE a duplicate message from another peer
		anotherPeerID, err := libp2ptest.RandPeerID()
		require.NoError(t, err)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, anotherPeerID, receivedAt)
		expectedErr = ErrDuplicatedMessage
		expectedErr.got = "round change, having round change"
		require.ErrorIs(t, err, expectedErr)
		require.True(t, errors.As(err, &valErr))
		require.False(t, valErr.reject)
	})

	// Decided with same signers should receive an error
	t.Run("decided with same signers", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateMultiSignedMessage(ks, committeeIdentifier, slot)

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])

		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.NoError(t, err)

		var valErr Error

		// IGNORE a duplicate message from the same peer (ideally we'd want to REJECT it, but for implementation simplicity we don't)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrDecidedMessageWithTooFewSigners)
		require.True(t, errors.As(err, &valErr))
		require.False(t, valErr.reject)

		// IGNORE a duplicate message from another peer
		anotherPeerID, err := libp2ptest.RandPeerID()
		require.NoError(t, err)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, anotherPeerID, receivedAt)
		require.ErrorIs(t, err, ErrDecidedMessageWithTooFewSigners)
		require.True(t, errors.As(err, &valErr))
		require.False(t, valErr.reject)
	})

	// Send message with a slot lower than in the previous message
	t.Run("slot already advanced", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, nonCommitteeIdentifier, slot, func(message *specqbft.Message) {
			message.Height = specqbft.Height(slot)
		})

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.NoError(t, err)

		signedSSVMessage = generateSignedMessage(ks, nonCommitteeIdentifier, slot, func(message *specqbft.Message) {
			message.Height = specqbft.Height(slot - 4)
		})

		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrSlotAlreadyAdvanced.Error())
	})

	// Send message with a round lower than in the previous message
	t.Run("round already advanced", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.Round = 5
		})

		receivedAt := netCfg.SlotStartTime(slot).Add(5 * roundtimer.QuickTimeout)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.NoError(t, err)

		signedSSVMessage = generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.Round = 1
		})

		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrRoundAlreadyAdvanced.Error())
	})

	// Receive message from a round that is too high for that epoch should receive an error
	t.Run("round too high", func(t *testing.T) {
		const epoch = 1
		slot := netCfg.FirstSlotAtEpoch(epoch)

		ds := dutystore.New()
		ds.Proposer.Set(epoch, []dutystore.StoreDuty[eth2apiv1.ProposerDuty]{
			{Slot: slot, ValidatorIndex: shares.active.ValidatorIndex, Duty: &eth2apiv1.ProposerDuty{}, InCommittee: true},
		})
		ds.SyncCommittee.Set(0, []dutystore.StoreSyncCommitteeDuty{
			{ValidatorIndex: shares.active.ValidatorIndex, Duty: &eth2apiv1.SyncCommitteeDuty{}, InCommittee: true},
		})

		validator := New(netCfg, validatorStore, operators, ds, signatureVerifier).(*messageValidator)

		tests := map[spectypes.RunnerRole]specqbft.Round{
			spectypes.RoleCommittee:                13,
			ssvtypes.RoleAggregator:                13,
			spectypes.RoleProposer:                 specqbft.FirstRound + 2,
			ssvtypes.RoleSyncCommitteeContribution: 7,
		}

		for role, round := range tests {
			t.Run(message.RunnerRoleToString(role), func(t *testing.T) {
				dutyExecutorID := shares.active.ValidatorPubKey[:]
				if validator.committeeRole(role) {
					dutyExecutorID = encodedCommitteeID
				}

				msgID := ssvtestingutils.NewMsgID(netCfg.DomainType, dutyExecutorID, role)
				signedSSVMessage := generateSignedMessage(ks, msgID, slot, func(message *specqbft.Message) {
					message.MsgType = specqbft.PrepareMsgType
					message.Round = round
				})
				signedSSVMessage.FullData = nil

				topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])

				// Search for a time-into-slot at which the estimator reports the target round, stepping
				// by a granularity smaller than any role's quick timeout rather than by QuickTimeout
				// itself. The proposer advances by DefaultProposerQuickTimeout (1.5s), so a 2s step
				// visits rounds 1,2,3,5,6,7,9,... for it - skipping 4 and 8, which would spin forever
				// if the target for this role were ever one of those.
				const searchStep = 100 * time.Millisecond
				const searchLimit = 2 * time.Hour
				timeIntoSlot := time.Duration(0)
				for {
					currentRound, err := validator.estimatedRoundAt(role, slot, timeIntoSlot)
					require.NoError(t, err)
					if currentRound == round {
						break
					}
					timeIntoSlot += searchStep
					require.Less(t, timeIntoSlot, searchLimit,
						"no time-into-slot yields round %d for role %s", round, message.RunnerRoleToString(role))
				}

				receivedAt := netCfg.SlotStartTime(slot).Add(timeIntoSlot)
				_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
				require.ErrorIs(t, err, ErrRoundTooHigh)
			})
		}
	})

	// Receive an event message from an operator that is not myself should receive an error
	t.Run("event message", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)
		signedSSVMessage.SSVMessage.MsgType = message.SSVEventMsgType

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])

		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrEventMessage)
	})

	// Receive a unknown message type from an operator that is not myself should receive an error
	t.Run("unknown type message", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)
		unknownType := spectypes.MsgType(12345)
		signedSSVMessage.SSVMessage.MsgType = unknownType

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])

		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, fmt.Sprintf("%s, got %d", ErrUnknownSSVMessageType.Error(), unknownType))
	})

	// Receive a message with a wrong signature
	t.Run("wrong signature", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, wrongSignatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])

		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrSignatureVerification.Error())
	})

	// Receive a message with an incorrect topic
	t.Run("incorrect topic", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := "incorrect"

		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrIncorrectTopic.Error())
	})

	// Receive nil signed ssv message
	t.Run("nil signed ssv message", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		receivedAt := netCfg.SlotStartTime(slot)

		_, err = validator.handleSignedSSVMessage(context.Background(), nil, "", peerID, receivedAt)
		require.ErrorContains(t, err, ErrNilSignedSSVMessage.Error())
	})

	// Receive nil ssv message
	t.Run("nil ssv message", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)
		signedSSVMessage.SSVMessage = nil

		receivedAt := netCfg.SlotStartTime(slot)

		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, "", peerID, receivedAt)
		require.ErrorContains(t, err, ErrNilSSVMessage.Error())
	})

	t.Run("validate handles nil ssv message without panic", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)
		signedSSVMessage.SSVMessage = nil

		encoded, err := signedSSVMessage.Encode()
		require.NoError(t, err)

		topic := "ssv.v2.0"
		pmsg := &pubsub.Message{
			Message: &pspb.Message{
				Data:  encoded,
				Topic: &topic,
			},
		}

		require.NotPanics(t, func() {
			result := validator.Validate(context.Background(), peerID, pmsg)
			require.Equal(t, pubsub.ValidationReject, result)
		})
	})

	// Receive zero round
	t.Run("zero round", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.Round = specqbft.NoRound
		})

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrZeroRound.Error())
	})

	// Receive a commit with a non-zero data round: it can't be aggregated with other commits
	t.Run("commit with data round", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.MsgType = specqbft.CommitMsgType
			message.DataRound = 1
		})
		signedSSVMessage.FullData = nil

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrUnexpectedDataRound.Error())

		// Ignored, not rejected, while older nodes still relay such commits.
		var valErr Error
		require.ErrorAs(t, err, &valErr)
		require.False(t, valErr.Reject())
	})

	// Receive a message with no signatures
	t.Run("no signatures", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot)
		signedSSVMessage.Signatures = [][]byte{}

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrNoSignatures.Error())
	})

	// Receive a message with mismatched identifier
	t.Run("mismatched identifier", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			wrongID := ssvtestingutils.NewMsgID(netCfg.DomainType, encodedCommitteeID[:], nonCommitteeRole)
			message.Identifier = wrongID[:]
		})
		signedSSVMessage.SSVMessage.MsgID = committeeIdentifier

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrMismatchedIdentifier.Error())
	})

	// Receive a prepare/commit message with FullData
	t.Run("prepare/commit with FullData", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.MsgType = specqbft.PrepareMsgType
		})

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrPrepareOrCommitWithFullData.Error())

		signedSSVMessage = generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.MsgType = specqbft.CommitMsgType
		})
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrPrepareOrCommitWithFullData.Error())
	})

	// Receive an unprepared round change with FullData
	t.Run("unprepared round change with full data", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.MsgType = specqbft.RoundChangeMsgType
		})

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrUnpreparedRoundChangeWithFullData)

		var valErr Error
		require.True(t, errors.As(err, &valErr))
		require.False(t, valErr.Reject())
	})

	// The same shape through the pubsub entry point: ignored, and neither the validation lock cache nor
	// the state cache changes, whether or not the message ID already has an entry.
	t.Run("unprepared round change with full data is ignored and leaves the caches unchanged", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)
		receivedAt := netCfg.SlotStartTime(slot)
		roundChange := func(fullData bool) *spectypes.SignedSSVMessage {
			msg := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
				message.MsgType = specqbft.RoundChangeMsgType
			})
			if !fullData {
				msg.FullData = nil
			}
			return msg
		}
		topic := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(committeeIdentifier.GetDutyExecutorID()[16:]))[0])
		validate := func() {
			encoded, err := roundChange(true).Encode()
			require.NoError(t, err)
			result := validator.Validate(t.Context(), peerID, &pubsub.Message{Message: &pspb.Message{Data: encoded, Topic: &topic}})
			require.Equal(t, pubsub.ValidationIgnore, result)

			_, err = validator.handleSignedSSVMessage(t.Context(), roundChange(true), topic, peerID, receivedAt)
			require.ErrorIs(t, err, ErrUnpreparedRoundChangeWithFullData)
		}

		validate()
		require.Zero(t, validator.states.Len())
		require.Zero(t, validator.validationLockCache.Len())

		// The same round change without full data is valid and does allocate both entries.
		_, err := validator.handleSignedSSVMessage(t.Context(), roundChange(false), topic, peerID, receivedAt)
		require.NoError(t, err)
		require.Equal(t, 1, validator.states.Len())
		require.Equal(t, 1, validator.validationLockCache.Len())
		stored := validator.states.Get(committeeIdentifier).Value()

		validate()
		require.Equal(t, 1, validator.states.Len())
		require.Equal(t, 1, validator.validationLockCache.Len())
		require.Same(t, stored, validator.states.Get(committeeIdentifier).Value())
	})

	// An unprepared round change with FullData is still subject to the rejecting rules that run
	// before the full-data rule.
	t.Run("unprepared round change with full data and mismatched root", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.MsgType = specqbft.RoundChangeMsgType
			message.Root = [32]byte{0xAA}
		})

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err := validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrInvalidHash)
	})

	t.Run("unprepared round change with full data and zero round", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.MsgType = specqbft.RoundChangeMsgType
			message.Round = specqbft.NoRound
		})

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err := validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrZeroRound)
	})

	// Receive round changes that are allowed to have, or not have, FullData
	t.Run("round change full data allowed cases", func(t *testing.T) {
		slot := netCfg.FirstSlotAtEpoch(1)
		receivedAt := netCfg.SlotStartTime(slot)

		t.Run("unprepared without full data", func(t *testing.T) {
			validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

			signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
				message.MsgType = specqbft.RoundChangeMsgType
			})
			signedSSVMessage.FullData = nil

			topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
			_, err := validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
			require.NoError(t, err)
		})

		// This passes only because gossip does not yet require prepare justifications on a prepared
		// round change (DataRound=1 with none here); give it a prepare quorum once that rule exists.
		t.Run("prepared with full data", func(t *testing.T) {
			validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

			signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
				message.MsgType = specqbft.RoundChangeMsgType
				message.DataRound = specqbft.FirstRound
				message.Round = 2
			})

			topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
			_, err := validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
			require.NoError(t, err)
		})
	})

	// A proposal, a prepared round change, or a decided message received without FullData is ignored
	// and not recorded, so the copy with FullData is then accepted whether it comes from the same peer
	// or from another one. Signatures are verified for real: they don't cover FullData.
	t.Run("proposal, prepared round change or decided without full data", func(t *testing.T) {
		forks := []struct {
			name string
			cfg  *networkconfig.Network
		}{
			{name: "pre-fork", cfg: netCfg},
			{name: "post-fork", cfg: postBooleCfg},
		}

		for _, fork := range forks {
			t.Run(fork.name, func(t *testing.T) {
				newValidator := func() *messageValidator {
					return New(fork.cfg, validatorStore, operators, dutyStore, realSignatureVerifier).(*messageValidator)
				}

				slot := fork.cfg.FirstSlotAtEpoch(1)
				receivedAt := fork.cfg.SlotStartTime(slot)
				msgID := ssvtestingutils.NewMsgID(fork.cfg.DomainTypeAtSlot(slot), encodedCommitteeID, committeeRole)

				committeeInfo, err := newValidator().getCommitteeAndValidatorIndices(msgID)
				require.NoError(t, err)
				topic := expectedCommitteeTopic(fork.cfg, committeeInfo, slot)

				tests := []struct {
					name    string
					genuine *spectypes.SignedSSVMessage
				}{
					{
						name:    "proposal",
						genuine: buildProposalWithRealLeader(fork.cfg, ks, committee, msgID, slot),
					},
					{
						name: "prepared round change",
						genuine: generateSignedMessage(ks, msgID, slot, func(message *specqbft.Message) {
							message.MsgType = specqbft.RoundChangeMsgType
							message.DataRound = specqbft.FirstRound
							message.Round = 2
						}),
					},
					{
						name:    "decided",
						genuine: generateMultiSignedMessage(ks, msgID, slot),
					},
				}

				for _, tc := range tests {
					t.Run(tc.name, func(t *testing.T) {
						anotherPeerID, err := libp2ptest.RandPeerID()
						require.NoError(t, err)

						// Both forms of stripped FullData: nil, and the empty non-nil slice a wire message decodes to.
						stripped := *tc.genuine
						stripped.FullData = nil
						encoded, err := stripped.Encode()
						require.NoError(t, err)
						decoded := &spectypes.SignedSSVMessage{}
						require.NoError(t, decoded.Decode(encoded))

						for _, strippedCopy := range []*spectypes.SignedSSVMessage{&stripped, decoded} {
							for _, genuineFrom := range []peer.ID{peerID, anotherPeerID} {
								desc := fmt.Sprintf("decoded: %v, genuine copy from the stripped copy's relay: %v", strippedCopy == decoded, genuineFrom == peerID)

								// A fresh validator per case: a second accepted genuine copy would be a duplicate.
								validator := newValidator()

								_, err = validator.handleSignedSSVMessage(context.Background(), strippedCopy, topic, peerID, receivedAt)
								require.ErrorIs(t, err, ErrMissingFullData, desc)

								var valErr Error
								require.True(t, errors.As(err, &valErr), desc)
								require.False(t, valErr.Reject(), desc)

								_, err = validator.handleSignedSSVMessage(context.Background(), tc.genuine, topic, genuineFrom, receivedAt)
								require.NoError(t, err, desc)
							}
						}
					})
				}
			})
		}
	})

	// A copy without full data is still subject to the rejecting rules that run before the full-data rule.
	t.Run("proposal without full data and zero round", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		signedSSVMessage := generateSignedMessage(ks, committeeIdentifier, slot, func(message *specqbft.Message) {
			message.Round = specqbft.NoRound
		})
		signedSSVMessage.FullData = nil

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		_, err := validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrZeroRound)
	})

	// Receive a non-consensus message with FullData
	t.Run("non-consensus with FullData", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		ssvMessage := spectestingutils.SSVMsgAggregator(nil, ssvtestingutils.PostConsensusAggregatorMsg(ks.Shares[1], 1, spec.DataVersionPhase0))
		ssvMessage.MsgID = committeeIdentifier
		signedSSVMessage := spectestingutils.SignPartialSigSSVMessage(ks, ssvMessage)
		signedSSVMessage.FullData = []byte{1}

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrFullDataNotInConsensusMessage)
	})

	// Receive a partial signature message with multiple signers
	t.Run("partial signature with multiple signers", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		ssvMessage := spectestingutils.SSVMsgAggregator(nil, ssvtestingutils.PostConsensusAggregatorMsg(ks.Shares[1], 1, spec.DataVersionPhase0))
		ssvMessage.MsgID = committeeIdentifier
		signedSSVMessage := spectestingutils.SignPartialSigSSVMessage(ks, ssvMessage)
		signedSSVMessage.OperatorIDs = []spectypes.OperatorID{1, 2}
		signedSSVMessage.Signatures = append(signedSSVMessage.Signatures, signedSSVMessage.Signatures[0])

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorIs(t, err, ErrPartialSigMessageMustHaveOneSigner)
	})

	// Receive a partial signature message with too many signers
	t.Run("partial signature with too many messages", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		messages := ssvtestingutils.PostConsensusAggregatorMsg(ks.Shares[1], 1, spec.DataVersionPhase0)
		for i := 0; i < 12; i++ {
			messages.Messages = append(messages.Messages, messages.Messages[0])
		}

		data, err := messages.Encode()
		require.NoError(t, err)

		ssvMessage := &spectypes.SSVMessage{
			MsgType: spectypes.SSVPartialSignatureMsgType,
			MsgID:   committeeIdentifier,
			Data:    data,
		}

		signedSSVMessage := spectestingutils.SignPartialSigSSVMessage(ks, ssvMessage)

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrTooManySignaturesInPartialSigMessage.Error())
	})

	// Receive a partial signature message with triple validator index
	t.Run("partial signature with triple validator index", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		messages := ssvtestingutils.PostConsensusAggregatorMsg(ks.Shares[1], 1, spec.DataVersionPhase0)
		for i := 0; i < 3; i++ {
			messages.Messages = append(messages.Messages, messages.Messages[0])
		}

		data, err := messages.Encode()
		require.NoError(t, err)

		ssvMessage := &spectypes.SSVMessage{
			MsgType: spectypes.SSVPartialSignatureMsgType,
			MsgID:   committeeIdentifier,
			Data:    data,
		}

		signedSSVMessage := spectestingutils.SignPartialSigSSVMessage(ks, ssvMessage)

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(spectypes.CommitteeID(signedSSVMessage.SSVMessage.GetID().GetDutyExecutorID()[16:]))[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrTooManyEqualValidatorIndicesInPartialSignatures.Error())
	})

	// Receive a partial signature message with validator index mismatch
	t.Run("partial signature with validator index mismatch", func(t *testing.T) {
		validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

		slot := netCfg.FirstSlotAtEpoch(1)

		messages := ssvtestingutils.PostConsensusAggregatorMsg(ks.Shares[1], 1, spec.DataVersionPhase0)
		messages.Messages[0].ValidatorIndex = math.MaxUint64

		data, err := messages.Encode()
		require.NoError(t, err)

		ssvMessage := &spectypes.SSVMessage{
			MsgType: spectypes.SSVPartialSignatureMsgType,
			MsgID:   nonCommitteeIdentifier,
			Data:    data,
		}

		signedSSVMessage := spectestingutils.SignPartialSigSSVMessage(ks, ssvMessage)

		receivedAt := netCfg.SlotStartTime(slot)
		topicID := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topicID, peerID, receivedAt)
		require.ErrorContains(t, err, ErrValidatorIndexMismatch.Error())
	})
}

// Test_DegenerateCommittee_NeverReachesTopicValidation exercises the case where a committee has
// no operators (commons.BooleCommitteeSubnet/AlanCommitteeSubnet would return UnknownSubnetId /
// subnet(0) for it - see registry/storage.Committee.BooleCommitteeSubnet). We check whether such
// a value can reach validateTopicAtSlot through the real entry point (handleSignedSSVMessage).
//
// It cannot: validateSignedSSVMessage rejects any message with zero signers (ErrNoSigners) before
// getCommitteeAndValidatorIndices/validateTopicAtSlot ever run, and any message with at least one
// signer is rejected by belongsToCommittee (ErrSignerNotInCommittee) - slices.Contains against an
// empty committee is always false - which also runs strictly before validateTopicAtSlot. So a
// degenerate empty-operator committee can never reach the topic check, let alone be accepted on
// the "unknown" sentinel topic string. This test proves that guard holds through the real
// pipeline, rather than asserting it only against the private helper in isolation.
func Test_DegenerateCommittee_NeverReachesTopicValidation(t *testing.T) {
	ctrl := gomock.NewController(t)

	logger := zaptest.NewLogger(t)
	db, err := kv.NewInMemory(logger, basedb.Options{})
	require.NoError(t, err)

	ns, err := storage.NewNodeStorage(networkconfig.TestNetwork.Beacon, logger, db)
	require.NoError(t, err)

	preBooleSSV := *networkconfig.TestNetwork.SSV
	preBooleSSV.Forks = networkconfig.SSVForks{Boole: phase0.Epoch(math.MaxUint64)}
	netCfg := &networkconfig.Network{Beacon: networkconfig.TestNetwork.Beacon, SSV: &preBooleSSV}

	ks := spectestingutils.Testing4SharesSet()
	_ = generateShares(t, ks, ns, netCfg)

	dutyStore := dutystore.New()
	validatorStore := mocks.NewMockValidatorStore(ctrl)
	operators := mocks.NewMockOperators(ctrl)

	degenerateCommitteeID := spectypes.CommitteeID{0xDE, 0xAD, 0xBE, 0xEF}

	validatorStore.EXPECT().Committee(gomock.Any()).DoAndReturn(func(id spectypes.CommitteeID) (*registrystorage.Committee, bool) {
		if id == degenerateCommitteeID {
			// Operators deliberately empty, Indices deliberately non-empty: this is the only way
			// to get past the `len(committee.Indices) == 0` guard in getCommitteeAndValidatorIndices
			// while still carrying an empty committee (a well-behaved store never produces this;
			// buildCommittee always populates Operators from the same shares as Indices).
			return &registrystorage.Committee{
				ID:        degenerateCommitteeID,
				Operators: nil,
				Indices:   []phase0.ValidatorIndex{1},
			}, true
		}
		return nil, false
	}).AnyTimes()

	operators.EXPECT().OperatorsExist(gomock.Any(), gomock.Any()).Return(true, nil).AnyTimes()

	signatureVerifier := signatureverifier.NewMockSignatureVerifier(ctrl)
	signatureVerifier.EXPECT().VerifySignature(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	peerID, err := libp2ptest.RandPeerID()
	require.NoError(t, err)

	validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

	slot := netCfg.FirstSlotAtEpoch(1)
	encodedDegenerateCommitteeID := append(bytes.Repeat([]byte{0}, 16), degenerateCommitteeID[:]...)
	degenerateIdentifier := ssvtestingutils.NewMsgID(netCfg.DomainType, encodedDegenerateCommitteeID, spectypes.RoleCommittee)

	// Confirm the store lookup itself succeeds (committee "exists"), so we know the rejection
	// below comes from belongsToCommittee, not from ErrNonExistentCommitteeID.
	committeeInfo, err := validator.getCommitteeAndValidatorIndices(degenerateIdentifier)
	require.NoError(t, err)
	require.Empty(t, committeeInfo.committee)
	require.Equal(t, uint64(commons.UnknownSubnetId), committeeInfo.subnet)

	signedSSVMessage := generateSignedMessage(ks, degenerateIdentifier, slot)
	receivedAt := netCfg.SlotStartTime(slot)

	// Try every candidate topic we can think of, including the literal "unknown" sentinel
	// (commons.UnknownSubnet) that BooleTopic emits for UnknownSubnetId: none must ever be
	// accepted, and the rejection must come from the signer/committee guard, never a false
	// "accept" via an unknown-subnet topic string match.
	candidateTopics := []string{
		commons.BooleTopic(netCfg.SSV.Name, commons.UnknownSubnetId),
		commons.GetTopicFullName(commons.SubnetTopicID(commons.AlanCommitteeSubnet(degenerateCommitteeID))),
		"incorrect",
	}
	for _, topic := range candidateTopics {
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, topic, peerID, receivedAt)
		require.ErrorIs(t, err, ErrSignerNotInCommittee)
	}
}

// Test_ForkBoundary_TopicParity confirms that at the exact Boole activation epoch boundary -
// not deep pre/post fork like the Test_ValidateSSVMessage subtests above, but the last pre-fork
// slot and the first post-fork slot - validateTopicAtSlot's choice of topic (reached through the
// real entry point) matches BroadcastAtSlot's choice for the same slot. Both call the same
// mv.netCfg.BooleForkAtSlot(slot)/n.cfg.NetworkConfig.BooleForkAtSlot(slot) boundary function, so
// this also guards against a future change that makes one side use a different boundary (e.g.
// InBooleTransitionWindow) while the other keeps the exact-epoch cutoff.
func Test_ForkBoundary_TopicParity(t *testing.T) {
	ctrl := gomock.NewController(t)

	logger := zaptest.NewLogger(t)
	db, err := kv.NewInMemory(logger, basedb.Options{})
	require.NoError(t, err)

	ns, err := storage.NewNodeStorage(networkconfig.TestNetwork.Beacon, logger, db)
	require.NoError(t, err)

	// Boole activates one epoch from now, so FirstSlotAtEpoch(boole-1) is the last pre-fork
	// slot and FirstSlotAtEpoch(boole) is the first post-fork slot - the boundary window.
	boundarySSV := *networkconfig.TestNetwork.SSV
	baseEpoch := networkconfig.TestNetwork.EstimatedCurrentEpoch()
	booleEpoch := baseEpoch + 1
	boundarySSV.Forks = networkconfig.SSVForks{Boole: booleEpoch}
	netCfg := &networkconfig.Network{Beacon: networkconfig.TestNetwork.Beacon, SSV: &boundarySSV}

	ks := spectestingutils.Testing4SharesSet()
	shares := generateShares(t, ks, ns, netCfg)

	dutyStore := dutystore.New()
	validatorStore := mocks.NewMockValidatorStore(ctrl)
	operators := mocks.NewMockOperators(ctrl)
	operators.EXPECT().OperatorsExist(gomock.Any(), gomock.Any()).Return(true, nil).AnyTimes()

	committee := slices.Collect(maps.Keys(ks.Shares))
	slices.Sort(committee)
	committeeID := shares.active.CommitteeID()
	encodedCommitteeID := append(bytes.Repeat([]byte{0}, 16), committeeID[:]...)

	validatorStore.EXPECT().Committee(gomock.Any()).DoAndReturn(func(id spectypes.CommitteeID) (*registrystorage.Committee, bool) {
		if id == committeeID {
			return &registrystorage.Committee{
				ID:        id,
				Operators: committee,
				Shares:    []*ssvtypes.SSVShare{shares.active},
				Indices:   []phase0.ValidatorIndex{shares.active.ValidatorIndex},
			}, true
		}
		return nil, false
	}).AnyTimes()

	signatureVerifier := signatureverifier.NewMockSignatureVerifier(ctrl)
	signatureVerifier.EXPECT().VerifySignature(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil).AnyTimes()

	peerID, err := libp2ptest.RandPeerID()
	require.NoError(t, err)

	validator := New(netCfg, validatorStore, operators, dutyStore, signatureVerifier).(*messageValidator)

	lastPreForkSlot := netCfg.FirstSlotAtEpoch(booleEpoch - 1)
	firstPostForkSlot := netCfg.FirstSlotAtEpoch(booleEpoch)

	require.False(t, netCfg.BooleForkAtSlot(lastPreForkSlot), "test setup: expected last slot before Boole epoch to be pre-fork")
	require.True(t, netCfg.BooleForkAtSlot(firstPostForkSlot), "test setup: expected first slot at Boole epoch to be post-fork")

	t.Run("last pre-fork slot accepts alan topic and rejects boole topic", func(t *testing.T) {
		slot := lastPreForkSlot
		identifier := ssvtestingutils.NewMsgID(netCfg.DomainTypeAtSlot(slot), encodedCommitteeID, spectypes.RoleCommittee)
		// generateSignedMessage hardcodes operator 1 as signer, which is only the leader at
		// heights where height%len(committee)==0. lastPreForkSlot depends on the wall-clock
		// current epoch (test setup above), so we must compute the real leader instead of
		// assuming operator 1, or this would flake depending on when the test runs.
		signedSSVMessage := buildProposalWithRealLeader(netCfg, ks, committee, identifier, slot)
		receivedAt := netCfg.SlotStartTime(slot)

		committeeInfo, err := validator.getCommitteeAndValidatorIndices(identifier)
		require.NoError(t, err)

		alanTopic := expectedCommitteeTopic(netCfg, committeeInfo, slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, alanTopic, peerID, receivedAt)
		require.NoError(t, err)

		booleTopic := commons.BooleTopic(netCfg.SSV.Name, committeeInfo.subnet)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, booleTopic, peerID, receivedAt)
		require.ErrorIs(t, err, ErrIncorrectTopic)
	})

	t.Run("first post-fork slot accepts boole topic and rejects alan topic", func(t *testing.T) {
		slot := firstPostForkSlot
		identifier := ssvtestingutils.NewMsgID(netCfg.DomainTypeAtSlot(slot), encodedCommitteeID, spectypes.RoleCommittee)
		signedSSVMessage := buildBooleProposal(netCfg, ks, committee, identifier, slot)
		receivedAt := netCfg.SlotStartTime(slot)

		committeeInfo, err := validator.getCommitteeAndValidatorIndices(identifier)
		require.NoError(t, err)

		booleTopic := expectedCommitteeTopic(netCfg, committeeInfo, slot)
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, booleTopic, peerID, receivedAt)
		require.NoError(t, err)

		alanTopic := commons.GetTopicFullName(commons.CommitteeTopicID(committeeID)[0])
		_, err = validator.handleSignedSSVMessage(context.Background(), signedSSVMessage, alanTopic, peerID, receivedAt)
		require.ErrorIs(t, err, ErrIncorrectTopic)
	})
}

// Test_CommitteeInfoSubnets is the cross-check that CommitteeInfo.subnet/subnetAlan (whatever
// value they were constructed with) equal what commons.* independently computes for the same
// committee, for many random committees. It never reads the value back from any cache: the
// expected side is recomputed from scratch via commons.BooleCommitteeSubnet/AlanCommitteeSubnet.
func Test_CommitteeInfoSubnets(t *testing.T) {
	rnd := mathrand.New(mathrand.NewSource(1)) //nolint:gosec

	for i := 0; i < 200; i++ {
		operators := make([]spectypes.OperatorID, 1+rnd.Intn(12))
		for j := range operators {
			operators[j] = rnd.Uint64()
		}

		var committeeID spectypes.CommitteeID
		_, err := rnd.Read(committeeID[:])
		require.NoError(t, err)

		booleSubnet := commons.BooleCommitteeSubnet(operators)
		alanSubnet := commons.AlanCommitteeSubnet(committeeID)

		info := newCommitteeInfo(committeeID, operators, nil, booleSubnet, alanSubnet)

		require.Equal(t, commons.BooleCommitteeSubnet(operators), info.subnet)
		require.Equal(t, commons.AlanCommitteeSubnet(committeeID), info.subnetAlan)
	}
}

// Deep copy helper function for testing purposes only
func cloneSSVShare(t *testing.T, original *ssvtypes.SSVShare) *ssvtypes.SSVShare {
	// json encode original
	originalJSON, err := json.Marshal(original)
	require.NoError(t, err)

	// json decode original
	cloned := new(ssvtypes.SSVShare)
	require.NoError(t, json.Unmarshal(originalJSON, cloned))

	return cloned
}

type shareSet struct {
	active                        *ssvtypes.SSVShare
	liquidated                    *ssvtypes.SSVShare
	inactive                      *ssvtypes.SSVShare
	nonUpdatedMetadata            *ssvtypes.SSVShare
	nonUpdatedMetadataFutureEpoch *ssvtypes.SSVShare
	noMetadata                    *ssvtypes.SSVShare
}

func generateShares(t *testing.T, ks *spectestingutils.TestKeySet, ns storage.Storage, netCfg *networkconfig.Network) shareSet {
	activeShare := &ssvtypes.SSVShare{
		Share:      *spectestingutils.TestingShare(ks, spectestingutils.TestingValidatorIndex),
		Status:     eth2apiv1.ValidatorStateActiveOngoing,
		Liquidated: false,
	}

	require.NoError(t, ns.Shares().Save(nil, activeShare))

	liquidatedShare := saveShareWithRandomKey(t, ns, &ssvtypes.SSVShare{
		Share:      *spectestingutils.TestingShare(ks, spectestingutils.TestingValidatorIndex),
		Status:     eth2apiv1.ValidatorStateActiveOngoing,
		Liquidated: true,
	})

	inactiveShare := saveShareWithRandomKey(t, ns, &ssvtypes.SSVShare{
		Share:      *spectestingutils.TestingShare(ks, spectestingutils.TestingValidatorIndex),
		Status:     eth2apiv1.ValidatorStateUnknown,
		Liquidated: false,
	})

	slot := netCfg.EstimatedCurrentSlot()
	activationEpoch := netCfg.EstimatedEpochAtSlot(slot)
	exitEpoch := goclient.FarFutureEpoch

	nonUpdatedMetadataShare := saveShareWithRandomKey(t, ns, &ssvtypes.SSVShare{
		Share:           *spectestingutils.TestingShare(ks, spectestingutils.TestingValidatorIndex),
		Status:          eth2apiv1.ValidatorStatePendingQueued,
		ActivationEpoch: activationEpoch,
		ExitEpoch:       exitEpoch,
		Liquidated:      false,
	})

	// Keep this validator "pending_queued / not yet attesting" for the whole run — the
	// "pending queued state validator" subtest asserts ErrValidatorNotAttesting. IsAttesting
	// compares ActivationEpoch against the wall-clock epoch at validation time, so a +1 margin
	// was flaky: a run crossing an epoch boundary before the assertion saw it as attesting.
	nonUpdatedMetadataFutureEpochShare := saveShareWithRandomKey(t, ns, &ssvtypes.SSVShare{
		Share:           *spectestingutils.TestingShare(ks, spectestingutils.TestingValidatorIndex),
		Status:          eth2apiv1.ValidatorStatePendingQueued,
		ActivationEpoch: activationEpoch + 100,
		ExitEpoch:       exitEpoch,
		Liquidated:      false,
	})

	noMetadataShare := saveShareWithRandomKey(t, ns, &ssvtypes.SSVShare{
		Share:      *spectestingutils.TestingShare(ks, spectestingutils.TestingValidatorIndex),
		Liquidated: false,
	})

	return shareSet{
		active:                        activeShare,
		liquidated:                    liquidatedShare,
		inactive:                      inactiveShare,
		nonUpdatedMetadata:            nonUpdatedMetadataShare,
		nonUpdatedMetadataFutureEpoch: nonUpdatedMetadataFutureEpochShare,
		noMetadata:                    noMetadataShare,
	}
}

// saveShareWithRandomKey assigns share a fresh random validator public key, persists it, and returns it.
func saveShareWithRandomKey(t *testing.T, ns storage.Storage, share *ssvtypes.SSVShare) *ssvtypes.SSVShare {
	sk, err := eth2types.GenerateBLSPrivateKey()
	require.NoError(t, err)
	copy(share.ValidatorPubKey[:], sk.PublicKey().Marshal())
	require.NoError(t, ns.Shares().Save(nil, share))
	return share
}

func generateSignedMessage(
	ks *spectestingutils.TestKeySet,
	identifier spectypes.MessageID,
	slot phase0.Slot,
	opts ...func(message *specqbft.Message),
) *spectypes.SignedSSVMessage {
	fullData := spectestingutils.TestingQBFTFullData
	height := specqbft.Height(slot)

	qbftMessage := &specqbft.Message{
		MsgType:    specqbft.ProposalMsgType,
		Height:     height,
		Round:      specqbft.FirstRound,
		Identifier: identifier[:],
		Root:       sha256.Sum256(fullData),

		RoundChangeJustification: [][]byte{},
		PrepareJustification:     [][]byte{},
	}

	for _, opt := range opts {
		opt(qbftMessage)
	}

	signedSSVMessage := spectestingutils.SignQBFTMsg(ks.OperatorKeys[1], 1, qbftMessage)
	signedSSVMessage.FullData = fullData

	return signedSSVMessage
}

func generateMultiSignedMessage(
	ks *spectestingutils.TestKeySet,
	identifier spectypes.MessageID,
	slot phase0.Slot,
	opts ...func(message *specqbft.Message),
) *spectypes.SignedSSVMessage {
	fullData := spectestingutils.TestingQBFTFullData
	height := specqbft.Height(slot)

	qbftMessage := &specqbft.Message{
		MsgType:    specqbft.CommitMsgType,
		Height:     height,
		Round:      specqbft.FirstRound,
		Identifier: identifier[:],
		Root:       sha256.Sum256(fullData),

		RoundChangeJustification: [][]byte{},
		PrepareJustification:     [][]byte{},
	}

	for _, opt := range opts {
		opt(qbftMessage)
	}

	signedSSVMessage := spectestingutils.MultiSignQBFTMsg(
		[]*rsa.PrivateKey{ks.OperatorKeys[1], ks.OperatorKeys[2], ks.OperatorKeys[3]},
		[]spectypes.OperatorID{1, 2, 3},
		qbftMessage,
	)
	signedSSVMessage.FullData = fullData

	return signedSSVMessage
}

var generateRandaoMsg = func(
	sk *bls.SecretKey,
	id spectypes.OperatorID,
	epoch phase0.Epoch,
	slot phase0.Slot,
) *spectypes.PartialSignatureMessages {
	signer := spectestingutils.NewTestingKeyManager()
	beacon := spectestingutils.NewTestingBeaconNode()
	d, _ := beacon.DomainData(epoch, spectypes.DomainRandao)
	signed, root, _ := signer.SignBeaconObject(spectypes.SSZUint64(epoch), d, sk.GetPublicKey().Serialize(), spectypes.DomainRandao)

	msgs := spectypes.PartialSignatureMessages{
		Type:     spectypes.RandaoPartialSig,
		Slot:     slot,
		Messages: []*spectypes.PartialSignatureMessage{},
	}
	msgs.Messages = append(msgs.Messages, &spectypes.PartialSignatureMessage{
		PartialSignature: signed[:],
		SigningRoot:      root,
		Signer:           id,
		ValidatorIndex:   spectestingutils.TestingValidatorIndex,
	})

	return &msgs
}

// expectedCommitteeTopic returns the pubsub topic a committee message is expected to arrive
// on for the fork active at the given slot, mirroring p2pNetwork.BroadcastAtSlot / validateTopicAtSlot.
func expectedCommitteeTopic(netCfg *networkconfig.Network, committeeInfo CommitteeInfo, slot phase0.Slot) string {
	if netCfg.BooleForkAtSlot(slot) {
		return commons.BooleTopic(netCfg.SSV.Name, commons.BooleCommitteeSubnet(committeeInfo.committee))
	}
	return commons.GetTopicFullName(commons.CommitteeTopicID(committeeInfo.committeeID)[0])
}

// buildBooleProposal builds a first-round QBFT proposal for the given message ID, signed by
// the fork-aware round-robin leader for that height. Post-fork proposals must be leader-signed,
// and the leader is not necessarily operator 1 (which generateSignedMessage hardcodes).
func buildBooleProposal(
	netCfg *networkconfig.Network,
	ks *spectestingutils.TestKeySet,
	committee []spectypes.OperatorID,
	msgID spectypes.MessageID,
	slot phase0.Slot,
) *spectypes.SignedSSVMessage {
	qbftMessage := &specqbft.Message{
		MsgType:                  specqbft.ProposalMsgType,
		Height:                   specqbft.Height(slot),
		Round:                    specqbft.FirstRound,
		Identifier:               msgID[:],
		Root:                     sha256.Sum256(spectestingutils.TestingQBFTFullData),
		RoundChangeJustification: [][]byte{},
		PrepareJustification:     [][]byte{},
	}
	leader := qbft.RoundRobinProposer(specqbft.Height(slot), specqbft.FirstRound, committee, netCfg)
	signedSSVMessage := spectestingutils.SignQBFTMsg(ks.OperatorKeys[leader], leader, qbftMessage)
	signedSSVMessage.FullData = spectestingutils.TestingQBFTFullData
	return signedSSVMessage
}

// buildProposalWithRealLeader is like buildBooleProposal but fork-agnostic: it resolves the
// leader via qbft.Proposer, which itself dispatches on netCfg.BooleForkAtSlot(slot), so it is
// safe to use both pre- and post-fork. Unlike generateSignedMessage (which hardcodes operator 1
// as signer), this must be used whenever the height isn't guaranteed to put operator 1 in the
// leader seat - e.g. at a slot derived from the wall-clock current epoch.
func buildProposalWithRealLeader(
	netCfg *networkconfig.Network,
	ks *spectestingutils.TestKeySet,
	committee []spectypes.OperatorID,
	msgID spectypes.MessageID,
	slot phase0.Slot,
) *spectypes.SignedSSVMessage {
	qbftMessage := &specqbft.Message{
		MsgType:                  specqbft.ProposalMsgType,
		Height:                   specqbft.Height(slot),
		Round:                    specqbft.FirstRound,
		Identifier:               msgID[:],
		Root:                     sha256.Sum256(spectestingutils.TestingQBFTFullData),
		RoundChangeJustification: [][]byte{},
		PrepareJustification:     [][]byte{},
	}
	leader := qbft.Proposer(specqbft.Height(slot), specqbft.FirstRound, committee, netCfg)
	signedSSVMessage := spectestingutils.SignQBFTMsg(ks.OperatorKeys[leader], leader, qbftMessage)
	signedSSVMessage.FullData = spectestingutils.TestingQBFTFullData
	return signedSSVMessage
}

// A panic in validation is recovered, dropping the message as IGNORE. It is logged at error with its stack, at
// most once per panicLogInterval; the next log counts the panics left unlogged in between.
func TestValidate_RecoversFromPanic(t *testing.T) {
	ctrl := gomock.NewController(t)

	validatorStore := mocks.NewMockValidatorStore(ctrl)
	validatorStore.EXPECT().Committee(gomock.Any()).DoAndReturn(func(spectypes.CommitteeID) (*registrystorage.Committee, bool) {
		panic("boom")
	}).Times(3)
	operators := mocks.NewMockOperators(ctrl)
	operators.EXPECT().OperatorsExist(gomock.Any(), gomock.Any()).Return(true, nil).AnyTimes()

	core, logs := observer.New(zapcore.DebugLevel)
	netCfg := networkconfig.TestNetwork
	validator := New(netCfg, validatorStore, operators, dutystore.New(), signatureverifier.NewMockSignatureVerifier(ctrl), WithLogger(zap.New(core))).(*messageValidator)

	ks := spectestingutils.Testing4SharesSet()
	msgID := ssvtestingutils.NewMsgID(netCfg.DomainType, make([]byte, 48), spectypes.RoleCommittee)
	encoded, err := generateSignedMessage(ks, msgID, netCfg.EstimatedCurrentSlot()).Encode()
	require.NoError(t, err)
	topic := "ssv.v2.0"
	pmsg := &pubsub.Message{Message: &pspb.Message{Data: encoded, Topic: &topic}}

	peerID, err := libp2ptest.RandPeerID()
	require.NoError(t, err)

	validate := func() {
		require.NotPanics(t, func() {
			require.Equal(t, pubsub.ValidationIgnore, validator.Validate(context.Background(), peerID, pmsg))
		})
	}
	panicLogs := func() []observer.LoggedEntry {
		return logs.FilterMessage("recovered from panic in message validation").All()
	}

	validate()
	require.Len(t, panicLogs(), 1)
	entry := panicLogs()[0]
	require.Equal(t, zapcore.ErrorLevel, entry.Level)
	require.Equal(t, "boom", entry.ContextMap()["panic"])
	require.Contains(t, entry.ContextMap()["stack"], "getCommitteeAndValidatorIndices", "stack must lead to the panic site")
	require.Equal(t, uint64(0), entry.ContextMap()["panics_not_logged"])

	validate()
	require.Len(t, panicLogs(), 1, "a panic within panicLogInterval of the last log is not logged")

	validator.lastPanicLog = validator.lastPanicLog.Add(-panicLogInterval)
	validate()
	require.Len(t, panicLogs(), 2)
	require.Equal(t, uint64(1), panicLogs()[1].ContextMap()["panics_not_logged"])
}

// A panic while the per-message lock is held, here from signature verification, leaves the lock released: the
// next message with the same ID is validated, not blocked. The panic comes before any state is recorded, so the
// same message is still new to validation and is accepted.
func TestValidate_RecoversFromPanicUnderMessageLock(t *testing.T) {
	ctrl := gomock.NewController(t)

	committee := []spectypes.OperatorID{1, 2, 3, 4}
	validatorStore := mocks.NewMockValidatorStore(ctrl)
	validatorStore.EXPECT().Committee(gomock.Any()).DoAndReturn(func(id spectypes.CommitteeID) (*registrystorage.Committee, bool) {
		return &registrystorage.Committee{ID: id, Operators: committee, Indices: []phase0.ValidatorIndex{spectestingutils.TestingValidatorIndex}}, true
	}).AnyTimes()
	operators := mocks.NewMockOperators(ctrl)
	operators.EXPECT().OperatorsExist(gomock.Any(), gomock.Any()).Return(true, nil).AnyTimes()
	verifier := signatureverifier.NewMockSignatureVerifier(ctrl)

	netCfg := networkconfig.TestNetwork
	validator := New(netCfg, validatorStore, operators, dutystore.New(), verifier).(*messageValidator)

	// A committee post-consensus partial signature for the current slot passes every check up to signature
	// verification at any point in the slot, as Validate reads the wall clock.
	slot := netCfg.EstimatedCurrentSlot()
	msgID := ssvtestingutils.NewMsgID(netCfg.DomainTypeAtSlot(slot), make([]byte, 48), spectypes.RoleCommittee)
	data, err := (&spectypes.PartialSignatureMessages{
		Type: spectypes.PostConsensusPartialSig,
		Slot: slot,
		Messages: []*spectypes.PartialSignatureMessage{{
			PartialSignature: bytes.Repeat([]byte{0xBB}, 96),
			SigningRoot:      [32]byte{1},
			Signer:           committee[0],
			ValidatorIndex:   spectestingutils.TestingValidatorIndex,
		}},
	}).Encode()
	require.NoError(t, err)
	encoded, err := (&spectypes.SignedSSVMessage{
		OperatorIDs: []spectypes.OperatorID{committee[0]},
		Signatures:  [][]byte{bytes.Repeat([]byte{0xAA}, rsaSignatureSize)},
		SSVMessage:  &spectypes.SSVMessage{MsgType: spectypes.SSVPartialSignatureMsgType, MsgID: msgID, Data: data},
	}).Encode()
	require.NoError(t, err)
	committeeInfo, err := validator.getCommitteeAndValidatorIndices(msgID)
	require.NoError(t, err)
	topic := expectedCommitteeTopic(netCfg, committeeInfo, slot)
	pmsg := &pubsub.Message{Message: &pspb.Message{Data: encoded, Topic: &topic}}

	peerID, err := libp2ptest.RandPeerID()
	require.NoError(t, err)

	var lockHeld bool
	gomock.InOrder(
		verifier.EXPECT().VerifySignature(gomock.Any(), gomock.Any(), gomock.Any()).DoAndReturn(
			func(spectypes.OperatorID, *spectypes.SSVMessage, []byte) error {
				if lock := validator.getValidationLock(msgID); lock.TryLock() {
					lock.Unlock()
				} else {
					lockHeld = true
				}
				panic("boom")
			}),
		verifier.EXPECT().VerifySignature(gomock.Any(), gomock.Any(), gomock.Any()).Return(nil),
	)

	require.Equal(t, pubsub.ValidationIgnore, validator.Validate(context.Background(), peerID, pmsg))
	require.True(t, lockHeld, "the panic must come while the per-message lock is held")

	result := make(chan pubsub.ValidationResult, 1)
	go func() { result <- validator.Validate(context.Background(), peerID, pmsg) }()
	select {
	case r := <-result:
		require.Equal(t, pubsub.ValidationAccept, r)
	case <-time.After(5 * time.Second):
		t.Fatal("the next message with the same ID blocked on the per-message lock")
	}
}
