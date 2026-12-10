package runner

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/attestantio/go-eth2-client/spec/bellatrix"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"go.uber.org/zap"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability/log/fields"
	"github.com/ssvlabs/ssv/protocol/v2/blockchain/beacon"
	protocolp2p "github.com/ssvlabs/ssv/protocol/v2/p2p"
	"github.com/ssvlabs/ssv/protocol/v2/ssv"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
	registrystorage "github.com/ssvlabs/ssv/registry/storage"
	"github.com/ssvlabs/ssv/ssvsigner/ekm"
)

var _ Runner = (*ProposerPreferencesRunner)(nil)
var _ MultiSlotRunner = (*ProposerPreferencesRunner)(nil)

// ProposerPreferencesRunner is the registered proposer-preferences runner for a validator (SIP #94
// §5). Unlike the single-duty runners (PTC, validator registration, ...), a validator can hold several
// upcoming proposal slots in the lookahead at once, and because preference messages route by
// MessageID (validator + role, with the proposal slot carried inside the message) they all arrive
// here. A single per-(validator, role) runner state can only hold one slot, so this dispatches each
// proposal slot to its own proposerPreferencesSlotRunner; otherwise concurrently-emitted slots would
// overwrite or reject one another.
//
// The embedded BaseRunner provides only the static Runner surface (role, share, persistence); the
// per-slot sub-runners own the actual duty state, so HasRunningDuty is overridden to aggregate them.
type ProposerPreferencesRunner struct {
	*BaseRunner

	opts ProposerPreferencesRunnerOptions

	// builders is opts.Builders resolved once at construction and handed to every per-slot sub-runner:
	// the §5 signing round reads pre-decoded auth data.
	builders []gloas.ResolvedBuilderEntry

	// bySlot holds one sub-runner per concurrently-active proposal slot. Accessed only from the
	// validator's single message-processing goroutine.
	bySlot map[phase0.Slot]*proposerPreferencesSlotRunner

	// pending stashes every §5 partial-signature message by proposal slot so StartNewDuty can replay
	// it into a new (or replacement) sub-runner. Operators broadcast their §5 partial exactly once, at
	// their own emission tick, and those ticks skew across the committee (registration/event-sync
	// timing); a partial that arrives before the local duty (re)starts would otherwise be lost — the
	// sender does not re-broadcast, and message validation would drop a same-root re-broadcast as a
	// duplicate anyway. Bounded per slot (committee × distinct-root cap), pruned with evictPastSlots.
	// Accessed only from the validator's single message-processing goroutine.
	pending map[phase0.Slot][]*spectypes.PartialSignatureMessages
}

// maxPendingRootsPerSigner caps stashed partials per (slot, signer): the wire admits at most this
// many distinct §5-role signing roots — the preference budget plus the request-auth budget, the
// same shared constants message validation enforces.
const maxPendingRootsPerSigner = gloas.MaxProposerPreferencesDistinctRoots + gloas.MaxRequestAuthDistinctRoots

// ProposerPreferencesRunnerOptions bundles the dependencies required by NewProposerPreferencesRunner.
type ProposerPreferencesRunnerOptions struct {
	BaseRunnerOptions

	FeeRecipientProvider cutoffFeeRecipientProvider
	GasLimit             uint64

	// Builders is the cluster's direct-builder config (validated at startup): for each entry the slot
	// sub-runners additionally threshold-sign a BuilderRequestAuth per upcoming proposal slot. Empty
	// Entries disables the overlay entirely.
	Builders gloas.BuilderConfig
	// RequestAuthCache receives each reconstructed SignedBuilderRequestAuth for the §4 produce path.
	RequestAuthCache *ssv.RequestAuthCache
}

func NewProposerPreferencesRunner(opts ProposerPreferencesRunnerOptions) (Runner, error) {
	if len(opts.Share) != 1 {
		return nil, fmt.Errorf("must have one share")
	}

	// Resolve the builder config once per validator (see the builders field). Startup already validated it.
	resolved, err := gloas.ResolveBuilderConfig(opts.Builders)
	if err != nil {
		return nil, fmt.Errorf("resolve builder config: %w", err)
	}

	return &ProposerPreferencesRunner{
		BaseRunner: &BaseRunner{
			RunnerRoleType: spectypes.RoleProposerPreferences,
			NetworkConfig:  opts.NetworkConfig,
			Share:          opts.Share,
		},
		opts:     opts,
		builders: resolved.Entries,
		bySlot:   map[phase0.Slot]*proposerPreferencesSlotRunner{},
		pending:  map[phase0.Slot][]*spectypes.PartialSignatureMessages{},
	}, nil
}

func (r *ProposerPreferencesRunner) StartNewDuty(ctx context.Context, logger *zap.Logger, duty spectypes.Duty, quorum uint64) error {
	validatorDuty, err := validatorDutyFromDuty(duty)
	if err != nil {
		return err
	}

	r.evictPastSlots()

	// One sub-runner per proposal slot; a re-emission for the same slot (e.g. after a reorg, or an
	// indices-change re-emit) replaces the prior one so it freezes the current dependent_root. The
	// replaced incarnation is concluded so its outcome watcher doesn't report a false "stuck", and its
	// submitted preference carries over so an unchanged re-emission stays idempotent (no duplicate
	// broadcast or beacon-node submit; see executeDuty).
	slot := validatorDuty.DutySlot()
	sub := newProposerPreferencesSlotRunner(r.opts, r.builders)
	prev, replacing := r.bySlot[slot]
	if replacing {
		sub.submittedPreferences = prev.submittedPreferences
		sub.broadcastPreferences = prev.broadcastPreferences
		// The auth markers carry over too — roots are re-emission-invariant (see the field docs).
		sub.broadcastAuthRoots = prev.broadcastAuthRoots
		sub.reconstructedAuthRoots = prev.reconstructedAuthRoots
	}

	// The replacement takes the slot over once its duty is ASSIGNED — the same gate as the stash replay
	// below — whether or not its start then failed. A sub-runner that executed at all has run its
	// request-auth round (which never fails the duty) and, before signing, frozen a preference: the one it
	// built, or the one this slot already broadcast if it couldn't build one. So it still takes this slot's
	// partials, and a failed start is already this duty's recorded outcome. It freezes none only when the
	// preference is already submitted, or when it couldn't build one and this slot never broadcast one.
	// The rare start that fails before assignment leaves the prior incarnation in place, containers and
	// outcome intact. Either way the error goes back to the caller.
	startErr := sub.StartNewDuty(ctx, logger, duty, quorum)
	if !sub.hasDutyAssigned() {
		return startErr
	}
	if replacing && prev.hasDutyRunning() {
		prev.markDutyNotRequired() // superseded by the re-emission, not stuck
	}
	r.bySlot[slot] = sub

	// Replay the stashed partials for this proposal slot. Peers broadcast their §5-role partials
	// once, at their own emission tick, so they may predate this (re)start; the stash is the only
	// recovery path — there is no re-broadcast, and message validation would dedup one by signing
	// root anyway. A stashed preference partial that doesn't match the freshly frozen preference
	// fails signature verification inside the sub-runner and is skipped; a stashed request-auth
	// partial outside the freshly frozen auth-root set is skipped the same way.
	//
	// The gate is duty-ASSIGNED, not running or started cleanly: a re-emission that concluded
	// immediately (unchanged preference → not-required sets State.Succeeded) or failed after freezing
	// its roots still must replay auth partials into its fresh container, or a yet-unreconstructed
	// auth could never reach quorum again. Preference partials replayed into a concluded duty bounce
	// off the succeeded-gate harmlessly; the auth rounds have no such gate by design.
	for _, stashed := range r.pending[slot] {
		if err := sub.ProcessPreConsensus(ctx, logger, stashed); err != nil {
			logger.Debug("skipped stashed proposer-preferences partial on replay",
				fields.Slot(slot), zap.Error(err))
		}
	}
	return startErr
}

func (r *ProposerPreferencesRunner) ProcessPreConsensus(ctx context.Context, logger *zap.Logger, signedMsg *spectypes.PartialSignatureMessages) error {
	// The §5 duty runs two pre-consensus rounds, preference and request-auth. Reject any other type before
	// the stash, so it neither takes stash room nor reaches the preference path.
	if signedMsg.Type != spectypes.ProposerPreferencesPartialSig && signedMsg.Type != spectypes.RequestAuthPartialSig {
		return spectypes.NewError(spectypes.ProposerPreferencesUnexpectedPartialSigTypeErrorCode,
			fmt.Sprintf("unexpected pre-consensus partial signature type %d for proposer-preferences runner", signedMsg.Type))
	}

	// Stash every §5-role partial — preference and request-auth alike (bounded, deduplicated) — even
	// when a sub-runner exists: a later re-emission replaces the sub-runner and its containers, and
	// peers won't re-broadcast, so the stash is what re-seeds the replacement (see StartNewDuty). Past
	// slots go first, so whatever a peer sends, the stash never outgrows the lookahead.
	r.evictPastSlots()
	r.stashPending(signedMsg)

	sub, ok := r.bySlot[signedMsg.Slot]
	if !ok {
		// No sub-runner for this proposal slot: its duty hasn't started here yet (StartNewDuty replays the
		// stash above once it does), or its slot has passed (the stash goes with it). Neither is a failure for
		// the queue to retry or report.
		return nil
	}
	return sub.ProcessPreConsensus(ctx, logger, signedMsg)
}

// stashPending records a §5-role packet's partials for its proposal slot so StartNewDuty can replay them.
// Each entry is stashed as its own single-entry packet, skipping (signer, signing root) duplicates: the two
// message types sign under different domains, so one keyspace serves both. A slot's stash is capped at the
// committee size times the wire's combined per-signer distinct-root budget, so a full stash can only mean
// noise, and only slots in the lookahead are stashed at all (inLookahead).
func (r *ProposerPreferencesRunner) stashPending(signedMsg *spectypes.PartialSignatureMessages) {
	if signedMsg == nil || !r.inLookahead(signedMsg.Slot) {
		return
	}
	for _, msg := range signedMsg.Messages {
		r.stashEntry(signedMsg, msg)
	}
}

// stashEntry records one partial of a §5-role packet as a single-entry packet (see stashPending).
func (r *ProposerPreferencesRunner) stashEntry(packet *spectypes.PartialSignatureMessages, msg *spectypes.PartialSignatureMessage) {
	stash := r.pending[packet.Slot]
	for _, existing := range stash {
		e := existing.Messages[0]
		if e.Signer == msg.Signer && e.SigningRoot == msg.SigningRoot {
			return
		}
	}
	if len(stash) >= len(r.GetShare().Committee)*maxPendingRootsPerSigner {
		return
	}
	r.pending[packet.Slot] = append(stash, &spectypes.PartialSignatureMessages{
		Type:     packet.Type,
		Slot:     packet.Slot,
		Messages: []*spectypes.PartialSignatureMessage{msg},
	})
}

func (r *ProposerPreferencesRunner) ProcessConsensus(ctx context.Context, logger *zap.Logger, signedMsg *spectypes.SignedSSVMessage) error {
	return fmt.Errorf("no consensus phase for proposer preferences")
}

func (r *ProposerPreferencesRunner) ProcessPostConsensus(ctx context.Context, logger *zap.Logger, signedMsg *spectypes.PartialSignatureMessages) error {
	return fmt.Errorf("no post-consensus phase for proposer preferences")
}

// HasRunningDuty reports whether any proposal slot is still running (the embedded BaseRunner's own
// state is unused — the sub-runners hold the duties).
func (r *ProposerPreferencesRunner) HasRunningDuty() bool {
	for _, sub := range r.bySlot {
		if sub.HasRunningDuty() {
			return true
		}
	}
	return false
}

// ServesMultipleSlots implements MultiSlotRunner: one sub-runner per upcoming proposal slot, all live at once.
func (r *ProposerPreferencesRunner) ServesMultipleSlots() {}

// CurrentDutySlot reports no duty slot: with every upcoming proposal slot served at once, no single slot is
// "the current one" (see MultiSlotRunner).
func (r *ProposerPreferencesRunner) CurrentDutySlot() (phase0.Slot, bool) {
	return 0, false
}

// inLookahead reports whether a partial for proposal slot can still be of use here: the slot hasn't passed, and
// is no further out than preferences are broadcast for. A peer sending partials for any other slot can't grow
// the stash with them.
func (r *ProposerPreferencesRunner) inLookahead(slot phase0.Slot) bool {
	current := r.NetworkConfig.EstimatedCurrentSlot()
	return slot >= current &&
		r.NetworkConfig.EstimatedEpochAtSlot(slot) <= r.NetworkConfig.EstimatedEpochAtSlot(current)+networkconfig.MinSeedLookahead
}

// evictPastSlots drops sub-runners (and stashed partials) whose proposal slot has passed; the
// preference is moot once the proposal slot arrives, and convergence completes well before it. It runs
// when a duty starts and on every partial the dispatcher handles.
func (r *ProposerPreferencesRunner) evictPastSlots() {
	current := r.NetworkConfig.EstimatedCurrentSlot()
	for slot := range r.bySlot {
		if slot < current {
			delete(r.bySlot, slot)
		}
	}
	for slot := range r.pending {
		if slot < current {
			delete(r.pending, slot)
		}
	}
}

func (r *ProposerPreferencesRunner) GetNetwork() protocolp2p.Network { return r.opts.Network }

func (r *ProposerPreferencesRunner) GetBeaconNode() beacon.BeaconNode { return r.opts.Beacon }

func (r *ProposerPreferencesRunner) GetSigner() ekm.BeaconSigner { return r.opts.Signer }

func (r *ProposerPreferencesRunner) GetOperatorSigner() ssvtypes.OperatorSigner {
	return r.opts.OperatorSigner
}

// expectedPreConsensusRootsAndDomain / expectedPostConsensusRootsAndDomains / executeDuty are part of
// the Runner interface but run on the per-slot sub-runners, never the dispatcher.
func (r *ProposerPreferencesRunner) expectedPreConsensusRootsAndDomain() ([]spectypes.HashRoot, phase0.DomainType, error) {
	return nil, spectypes.DomainError, fmt.Errorf("proposer preferences dispatcher has no frozen preference")
}

func (r *ProposerPreferencesRunner) expectedPostConsensusRootsAndDomains(context.Context) ([]PostConsensusRoot, error) {
	return nil, fmt.Errorf("no post-consensus roots for proposer preferences")
}

func (r *ProposerPreferencesRunner) executeDuty(ctx context.Context, logger *zap.Logger, duty spectypes.Duty) error {
	return fmt.Errorf("proposer preferences dispatcher does not execute duties directly")
}

// Only the static BaseRunner is persisted; the per-slot sub-runners are transient (re-emitted by the
// duty handler).
func (r *ProposerPreferencesRunner) MarshalJSON() ([]byte, error) {
	type proposerPreferencesRunnerJSON struct {
		BaseRunner *BaseRunner `json:"BaseRunner"`
	}
	return json.Marshal(&proposerPreferencesRunnerJSON{BaseRunner: r.BaseRunner})
}

func (r *ProposerPreferencesRunner) UnmarshalJSON(data []byte) error {
	type proposerPreferencesRunnerJSON struct {
		BaseRunner *BaseRunner `json:"BaseRunner"`
	}
	aux := &proposerPreferencesRunnerJSON{}
	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}
	if aux.BaseRunner == nil {
		return fmt.Errorf("missing BaseRunner")
	}
	r.BaseRunner = aux.BaseRunner
	if r.bySlot == nil {
		r.bySlot = map[phase0.Slot]*proposerPreferencesSlotRunner{}
	}
	if r.pending == nil {
		r.pending = map[phase0.Slot][]*spectypes.PartialSignatureMessages{}
	}
	return nil
}

func (r *ProposerPreferencesRunner) Encode() ([]byte, error) {
	return json.Marshal(r)
}

func (r *ProposerPreferencesRunner) Decode(data []byte) error {
	return json.Unmarshal(data, r)
}

func (r *ProposerPreferencesRunner) GetRoot() ([32]byte, error) {
	marshaledRoot, err := r.Encode()
	if err != nil {
		return [32]byte{}, fmt.Errorf("could not encode ProposerPreferencesRunner: %w", err)
	}
	return sha256.Sum256(marshaledRoot), nil
}

var _ Runner = (*proposerPreferencesSlotRunner)(nil)

// proposerPreferencesSlotRunner runs the Gloas (ePBS) proposer-preferences duty for one proposal slot
// (SIP #94 §5), driven by ProposerPreferencesRunner (one per concurrently-active slot). Like the PTC
// runner it has no consensus or pre-consensus negotiation — each operator builds the preference from
// its own beacon node and a per-validator signature reconstructs only once a threshold of operators
// converged on byte-identical preferences (honest convergence, not consensus).
//
// duty.Slot is the proposal slot the preference targets, which is also the slot carried on the
// partial-signature message and the slot whose epoch fixes the signing domain — keeping all three in
// step with the base runner's slot checks. The duty executes (emits) earlier, near the current slot,
// so the message rides a future slot; permitting that is the message-validation layer's job.
type proposerPreferencesSlotRunner struct {
	*BaseRunner

	beacon               beacon.BeaconNode
	network              protocolp2p.Network
	signer               ekm.BeaconSigner
	operatorSigner       ssvtypes.OperatorSigner
	feeRecipientProvider cutoffFeeRecipientProvider
	gasLimit             uint64

	// proposerPreferences is the operator's frozen observation for this proposal slot: the preference
	// it built (including the dependent_root its own beacon node reported). Incoming partial signatures
	// are validated and aggregated against exactly this object's signing root; nil means the duty has
	// not executed yet.
	proposerPreferences *gloas.ProposerPreferences

	// submittedPreferences is the preference this proposal slot already submitted to the beacon node,
	// carried across sub-runner replacements by the dispatcher. executeDuty compares against it so a
	// re-emission that would rebuild the exact same preference (e.g. an indices-change re-emit under an
	// unchanged dependent_root) concludes as not-required instead of duplicating the gossip broadcast
	// (peers dedup it by signing root) and the beacon-node submit.
	submittedPreferences *gloas.ProposerPreferences

	// broadcastPreferences is the preference this proposal slot already broadcast a partial signature
	// for, carried across sub-runner replacements like submittedPreferences. It covers the in-flight
	// case (broadcast, quorum still converging): a re-emission that rebuilds it byte-identically, or
	// can't rebuild at all, keeps converging on it without re-signing — peers IGNORE an identical
	// re-broadcast as a repeated root (SIP #94 §7), so it could only spend bandwidth (issue #2934); the
	// dispatcher's stash replay re-seeds the replacement instead, our own first partial included.
	broadcastPreferences *gloas.ProposerPreferences

	// builders is the cluster's resolved direct-builder entry list: for each entry executeDuty freezes and
	// threshold-signs a BuilderRequestAuth{data, proposal_slot} alongside the §5 preference. Empty disables
	// the request-auth round entirely.
	builders         []gloas.ResolvedBuilderEntry
	requestAuthCache *ssv.RequestAuthCache

	// requestAuths maps each frozen BuilderRequestAuth's signing root to the object and its builders;
	// incoming RequestAuthPartialSig messages are admitted only against these roots. nil until the
	// duty executes here; empty when it executed but could freeze nothing (domain-fetch failure),
	// so peer partials hard-fail as unknown roots instead of burning queue retries — the
	// dispatcher stash keeps them for replay should a re-emission freeze successfully.
	requestAuths map[[32]byte]*frozenRequestAuth

	// requestAuthContainer collects request-auth partials separately from the preference round:
	// different signing domains cannot share the base pre-consensus round, and auth collection must
	// keep running after the preference concludes the duty.
	requestAuthContainer *ssv.PartialSigContainer

	// broadcastAuthRoots and reconstructedAuthRoots carry across sub-runner replacements like
	// broadcastPreferences: auth roots are re-emission-invariant, so a replacement must neither
	// re-broadcast a root already out (peers IGNORE the repeat, issue #2934) nor redo a
	// reconstruction its stash replay would re-reach quorum for.
	//
	// Both markers are in-memory: a restart mid-lookahead re-broadcasts every pending root, which peers
	// IGNORE as recorded (SIP #94 §7, issue #3016) — bandwidth, not a penalty. Persisting them would save
	// that traffic but also suppress the retry a peer that missed the original broadcast still needs.
	broadcastAuthRoots     map[[32]byte]struct{}
	reconstructedAuthRoots map[[32]byte]struct{}
}

func newProposerPreferencesSlotRunner(opts ProposerPreferencesRunnerOptions, builders []gloas.ResolvedBuilderEntry) *proposerPreferencesSlotRunner {
	return &proposerPreferencesSlotRunner{
		BaseRunner: &BaseRunner{
			RunnerRoleType: spectypes.RoleProposerPreferences,
			NetworkConfig:  opts.NetworkConfig,
			Share:          opts.Share,
		},

		beacon:                 opts.Beacon,
		network:                opts.Network,
		signer:                 opts.Signer,
		operatorSigner:         opts.OperatorSigner,
		feeRecipientProvider:   opts.FeeRecipientProvider,
		gasLimit:               opts.GasLimit,
		builders:               builders,
		requestAuthCache:       opts.RequestAuthCache,
		broadcastAuthRoots:     map[[32]byte]struct{}{},
		reconstructedAuthRoots: map[[32]byte]struct{}{},
	}
}

func (r *proposerPreferencesSlotRunner) StartNewDuty(ctx context.Context, logger *zap.Logger, duty spectypes.Duty, quorum uint64) error {
	validatorDuty, err := validatorDutyFromDuty(duty)
	if err != nil {
		return err
	}
	// Clear any prior observations; executeDuty re-freezes them, so a not-yet-executed duty stays nil.
	r.proposerPreferences = nil
	r.requestAuths = nil
	r.requestAuthContainer = ssv.NewPartialSigContainer(quorum)
	return r.baseStartNewNonBeaconDuty(ctx, logger, r, validatorDuty, quorum)
}

func (r *proposerPreferencesSlotRunner) ProcessPreConsensus(ctx context.Context, logger *zap.Logger, signedMsg *spectypes.PartialSignatureMessages) (err error) {
	if signedMsg.Type == spectypes.RequestAuthPartialSig {
		return r.processRequestAuthPartial(ctx, logger, signedMsg)
	}

	hasQuorum, roots, err := r.basePreConsensusMsgProcessing(ctx, logger, r, signedMsg)
	if err != nil {
		return fmt.Errorf("failed processing proposer preferences message: %w", err)
	}

	// hasQuorum is set only when a root just reached quorum.
	if !hasQuorum {
		return nil
	}

	// We have quorum and are committed to completing this duty here, so a failure below fails it, except a
	// recoverable reconstruct failure (see reconstructQuorumSig).
	defer func() {
		if err != nil && !isRecoverableReconstructError(err) {
			r.markDutyFailed(err)
		}
	}()

	if r.proposerPreferences == nil {
		return fmt.Errorf("reached quorum without frozen proposer preferences")
	}

	// only 1 root, verified in basePreConsensusMsgProcessing
	root := roots[0]
	signature, err := r.reconstructQuorumSig(r.State.PreConsensusContainer, root, r.GetShare(), "pre-consensus")
	if err != nil {
		return err
	}

	signed := &gloas.SignedProposerPreferences{
		Message:   r.proposerPreferences,
		Signature: signature,
	}
	if err := r.beacon.SubmitProposerPreferences(ctx, []*gloas.SignedProposerPreferences{signed}); err != nil {
		recordFailedSubmission(ctx, spectypes.BNRoleProposerPreferences)
		const errMsg = "could not submit proposer preferences"
		logger.Error(errMsg, fields.Slot(r.proposerPreferences.ProposalSlot), zap.Error(err))
		return fmt.Errorf("%s: %w", errMsg, err)
	}

	recordSuccessfulSubmission(ctx, 1, r.NetworkConfig.EstimatedEpochAtSlot(r.proposerPreferences.ProposalSlot), spectypes.BNRoleProposerPreferences)
	r.submittedPreferences = r.proposerPreferences
	r.markDutySucceeded()
	logger.Info("✔️ successfully submitted proposer preferences", fields.Slot(r.proposerPreferences.ProposalSlot))
	return nil
}

func (r *proposerPreferencesSlotRunner) ProcessConsensus(ctx context.Context, logger *zap.Logger, signedMsg *spectypes.SignedSSVMessage) error {
	return fmt.Errorf("no consensus phase for proposer preferences")
}

func (r *proposerPreferencesSlotRunner) ProcessPostConsensus(ctx context.Context, logger *zap.Logger, signedMsg *spectypes.PartialSignatureMessages) error {
	return fmt.Errorf("no post-consensus phase for proposer preferences")
}

func (r *proposerPreferencesSlotRunner) expectedPreConsensusRootsAndDomain() ([]spectypes.HashRoot, phase0.DomainType, error) {
	if r.proposerPreferences == nil {
		return nil, spectypes.DomainError, fmt.Errorf("no frozen proposer preferences")
	}
	return []spectypes.HashRoot{r.proposerPreferences}, phase0.DomainType(spectypes.DomainProposerPreferences), nil
}

func (r *proposerPreferencesSlotRunner) expectedPostConsensusRootsAndDomains(context.Context) ([]PostConsensusRoot, error) {
	return nil, fmt.Errorf("no post-consensus roots for proposer preferences")
}

func (r *proposerPreferencesSlotRunner) executeDuty(ctx context.Context, logger *zap.Logger, duty spectypes.Duty) error {
	validatorDuty, err := validatorDutyFromDuty(duty)
	if err != nil {
		return err
	}
	proposalSlot := validatorDuty.DutySlot()

	// The request-auth round rides every execution of the §5 duty, ahead of the preference logic so
	// none of its early-return paths can skip it; it never fails the duty.
	r.runRequestAuthRound(ctx, logger, validatorDuty, proposalSlot)

	preferences, err := r.buildProposerPreferences(ctx, logger, proposalSlot)
	switch {
	case err == nil:
		logger.Debug("built proposer preferences",
			fields.Slot(proposalSlot),
			zap.String("dependent_root", preferences.DependentRoot.String()),
			fields.FeeRecipient(preferences.FeeRecipient[:]),
			zap.Uint64("target_gas_limit", preferences.TargetGasLimit))
	case r.broadcastPreferences != nil:
		// A re-emission that can't rebuild keeps converging on the preference this slot already broadcast:
		// taking the slot over with nothing frozen would drop the partials gathered for it.
		logger.Warn("proposer preferences: could not rebuild preferences, keeping the one already broadcast",
			fields.Slot(proposalSlot), zap.Error(err))
		preferences = r.broadcastPreferences
	case errors.Is(err, registrystorage.ErrFeeRecipientEventsNotCovered):
		// Not a failure: this operator's contract events lag the cutoff, so it can't tell yet which fee
		// recipient its peers sign. The scheduler emits the slot again once the events are past the cutoff,
		// and that emission takes the slot over and signs. Until then the duty stays open with no preference
		// frozen: the request-auth round above went out, and peers' preference partials wait in the stash.
		logger.Info("proposer preferences not signed yet: contract events are not processed past the fee recipient cutoff",
			fields.Slot(proposalSlot), zap.Error(err))
		return nil
	case errors.Is(err, registrystorage.ErrFeeRecipientUnknown):
		// Not a failure either: the fee recipient history was rebuilt after a version that kept none processed
		// blocks, and the owner's value as of this cutoff is unknown. This operator abstains rather than sign a
		// value its peers may not. No later emission can change that, so the duty concludes; the request-auth
		// round above is unaffected.
		logger.Info("proposer preferences not signed: the fee recipient as of the cutoff is unknown after the history was rebuilt",
			fields.Slot(proposalSlot), zap.Error(err))
		r.markDutyNotRequired()
		return nil
	default:
		// Building hits the beacon node (dependent-root fetch) and validator config (fee recipient);
		// a failure there is operational, so record a failed duty to surface it in metrics.
		logger.Warn("proposer preferences failed: could not build preferences", fields.Slot(proposalSlot), zap.Error(err))
		r.markDutyFailed(err)
		return nil
	}

	if r.submittedPreferences != nil && *preferences == *r.submittedPreferences {
		// A re-emission rebuilt the exact preference this slot already submitted: nothing changed, so
		// re-signing it would only produce a duplicate broadcast (dropped by peers' signing-root dedup)
		// and a duplicate beacon-node submit. Conclude quietly.
		logger.Debug("proposer preferences unchanged since last successful submit; skipping re-emission",
			fields.Slot(proposalSlot))
		r.markDutyNotRequired()
		return nil
	}

	// Freeze the observation: peers' partial signatures are validated and aggregated against exactly
	// this object's signing root, so only operators that converged on identical preferences (same
	// dependent_root, fee recipient, gas limit) reach quorum.
	r.proposerPreferences = preferences

	if r.broadcastPreferences != nil && *preferences == *r.broadcastPreferences {
		// A prior incarnation of this slot already broadcast this exact preference (quorum still
		// converging): a re-broadcast is useless — peers stash the first copy and IGNORE the repeat as a
		// recorded root (SIP #94 §7, issue #2934). Keep the duty running so the stash replay (see
		// StartNewDuty) and live partials complete the quorum against the frozen preference above.
		logger.Debug("proposer preferences unchanged since last broadcast; skipping re-broadcast",
			fields.Slot(proposalSlot))
		return nil
	}

	msg, err := signBeaconObject(ctx, r, r.NetworkConfig, validatorDuty, preferences, proposalSlot, phase0.DomainType(spectypes.DomainProposerPreferences))
	if err != nil {
		return fmt.Errorf("could not sign proposer preferences: %w", err)
	}

	msgs := &spectypes.PartialSignatureMessages{
		Type:     spectypes.ProposerPreferencesPartialSig,
		Slot:     proposalSlot,
		Messages: []*spectypes.PartialSignatureMessage{msg},
	}

	if err := r.signAndBroadcastPartialSigMsgs(ctx, r.network, r.operatorSigner, r.GetShare().ValidatorPubKey, msgs); err != nil {
		return fmt.Errorf("could not sign/broadcast proposer preferences partial sig: %w", err)
	}
	r.broadcastPreferences = preferences
	return nil
}

// buildProposerPreferences assembles the preference for the proposal slot from this operator's own
// view: the target gas limit per proposerPreferencesGasLimit, the owner's fee recipient as of the proposal
// epoch's cutoff, and the dependent_root of the proposer duties for the proposal slot's epoch — the seed that
// fixed this proposal assignment (SIP #94 §5), fetched per-operator so convergence is over identical roots.
//
// The fee recipient is not the current one: operators process the contract's events at their own pace, so
// around an update they would sign different preferences and miss quorum, and gossip keeps only the first
// preference per (dependent_root, proposal_slot). The cutoff is a function of the proposal epoch, so every
// operator, and every re-emission for the slot, reads the same value; an update after it applies from the
// first epoch whose cutoff includes it. The read fails until the events are processed past the cutoff
// (ErrFeeRecipientEventsNotCovered): the scheduler emits the epoch when it is due whether or not they are, and
// once more when they are, so an operator that lags signs late rather than signing another value.
func (r *proposerPreferencesSlotRunner) buildProposerPreferences(ctx context.Context, logger *zap.Logger, proposalSlot phase0.Slot) (*gloas.ProposerPreferences, error) {
	validatorPubKey := r.GetShare().ValidatorPubKey
	epoch := r.NetworkConfig.EstimatedEpochAtSlot(proposalSlot)

	if r.feeRecipientProvider == nil {
		return nil, fmt.Errorf("no fee recipient provider")
	}
	cutoff := r.NetworkConfig.ProposerPreferencesFeeRecipientCutoff(epoch)
	feeRecipient, err := r.feeRecipientProvider.GetFeeRecipientAt(validatorPubKey, cutoff)
	if err != nil {
		return nil, fmt.Errorf("could not get fee recipient for validator %x as of %d: %w", validatorPubKey, cutoff, err)
	}

	gasLimit := proposerPreferencesGasLimit(logger, r.NetworkConfig.SSV, r.gasLimit, epoch)

	dependentRoot, err := r.beacon.ProposerDutiesDependentRoot(ctx, epoch)
	if err != nil {
		// The scheduler emitted this duty moments ago under a root it fetched through the same beacon
		// client, which remembers it: build under that root rather than fail the emission over a transient
		// fetch error — the scheduler re-emits an epoch only when its root changes (or the validator set
		// does), so a failed build here would leave the slot without this operator's preference for good.
		last, ok := r.beacon.LastProposerDutiesDependentRoot(epoch)
		if !ok {
			return nil, fmt.Errorf("could not fetch proposer-duties dependent root for epoch %d: %w", epoch, err)
		}
		logger.Warn("proposer preferences: dependent-root fetch failed, building under the root last seen for the epoch",
			fields.Epoch(epoch), zap.String("dependent_root", last.String()), zap.Error(err))
		dependentRoot = last
	}

	// The inputs are final when read here: the scheduler emits an epoch only once its dependent_root block has
	// settled, the fee recipient read above succeeds only once the contract events are processed past the
	// cutoff, and target_gas_limit is config. A later reorg that changes dependent_root is handled — the
	// scheduler re-emits only on a real change and message validation admits the new signing root — but a
	// preference already published under the old root is not retracted (it is a different gossip key, so it
	// doesn't block the new one).
	//
	// A re-emission that can't build its preference keeps the one already broadcast (executeDuty):
	// if a dependent_root change triggered it, that preference is stale, peers converge on the new root without
	// this operator, and the duty is reported stuck at the proposal slot.
	return &gloas.ProposerPreferences{
		DependentRoot:  dependentRoot,
		ProposalSlot:   proposalSlot,
		ValidatorIndex: r.GetShare().ValidatorIndex,
		FeeRecipient:   feeRecipient,
		TargetGasLimit: gasLimit,
	}, nil
}

// cutoffFeeRecipientProvider gives a validator's fee recipient as of a cutoff (a Unix timestamp): the one its
// owner had set by the last FeeRecipientAddressUpdated event at or before it. It fails, with
// registrystorage.ErrFeeRecipientEventsNotCovered, while the contract events aren't processed past the cutoff.
type cutoffFeeRecipientProvider interface {
	GetFeeRecipientAt(validatorPK spectypes.ValidatorPK, cutoff uint64) (bellatrix.ExecutionAddress, error)
}

// Where a proposer preference's target gas limit came from, for logs.
const (
	gasLimitSourceOperator = "operator_config"
	gasLimitSourceSchedule = "gas_limit_schedule"
	gasLimitSourceDefault  = "default"
)

// proposerPreferencesGasLimit is the target gas limit of the proposer preference for a proposal in epoch, in SIP-94
// §5's order: the operator's configured gas limit (ExperimentalGasLimit) when set; otherwise the SSV network config's
// gas-limit schedule entry for the proposal's epoch (not the current one: preferences are emitted ahead, possibly
// across an entry); otherwise DefaultGasLimit. A configured value that differs from the schedule is warned about
// once, node-wide, at startup (validator.NewController), not here per duty.
//
// A cluster's operators threshold-sign the preference without a consensus round, so they must all arrive at the same
// value. The schedule therefore comes only from the SSV network config, never from the beacon node: beacon clients
// differ in whether they serve GAS_LIMIT_SCHEDULE, and the default must not depend on which one an operator runs.
func proposerPreferencesGasLimit(logger *zap.Logger, ssvCfg *networkconfig.SSV, configured uint64, epoch phase0.Epoch) uint64 {
	gasLimit, source := DefaultGasLimit, gasLimitSourceDefault
	if configured != 0 {
		gasLimit, source = configured, gasLimitSourceOperator
	} else if scheduled, ok := ssvCfg.ScheduledGasLimit(epoch); ok {
		gasLimit, source = scheduled, gasLimitSourceSchedule
	}
	logger.Debug("proposer preferences: target gas limit",
		fields.Epoch(epoch),
		zap.Uint64("target_gas_limit", gasLimit),
		zap.String("source", source))
	return gasLimit
}

func (r *proposerPreferencesSlotRunner) GetNetwork() protocolp2p.Network { return r.network }

func (r *proposerPreferencesSlotRunner) GetBeaconNode() beacon.BeaconNode { return r.beacon }

func (r *proposerPreferencesSlotRunner) GetSigner() ekm.BeaconSigner { return r.signer }

func (r *proposerPreferencesSlotRunner) GetOperatorSigner() ssvtypes.OperatorSigner {
	return r.operatorSigner
}

// Only BaseRunner is persisted; the frozen observation is transient per-duty state.
func (r *proposerPreferencesSlotRunner) MarshalJSON() ([]byte, error) {
	type proposerPreferencesSlotRunnerJSON struct {
		BaseRunner *BaseRunner `json:"BaseRunner"`
	}
	return json.Marshal(&proposerPreferencesSlotRunnerJSON{BaseRunner: r.BaseRunner})
}

func (r *proposerPreferencesSlotRunner) UnmarshalJSON(data []byte) error {
	type proposerPreferencesSlotRunnerJSON struct {
		BaseRunner *BaseRunner `json:"BaseRunner"`
	}
	aux := &proposerPreferencesSlotRunnerJSON{}
	if err := json.Unmarshal(data, aux); err != nil {
		return err
	}
	if aux.BaseRunner == nil {
		return fmt.Errorf("missing BaseRunner")
	}
	r.BaseRunner = aux.BaseRunner
	return nil
}

func (r *proposerPreferencesSlotRunner) Encode() ([]byte, error) {
	return json.Marshal(r)
}

func (r *proposerPreferencesSlotRunner) Decode(data []byte) error {
	return json.Unmarshal(data, r)
}

func (r *proposerPreferencesSlotRunner) GetRoot() ([32]byte, error) {
	marshaledRoot, err := r.Encode()
	if err != nil {
		return [32]byte{}, fmt.Errorf("could not encode proposerPreferencesSlotRunner: %w", err)
	}
	return sha256.Sum256(marshaledRoot), nil
}
