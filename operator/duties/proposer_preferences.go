package duties

import (
	"context"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/observability/log/fields"
)

// ProposerPreferencesHandler schedules the Gloas (ePBS) proposer-preferences duty (SIP #94 §5): for
// each upcoming proposal slot a local validator holds within the proposer lookahead, it emits one
// duty so the runner broadcasts that validator's fee recipient and target gas limit ahead of the
// slot. Unlike slot-bound duties it emits in advance — duty.Slot is the future proposal slot, and the
// duty executes (the runner signs and broadcasts) as soon as the assignment is known.
type ProposerPreferencesHandler struct {
	baseHandler

	// emitted records the dependent_root each epoch was last emitted under, so emitForEpoch emits an epoch
	// once per root (SIP #94 §5). Accessed only from the HandleDuties goroutine.
	emitted map[phase0.Epoch]phase0.Root

	// recheckLookahead is set by a reorg so the next tick re-evaluates each lookahead epoch's
	// dependent_root instead of trusting its emitted marker. Accessed only from the HandleDuties goroutine.
	recheckLookahead bool

	// gloasForkRechecked is set once the first Gloas tick has forced a lookahead recheck (see
	// emitForTick). Accessed only from the HandleDuties goroutine.
	gloasForkRechecked bool

	// emitAfterSlot defers emission until the given slot after a validator-set change (see
	// HandleDuties / emitForTick). Accessed only from the HandleDuties goroutine.
	emitAfterSlot phase0.Slot

	// feeRecipientEventCoverage returns the timestamp of the latest execution block whose contract events are
	// processed (zero while unknown). A preference can be signed only once it is past the epoch's fee
	// recipient cutoff (see emitForEpoch). Nil means it always is.
	feeRecipientEventCoverage func() uint64

	// awaitingFeeRecipientEvents holds the epochs emitted while the contract events weren't processed past
	// the epoch's fee recipient cutoff. Such an epoch is emitted once more when they are (see emitForEpoch).
	// Accessed only from the HandleDuties goroutine.
	awaitingFeeRecipientEvents map[phase0.Epoch]struct{}
}

// indicesChangeEmitGraceSlots is how many slots §5 emission waits after a validator-set change.
// Peers learn of new validators (contract-event sync) and refresh their proposer-duty views on their
// own clocks; a §5 partial broadcast into that window is dropped at their wire with no redelivery
// (an identical re-broadcast is eaten by the gossip seen-cache). Two slots cover typical event-sync
// skew plus the peers' duty-refetch debounce; preferences target future slots, so the delay is free.
const indicesChangeEmitGraceSlots = 2

func NewProposerPreferencesHandler(feeRecipientEventCoverage func() uint64) *ProposerPreferencesHandler {
	return &ProposerPreferencesHandler{
		emitted:                    map[phase0.Epoch]phase0.Root{},
		feeRecipientEventCoverage:  feeRecipientEventCoverage,
		awaitingFeeRecipientEvents: map[phase0.Epoch]struct{}{},
	}
}

func (h *ProposerPreferencesHandler) Name() string {
	return spectypes.BNRoleProposerPreferences.String()
}

func (h *ProposerPreferencesHandler) WaitShutdown() {}

// HandleDuties emits proposer-preferences duties across the proposer lookahead (current + next epoch,
// MIN_SEED_LOOKAHEAD=1). In the epoch immediately before the Gloas fork it pre-emits the first Gloas
// epoch's preferences (SIP #94 §5) so builders have them before the fork. Reorg/indices-change re-emission
// is handled below.
func (h *ProposerPreferencesHandler) HandleDuties(ctx context.Context) {
	h.logger.Info("starting duty handler")
	defer h.logger.Info("duty handler exited")

	next := h.ticker.Next()
	for {
		select {
		case <-ctx.Done():
			return

		case <-next:
			slot := h.ticker.Slot()
			next = h.ticker.Next()
			h.emitForTick(ctx, slot)

		case <-h.indicesChangeCh:
			// New local validators may hold proposal slots in an already-emitted epoch, so drop the
			// markers to re-emit the full lookahead for them — after a short grace, so the committee's
			// peers have learned of the new validators and refreshed their duty views before the
			// one-shot partials are broadcast (see indicesChangeEmitGraceSlots).
			h.logger.Debug("🔀 re-emitting proposer preferences on indices change")
			clear(h.emitted)
			h.emitAfterSlot = h.netCfg.EstimatedCurrentSlot() + indicesChangeEmitGraceSlots

		case <-h.reorgEventsCh:
			// A reorg may have changed a proposal slot's dependent_root; recheck the lookahead on the next
			// tick and re-emit only the epochs whose root actually changed (SIP #94 §5).
			h.logger.Debug("🔀 rechecking proposer-preferences dependent roots on reorg")
			h.recheckLookahead = true
		}
	}
}

// emitForTick emits the lookahead's preferences for the tick's slot: the current epoch in steady state, and
// the next epoch from slot SLOTS_PER_EPOCH/2 - 1, once that epoch's dependent_root block has settled (SIP #94
// §5). In the pre-fork window only the next-epoch emission runs, for the first Gloas epoch, from the same slot;
// any earlier tick does nothing. A reorg recheck flagged since the last tick is consumed here, forcing the
// lookahead's dependent roots to be re-evaluated; an earlier tick just drops it, as nothing has been emitted
// yet. Ticks within the grace after a validator-set change are skipped entirely.
func (h *ProposerPreferencesHandler) emitForTick(ctx context.Context, slot phase0.Slot) {
	// Within the post-indices-change grace, don't emit (and don't consume a pending recheck): the
	// committee is still converging on the new validator set, and partials broadcast now would be
	// dropped by peers whose view lags — unrecoverably, as §5 broadcasts are one-shot.
	if slot < h.emitAfterSlot {
		return
	}

	recheck := h.recheckLookahead
	h.recheckLookahead = false

	epoch := h.netCfg.EstimatedEpochAtSlot(slot)
	switch {
	case h.netCfg.IsGloas(epoch):
		// The first Gloas tick forces a recheck, like a reorg would: the pre-fork window emitted the
		// fork epoch under the pre-fork view of its dependent_root, and a CL whose reported root
		// shifts at the fork transition would otherwise leave the boundary epoch pinned to the stale
		// root (an epoch re-emits only on a root change). With an unchanged root this is a no-op.
		if !h.gloasForkRechecked {
			h.gloasForkRechecked = true
			recheck = true
		}
		h.emitForEpoch(ctx, epoch, slot, recheck)
		if h.shouldFetchNextEpoch(slot) {
			h.emitForEpoch(ctx, epoch+1, slot, recheck)
		}
		h.evictOutdated(epoch)
	case h.netCfg.InGloasPriorWindow(slot) && h.shouldFetchNextEpoch(slot):
		// epoch+1 is GLOAS_FORK_EPOCH throughout the prior window (MIN_SEED_LOOKAHEAD=1).
		h.emitForEpoch(ctx, epoch+1, slot, recheck)
	}
}

// emitForEpoch emits one proposer-preferences duty per still-upcoming local proposal assignment in
// the epoch, to be broadcast immediately. It emits once per (epoch, dependent_root): a steady-state tick skips an
// already-emitted epoch, and a post-reorg recheck re-emits only when the epoch's dependent_root changed —
// re-emitting under an unchanged root would just duplicate the preference, which peers drop (SIP #94 §5, §7).
//
// A preference carries the owner's fee recipient as of the epoch's cutoff, and the runner doesn't sign it
// until the contract events are processed through an execution block with a later timestamp: until then an
// update at or before the cutoff may still be unseen, and this operator would sign another value than its
// peers (SIP #94 §5). The epoch is emitted all the same, because the duty also runs the request-auth round,
// which has no fee recipient in it and which the preference round must not hold back. It is then emitted
// once more when the events are past the cutoff, and that emission signs the preference; the runner
// broadcasts each request-auth root once across emissions. The cutoff is at least 15 slots old at an
// epoch's earliest emission and the events are read 8 blocks behind the head, so a synced node emits twice
// only after a restart or a run of missed slots.
func (h *ProposerPreferencesHandler) emitForEpoch(ctx context.Context, epoch phase0.Epoch, currentSlot phase0.Slot, recheck bool) {
	covered := true
	if h.feeRecipientEventCoverage != nil {
		covered = h.feeRecipientEventCoverage() > h.netCfg.ProposerPreferencesFeeRecipientCutoff(epoch)
	}
	_, awaiting := h.awaitingFeeRecipientEvents[epoch]
	// The events are now past the cutoff of an epoch that was emitted before they were.
	nowCovered := awaiting && covered

	if _, done := h.emitted[epoch]; done && !recheck && !nowCovered {
		return
	}

	indices := h.selfParticipatingIndices(epoch)
	if len(indices) == 0 {
		return // no local validators yet; retry on the next tick
	}

	dependentRoot, err := h.beaconNode.ProposerDutiesDependentRoot(ctx, epoch)
	if err != nil {
		h.logger.Warn("failed to fetch proposer-duties dependent root", fields.Epoch(epoch), zap.Error(err))
		h.keepRecheck(recheck)
		return // retry on the next tick
	}
	if prev, done := h.emitted[epoch]; done && prev == dependentRoot && !nowCovered {
		return // dependent_root unchanged; a re-emission would only duplicate the preference
	}

	duties, err := h.beaconNode.ProposerDuties(ctx, epoch, indices)
	if err != nil {
		h.logger.Warn("failed to fetch proposer duties", fields.Epoch(epoch), zap.Error(err))
		h.keepRecheck(recheck)
		return // retry on the next tick
	}

	preferenceDuties := make([]*spectypes.ValidatorDuty, 0, len(duties))
	for _, d := range duties {
		if d.Slot <= currentSlot {
			// The epoch fetch returns every assignment in the epoch, including proposal slots already
			// reached: a preference for those is moot (builders needed it beforehand) and peers would
			// reject its partials as late, so emitting it could only produce a doomed duty.
			continue
		}
		preferenceDuties = append(preferenceDuties, &spectypes.ValidatorDuty{
			Type:           spectypes.BNRoleProposerPreferences,
			PubKey:         d.PubKey,
			Slot:           d.Slot, // proposal slot — the self-identifying duty.Slot
			ValidatorIndex: d.ValidatorIndex,
		})
	}
	h.emitted[epoch] = dependentRoot
	if covered {
		delete(h.awaitingFeeRecipientEvents, epoch)
	} else {
		if !awaiting && len(preferenceDuties) > 0 {
			h.logger.Info("contract events are not processed past the fee recipient cutoff: "+
				"proposer preferences will be signed once they are",
				fields.Epoch(epoch),
				zap.Uint64("cutoff", h.netCfg.ProposerPreferencesFeeRecipientCutoff(epoch)),
				zap.Uint64("events_processed_through", h.feeRecipientEventCoverage()))
		}
		h.awaitingFeeRecipientEvents[epoch] = struct{}{}
	}

	if len(preferenceDuties) == 0 {
		return
	}

	// Emit now: the runner builds, signs, and broadcasts immediately. duty.Slot is the (future)
	// proposal slot, and operators emit at their own ticks (registration/event timing), so §5
	// convergence may legitimately span the slots up to it — give each duty an execution window
	// running to the end of its own proposal slot, matching the runner's §5 outcome horizon.
	for _, d := range preferenceDuties {
		h.dutiesExecutor.ExecuteDuties(ctx, []*spectypes.ValidatorDuty{d}, h.netCfg.SlotStartTime(d.Slot+1))
	}

	h.logger.Debug("emitted proposer preferences duties",
		fields.Epoch(epoch),
		fields.Count(len(preferenceDuties)),
		zap.String("dependent_root", dependentRoot.String()),
	)
}

// keepRecheck re-arms a reorg recheck that a failed fetch could not carry out: emitForTick consumed the
// flag before calling in, and an emitted epoch is otherwise skipped on every later tick, so without this the
// root the reorg changed would never be re-emitted.
func (h *ProposerPreferencesHandler) keepRecheck(recheck bool) {
	if recheck {
		h.recheckLookahead = true
	}
}

// evictOutdated drops emitted-epoch markers for epochs before the current one.
func (h *ProposerPreferencesHandler) evictOutdated(currentEpoch phase0.Epoch) {
	evictEpochsBefore(h.emitted, currentEpoch)
	evictEpochsBefore(h.awaitingFeeRecipientEvents, currentEpoch)
}
