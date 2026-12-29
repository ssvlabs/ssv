package runner

import (
	"fmt"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"

	ssvtypes "github.com/ssvlabs/ssv/protocol/v2/types"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

func validatorDutyFromDuty(duty spectypes.Duty) (*spectypes.ValidatorDuty, error) {
	if duty == nil {
		return nil, fmt.Errorf("duty is nil")
	}

	validatorDuty, ok := duty.(*spectypes.ValidatorDuty)
	if !ok {
		return nil, fmt.Errorf("duty is not a ValidatorDuty: %T", duty)
	}
	if validatorDuty == nil {
		return nil, fmt.Errorf("validator duty is nil")
	}

	return validatorDuty, nil
}

func (b *BaseRunner) currentValidatorDuty() (*spectypes.ValidatorDuty, error) {
	if !b.hasDutyAssigned() {
		return nil, fmt.Errorf("no current duty assigned")
	}

	// CurrentDuty is not nil if State is not nil by construction.
	return validatorDutyFromDuty(b.State.CurrentDuty)
}

func committeeDutyFromDuty(duty spectypes.Duty) (*spectypes.CommitteeDuty, error) {
	if duty == nil {
		return nil, fmt.Errorf("duty is nil")
	}

	committeeDuty, ok := duty.(*spectypes.CommitteeDuty)
	if !ok {
		return nil, fmt.Errorf("duty is not a CommitteeDuty: %T", duty)
	}
	if committeeDuty == nil {
		return nil, fmt.Errorf("committee duty is nil")
	}

	return committeeDuty, nil
}

func (b *BaseRunner) currentCommitteeDuty() (*spectypes.CommitteeDuty, error) {
	if !b.hasDutyAssigned() {
		return nil, fmt.Errorf("no current duty assigned")
	}

	// CurrentDuty is not nil if State is not nil by construction.
	return committeeDutyFromDuty(b.State.CurrentDuty)
}

func (b *BaseRunner) currentDutySlot() (phase0.Slot, error) {
	if !b.hasDutyAssigned() {
		return 0, fmt.Errorf("no current duty assigned")
	}

	// CurrentDuty is not nil if State is not nil by construction.
	switch duty := b.State.CurrentDuty.(type) {
	case *spectypes.ValidatorDuty:
		if duty == nil {
			return 0, fmt.Errorf("validator duty is nil")
		}
		return duty.DutySlot(), nil
	case *spectypes.CommitteeDuty:
		if duty == nil {
			return 0, fmt.Errorf("committee duty is nil")
		}
		return duty.DutySlot(), nil
	case *spectypes.AggregatorCommitteeDuty:
		if duty == nil {
			return 0, fmt.Errorf("aggregator committee duty is nil")
		}
		return duty.DutySlot(), nil
	default:
		return 0, fmt.Errorf("unsupported duty type: %T", b.State.CurrentDuty)
	}
}

// runningDutySlot is the slot of the duty the runner last started, finished or not, or 0 before its first duty (or on a
// nil runner). Value checks pin values to it, and skip the pin on 0.
func (b *BaseRunner) runningDutySlot() phase0.Slot {
	if b == nil {
		return 0
	}
	slot, err := b.currentDutySlot()
	if err != nil {
		return 0
	}
	return slot
}

// decidedAttestationVote extracts the committee runner's decided consensus value: the head block root and FFG
// checkpoints both forks' votes carry, as a PreGloasBeaconVote, plus on Gloas-and-later slots the payload-status
// index (SIP #94 §2). The concrete type — fixed by the caller's decode prototype — selects the fork: a
// GloasBeaconVote yields a non-nil index, a PreGloasBeaconVote a nil one. The vote is validated too: the value
// check has already validated any decided value, so this only guards against that check regressing.
func decidedAttestationVote(value spectypes.Encoder) (*ssvtypes.PreGloasBeaconVote, *phase0.CommitteeIndex, error) {
	switch v := value.(type) {
	case *gloas.GloasBeaconVote:
		if err := v.Validate(); err != nil {
			return nil, nil, err
		}
		index := v.AttestationDataIndex
		return &ssvtypes.PreGloasBeaconVote{BlockRoot: v.BlockRoot, Source: v.Source, Target: v.Target}, &index, nil
	case *ssvtypes.PreGloasBeaconVote:
		if err := v.Validate(); err != nil {
			return nil, nil, err
		}
		return v, nil, nil
	case nil:
		return nil, nil, fmt.Errorf("decided value is nil")
	default:
		return nil, nil, fmt.Errorf("decided value is not a beacon vote: %T", value)
	}
}
