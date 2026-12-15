package validation

import (
	"fmt"
	"math"
	"testing"
	"time"

	eth2apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	specqbft "github.com/ssvlabs/ssv-spec/qbft"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	"github.com/stretchr/testify/require"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/operator/duties/dutystore"
	"github.com/ssvlabs/ssv/protocol/v2/message"
	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/ssvtestingutils"
)

// validateSlotTime's early bound is clockErrorTolerance plus earlyMessageMargin before the moment a message
// for the slot is expected: the slot's start for every role (issue #3026), and for proposer preferences the
// start of the epoch before the slot's — the proposer lookahead, the current epoch and the next.
func TestValidateSlotTime_Earliness(t *testing.T) {
	netCfg := networkconfig.TestNetwork
	mv := &messageValidator{netCfg: netCfg}

	slot := phase0.Slot(1000)
	margin := clockErrorTolerance + earlyMessageMargin

	for _, role := range runnerRoles() {
		if role == spectypes.RoleProposerPreferences {
			continue // its lookahead window is covered below
		}
		t.Run(message.RunnerRoleToString(role), func(t *testing.T) {
			require.NoError(t, mv.validateSlotTime(slot, role, netCfg.SlotStartTime(slot).Add(-margin)), "at the margin")
			err := mv.validateSlotTime(slot, role, netCfg.SlotStartTime(slot).Add(-margin-time.Millisecond))
			require.ErrorIs(t, err, ErrEarlySlotMessage, "beyond the margin")
		})
	}

	t.Run("proposer preferences", func(t *testing.T) {
		role := spectypes.RoleProposerPreferences
		// slot 1000 sits in epoch 31; it is expected from the start of epoch 30 (slot 960) on.
		expectedFrom := netCfg.SlotStartTime(netCfg.FirstSlotAtEpoch(netCfg.EstimatedEpochAtSlot(slot) - 1))
		require.NoError(t, mv.validateSlotTime(slot, role, expectedFrom.Add(-margin)), "at the lookahead window")
		require.NoError(t, mv.validateSlotTime(slot, role, expectedFrom.Add(netCfg.SlotDuration)), "inside the window")
		err := mv.validateSlotTime(slot, role, expectedFrom.Add(-margin-time.Millisecond))
		require.ErrorIs(t, err, ErrEarlySlotMessage, "beyond the lookahead window")

		// From the first slot of epoch 30, the last slot of epoch 31 is in reach and the first of epoch 32 is
		// not — the lookahead is two epochs, not two epochs' worth of slots from the message.
		now := netCfg.SlotStartTime(netCfg.FirstSlotAtEpoch(30))
		require.NoError(t, mv.validateSlotTime(netCfg.FirstSlotAtEpoch(32)-1, role, now), "last slot of the next epoch")
		require.ErrorIs(t, mv.validateSlotTime(netCfg.FirstSlotAtEpoch(32), role, now), ErrEarlySlotMessage, "first slot of the epoch after")
	})
}

// TestCommitteeRole locks the publish/receive symmetry for committee-backed roles.
// Every role that p2pNetwork.BroadcastAtSlot routes to the committee topic
// (RoleCommittee, RoleAggregatorCommittee) must resolve to the committee lookup on
// receive, otherwise those messages would be rejected as unknown validators.
func TestCommitteeRole(t *testing.T) {
	mv := &messageValidator{}

	require.True(t, mv.committeeRole(spectypes.RoleCommittee))
	require.True(t, mv.committeeRole(spectypes.RoleAggregatorCommittee))

	require.False(t, mv.committeeRole(spectypes.RoleProposer))
	require.False(t, mv.committeeRole(ssvtypes.RoleAggregator))
}

// runnerRoles returns every role validRoleUnion admits, so tests ranging over it pick up a new role.
func runnerRoles() []spectypes.RunnerRole {
	mv := &messageValidator{}
	var roles []spectypes.RunnerRole
	for role := spectypes.RoleUnknown; role < 256; role++ {
		if mv.validRoleUnion(role) {
			roles = append(roles, role)
		}
	}
	return roles
}

type namedSlot struct {
	name string
	slot phase0.Slot
}

// extremeSlots returns slots a message may carry that SlotStartTime can't convert to a time.
func extremeSlots(beacon *networkconfig.Beacon) []namedSlot {
	return []namedSlot{
		{"first unrepresentable", phase0.Slot(math.MaxInt64/int64(beacon.SlotDuration)) + 1},
		{"max int64", math.MaxInt64}, // passes a bare slot > MaxInt64 check, but slot+ttl overflows
		{"2^63", 1 << 63},
		{"max uint64", math.MaxUint64},
	}
}

// validateSlotTime rejects an extreme slot as too far ahead rather than panicking, for every role, including
// before genesis, where the current slot can't be estimated.
func TestValidateSlotTime_ExtremeSlots(t *testing.T) {
	netCfg := networkconfig.TestNetwork
	mv := &messageValidator{netCfg: netCfg}

	arrivals := map[string]time.Time{
		"after genesis":  netCfg.SlotStartTime(1000),
		"before genesis": netCfg.GenesisTime.Add(-time.Hour),
	}
	for _, role := range runnerRoles() {
		for name, receivedAt := range arrivals {
			t.Run(message.RunnerRoleToString(role)+"/"+name, func(t *testing.T) {
				for _, s := range extremeSlots(netCfg.Beacon) {
					require.NotPanics(t, func() {
						require.ErrorIs(t, mv.validateSlotTime(s.slot, role, receivedAt), ErrSlotTooFarAhead, s.name)
					})
				}
			})
		}
	}
}

// TestFurthestAcceptableSlot pins the bound at three epochs past the current slot, since the extreme-slot tests
// derive a slot from it and can't catch it moving, and checks it is never tighter than messageEarliness: every slot
// messageEarliness admits is within it, for every role, at arrivals across an epoch (including the worst case, the
// early-arrival margin before the next one), for slot durations and epoch lengths that meet the bound's precondition.
func TestFurthestAcceptableSlot(t *testing.T) {
	margin := clockErrorTolerance + earlyMessageMargin
	for _, slotDuration := range []time.Duration{12 * time.Second, 2 * time.Second, 500 * time.Millisecond} {
		for _, slotsPerEpoch := range []uint64{32, 8} {
			beacon := *networkconfig.TestNetwork.Beacon
			beacon.SlotDuration = slotDuration
			beacon.SlotsPerEpoch = slotsPerEpoch
			netCfg := &networkconfig.Network{Beacon: &beacon, SSV: networkconfig.TestNetwork.SSV}
			config := fmt.Sprintf("%v slots, %d per epoch", slotDuration, slotsPerEpoch)
			require.GreaterOrEqual(t, netCfg.EpochDuration(), margin, "%s: outside the bound's precondition", config)
			mv := &messageValidator{netCfg: netCfg}

			epochStart := netCfg.SlotStartTime(netCfg.FirstSlotAtEpoch(10))
			arrivals := []time.Time{
				epochStart,
				epochStart.Add(netCfg.EpochDuration() / 2),
				epochStart.Add(netCfg.EpochDuration() - margin), // the worst case
				epochStart.Add(netCfg.EpochDuration() - time.Millisecond),
			}
			for _, receivedAt := range arrivals {
				current := netCfg.EstimatedSlotAtTime(receivedAt)
				furthest := mv.furthestAcceptableSlot(receivedAt)
				require.Equal(t, current+phase0.Slot(3*slotsPerEpoch), furthest, "%s, received at %v", config, receivedAt)

				for _, role := range runnerRoles() {
					for slot := current; slot <= current+phase0.Slot(5*slotsPerEpoch); slot++ {
						if mv.messageEarliness(slot, role, receivedAt) > margin {
							continue
						}
						require.LessOrEqual(t, slot, furthest, "%s, %v role, received at %v: slot %d is not early but past the bound",
							config, message.RunnerRoleToString(role), receivedAt, slot)
					}
				}
			}
		}
	}
}

// syncPeriodBoundaryValidator returns a validator whose duty store holds one outgoing-only sync committee member
// in period 1 and one incoming-only member in period 2, along with period 1's last slot.
func syncPeriodBoundaryValidator() (mv *messageValidator, lastSlot phase0.Slot, outgoing, incoming phase0.ValidatorIndex) {
	netCfg := networkconfig.TestNetwork
	const period = uint64(1)
	outgoing, incoming = 1, 2

	ds := dutystore.New()
	ds.SyncCommittee.Set(period, []dutystore.StoreSyncCommitteeDuty{
		{ValidatorIndex: outgoing, Duty: &eth2apiv1.SyncCommitteeDuty{ValidatorIndex: outgoing}},
	})
	ds.SyncCommittee.Set(period+1, []dutystore.StoreSyncCommitteeDuty{
		{ValidatorIndex: incoming, Duty: &eth2apiv1.SyncCommitteeDuty{ValidatorIndex: incoming}},
	})

	lastSlot = netCfg.FirstSlotAtEpoch(netCfg.FirstEpochOfSyncPeriod(period+1)) - 1
	return &messageValidator{netCfg: netCfg, dutyStore: ds}, lastSlot, outgoing, incoming
}

// In a period's last slot, contributions from both the incoming committee (on duty) and the outgoing one (still run
// there by peers on older versions) are valid.
func TestValidateBeaconDuty_SyncCommitteeContributionPeriodBoundary(t *testing.T) {
	mv, lastSlot, outgoing, incoming := syncPeriodBoundaryValidator()

	validate := func(slot phase0.Slot, validatorIndex phase0.ValidatorIndex) error {
		return mv.validateBeaconDuty(ssvtypes.RoleSyncCommitteeContribution, slot, []phase0.ValidatorIndex{validatorIndex})
	}

	require.NoError(t, validate(lastSlot-1, outgoing))
	require.ErrorIs(t, validate(lastSlot-1, incoming), ErrNoDuty)

	require.NoError(t, validate(lastSlot, incoming))
	require.NoError(t, validate(lastSlot, outgoing))

	require.NoError(t, validate(lastSlot+1, incoming))
	require.ErrorIs(t, validate(lastSlot+1, outgoing), ErrNoDuty)
}

// A sync committee contribution is ignored only when every period that qualifies at the slot is fetched and none
// lists the validator; until then, the duty can't be ruled out.
func TestValidateBeaconDuty_SyncCommitteeContributionUnfetchedPeriod(t *testing.T) {
	netCfg := networkconfig.TestNetwork
	const period = uint64(1)
	member, nonMember := phase0.ValidatorIndex(1), phase0.ValidatorIndex(2)
	lastSlot := netCfg.FirstSlotAtEpoch(netCfg.FirstEpochOfSyncPeriod(period+1)) - 1

	ds := dutystore.New()
	mv := &messageValidator{netCfg: netCfg, dutyStore: ds}
	validate := func(slot phase0.Slot, validatorIndex phase0.ValidatorIndex) error {
		return mv.validateBeaconDuty(ssvtypes.RoleSyncCommitteeContribution, slot, []phase0.ValidatorIndex{validatorIndex})
	}

	// Nothing fetched.
	require.NoError(t, validate(lastSlot-1, nonMember))
	require.NoError(t, validate(lastSlot, nonMember))

	// Only the outgoing period fetched: a non-member is ignored, except in the last slot, where the unfetched
	// incoming period qualifies too.
	ds.SyncCommittee.Set(period, []dutystore.StoreSyncCommitteeDuty{
		{ValidatorIndex: member, Duty: &eth2apiv1.SyncCommitteeDuty{ValidatorIndex: member}},
	})
	require.NoError(t, validate(lastSlot-1, member))
	require.ErrorIs(t, validate(lastSlot-1, nonMember), ErrNoDuty)
	require.NoError(t, validate(lastSlot, nonMember))

	// Both periods fetched: a non-member is ignored in the last slot too.
	ds.SyncCommittee.Set(period+1, nil)
	require.ErrorIs(t, validate(lastSlot, nonMember), ErrNoDuty)
	require.NoError(t, validate(lastSlot, member))
}

// A proposal duty message needs the validator's proposer duty once the epoch is fetched, even by a fetch that found
// none. An unfetched epoch is accepted in any slot, not only for a RANDAO in its first.
func TestValidateBeaconDuty_ProposerRequiresAssignmentOnceFetched(t *testing.T) {
	netCfg := networkconfig.TestNetwork
	const epoch = phase0.Epoch(5)
	idx := phase0.ValidatorIndex(7)
	slot := netCfg.FirstSlotAtEpoch(epoch) + 3

	ds := dutystore.New()
	ds.Proposer.Set(epoch, []dutystore.StoreDuty[eth2apiv1.ProposerDuty]{
		{Slot: slot, ValidatorIndex: idx, Duty: &eth2apiv1.ProposerDuty{Slot: slot, ValidatorIndex: idx}},
	})
	ds.Proposer.Set(epoch+1, nil) // fetched, none of the node's validators proposing
	mv := &messageValidator{netCfg: netCfg, dutyStore: ds}
	validate := func(slot phase0.Slot) error {
		return mv.validateBeaconDuty(spectypes.RoleProposer, slot, []phase0.ValidatorIndex{idx})
	}

	require.NoError(t, validate(slot))
	require.ErrorIs(t, validate(slot+1), ErrNoDuty)
	require.ErrorIs(t, validate(netCfg.FirstSlotAtEpoch(epoch+1)), ErrNoDuty)

	unfetched := netCfg.FirstSlotAtEpoch(epoch + 10)
	require.NoError(t, validate(unfetched))
	require.NoError(t, validate(unfetched+3))
}

// A sync committee member lifts a small committee's per-epoch duty limit for the whole epoch. Throughout a period's
// last epoch that holds for both the outgoing committee and the incoming one (on duty in that epoch's last slot).
func TestDutyLimit_CommitteeSyncPeriodBoundary(t *testing.T) {
	mv, lastSlot, outgoing, incoming := syncPeriodBoundaryValidator()
	msgID := ssvtestingutils.NewMsgID(spectypes.DomainType{}, make([]byte, 32), spectypes.RoleCommittee)

	limit := func(slot phase0.Slot, validatorIndex phase0.ValidatorIndex) uint64 {
		limit, ok := mv.dutyLimit(msgID, slot, []phase0.ValidatorIndex{validatorIndex})
		require.True(t, ok)
		return limit
	}
	allSlots := mv.netCfg.SlotsPerEpoch
	const attestationOnly = uint64(2) // 2*V, for a single validator

	lastEpochStart := mv.netCfg.FirstSlotAtEpoch(mv.netCfg.EstimatedEpochAtSlot(lastSlot))

	// The epoch before the period's last one.
	require.Equal(t, allSlots, limit(lastEpochStart-1, outgoing))
	require.Equal(t, attestationOnly, limit(lastEpochStart-1, incoming))

	// The period's last epoch.
	for slot := lastEpochStart; slot <= lastSlot; slot++ {
		require.Equal(t, allSlots, limit(slot, outgoing), "slot %d", slot)
		require.Equal(t, allSlots, limit(slot, incoming), "slot %d", slot)
	}

	// The next period's first epoch.
	require.Equal(t, attestationOnly, limit(lastSlot+1, outgoing))
	require.Equal(t, allSlots, limit(lastSlot+1, incoming))
}

// Until both of the epoch's sync committee periods are fetched, a small committee may have a member, and so a duty
// in every slot: its limit is SlotsPerEpoch, not 2*V.
func TestDutyLimit_CommitteeWithoutSyncCommitteeData(t *testing.T) {
	netCfg := networkconfig.TestNetwork
	const period = uint64(1)
	msgID := ssvtestingutils.NewMsgID(spectypes.DomainType{}, make([]byte, 32), spectypes.RoleCommittee)
	periodStart := netCfg.FirstSlotAtEpoch(netCfg.FirstEpochOfSyncPeriod(period))
	lastSlot := netCfg.FirstSlotAtEpoch(netCfg.FirstEpochOfSyncPeriod(period+1)) - 1

	ds := dutystore.New()
	mv := &messageValidator{netCfg: netCfg, dutyStore: ds}
	limit := func(slot phase0.Slot) uint64 {
		limit, ok := mv.dutyLimit(msgID, slot, []phase0.ValidatorIndex{1})
		require.True(t, ok)
		return limit
	}
	allSlots := netCfg.SlotsPerEpoch
	const attestationOnly = uint64(2) // 2*V, for a single validator

	// Nothing fetched.
	require.Equal(t, allSlots, limit(periodStart))
	require.Equal(t, allSlots, limit(lastSlot))

	// Only the current period fetched, without the validator: 2*V, except in the period's last epoch, where the
	// unfetched incoming period counts too.
	ds.SyncCommittee.Set(period, nil)
	require.Equal(t, attestationOnly, limit(periodStart))
	require.Equal(t, allSlots, limit(lastSlot))

	// Both periods fetched without the validator.
	ds.SyncCommittee.Set(period+1, nil)
	require.Equal(t, attestationOnly, limit(lastSlot))
}

// A single-validator committee in the incoming sync committee can count three duties in a period's last epoch: two
// attestation slots (the reorg margin) and the last slot's sync duty. Later messages for its earlier slots must still
// pass, as the limit holds for the whole epoch.
func TestValidateDutyCount_CommitteeIncomingSyncMemberLastEpoch(t *testing.T) {
	mv, lastSlot, _, incoming := syncPeriodBoundaryValidator()
	role := spectypes.RoleCommittee
	msgID := ssvtestingutils.NewMsgID(spectypes.DomainType{}, make([]byte, 32), role)
	indices := []phase0.ValidatorIndex{incoming}
	os := newOperatorState(mv.storedSlotCount(role), mv.storedEpochCount(role))

	lastEpoch := mv.netCfg.EstimatedEpochAtSlot(lastSlot)
	attestationSlot := mv.netCfg.FirstSlotAtEpoch(lastEpoch)
	for _, slot := range []phase0.Slot{attestationSlot, attestationSlot + 1, lastSlot} {
		require.NoError(t, mv.validateDutyCount(msgID, slot, indices, os))
		os.SetSignerStateForSlot(slot, lastEpoch, newSignerState(slot, specqbft.FirstRound))
	}
	require.Equal(t, uint64(3), os.DutyCount(lastEpoch))

	require.NoError(t, mv.validateDutyCount(msgID, attestationSlot, indices, os))
}
