package networkconfig

import (
	"cmp"
	"fmt"
	"slices"

	"github.com/attestantio/go-eth2-client/spec/phase0"
)

// GasLimitScheduleEntry is one entry of a network's gas-limit schedule, in the format of EIP-8261's
// GAS_LIMIT_SCHEDULE: from Epoch on, GasLimit is the target gas limit validators sign in proposer preferences when
// their operator hasn't configured one.
type GasLimitScheduleEntry struct {
	Epoch    phase0.Epoch `json:"epoch" yaml:"Epoch"`
	GasLimit uint64       `json:"gas_limit" yaml:"GasLimit"`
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

// ScheduledGasLimit mirrors the consensus-specs (Gloas) get_scheduled_gas_limit over the SSV config's schedule: the
// gas limit of the GasLimitSchedule entry with the largest epoch not after the given one, and false when there is
// none (no schedule, or the epoch precedes its first entry). GasLimitSchedule must be sorted by epoch
// (NewGasLimitSchedule).
func (s *SSV) ScheduledGasLimit(epoch phase0.Epoch) (uint64, bool) {
	for i := len(s.GasLimitSchedule) - 1; i >= 0; i-- {
		if s.GasLimitSchedule[i].Epoch <= epoch {
			return s.GasLimitSchedule[i].GasLimit, true
		}
	}
	return 0, false
}
