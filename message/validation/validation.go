// Package validation provides functions and structures for validating messages.
package validation

// validator.go contains main code for validation and most of the rule checks.

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"sync"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/jellydator/ttlcache/v3"
	pubsub "github.com/libp2p/go-libp2p-pubsub"
	"github.com/libp2p/go-libp2p/core/peer"
	"go.uber.org/zap"
	"tailscale.com/util/singleflight"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/message/signatureverifier"
	"github.com/ssvlabs/ssv/network/commons"
	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability/log/fields"
	"github.com/ssvlabs/ssv/operator/duties/dutystore"
	"github.com/ssvlabs/ssv/protocol/v2/ssv/queue"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	registrystorage "github.com/ssvlabs/ssv/registry/storage"
	"github.com/ssvlabs/ssv/storage/basedb"
)

// MessageValidator defines methods for validating pubsub messages.
type MessageValidator interface {
	ValidatorForTopic(topic string) func(ctx context.Context, p peer.ID, pmsg *pubsub.Message) pubsub.ValidationResult
	Validate(ctx context.Context, p peer.ID, pmsg *pubsub.Message) pubsub.ValidationResult
	// SetSelfPID records this node's own libp2p peer ID so the validator can recognize the messages
	// it publishes itself (gossipsub validates outbound messages locally). It does not bypass
	// validation — it only affects how self-discards are logged. Call once during setup, before
	// validation begins.
	SetSelfPID(pid peer.ID)
}

// operators defines the minimal interface needed for validation
type operators interface {
	OperatorsExist(r basedb.Reader, ids []spectypes.OperatorID) (bool, error)
}

// validatorStore defines the minimal interface needed for validation
type validatorStore interface {
	Validator(pubKey []byte) (*ssvtypes.SSVShare, bool)
	Committee(id spectypes.CommitteeID) (*registrystorage.Committee, bool)
}

type messageValidator struct {
	logger         *zap.Logger
	netCfg         *networkconfig.Network
	validatorStore validatorStore
	operators      operators
	dutyStore      *dutystore.Store

	signatureVerifier signatureverifier.SignatureVerifier // TODO: use spectypes.SignatureVerifier

	// validationLockCache is a map of locks (SSV message ID -> lock) to ensure messages with
	// the same ID apply any state modifications (during message validation - which is not
	// stateless) in an isolated synchronized manner with respect to each other.
	validationLockCache *ttlcache.Cache[spectypes.MessageID, *sync.Mutex]
	// validationLocksInflight helps us prevent generating 2 different validation locks
	// for messages that must lock on the same lock (messages with the same ID) when undergoing
	// validation (that validation is not stateless - it often requires messageValidator to
	// update some state).
	validationLocksInflight singleflight.Group[spectypes.MessageID, *sync.Mutex]
	// states keeps track of signers(individual runners, of which every operator has multiple) per validator.
	// It has no capacity limit: entries are cached only after a verified operator signature for a known
	// validator or committee, so its key space is bounded by (validator or committee, role, domain) on
	// subscribed subnets. The TTL is sliding: every lookup or store of an entry restarts it (a message
	// that reaches the lookup refreshes it even if its signature then fails), so an entry expires after
	// a full TTL without one. An LRU cap could evict live dedup state.
	states *ttlcache.Cache[spectypes.MessageID, *ValidatorState]

	selfPID    peer.ID
	selfAccept bool

	// panicLogMu guards lastPanicLog and panicsNotLogged, which rate-limit logRecoveredPanic.
	panicLogMu      sync.Mutex
	lastPanicLog    time.Time
	panicsNotLogged uint64
}

// New returns a new MessageValidator with the given network configuration and options.
// It starts a goroutine that cleans up the state.
func New(
	netCfg *networkconfig.Network,
	validatorStore validatorStore,
	operators operators,
	dutyStore *dutystore.Store,
	signatureVerifier signatureverifier.SignatureVerifier,
	opts ...Option,
) MessageValidator {
	mv := &messageValidator{
		logger:              zap.NewNop(),
		netCfg:              netCfg,
		validationLockCache: ttlcache.New[spectypes.MessageID, *sync.Mutex](),
		validatorStore:      validatorStore,
		operators:           operators,
		dutyStore:           dutyStore,
		signatureVerifier:   signatureVerifier,
	}

	ttl := time.Duration(mv.maxStoredSlots()) * netCfg.SlotDuration // #nosec G115 -- amount of slots cannot exceed int64
	mv.states = ttlcache.New(
		ttlcache.WithTTL[spectypes.MessageID, *ValidatorState](ttl),
	)

	for _, opt := range opts {
		opt(mv)
	}

	// Start automatic expired item deletion for validationLockCache.
	go mv.validationLockCache.Start()
	// Start automatic expired item deletion for states.
	go mv.states.Start()

	return mv
}

func (mv *messageValidator) SetSelfPID(pid peer.ID) {
	mv.selfPID = pid
}

// isSelfPeer reports whether peerID is this node's own peer — i.e. a message we are publishing
// ourselves, which gossipsub routes through validation with peerID set to our host ID.
func (mv *messageValidator) isSelfPeer(peerID peer.ID) bool {
	return mv.selfPID != "" && peerID == mv.selfPID
}

// ValidatorForTopic returns a validation function for the given topic.
// This function can be used to validate messages within the libp2p pubsub framework.
func (mv *messageValidator) ValidatorForTopic(_ string) func(ctx context.Context, p peer.ID, pmsg *pubsub.Message) pubsub.ValidationResult {
	return mv.Validate
}

// Validate validates the given pubsub message.
// Depending on the outcome, it will return one of the pubsub validation results (Accept, Ignore, or Reject).
func (mv *messageValidator) Validate(ctx context.Context, peerID peer.ID, pmsg *pubsub.Message) (result pubsub.ValidationResult) {
	// Pubsub calls validators without a recover. A message whose validation panics is dropped as IGNORE: the
	// panic is our bug, not evidence against the peer.
	defer func() {
		if r := recover(); r != nil {
			mv.logRecoveredPanic(r, peerID, pmsg.GetTopic())
			recordIgnoredMessage(ctx, spectypes.RoleUnknown, validationPanicReason)
			result = pubsub.ValidationIgnore
		}
	}()

	if mv.selfAccept && peerID == mv.selfPID {
		return mv.validateSelf(pmsg)
	}

	if err := ctx.Err(); err != nil {
		return mv.handleValidationError(ctx, peerID, pmsg.GetTopic(), nil, err, time.Now())
	}

	validationStart := time.Now()

	// Deferred before handlePubsubMessage runs, so a message whose validation panics is timed too.
	var decodedMessage *queue.SSVMessage
	defer func() {
		recordMessageDuration(ctx, messageRole(decodedMessage), time.Since(validationStart))
	}()

	decodedMessage, err := mv.handlePubsubMessage(ctx, pmsg, validationStart)
	if err != nil {
		return mv.handleValidationError(ctx, peerID, pmsg.GetTopic(), decodedMessage, err, validationStart)
	}

	pmsg.ValidatorData = decodedMessage

	return mv.handleValidationSuccess(ctx, decodedMessage)
}

// panicLogInterval is the minimum time between recovered-panic logs.
const panicLogInterval = time.Minute

// logRecoveredPanic logs a panic recovered in Validate with the stack it was raised on, at most once per
// panicLogInterval; each log counts the panics skipped since the previous one.
func (mv *messageValidator) logRecoveredPanic(r any, peerID peer.ID, topic string) {
	mv.panicLogMu.Lock()
	if time.Since(mv.lastPanicLog) < panicLogInterval {
		mv.panicsNotLogged++
		mv.panicLogMu.Unlock()
		return
	}
	mv.lastPanicLog = time.Now()
	notLogged := mv.panicsNotLogged
	mv.panicsNotLogged = 0
	mv.panicLogMu.Unlock()

	mv.logger.Error("recovered from panic in message validation",
		zap.Any("panic", r),
		zap.Stack("stack"),
		zap.Uint64("panics_not_logged", notLogged),
		fields.PeerID(peerID),
		fields.Topic(topic),
	)
}

func messageRole(decodedMessage *queue.SSVMessage) spectypes.RunnerRole {
	if decodedMessage == nil || decodedMessage.SSVMessage == nil {
		return spectypes.RoleUnknown
	}
	return decodedMessage.SSVMessage.GetID().GetRoleType()
}

func (mv *messageValidator) handlePubsubMessage(ctx context.Context, pMsg *pubsub.Message, receivedAt time.Time) (*queue.SSVMessage, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if err := mv.validatePubSubMessage(pMsg); err != nil {
		return nil, err
	}

	signedSSVMessage, err := mv.decodeSignedSSVMessage(pMsg)
	if err != nil {
		return nil, err
	}

	return mv.handleSignedSSVMessage(ctx, signedSSVMessage, pMsg.GetTopic(), pMsg.ReceivedFrom, receivedAt)
}

func (mv *messageValidator) handleSignedSSVMessage(
	ctx context.Context,
	signedSSVMessage *spectypes.SignedSSVMessage,
	topic string,
	receivedFrom peer.ID,
	receivedAt time.Time,
) (*queue.SSVMessage, error) {
	decodedMessage := &queue.SSVMessage{
		SignedSSVMessage: signedSSVMessage,
	}

	if err := ctx.Err(); err != nil {
		return decodedMessage, err
	}

	if err := mv.validateSignedSSVMessage(signedSSVMessage); err != nil {
		return decodedMessage, err
	}

	decodedMessage.SSVMessage = signedSSVMessage.SSVMessage

	if err := mv.validateSSVMessage(signedSSVMessage.SSVMessage); err != nil {
		return decodedMessage, err
	}
	if err := mv.validateDomainAllowlist(signedSSVMessage.SSVMessage.GetID()); err != nil {
		return decodedMessage, err
	}

	committeeInfo, err := mv.getCommitteeAndValidatorIndices(signedSSVMessage.SSVMessage.GetID())
	if err != nil {
		return decodedMessage, err
	}

	if err := mv.belongsToCommittee(signedSSVMessage.OperatorIDs, committeeInfo.committee); err != nil {
		return decodedMessage, err
	}

	if err := ctx.Err(); err != nil {
		return decodedMessage, err
	}

	switch signedSSVMessage.SSVMessage.MsgType {
	case spectypes.SSVConsensusMsgType:
		consensusMessage, err := mv.validateConsensusMessage(ctx, signedSSVMessage, committeeInfo, topic, receivedFrom, receivedAt)
		decodedMessage.Body = consensusMessage
		if err != nil {
			return decodedMessage, err
		}

	case spectypes.SSVPartialSignatureMsgType:
		partialSignatureMessages, err := mv.validatePartialSignatureMessage(ctx, signedSSVMessage, committeeInfo, topic, receivedFrom, receivedAt)
		decodedMessage.Body = partialSignatureMessages
		if err != nil {
			return decodedMessage, err
		}

	default:
		return decodedMessage, fmt.Errorf("unreachable: message type assertion should have been done")
	}

	return decodedMessage, nil
}

// validateDomainAllowlist enforces that the message domain matches either the current (Alan) or
// next (Boole) fork domain. This is a cheap pre-decode allowlist; the exact per-slot domain is
// enforced by validateDomainAtSlot once the message slot is known (see consensus/partial validation).
func (mv *messageValidator) validateDomainAllowlist(msgID spectypes.MessageID) error {
	msgDomain := msgID.GetDomain()
	currentDomain := mv.netCfg.DomainType[:]
	nextDomain := mv.netCfg.NextDomainType[:]
	if !bytes.Equal(msgDomain, currentDomain) && !bytes.Equal(msgDomain, nextDomain) {
		err := ErrWrongDomain
		err.got = hex.EncodeToString(msgDomain)
		err.want = fmt.Sprintf("%s or %s", hex.EncodeToString(currentDomain), hex.EncodeToString(nextDomain))
		return err
	}

	return nil
}

// validateTopicAtSlot enforces that the message arrived on the topic that matches the
// committee's subnet for the fork active at the given slot. The expected topic strings
// mirror the publish side (p2pNetwork.BroadcastAtSlot) exactly.
func (mv *messageValidator) validateTopicAtSlot(committeeInfo CommitteeInfo, topic string, slot phase0.Slot) error {
	var expectedTopic string
	if mv.netCfg.BooleForkAtSlot(slot) {
		expectedTopic = commons.BooleTopic(mv.netCfg.SSV.Name, committeeInfo.subnet)
	} else {
		// SubnetTopicID(committeeInfo.subnetAlan) == CommitteeTopicID(cid)[0], which is what
		// BroadcastAtSlot publishes on the Alan side, so the full names byte-match.
		expectedTopic = commons.GetTopicFullName(commons.SubnetTopicID(committeeInfo.subnetAlan))
	}

	// Rule: Check if message was sent in the correct topic
	if expectedTopic != topic {
		e := ErrIncorrectTopic
		e.got = fmt.Sprintf("%v @ %v", topic, slot)
		e.want = expectedTopic
		return e
	}

	return nil
}

// validateDomainAtSlot enforces that the message domain matches the fork active at the
// given slot (Alan before the Boole fork, Boole after).
func (mv *messageValidator) validateDomainAtSlot(msgID spectypes.MessageID, slot phase0.Slot) error {
	expectedDomain := mv.netCfg.DomainTypeAtSlot(slot)
	if msgDomain := msgID.GetDomain(); !bytes.Equal(msgDomain, expectedDomain[:]) {
		err := ErrWrongDomain
		err.got = hex.EncodeToString(msgDomain)
		err.want = hex.EncodeToString(expectedDomain[:])
		return err
	}

	return nil
}

func (mv *messageValidator) getValidationLock(key spectypes.MessageID) *sync.Mutex {
	lock, _, _ := mv.validationLocksInflight.Do(key, func() (*sync.Mutex, error) {
		cachedLock := mv.validationLockCache.Get(key)
		if cachedLock != nil {
			return cachedLock.Value(), nil
		}

		lock := &sync.Mutex{}

		// validationLockTTL specifies how much time a particular validation lock is meant to
		// live. It must be large enough for validation lock to never expire while we still are
		// expecting to process messages targeting that same validation lock. For a message
		// that will get rejected due to being stale (even after acquiring some validation lock)
		// it doesn't matter which exact lock will get acquired (because no state updates will
		// be allowed to take place).
		// 2 epoch duration is a safe TTL to use - message validation will reject processing
		// for any message older than that.
		mv.validationLockCache.Set(key, lock, 2*mv.netCfg.EpochDuration())

		return lock, nil
	})
	return lock
}

func (mv *messageValidator) getCommitteeAndValidatorIndices(msgID spectypes.MessageID) (CommitteeInfo, error) {
	if mv.committeeRole(msgID.GetRoleType()) {
		// TODO: add metrics and logs for committee role
		committeeID := spectypes.CommitteeID(msgID.GetDutyExecutorID()[16:])

		// Rule: Cluster does not exist
		committee, exists := mv.validatorStore.Committee(committeeID) // TODO: consider passing whole duty executor ID
		if !exists {
			e := ErrNonExistentCommitteeID
			e.got = hex.EncodeToString(committeeID[:])
			return CommitteeInfo{}, e
		}

		// Defensive assertion, currently unreachable: every stored committee is built from at
		// least one share and Indices is share-cardinality (one entry per share, with a zero
		// placeholder for shares awaiting beacon metadata — see storage.Committee.Indices),
		// while removal of the last share deletes the committee entirely. If this ever fires,
		// a buildCommittee refactor made it live, and it rejects every message for a committee
		// that is mid-metadata-sync.
		if len(committee.Indices) == 0 {
			return CommitteeInfo{}, ErrNoValidators
		}

		return newCommitteeInfo(committeeID, committee.Operators, committee.Indices, committee.BooleCommitteeSubnet(), committee.AlanCommitteeSubnet()), nil
	}

	share, exists := mv.validatorStore.Validator(msgID.GetDutyExecutorID())
	if !exists {
		e := ErrUnknownValidator
		e.got = hex.EncodeToString(msgID.GetDutyExecutorID())
		return CommitteeInfo{}, e
	}

	// Rule: If validator is liquidated
	if share.Liquidated {
		return CommitteeInfo{}, ErrValidatorLiquidated
	}

	if !share.HasBeaconMetadata() {
		return CommitteeInfo{}, ErrNoShareMetadata
	}

	// Rule: If validator is not active
	if !share.IsAttesting(mv.netCfg.EstimatedCurrentEpoch()) {
		e := ErrValidatorNotAttesting
		e.got = share.Status.String()
		return CommitteeInfo{}, e
	}

	operators := make([]spectypes.OperatorID, 0, len(share.Committee))
	for _, c := range share.Committee {
		operators = append(operators, c.Signer)
	}

	indices := []phase0.ValidatorIndex{share.ValidatorIndex}
	return newCommitteeInfo(share.CommitteeID(), operators, indices, share.BooleCommitteeSubnet(), share.AlanCommitteeSubnet()), nil
}

func (mv *messageValidator) peekValidatorState(key spectypes.MessageID, committeeInfo CommitteeInfo) (*ValidatorState, bool) {
	if v := mv.states.Get(key); v != nil {
		// Since mv.states keeps track of validator-state per operator-runner, it is possible that validator
		// has changed the committee/operator-cluster that manages this validator such that the state stored
		// in mv.states under this key is no longer relevant ... and so we need re-initialize the cached-state
		// entry in mv.states map from scratch whenever we spot the committee ID change.
		if v.Value().committeeID == committeeInfo.committeeID {
			return v.Value(), true
		}
	}

	cs := &ValidatorState{
		committeeID:      committeeInfo.committeeID,
		operators:        make([]*OperatorState, len(committeeInfo.committee)),
		storedSlotCount:  mv.storedSlotCount(key.GetRoleType()),
		storedEpochCount: mv.storedEpochCount(key.GetRoleType()),
	}
	return cs, false
}

// storeValidatorState caches state under key for the role's TTL. Call it only after the message's signature
// verifies, with the validation lock for key held.
func (mv *messageValidator) storeValidatorState(key spectypes.MessageID, state *ValidatorState) {
	mv.states.Set(key, state, mv.stateTTL(key.GetRoleType()))
}

// stateTTL is how long a role's validation state outlives the last message that touched it: every read or
// write of the state restarts it. It must cover every message the state still gates, or the role's dedup and
// duty-count budgets reopen (SIP #94 §7). Proposer preferences arrive in sparse bursts yet stay acceptable from
// the epoch before their proposal slot until 2 slots after it, past the cache's default TTL, so their state
// lives for their slot ring's span plus a slot of margin. Every other role fits the default.
func (mv *messageValidator) stateTTL(role spectypes.RunnerRole) time.Duration {
	if role == spectypes.RoleProposerPreferences {
		return time.Duration(mv.storedSlotCount(role)+1) * mv.netCfg.SlotDuration // #nosec G115 -- slot counts are small
	}
	return ttlcache.DefaultTTL
}

// maxStoredSlots stores max amount of slots message validation stores.
func (mv *messageValidator) maxStoredSlots() uint64 {
	return mv.netCfg.SlotsPerEpoch + LateSlotAllowance
}

// storedSlotCount returns how many recent slots of per-signer state a role retains, so that every slot the role
// accepts at once has its own ring slot and per-slot dedup stays exact. Proposer preferences ride proposal slots
// across the proposer lookahead — through the end of the next epoch, so up to
// proposerPreferencesEarlyEpochs*SlotsPerEpoch-1 slots ahead at an epoch's first slot — and LateSlotAllowance
// behind. One more slot is spare: where the late and early margins together exceed a slot, as on short-slot
// devnets, an epoch's last slot already admits the epoch after next while still admitting LateSlotAllowance
// slots back. Every other role only ever sees roughly the current slot.
func (mv *messageValidator) storedSlotCount(role spectypes.RunnerRole) uint64 {
	if role == spectypes.RoleProposerPreferences {
		return proposerPreferencesEarlyEpochs*mv.netCfg.SlotsPerEpoch + LateSlotAllowance + 1
	}
	return mv.maxStoredSlots()
}

// storedEpochCount returns how many epochs of per-signer duty counts a role retains. Counts must live as
// long as any message they gate is acceptable (SIP #94 §7). Proposer preferences ride proposal slots through
// the next epoch and LateSlotAllowance slots behind, so their acceptable slots span the previous epoch's tail,
// the current epoch and the next — three consecutive epochs at any instant (the current, the next and the one
// after in the moments before an epoch turns). The roles with the long lateness TTL (maxStoredSlots: an epoch
// plus LateSlotAllowance) can still accept a slot two epochs back while the current epoch's arrive — three
// epochs. Every other role's TTL crosses at most one epoch boundary — two.
func (mv *messageValidator) storedEpochCount(role spectypes.RunnerRole) uint64 {
	switch role {
	case spectypes.RoleProposerPreferences:
		return proposerPreferencesEarlyEpochs + 1
	case spectypes.RoleCommittee, spectypes.RoleAggregatorCommittee, ssvtypes.RoleAggregator:
		return 3
	default:
		return 2
	}
}
