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
	// - for Committee and AggregatorCommittee, min(2*V, SlotsPerEpoch) for a cluster of V validators, or
	//   SlotsPerEpoch if one of them may be in the sync committee
	// - SlotsPerEpoch for proposer preferences
	// - no limit for the other roles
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

		// Each validator has one attestation slot per epoch, so the limit is 2*V (with a reorg margin), capped at
		// SlotsPerEpoch. A sync committee member gives the committee a duty in every slot, lifting the limit to the
		// cap, so a committee below the cap looks for one. The limit holds for the whole epoch: in a period's last
		// epoch, the incoming committee (on duty in its last slot, see SyncCommitteeDutyPeriodAtSlot) counts too.
		// Until both periods are fetched a member can't be ruled out, and a lower limit would make a node without
		// the data drop the committee's later duties (see validateBeaconDuty).
		if validatorIndexCount < slotsPerEpoch/2 {
			epoch := mv.netCfg.EstimatedEpochAtSlot(slot)
			period := mv.netCfg.EstimatedSyncCommitteePeriodAtEpoch(epoch)
			nextEpochPeriod := mv.netCfg.EstimatedSyncCommitteePeriodAtEpoch(epoch + 1)
			if !mv.syncCommitteePeriodsFetched(period, nextEpochPeriod) {
				return slotsPerEpoch, true
			}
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

// syncCommitteePeriodsFetched reports whether the sync committee duties of both periods are fetched, so that a
// false inSyncCommittee rules the validator out.
func (mv *messageValidator) syncCommitteePeriodsFetched(period, otherPeriod uint64) bool {
	return mv.dutyStore.SyncCommittee.IsPeriodSet(period) &&
		(otherPeriod == period || mv.dutyStore.SyncCommittee.IsPeriodSet(otherPeriod))
}

// validateBeaconDuty checks a message against the beacon duties this node has fetched, ignoring it only when they
// rule its duty out. Without the data (not fetched yet, a failed fetch, already erased, or never fetched, as on a
// standard-mode exporter) the node accepts: gossipsub forwards only accepted messages, so where such a node is the
// only path between a committee's operators, ignoring would stall the duty, as its partials are broadcast only
// once. Nodes holding the data still filter, so an insider's spam (the signer must be in the validator's
// committee) stops one hop past the nodes without it.
func (mv *messageValidator) validateBeaconDuty(
	role spectypes.RunnerRole,
	slot phase0.Slot,
	indices []phase0.ValidatorIndex,
) error {
	epoch := mv.netCfg.EstimatedEpochAtSlot(slot)

	// Every duty has a validator; the non-committee roles checked below have exactly one.
	if len(indices) == 0 {
		return ErrNoValidators
	}
	validatorIndex := indices[0]

	// Rule: a proposal duty message needs the validator's proposer duty at the slot, once the epoch is fetched.
	if role == spectypes.RoleProposer {
		if mv.dutyStore.Proposer.IsEpochSet(epoch) && mv.dutyStore.Proposer.ValidatorDuty(epoch, slot, validatorIndex) == nil {
			return ErrNoDuty
		}
	}

	// Rule: a proposer-preferences message needs the validator's proposer duty at the slot, once the epoch is
	// fetched and fresh. A stale epoch (fetched before the latest indices change, or before a reorg that may have
	// moved its proposers) can't rule a duty out either (SIP #94 §5, §7).
	if role == spectypes.RoleProposerPreferences {
		if mv.dutyStore.Proposer.IsEpochSet(epoch) && !mv.dutyStore.Proposer.IsEpochStale(epoch) &&
			mv.dutyStore.Proposer.ValidatorDuty(epoch, slot, validatorIndex) == nil {
			return ErrNoDuty
		}
	}

	// Rule: a sync committee contribution message needs the validator in a sync committee that qualifies at the
	// slot, once their periods are fetched. In a period's last slot both qualify: the incoming committee is on duty
	// (see SyncCommitteeDutyPeriodAtSlot), and peers on older versions still run the outgoing one.
	if role == ssvtypes.RoleSyncCommitteeContribution {
		period := mv.netCfg.EstimatedSyncCommitteePeriodAtEpoch(epoch)
		dutyPeriod := mv.netCfg.SyncCommitteeDutyPeriodAtSlot(slot)
		if mv.syncCommitteePeriodsFetched(period, dutyPeriod) && !mv.inSyncCommittee(validatorIndex, period, dutyPeriod) {
			return ErrNoDuty
		}
	}

	// Rule: a PTC attestation message needs the validator's PTC duty at the slot, once the epoch is fetched. A
	// validator-set change clears the PTC store (SIP #94 §3: the refetch replaces it), so until the next tick
	// refetches, the epoch reads as not fetched: the freshness the proposer-preferences rule gets from IsEpochStale.
	if role == spectypes.RolePTCAttester {
		if mv.dutyStore.PTC.IsEpochSet(epoch) && mv.dutyStore.PTC.ValidatorDuty(epoch, slot, validatorIndex) == nil {
			return ErrNoDuty
		}
	}

	// Committee roles (RoleCommittee and RoleAggregatorCommittee) get no per-validator duty check: operators aren't
	// assumed to agree on each other's validator sets (knowledge-base#2), so it would reject legitimate messages from
	// nodes still mid-sync. RoleSyncCommitteeContribution has its check above only as a pre-Boole per-validator role;
	// RoleAggregatorCommittee carries that traffic after the fork. Committee-role spam is insider-only (the signer is
	// an authenticated committee member) and bounded per epoch by dutyLimit.
	return nil
}
