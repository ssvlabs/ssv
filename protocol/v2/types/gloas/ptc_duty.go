package gloas

import (
	eth2apiv1 "github.com/attestantio/go-eth2-client/api/v1"
	"github.com/attestantio/go-eth2-client/spec/phase0"
)

// PTCDuty is one validator's Payload Timeliness Committee assignment for a slot, as returned by the beacon
// node's /eth/v1/validator/duties/ptc/{epoch} endpoint.
type PTCDuty = eth2apiv1.PTCDuty

// PTCDuties is the beacon node's answer for an epoch: the assignments and the dependent_root they were
// derived from — the block closing the epoch two before, so only a reorg past that block changes them.
type PTCDuties struct {
	DependentRoot phase0.Root
	Duties        []*PTCDuty
}
