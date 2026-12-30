package operator

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ssvlabs/ssv/cli/config/configtest"
)

// Test_config_defaults_golden is the project-wide backward-compatibility guard for moving config
// defaults out of cleanenv env-default tags into code. The golden was captured from the original
// tag-based defaults; this asserts ApplyDefaults reproduces them exactly, and that no field silently
// gains or loses a default. It snapshots ApplyDefaults directly (not load) so it stays independent
// of any ambient SSV env vars on the host/CI runner (e.g. HOST_ADDRESS).
//
// Regenerate intentionally — only when a default change is deliberate — with:
//
//	UPDATE_GOLDEN=1 go test ./cli/operator -run _golden
func Test_config_defaults_golden(t *testing.T) {
	var c config
	c.ApplyDefaults()

	configtest.AssertDefaultsGolden(t, filepath.Join("testdata", "defaults.golden.json"), &c)
}

// Test_config_envNames_golden pins the operator's env var names. It does not replace literal-name load
// tests like Test_config_load_legacyProposerRoundTimeout for the settings operators reach for
// mid-incident.
//
// Regenerate intentionally, only when an env var is deliberately added or renamed, with:
//
//	UPDATE_GOLDEN=1 go test ./cli/operator -run _golden
func Test_config_envNames_golden(t *testing.T) {
	configtest.AssertEnvNamesGolden(t, filepath.Join("testdata", "envnames.golden.json"), &config{})
}

func Test_config_envNames_matchCleanenv(t *testing.T) {
	configtest.AssertEnvNamesMatchCleanenv(t, &config{})
}

func Test_config_fields_wellFormed(t *testing.T) {
	configtest.AssertFieldsWellFormed(t, &config{})
}

// Test_config_load_missingRequiredFieldErrors guards the other half of the defaults migration:
// ApplyDefaults must NOT seed the env-required fields (eth1 ETH1Addr, eth2 BeaconNodeAddr). Were one
// seeded, it would be non-zero before ReadConfig and cleanenv would silently stop enforcing it. A
// config that omits both must therefore still fail to load.
func Test_config_load_missingRequiredFieldErrors(t *testing.T) {
	var c config
	path := filepath.Join(t.TempDir(), "config.yaml")
	require.NoError(t, os.WriteFile(path, []byte("p2p:\n  TcpPort: 13001\n"), 0o600))
	require.Error(t, c.load(path, ""))
}
