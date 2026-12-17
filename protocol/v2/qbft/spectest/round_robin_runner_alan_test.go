//go:build alan_spec

package qbft

import (
	"testing"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectests "github.com/ssvlabs/ssv-spec/qbft/spectest/tests"
)

// preBooleForkNetConfig routes Proposer to the pre-Boole round-robin selection, which is
// what the Alan vectors encode.
type preBooleForkNetConfig struct{}

func (preBooleForkNetConfig) EstimatedEpochAtSlot(phase0.Slot) phase0.Epoch { return 0 }
func (preBooleForkNetConfig) BooleForkAtSlot(phase0.Slot) bool              { return false }

// runRoundRobinSpecTest checks our pre-Boole proposer selection against the Alan vectors.
func runRoundRobinSpecTest(t *testing.T, test *spectests.RoundRobinSpecTest) {
	assertNodeProposers(t, test, preBooleForkNetConfig{})
}
