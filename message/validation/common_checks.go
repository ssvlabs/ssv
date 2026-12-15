package validation

import (
	"fmt"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/networkconfig"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
)

func (mv *messageValidator) committeeRole(role spectypes.RunnerRole) bool {
	return role == spectypes.RoleCommittee || role == spectypes.RoleAggregatorCommittee
}

// monotonicSlotRole reports whether a role's signer advances through slots one at a time, so a message
// for a slot below the signer's max is stale and must be rejected. False for committee roles (state is
// slot-keyed across many validators) and for proposer preferences (a signer holds its whole lookahead
// of proposal slots at once, so a lower slot is a concurrent duty, not a stale one — its replay bound
// is the earliness/lateness window instead).
func (mv *messageValidator) monotonicSlotRole(role spectypes.RunnerRole) bool {
	return !mv.committeeRole(role) && role != spectypes.RoleProposerPreferences
}

// validateSlotTime bounds a message's arrival against its slot: no earlier than clockErrorTolerance plus
// earlyMessageMargin before the moment a message for the slot is expected (see messageEarliness), and no
// later than the role's TTL plus lateMessageMargin (see messageLateness).
func (mv *messageValidator) validateSlotTime(messageSlot phase0.Slot, role spectypes.RunnerRole, receivedAt time.Time) error {
	// Rule: the slot must not be past the furthest slot any role accepts. This compares slots only, as converting
	// an unbounded slot to a time overflows; no check before this one may convert it either (enforced by
	// TestExtremeSlotsReachSlotBound).
	if furthestSlot := mv.furthestAcceptableSlot(receivedAt); messageSlot > furthestSlot {
		e := ErrSlotTooFarAhead
		e.got = fmt.Sprintf("slot %d", messageSlot)
		e.want = fmt.Sprintf("slot <= %d", furthestSlot)
		return e
	}

	if earliness := mv.messageEarliness(messageSlot, role, receivedAt); earliness > clockErrorTolerance+earlyMessageMargin {
		e := ErrEarlySlotMessage
		e.got = fmt.Sprintf("early by %v", earliness)
		return e
	}

	if lateness := mv.messageLateness(messageSlot, role, receivedAt); lateness > clockErrorTolerance {
		e := ErrLateSlotMessage
		e.got = fmt.Sprintf("late by %v", lateness)
		return e
	}

	return nil
}

// furthestAcceptableSlot returns a slot past which no role accepts a message received at receivedAt, computed
// without converting any slot to a time. Proposer preferences reach furthest (see messageEarliness): to the end of
// the next epoch, or of the one after within the early-arrival margin (clockErrorTolerance+earlyMessageMargin) of
// the next epoch's start. Three epochs past the current slot cover that as long as an epoch lasts at least that
// margin. The bound is loose on purpose; messageEarliness applies each role's exact one.
func (mv *messageValidator) furthestAcceptableSlot(receivedAt time.Time) phase0.Slot {
	var currentSlot phase0.Slot // stays 0 before genesis, where EstimatedSlotAtTime panics
	if !receivedAt.Before(mv.netCfg.GenesisTime) {
		currentSlot = mv.netCfg.EstimatedSlotAtTime(receivedAt)
	}
	return currentSlot + phase0.Slot((proposerPreferencesEarlyEpochs+1)*mv.netCfg.SlotsPerEpoch)
}

// messageEarliness returns how early the message is, negative if it is not: the time from its arrival to the
// earliest moment a message for its slot is expected. That is the slot's own start for every role that acts
// at or after its slot. Proposer preferences are broadcast across the proposer lookahead — the current epoch
// and the next (MIN_SEED_LOOKAHEAD) — so one for a slot in epoch E is expected from the start of epoch E-1;
// one further out is early: no honest operator holds a proposer assignment that far ahead, and the proposer
// gate in validateBeaconDuty could not check it against duties not fetched yet.
func (mv *messageValidator) messageEarliness(slot phase0.Slot, role spectypes.RunnerRole, receivedAt time.Time) time.Duration {
	expectedFrom := mv.netCfg.SlotStartTime(slot)
	if role == spectypes.RoleProposerPreferences {
		epoch := mv.netCfg.EstimatedEpochAtSlot(slot)
		const lookback = phase0.Epoch(networkconfig.MinSeedLookahead)
		if epoch >= lookback {
			epoch -= lookback
		} else {
			epoch = 0
		}
		expectedFrom = mv.netCfg.SlotStartTime(mv.netCfg.FirstSlotAtEpoch(epoch))
	}
	return expectedFrom.Sub(receivedAt)
}

// messageLateness returns how late the message is, negative if it is not: its arrival minus its deadline, which is
// its slot's start plus the role's TTL in slots plus lateMessageMargin. A role without a lateness bound gets 0.
func (mv *messageValidator) messageLateness(slot phase0.Slot, role spectypes.RunnerRole, receivedAt time.Time) time.Duration {
	var ttl uint64
	switch role {
	case spectypes.RoleProposer, spectypes.RolePTCAttester, ssvtypes.RoleSyncCommitteeContribution:
		ttl = 1 + LateSlotAllowance
	case spectypes.RoleCommittee, spectypes.RoleAggregatorCommittee, ssvtypes.RoleAggregator:
		ttl = mv.maxStoredSlots()
	case ssvtypes.RoleValidatorRegistration, spectypes.RoleVoluntaryExit:
		// Deliberately exempt from the lateness bound: these duties aren't tied to a slot
		// deadline, so only the early-message check and per-epoch duty limits apply.
		return 0
	case spectypes.RoleProposerPreferences:
		// Preferences are consumed before their proposal slot; allow only a small grace past it so a
		// preference for a slot already behind us is rejected as a replay. This is the role's past
		// bound, since it is exempt from the monotonic slot-advance check.
		ttl = LateSlotAllowance
	default:
		return 0
	}

	deadline := mv.netCfg.SlotStartTime(slot + phase0.Slot(ttl)).
		Add(lateMessageMargin)

	return receivedAt.Sub(deadline)
}

func (mv *messageValidator) validateDutyCount(
	msgID spectypes.MessageID,
	msgSlot phase0.Slot,
	validatorIndices []phase0.ValidatorIndex,
	operatorState *OperatorState,
) error {
	dutyCount := operatorState.DutyCount(mv.netCfg.EstimatedEpochAtSlot(msgSlot))

	dutyLimit, exists := mv.dutyLimit(msgID, msgSlot, validatorIndices)
	if !exists {
		return nil
	}

	// If no message has been observed for this slot yet, treat it as a new duty.
	// It will increment the duty count during state update after successful validation,
	// so we preemptively increment the checked duty count to reflect that.
	if operatorState.GetSignerStateForSlot(msgSlot) == nil {
		dutyCount++
	}

	// Rule: valid number of duties per epoch:
	// - 2 for aggregation, validator registration and PTC attestation
	// - the tracked exit-duty count for voluntary exit
	// - 2*V for Committee and AggregatorCommittee duty (where V is the number of validators in the cluster) (if no validator is doing sync committee in this epoch)
	// - SlotsPerEpoch for proposer preferences
	// - else, accept
	if dutyCount > dutyLimit {
		e := ErrTooManyDutiesPerEpoch
		e.got = fmt.Sprintf("%v (role %v)", dutyCount, ssvtypes.RunnerRoleToString(msgID.GetRoleType()))
		e.want = fmt.Sprintf("<=%v", dutyLimit)
		return e
	}

	return nil
}

func (mv *messageValidator) dutyLimit(msgID spectypes.MessageID, slot phase0.Slot, validatorIndices []phase0.ValidatorIndex) (uint64, bool) {
	switch msgID.GetRoleType() {
	case spectypes.RoleVoluntaryExit:
		pk := phase0.BLSPubKey{}
		copy(pk[:], msgID.GetDutyExecutorID())

		return mv.dutyStore.VoluntaryExit.GetDutyCount(slot, pk), true

	case ssvtypes.RoleAggregator, ssvtypes.RoleValidatorRegistration, spectypes.RolePTCAttester:
		// 2 = one duty per epoch plus a reorg margin. A PTC member is drawn from a beacon committee, and a
		// validator sits on exactly one beacon committee per epoch, so it signs at most one payload
		// attestation per epoch — the same bound as aggregation and validator registration.
		return 2, true

	case spectypes.RoleCommittee, spectypes.RoleAggregatorCommittee:
		validatorIndexCount := uint64(len(validatorIndices))
		slotsPerEpoch := mv.netCfg.SlotsPerEpoch

		// Skip duty search if validators * 2 exceeds slots per epoch,
		// as the maximum duties per epoch is capped at the number of slots.
		// This avoids unnecessary checks.
		if validatorIndexCount < slotsPerEpoch/2 {
			// Check if there is at least one validator in the sync committee during this epoch.
			// If so, the duty limit is equal to the number of slots per epoch.
			// The limit caps the whole epoch, so it must not vary by slot: in a period's last epoch, the incoming
			// committee (on duty in its last slot, see SyncCommitteeDutyPeriodAtSlot) counts too.
			epoch := mv.netCfg.EstimatedEpochAtSlot(slot)
			period := mv.netCfg.EstimatedSyncCommitteePeriodAtEpoch(epoch)
			nextEpochPeriod := mv.netCfg.EstimatedSyncCommitteePeriodAtEpoch(epoch + 1)
			for _, i := range validatorIndices {
				if mv.inSyncCommittee(i, period, nextEpochPeriod) {
					return slotsPerEpoch, true
				}
			}
		}

		return min(slotsPerEpoch, 2*validatorIndexCount), true

	case spectypes.RoleProposerPreferences:
		// A validator proposes at most once per slot, so at most SlotsPerEpoch preferences per epoch.
		return mv.netCfg.SlotsPerEpoch, true

	default:
		return 0, false
	}
}

// inSyncCommittee reports whether the validator is in the sync committee of period or otherPeriod.
func (mv *messageValidator) inSyncCommittee(validatorIndex phase0.ValidatorIndex, period, otherPeriod uint64) bool {
	return mv.dutyStore.SyncCommittee.Duty(period, validatorIndex) != nil ||
		otherPeriod != period && mv.dutyStore.SyncCommittee.Duty(otherPeriod, validatorIndex) != nil
}

// validateBeaconDuty checks a validator-role message against the beacon duties this node has fetched. Each
// role's check ignores a message only when fetched duty data rules its duty out. A node without the data for
// the slot can't tell, so it accepts: it hasn't fetched the slot's epoch (or period) yet, its fetch failed,
// the data is already erased, or the node never fetches duties at all — a standard-mode exporter runs no duty
// scheduler. Ignoring there would cost more than it saves: gossipsub forwards only accepted messages, so where
// such a node is the only path between a committee's operators (a sparse mesh), the duty stalls short of
// quorum, as its one-shot partials are never resent. Nodes holding the data still filter, so an insider's spam
// (the signer must be in the validator's committee) stops one hop past the nodes without it.
func (mv *messageValidator) validateBeaconDuty(
	role spectypes.RunnerRole,
	slot phase0.Slot,
	indices []phase0.ValidatorIndex,
) error {
	epoch := mv.netCfg.EstimatedEpochAtSlot(slot)

	// The non-committee role checks below index indices[0]; reject a message carrying no validator
	// indices (every duty has at least one validator).
	if len(indices) == 0 {
		return ErrNoValidators
	}

	// Rule: For a proposal duty message, require a real proposer assignment for the validator at the slot,
	// once the slot's epoch is fetched.
	if role == spectypes.RoleProposer {
		// Non-committee roles always have one validator index.
		validatorIndex := indices[0]
		if mv.dutyStore.Proposer.IsEpochSet(epoch) && mv.dutyStore.Proposer.ValidatorDuty(epoch, slot, validatorIndex) == nil {
			return ErrNoDuty
		}
	}

	// Rule: For a proposer-preferences message, require a real proposer assignment for the validator at
	// the slot — but only from a fetched AND fresh epoch. It rides a proposal slot whose epoch may still
	// be in flight (tolerated; the earliness/lateness window bounds the slot), and an epoch fetched before
	// the latest indices change, or before a reorg that may have moved its proposers, is equally unusable
	// for rejection: dropping an honest one-shot partial on a stale view starves its quorum permanently — an
	// identical re-broadcast can't pass the gossip seen-cache (SIP #94 §5, §7).
	if role == spectypes.RoleProposerPreferences {
		validatorIndex := indices[0]
		if mv.dutyStore.Proposer.IsEpochSet(epoch) && !mv.dutyStore.Proposer.IsEpochStale(epoch) &&
			mv.dutyStore.Proposer.ValidatorDuty(epoch, slot, validatorIndex) == nil {
			return ErrNoDuty
		}
	}

	// Rule: For a sync committee aggregation duty message, require the validator to be in a sync committee
	// that qualifies at the slot, once every such committee's period is fetched.
	if role == ssvtypes.RoleSyncCommitteeContribution {
		// In a period's last slot both committees qualify: the incoming one is on duty (see
		// SyncCommitteeDutyPeriodAtSlot), and peers on older versions still run the outgoing one.
		period := mv.netCfg.EstimatedSyncCommitteePeriodAtEpoch(epoch)
		dutyPeriod := mv.netCfg.SyncCommitteeDutyPeriodAtSlot(slot)
		// Non-committee roles always have one validator index.
		validatorIndex := indices[0]
		if mv.dutyStore.SyncCommittee.IsPeriodSet(period) && mv.dutyStore.SyncCommittee.IsPeriodSet(dutyPeriod) &&
			!mv.inSyncCommittee(validatorIndex, period, dutyPeriod) {
			return ErrNoDuty
		}
	}

	// Rule: For a PTC attestation message, require a real PTC assignment for the validator at the slot,
	// but only once the slot's epoch is fetched — PTC duties are fetched per epoch, so a not-yet-fetched
	// epoch (e.g. at startup) must be tolerated rather than rejected. A validator-set change clears the
	// PTC store outright (SIP #94 §3: the refetch replaces the cache rather than merging into it), so until
	// the next tick refetches — one slot at most — the epoch reads as not yet fetched and is tolerated the
	// same way: the tolerance the proposer-preferences branch above takes from IsEpochStale, reached here
	// through the store's own replace semantics.
	if role == spectypes.RolePTCAttester {
		// Non-committee roles always have one validator index.
		validatorIndex := indices[0]
		if mv.dutyStore.PTC.IsEpochSet(epoch) && mv.dutyStore.PTC.ValidatorDuty(epoch, slot, validatorIndex) == nil {
			return ErrNoDuty
		}
	}

	// Committee roles (RoleCommittee and RoleAggregatorCommittee) are intentionally not
	// per-validator duty-asserted here. As elsewhere in committee-role validation, we do not assume
	// operators are synced on each other's validator sets (see knowledge-base#2), so asserting a
	// per-validator attester/sync-committee duty would reject legitimate messages from nodes still
	// mid-sync — the self-reinforcing failure mode kb#2 documents. The pre-Boole
	// RoleSyncCommitteeContribution branch above has the assertion only because it was a
	// per-validator (non-committee) role with a single known index; RoleAggregatorCommittee carries
	// that traffic post-fork as a committee role, so the assertion is dropped by design. The residual
	// spam is insider-only (the signer is an authenticated committee member) and bounded by the
	// per-epoch duty-count limit for committee roles in dutyLimit (min(slotsPerEpoch, 2*validators)).
	return nil
}
