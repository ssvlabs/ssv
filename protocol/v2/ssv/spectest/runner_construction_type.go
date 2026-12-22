package spectest

import (
	"encoding/hex"
	"fmt"
	"testing"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	spectests "github.com/ssvlabs/ssv-spec/qbft/spectest/tests"
	specssv "github.com/ssvlabs/ssv-spec/ssv"
	"github.com/ssvlabs/ssv-spec/types"
	"github.com/stretchr/testify/require"

	runnertesting "github.com/ssvlabs/ssv/protocol/v2/ssv/testing"
	protocoltesting "github.com/ssvlabs/ssv/protocol/v2/testing"
	"github.com/ssvlabs/ssv/protocol/v2/types/gloas"
)

type RunnerConstructionSpecTest struct {
	Name   string
	Shares map[phase0.ValidatorIndex]*types.Share
	// BuilderEntries configure the proposer-preferences runner (SIP #94 §5).
	BuilderEntries []specssv.BuilderEntry
	// RoleError is the error text construction must return for a role (empty for none), RoleErrorCode the error
	// code. A role is listed in one of the two.
	RoleError     map[types.RunnerRole]string
	RoleErrorCode map[types.RunnerRole]int
}

func (test *RunnerConstructionSpecTest) TestName() string {
	return "RunnerConstruction " + test.Name
}

func (test *RunnerConstructionSpecTest) Run(t *testing.T) {
	logger := protocoltesting.SpectestLogger(t)
	require.False(t, len(test.RoleError) == 0 && len(test.RoleErrorCode) == 0, "no roles")

	builders := builderConfigFromSpec(test.BuilderEntries)

	for role, expectedError := range test.RoleError {
		_, err := runnertesting.ConstructBaseRunnerWithShareMapAndBuilders(logger, role, test.Shares, builders)
		if len(expectedError) > 0 {
			require.Error(t, err)
			require.Contains(t, err.Error(), expectedError)
		} else {
			require.NoError(t, err)
		}
	}

	for role, expectedErrorCode := range test.RoleErrorCode {
		_, err := runnertesting.ConstructBaseRunnerWithShareMapAndBuilders(logger, role, test.Shares, builders)
		spectests.AssertErrorCode(t, adjustExpectedErrorCode(expectedErrorCode), err)
	}
}

// builderConfigFromSpec maps the vector's builder entries onto the node's config. The node's config requires a URL
// per entry, the spec's does not: an entry without one gets a placeholder of its own.
func builderConfigFromSpec(entries []specssv.BuilderEntry) gloas.BuilderConfig {
	cfg := gloas.BuilderConfig{Entries: make([]gloas.BuilderEntry, 0, len(entries))}
	for i, e := range entries {
		entry := gloas.BuilderEntry{URL: e.URL}
		if entry.URL == "" {
			entry.URL = fmt.Sprintf("https://builder-%d.example", i)
		}
		if e.Data != nil { // nil selects the default, derived from the URL, in both configs
			entry.AuthData = "0x" + hex.EncodeToString(e.Data)
		}
		cfg.Entries = append(cfg.Entries, entry)
	}
	return cfg
}

func (test *RunnerConstructionSpecTest) GetPostState() (any, error) {
	return nil, nil
}
