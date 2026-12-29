package cli

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/networkconfig"
)

// runGenerateConfig runs generate-config with the given flags and returns the config it writes.
func runGenerateConfig(t *testing.T, flags ...string) SSVConfig {
	t.Helper()

	out := filepath.Join(t.TempDir(), "config.yaml")
	parseFlags(t, append(flags, "--output-path="+out)...)
	generateConfigCmd.Run(generateConfigCmd, nil)

	data, err := os.ReadFile(out)
	require.NoError(t, err)

	var cfg SSVConfig
	require.NoError(t, yaml.Unmarshal(data, &cfg))
	require.NotNil(t, cfg.SSV.CustomNetwork)
	return cfg
}

// parseFlags parses the flags as on the command line. They are package variables, which keep the values of
// an earlier run, so all of them are first reset, as if none had been passed.
func parseFlags(t *testing.T, flags ...string) {
	t.Helper()

	for _, name := range flagNames() {
		flag := generateConfigCmd.Flag(name)
		require.NoError(t, flag.Value.Set(flag.DefValue))
		flag.Changed = false
	}
	require.NoError(t, generateConfigCmd.ParseFlags(flags))
}

// flagNames returns the names of the command's flags. They are read from the usage text, because listing the
// flags takes pflag, which is only an indirect dependency.
func flagNames() []string {
	return submatches(`(?m)^ .*?--([\w-]+)`, generateConfigCmd.LocalFlags().FlagUsages())
}

// submatches returns the text of the pattern's group in each match.
func submatches(pattern, text string) []string {
	matches := regexp.MustCompile(pattern).FindAllStringSubmatch(text, -1)
	groups := make([]string, len(matches))
	for i, match := range matches {
		groups[i] = match[1]
	}
	return groups
}

func TestGenerateConfigDefaults(t *testing.T) {
	// Without flags the network is the local testnet, except for the validator count, which has no flag.
	want := *defaultNetwork
	want.TotalEthereumValidators = 0

	require.Equal(t, want.String(), runGenerateConfig(t).SSV.CustomNetwork.String())
}

// An empty name keeps a database usable that was created before generated networks had one.
func TestGenerateConfigEmptyNetworkName(t *testing.T) {
	require.Empty(t, runGenerateConfig(t, "--ssv-network-name=").SSV.CustomNetwork.Name)
}

func TestGenerateConfigForkOverrides(t *testing.T) {
	cfg := runGenerateConfig(t, "--ssv-boole-fork-epoch=100", "--ssv-next-domain=0x00000404")

	require.Equal(t, phase0.Epoch(100), cfg.SSV.CustomNetwork.Forks.Boole)
	require.Equal(t, spectypes.DomainType{0x00, 0x00, 0x04, 0x04}, cfg.SSV.CustomNetwork.NextDomainType)
}

func TestGenerateConfigGlamsterdamFork(t *testing.T) {
	testCases := []struct {
		name        string
		flags       []string
		wantFork    *networkconfig.GlamsterdamFork
		wantChainID uint64
	}{
		{
			name:        "left out",
			wantChainID: defaultNetwork.ChainID,
		},
		{
			name:        "max uint64 means unscheduled",
			flags:       []string{"--ssv-glamsterdam-fork-epoch=18446744073709551615"},
			wantChainID: defaultNetwork.ChainID,
		},
		{
			name:        "epoch 0 is a fork at genesis",
			flags:       []string{"--ssv-glamsterdam-fork-epoch=0"},
			wantFork:    &networkconfig.GlamsterdamFork{Epoch: 0},
			wantChainID: defaultNetwork.ChainID,
		},
		{
			name:        "later epoch and another chain ID",
			flags:       []string{"--ssv-glamsterdam-fork-epoch=100", "--ssv-chain-id=12345"},
			wantFork:    &networkconfig.GlamsterdamFork{Epoch: 100},
			wantChainID: 12345,
		},
		{
			name:        "chain ID without the fork",
			flags:       []string{"--ssv-chain-id=12345"},
			wantChainID: 12345,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			ssv := runGenerateConfig(t, tc.flags...).SSV.CustomNetwork

			require.Equal(t, tc.wantFork, ssv.Forks.Glamsterdam)
			require.Equal(t, tc.wantChainID, ssv.ChainID)
			require.NoError(t, networkconfig.Network{Beacon: networkconfig.TestNetwork.Beacon, SSV: ssv}.Validate())
		})
	}
}

func TestGenerateConfigInvalidFlags(t *testing.T) {
	testCases := []struct {
		flag    string
		wantErr string
	}{
		{"--ssv-network-name=dev/net", `invalid --ssv-network-name: "dev/net" contains a slash`},
		{"--ssv-domain=0x123456", "invalid --ssv-domain: expected 4 bytes, got 3"},
		{"--ssv-next-domain=0x1234567890", "invalid --ssv-next-domain: expected 4 bytes, got 5"},
		{"--ssv-registry-contract-addr=0x1234", "invalid --ssv-registry-contract-addr: expected 20 bytes, got 2"},
		{"--ssv-registry-contract-addr=0xYourAddress", "invalid --ssv-registry-contract-addr: encoding/hex: invalid byte: U+0059 'Y'"},
		{"--ssv-discovery-protocol-id=0x1234567890", "invalid --ssv-discovery-protocol-id: expected 6 bytes, got 5"},
		{"--ssv-discovery-protocol-id=0x1234567890abcd", "invalid --ssv-discovery-protocol-id: expected 6 bytes, got 7"},
	}

	for _, tc := range testCases {
		t.Run(tc.flag, func(t *testing.T) {
			parseFlags(t, tc.flag)

			_, err := networkFromFlags()
			require.EqualError(t, err, tc.wantErr)
		})
	}
}

// The guide has to match the command: its table lists the command's flags, its examples run, and its YAML
// shows the network that the last example generates.
func TestGenerateConfigGuide(t *testing.T) {
	data, err := os.ReadFile("GENERATE_CONFIG.md")
	require.NoError(t, err)
	guide := string(data)

	require.ElementsMatch(t, flagNames(), submatches("(?m)^\\| `--([\\w-]+)`", guide))

	var generated SSVConfig
	for _, example := range submatches("(?s)\nssvnode generate-config (.*?)\n```", guide) {
		flags := strings.Fields(strings.NewReplacer("\\\n", "", `"`, "").Replace(example))
		generated = runGenerateConfig(t, flags...)
		// runGenerateConfig skips this check, which the command makes before it runs.
		require.NoError(t, generateConfigCmd.ValidateRequiredFlags())
	}

	shown := submatches("(?s)```yaml\n(.*?)```", guide)
	require.Len(t, shown, 1)
	var want SSVConfig
	decoder := yaml.NewDecoder(strings.NewReader(shown[0]))
	decoder.KnownFields(true)
	require.NoError(t, decoder.Decode(&want))
	require.Equal(t, want.SSV, generated.SSV)
}
