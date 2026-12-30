package ssvtestingutils

import (
	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectypes "github.com/ssvlabs/ssv-spec/types"
	spectestingutils "github.com/ssvlabs/ssv-spec/types/testingutils"
)

// TestingContributionsAt returns copies of ssv-spec's testing contributions, moved to slot: one per subcommittee 0 to 2,
// each with its own selection proof.
func TestingContributionsAt(slot phase0.Slot) spectypes.Contributions {
	contributions := make(spectypes.Contributions, 0, len(spectestingutils.TestingContributionsData))
	for _, fixture := range spectestingutils.TestingContributionsData {
		contribution := *fixture
		contribution.Contribution.Slot = slot
		contributions = append(contributions, &contribution)
	}
	return contributions
}
