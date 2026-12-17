//go:build !alan_spec

package qbft

import (
	"testing"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectests "github.com/ssvlabs/ssv-spec/qbft/spectest/tests"

	"github.com/ssvlabs/ssv/networkconfig"
)

// runRoundRobinSpecTest checks our proposer selection against the vectors, under the test network's fork schedule.
// The vectors encode the selection the node applies from the Boole fork on, so they run only with Boole active
// (SSV_TEST_BOOLE_FORK=post, CI's spec-test-boole-post job). Before Boole the node keeps the Alan selection, which
// the alan_spec build checks.
func runRoundRobinSpecTest(t *testing.T, test *spectests.RoundRobinSpecTest) {
	netCfg := networkconfig.TestNetwork
	for _, height := range test.Heights {
		if !netCfg.BooleForkAtSlot(phase0.Slot(height)) {
			t.Skip("the node applies the vectors' proposer selection from the Boole fork on: " +
				"run with SSV_TEST_BOOLE_FORK=post (issue #3260)")
		}
	}
	assertNodeProposers(t, test, netCfg)
}
