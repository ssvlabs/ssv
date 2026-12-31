package networkconfig

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/phase0"
)

// DataVersionGloas is the Gloas (ePBS) beacon data version — go-eth2-client's spec.DataVersionGloas,
// re-exported under the node's name for its call sites.
const DataVersionGloas = spec.DataVersionGloas

// Beacon defines beacon network configuration. It is fetched from the consensus client during the node runtime.
type Beacon struct {
	Name                                 string
	SlotDuration                         time.Duration
	SlotsPerEpoch                        uint64
	EpochsPerSyncCommitteePeriod         uint64
	SyncCommitteeSize                    uint64
	SyncCommitteeSubnetCount             uint64
	TargetAggregatorsPerSyncSubcommittee uint64
	TargetAggregatorsPerCommittee        uint64
	GenesisForkVersion                   phase0.Version
	GenesisTime                          time.Time
	GenesisValidatorsRoot                phase0.Root
	Forks                                map[spec.DataVersion]phase0.Fork
}

func (b *Beacon) String() string {
	marshaled, err := json.Marshal(b)
	if err != nil {
		panic(err)
	}

	return string(marshaled)
}

func (b *Beacon) NetworkName() string {
	return b.Name
}

func (b *Beacon) GenesisRoot() phase0.Root {
	return b.GenesisValidatorsRoot
}

// SlotStartTime returns the start time of the given slot. It panics, rather than wrap around, on a slot whose
// offset from genesis overflows time.Duration (~292 years), so callers must bound the slot first.
func (b *Beacon) SlotStartTime(slot phase0.Slot) time.Time {
	sinceGenesis, ok := b.slotsDuration(uint64(slot))
	if !ok {
		panic(fmt.Sprintf("slot %d out of range", slot))
	}
	return b.GenesisTime.Add(sinceGenesis)
}

// slotsDuration returns how long n slots last, and false where that overflows time.Duration.
func (b *Beacon) slotsDuration(n uint64) (time.Duration, bool) {
	// #nosec G115 -- converted only once n <= math.MaxInt64
	if n > math.MaxInt64 || (b.SlotDuration > 0 && time.Duration(n) > math.MaxInt64/b.SlotDuration) {
		return 0, false
	}
	return time.Duration(n) * b.SlotDuration, true // #nosec G115 -- checked above
}

// PayloadDueCutoff is the point 50% into the slot (PAYLOAD_DUE) by which a Gloas PTC member must have seen
// the payload's envelope to attest that the payload is present.
func (b *Beacon) PayloadDueCutoff(slot phase0.Slot) time.Time {
	return b.SlotStartTime(slot).Add(b.SlotDuration / 2)
}

// PayloadAttestationCutoff is the point 75% into the slot (PAYLOAD_ATTESTATION_DUE) at which a
// Gloas PTC member observes payload presence and runs its attestation.
func (b *Beacon) PayloadAttestationCutoff(slot phase0.Slot) time.Time {
	return b.SlotStartTime(slot).Add(b.SlotDuration * 3 / 4)
}

// EstimatedCurrentSlot returns the estimation of the current slot
func (b *Beacon) EstimatedCurrentSlot() phase0.Slot {
	return b.EstimatedSlotAtTime(time.Now())
}

// EstimatedSlotAtTime estimates slot at the given time
func (b *Beacon) EstimatedSlotAtTime(t time.Time) phase0.Slot {
	if t.Before(b.GenesisTime) {
		panic(fmt.Sprintf("time %v is before genesis time %v", t, b.GenesisTime))
	}
	timeAfterGenesis := t.Sub(b.GenesisTime)
	return phase0.Slot(timeAfterGenesis / b.SlotDuration) // #nosec G115 -- t is not before genesis, checked above
}

// EstimatedTimeIntoSlot returns the duration passed since EstimatedCurrentSlot.
func (b *Beacon) EstimatedTimeIntoSlot() time.Duration {
	return time.Since(b.SlotStartTime(b.EstimatedCurrentSlot()))
}

// EstimatedCurrentEpoch estimates the current epoch
// https://github.com/ethereum/eth2.0-specs/blob/dev/specs/phase0/beacon-chain.md#compute_start_slot_at_epoch
func (b *Beacon) EstimatedCurrentEpoch() phase0.Epoch {
	return b.EstimatedEpochAtSlot(b.EstimatedCurrentSlot())
}

// EstimatedEpochAtSlot estimates epoch at the given slot
func (b *Beacon) EstimatedEpochAtSlot(slot phase0.Slot) phase0.Epoch {
	return phase0.Epoch(uint64(slot) / b.SlotsPerEpoch)
}

// EstimatedEpochAtTime estimates epoch at the given time
func (b *Beacon) EstimatedEpochAtTime(t time.Time) phase0.Epoch {
	return b.EstimatedEpochAtSlot(b.EstimatedSlotAtTime(t))
}

// IsFirstSlotOfEpoch reports whether the slot is the first of its epoch
func (b *Beacon) IsFirstSlotOfEpoch(slot phase0.Slot) bool {
	return uint64(slot)%b.SlotsPerEpoch == 0
}

// EstimatedSyncCommitteePeriodAtEpoch estimates the current sync committee period at the given Epoch
func (b *Beacon) EstimatedSyncCommitteePeriodAtEpoch(epoch phase0.Epoch) uint64 {
	return uint64(epoch) / b.EpochsPerSyncCommitteePeriod
}

// SyncCommitteeDutyPeriodAtSlot returns the period whose sync committee is on duty (messages and contributions)
// during the given slot. A message for slot s is included in block s+1 and checked against that slot's committee,
// so in a period's last slot the next period's committee is on duty (Altair validator spec, "Sync committee").
func (b *Beacon) SyncCommitteeDutyPeriodAtSlot(slot phase0.Slot) uint64 {
	return b.EstimatedSyncCommitteePeriodAtEpoch(b.EstimatedEpochAtSlot(slot + 1))
}

// FirstEpochOfSyncPeriod calculates the first epoch of the given sync period.
func (b *Beacon) FirstEpochOfSyncPeriod(period uint64) phase0.Epoch {
	return phase0.Epoch(period * b.EpochsPerSyncCommitteePeriod)
}

// LastActionableSlotOfSyncPeriod returns the last slot in which the given period's sync committee is on duty: the
// period's second-to-last slot, as the next period's committee takes over in its last one (see
// SyncCommitteeDutyPeriodAtSlot).
func (b *Beacon) LastActionableSlotOfSyncPeriod(period uint64) phase0.Slot {
	return b.FirstSlotAtEpoch(b.FirstEpochOfSyncPeriod(period+1)) - 2
}

func (b *Beacon) FirstSlotAtEpoch(epoch phase0.Epoch) phase0.Slot {
	return phase0.Slot(uint64(epoch) * b.SlotsPerEpoch)
}

func (b *Beacon) EpochStartTime(epoch phase0.Epoch) time.Time {
	return b.SlotStartTime(b.FirstSlotAtEpoch(epoch))
}

// ProposerPreferencesFeeRecipientCutoff returns the Unix timestamp that fixes the fee recipient of the proposer
// preferences for proposal slots in proposalEpoch: the start of epoch proposalEpoch - MIN_SEED_LOOKAHEAD,
// floored at the genesis epoch (SIP #94 §5). The preferences carry the owner's fee recipient as of the last
// FeeRecipientAddressUpdated event in an execution block whose timestamp is at or before it. It depends on the
// proposal epoch alone, so every operator, and every re-emission, reads the same value.
func (b *Beacon) ProposerPreferencesFeeRecipientCutoff(proposalEpoch phase0.Epoch) uint64 {
	cutoffEpoch := phase0.Epoch(0)
	if proposalEpoch > MinSeedLookahead {
		cutoffEpoch = proposalEpoch - MinSeedLookahead
	}
	return uint64(b.EpochStartTime(cutoffEpoch).Unix()) // #nosec G115 -- genesis is after the Unix epoch
}

// IntervalDuration is the slot fraction that duty deadlines are multiples of: 1/3 of the slot before
// Gloas, 1/4 from Gloas on. ePBS retimes the deadlines to quarters — attestation/sync 1× (25%),
// aggregate/contribution 2× (50%), payload attestation 3× (75%); SIP #94 §1.
func (b *Beacon) IntervalDuration(slot phase0.Slot) time.Duration {
	intervalsPerSlot := 3
	if b.IsGloasAtSlot(slot) {
		intervalsPerSlot = 4
	}
	return b.SlotDuration / time.Duration(intervalsPerSlot)
}

// EpochDuration returns an epoch's length. It panics, rather than wrap around, where it overflows time.Duration.
func (b *Beacon) EpochDuration() time.Duration {
	epochDuration, ok := b.slotsDuration(b.SlotsPerEpoch)
	if !ok {
		panic("slots per epoch out of range")
	}
	return epochDuration
}

// ForkAtEpoch returns the beacon fork active at the epoch, Gloas included, so fork-versioned values —
// attestations, the aggregator consensus data — stamp the slot's real fork (SIP #94 §2). Forks absent
// from the map are skipped: a Beacon without a Gloas entry still resolves to the latest fork it carries.
func (b *Beacon) ForkAtEpoch(epoch phase0.Epoch) (spec.DataVersion, *phase0.Fork) {
	versions := []spec.DataVersion{
		spec.DataVersionPhase0,
		spec.DataVersionAltair,
		spec.DataVersionBellatrix,
		spec.DataVersionCapella,
		spec.DataVersionDeneb,
		spec.DataVersionElectra,
		spec.DataVersionFulu,
		DataVersionGloas,
	}

	var (
		activeVersion spec.DataVersion
		activeFork    phase0.Fork
		hasActive     bool
	)
	for _, v := range versions {
		fork, ok := b.Forks[v]
		if !ok {
			continue
		}
		if epoch < fork.Epoch {
			if !hasActive {
				panic("epoch before genesis")
			}
			return activeVersion, &activeFork
		}
		activeVersion, activeFork, hasActive = v, fork, true
	}
	if !hasActive {
		panic("no forks configured")
	}
	return activeVersion, &activeFork
}

func (b *Beacon) ForkAtVersion(version spec.DataVersion) (phase0.Fork, bool) {
	fork, ok := b.Forks[version]
	return fork, ok
}

// IsGloas reports whether the beacon fork active at the given epoch is Gloas (ePBS).
// Returns false when there is no scheduled Gloas fork (absent from Forks or far-future),
// so it is safe on pre-Gloas networks and Beacon values without a Gloas entry.
func (b *Beacon) IsGloas(epoch phase0.Epoch) bool {
	fork, ok := b.Forks[DataVersionGloas]
	return ok && epoch >= fork.Epoch
}

// IsGloasAtSlot reports whether the Gloas (ePBS) fork is active at the given slot — the slot-keyed
// shorthand for IsGloas(EstimatedEpochAtSlot(slot)) used across the duty runners and validators.
func (b *Beacon) IsGloasAtSlot(slot phase0.Slot) bool {
	return b.IsGloas(b.EstimatedEpochAtSlot(slot))
}

// GloasForkEpoch returns the scheduled Gloas (ePBS) fork epoch and whether a Gloas fork is present in
// the schedule. An unscheduled far-future epoch is returned as-is; callers that gate on it (IsGloas,
// InGloasPriorWindow) treat it as never active via the epoch comparison. GloasScheduled reports whether the
// fork is scheduled at all.
func (b *Beacon) GloasForkEpoch() (phase0.Epoch, bool) {
	fork, ok := b.Forks[DataVersionGloas]
	return fork.Epoch, ok
}

// GloasScheduled reports whether a Gloas (ePBS) fork is scheduled: present in the schedule, and not at the
// far-future epoch a beacon node gives a fork it names but hasn't scheduled.
func (b *Beacon) GloasScheduled() bool {
	epoch, ok := b.GloasForkEpoch()
	return ok && epoch != FarFutureEpoch
}

func (b *Beacon) AssertSame(other *Beacon) error {
	if b.Name != other.Name {
		return fmt.Errorf("different Name")
	}
	if b.SlotDuration != other.SlotDuration {
		return fmt.Errorf("different SlotDuration")
	}
	if b.SlotsPerEpoch != other.SlotsPerEpoch {
		return fmt.Errorf("different SlotsPerEpoch")
	}
	if b.EpochsPerSyncCommitteePeriod != other.EpochsPerSyncCommitteePeriod {
		return fmt.Errorf("different EpochsPerSyncCommitteePeriod")
	}
	if b.SyncCommitteeSize != other.SyncCommitteeSize {
		return fmt.Errorf("different SyncCommitteeSize")
	}
	if b.SyncCommitteeSubnetCount != other.SyncCommitteeSubnetCount {
		return fmt.Errorf("different SyncCommitteeSubnetCount")
	}
	if b.TargetAggregatorsPerSyncSubcommittee != other.TargetAggregatorsPerSyncSubcommittee {
		return fmt.Errorf("different TargetAggregatorsPerSyncSubcommittee")
	}
	if b.TargetAggregatorsPerCommittee != other.TargetAggregatorsPerCommittee {
		return fmt.Errorf("different TargetAggregatorsPerCommittee")
	}
	if b.GenesisForkVersion != other.GenesisForkVersion {
		return fmt.Errorf("different GenesisForkVersion")
	}
	if b.GenesisTime != other.GenesisTime {
		return fmt.Errorf("different GenesisTime")
	}
	if b.GenesisValidatorsRoot != other.GenesisValidatorsRoot {
		return fmt.Errorf("different GenesisValidatorsRoot")
	}
	if err := assertSameForks(b.Forks, other.Forks, b.EstimatedCurrentEpoch()); err != nil {
		return err
	}

	return nil
}

// FarFutureEpoch marks a fork the beacon node names but has not scheduled.
const FarFutureEpoch = phase0.Epoch(math.MaxUint64)

// ForkScheduleLagError reports two beacon configs that agree on the chain so far and disagree only about a
// fork still ahead of both: one schedules it and the other does not, or they schedule it at different epochs.
// Same genesis and same forks to date means the same chain, so such a disagreement is one client lagging its
// network's configuration — the normal state of a staggered client upgrade, until the lagging client is
// upgraded (or parts ways at the fork). Callers decide how loudly to say so; AssertSame returns it as is.
type ForkScheduleLagError struct {
	Version spec.DataVersion
	// Ours and Theirs are the two schedules; an unscheduled side carries FarFutureEpoch.
	Ours, Theirs phase0.Fork
}

func (e *ForkScheduleLagError) Error() string {
	return fmt.Sprintf("fork schedules differ ahead of the chain: %s is %s on one client and %s on the other",
		e.Version, DescribeForkSchedule(e.Ours), DescribeForkSchedule(e.Theirs))
}

// DescribeForkSchedule words a fork's schedule for logs and errors.
func DescribeForkSchedule(fork phase0.Fork) string {
	if fork.Epoch == FarFutureEpoch {
		return "not scheduled"
	}
	return fmt.Sprintf("scheduled at epoch %d (version %#x)", fork.Epoch, fork.CurrentVersion)
}

// assertSameForks compares two fork schedules. A fork unscheduled on both is the same whether a client names it
// (far-future epoch, any version) or omits it. Every fork active on either client at currentEpoch must be
// scheduled identically on both: they are on different chains otherwise. A disagreement confined to forks
// still ahead of both is a *ForkScheduleLagError.
func assertSameForks(ours, theirs map[spec.DataVersion]phase0.Fork, currentEpoch phase0.Epoch) error {
	versions := make(map[spec.DataVersion]struct{}, len(ours)+len(theirs))
	for version := range ours {
		versions[version] = struct{}{}
	}
	for version := range theirs {
		versions[version] = struct{}{}
	}
	var lag *ForkScheduleLagError
	for _, version := range slices.Sorted(maps.Keys(versions)) {
		mine, mineScheduled := scheduledFork(ours, version)
		other, otherScheduled := scheduledFork(theirs, version)
		if (!mineScheduled && !otherScheduled) || mine == other {
			continue
		}
		active := (mineScheduled && mine.Epoch <= currentEpoch) || (otherScheduled && other.Epoch <= currentEpoch)
		if active {
			return fmt.Errorf("different Forks: %s is %s on one client and %s on the other",
				version, DescribeForkSchedule(mine), DescribeForkSchedule(other))
		}
		if lag == nil {
			lag = &ForkScheduleLagError{Version: version, Ours: mine, Theirs: other}
		}
	}
	if lag != nil {
		return lag
	}
	return nil
}

// scheduledFork returns a fork's schedule and whether it is scheduled: a fork left out of forks, or named at
// FarFutureEpoch, is unscheduled and comes back at FarFutureEpoch with no version.
func scheduledFork(forks map[spec.DataVersion]phase0.Fork, version spec.DataVersion) (phase0.Fork, bool) {
	fork, ok := forks[version]
	if !ok || fork.Epoch == FarFutureEpoch {
		return phase0.Fork{Epoch: FarFutureEpoch}, false
	}
	return fork, true
}

// ExtendsForkSchedule reports whether b is other plus forks: the two differ only by a fork-schedule lag
// (AssertSame), and b schedules each fork other schedules the same way, plus at least one more. Such a b is usually
// the more up-to-date config, as a client gains a fork by being upgraded, but not always: a client left on a release
// whose fork was later dropped or postponed still names it.
func (b *Beacon) ExtendsForkSchedule(other *Beacon) bool {
	var lag *ForkScheduleLagError
	if !errors.As(other.AssertSame(b), &lag) {
		return false
	}
	for version := range other.Forks {
		theirs, scheduled := scheduledFork(other.Forks, version)
		if !scheduled {
			continue
		}
		if mine, _ := scheduledFork(b.Forks, version); mine != theirs {
			return false
		}
	}
	// The schedules differ, yet not in a fork other schedules: b schedules one more.
	return true
}
