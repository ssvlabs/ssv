package networkconfig

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/attestantio/go-eth2-client/spec/phase0"
)

// GasLimitScheduleEntry is one entry of the GAS_LIMIT_SCHEDULE beacon config value (EIP-8261): from Epoch on,
// GasLimit is the default gas limit validators target when their operator hasn't configured one.
type GasLimitScheduleEntry struct {
	Epoch    phase0.Epoch
	GasLimit uint64
}

// NewGasLimitSchedule validates a gas-limit schedule and returns it sorted by epoch. It rejects two entries for
// the same epoch, which would leave the scheduled value for that epoch ambiguous, and a zero gas limit. An empty
// schedule is valid and comes back nil.
func NewGasLimitSchedule(entries []GasLimitScheduleEntry) ([]GasLimitScheduleEntry, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	sorted := slices.Clone(entries)
	slices.SortFunc(sorted, func(a, b GasLimitScheduleEntry) int { return cmp.Compare(a.Epoch, b.Epoch) })
	for i, entry := range sorted {
		if entry.GasLimit == 0 {
			return nil, fmt.Errorf("zero gas limit at epoch %d", entry.Epoch)
		}
		if i > 0 && sorted[i-1].Epoch == entry.Epoch {
			return nil, fmt.Errorf("duplicate epoch %d", entry.Epoch)
		}
	}
	return sorted, nil
}

// ScheduledGasLimit mirrors the consensus-specs (Gloas) get_scheduled_gas_limit: the gas limit of the
// GasLimitSchedule entry with the largest epoch not after the given one, and false when there is none (no
// schedule, or the epoch precedes its first entry). GasLimitSchedule must be sorted by epoch (NewGasLimitSchedule).
func (b *Beacon) ScheduledGasLimit(epoch phase0.Epoch) (uint64, bool) {
	for i := len(b.GasLimitSchedule) - 1; i >= 0; i-- {
		if b.GasLimitSchedule[i].Epoch <= epoch {
			return b.GasLimitSchedule[i].GasLimit, true
		}
	}
	return 0, false
}

// EffectiveGasLimitSchedule is the part of a gas-limit schedule that can still change a signed value from some epoch
// on: the gas limit scheduled at that epoch and the entries after it. Superseded entries, and the epoch the current
// value took effect at, don't matter any more.
type EffectiveGasLimitSchedule struct {
	// Current is the gas limit scheduled at the epoch, 0 when no entry applies yet (a schedule never holds a zero
	// gas limit, see NewGasLimitSchedule).
	Current uint64
	// Upcoming are the entries after the epoch, sorted by epoch.
	Upcoming []GasLimitScheduleEntry
}

// EffectiveGasLimitSchedule is the config's gas-limit schedule as seen from the epoch (see EffectiveGasLimitSchedule),
// normalized: an upcoming entry that repeats the value before it changes nothing and is left out.
func (b *Beacon) EffectiveGasLimitSchedule(epoch phase0.Epoch) EffectiveGasLimitSchedule {
	current, _ := b.ScheduledGasLimit(epoch)
	var upcoming []GasLimitScheduleEntry
	for _, entry := range b.GasLimitSchedule {
		if entry.Epoch > epoch {
			upcoming = append(upcoming, entry)
		}
	}
	return EffectiveGasLimitSchedule{Current: current, Upcoming: upcoming}.normalized()
}

// normalized drops the upcoming entries that repeat the gas limit before them (Current for the first), which don't
// change the gas limit at any epoch. Upcoming must be sorted by epoch.
func (s EffectiveGasLimitSchedule) normalized() EffectiveGasLimitSchedule {
	var upcoming []GasLimitScheduleEntry
	previous := s.Current
	for _, entry := range s.Upcoming {
		if entry.GasLimit != previous {
			upcoming = append(upcoming, entry)
			previous = entry.GasLimit
		}
	}
	return EffectiveGasLimitSchedule{Current: s.Current, Upcoming: upcoming}
}

// Equal reports whether two effective schedules yield the same gas limit at every epoch from theirs on: they are
// compared normalized, so an upcoming entry that repeats the value before it doesn't make them differ.
func (s EffectiveGasLimitSchedule) Equal(other EffectiveGasLimitSchedule) bool {
	s, other = s.normalized(), other.normalized()
	return s.Current == other.Current && slices.Equal(s.Upcoming, other.Upcoming)
}

// Extends reports whether s is other plus upcoming entries: the same current gas limit, each of other's upcoming
// entries, and at least one more (both normalized). Analogous to Beacon.ExtendsForkSchedule: a client gains an entry
// by being upgraded, so such an s is usually the more up-to-date schedule.
func (s EffectiveGasLimitSchedule) Extends(other EffectiveGasLimitSchedule) bool {
	s, other = s.normalized(), other.normalized()
	if s.Current != other.Current || len(s.Upcoming) <= len(other.Upcoming) {
		return false
	}
	for _, entry := range other.Upcoming {
		if !slices.Contains(s.Upcoming, entry) {
			return false
		}
	}
	return true
}

// IsEmpty reports whether no entry applies at the epoch or after it.
func (s EffectiveGasLimitSchedule) IsEmpty() bool {
	return s.Current == 0 && len(s.Upcoming) == 0
}

// String is a compact rendering for logs, also usable as a key.
func (s EffectiveGasLimitSchedule) String() string {
	var b strings.Builder
	if s.Current == 0 {
		b.WriteString("current: none")
	} else {
		fmt.Fprintf(&b, "current: %d", s.Current)
	}
	for _, entry := range s.Upcoming {
		fmt.Fprintf(&b, ", from epoch %d: %d", entry.Epoch, entry.GasLimit)
	}
	return b.String()
}
