package storage

import (
	"encoding/json"
	"fmt"

	"github.com/attestantio/go-eth2-client/spec/phase0"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/storage/basedb"
)

var (
	registryForkScheduleKey   = []byte("registry-fork-schedule")
	registryDropPendingKey    = []byte("registry-drop-pending")
	registryDroppedAtBlockKey = []byte("registry-dropped-at-block")
)

// RegistryForkSchedule records the SSV fork schedule the registry was synced under. The verdict on a
// ValidatorAdded event depends on the Glamsterdam fork epoch (the share proof of possession), so a
// registry synced under another epoch, or by a version without the rule, can differ from a fresh sync.
// The node compares it with its configured schedule at startup (cli/operator).
//
// No record, as in every database from before the record existed, means that every processed block
// was processed with the fork unscheduled.
type RegistryForkSchedule struct {
	// GlamsterdamEpoch is the SSV Glamsterdam fork epoch; nil if the fork was unscheduled.
	GlamsterdamEpoch *phase0.Epoch `json:"glamsterdam_epoch"`
	// LastProcessedBlock is the last processed block when the record was written. The event handler
	// writes the record with every block it processes, so a last processed block above it means that a
	// version without the record processed the blocks after it, with the fork unscheduled.
	LastProcessedBlock uint64 `json:"last_processed_block"`
}

// NewRegistryForkSchedule returns the record of network's fork schedule at lastProcessedBlock.
func NewRegistryForkSchedule(network *networkconfig.Network, lastProcessedBlock uint64) *RegistryForkSchedule {
	s := &RegistryForkSchedule{LastProcessedBlock: lastProcessedBlock}
	if fork := network.SSV.Forks.Glamsterdam; fork != nil {
		epoch := fork.Epoch
		s.GlamsterdamEpoch = &epoch
	}
	return s
}

// SameSchedule reports whether s and other record the same fork schedule.
func (s *RegistryForkSchedule) SameSchedule(other *RegistryForkSchedule) bool {
	a, b := s.GlamsterdamEpoch, other.GlamsterdamEpoch
	return (a == nil) == (b == nil) && (a == nil || *a == *b)
}

// GetRegistryForkSchedule returns the stored RegistryForkSchedule, if any.
func (s *storage) GetRegistryForkSchedule(r basedb.Reader) (*RegistryForkSchedule, bool, error) {
	obj, found, err := s.db.UsingReader(r).Get(OperatorStoragePrefix, registryForkScheduleKey)
	if err != nil {
		return nil, false, fmt.Errorf("db: %w", err)
	}
	if !found {
		return nil, false, nil
	}
	schedule := &RegistryForkSchedule{}
	if err := json.Unmarshal(obj.Value, schedule); err != nil {
		return nil, false, fmt.Errorf("unmarshal: %w", err)
	}
	return schedule, true, nil
}

// SaveRegistryForkSchedule stores schedule.
func (s *storage) SaveRegistryForkSchedule(rw basedb.ReadWriter, schedule *RegistryForkSchedule) error {
	b, err := json.Marshal(schedule)
	if err != nil {
		return fmt.Errorf("marshal: %w", err)
	}
	if err := s.db.Using(rw).Set(OperatorStoragePrefix, registryForkScheduleKey, b); err != nil {
		return fmt.Errorf("db: %w", err)
	}
	return nil
}

func (s *storage) dropRegistryForkSchedule() error {
	return s.db.DropPrefix(append(append([]byte{}, OperatorStoragePrefix...), registryForkScheduleKey...))
}
