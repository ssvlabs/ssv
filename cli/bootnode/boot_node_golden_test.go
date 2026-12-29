package bootnode

import (
	"path/filepath"
	"testing"

	"github.com/ssvlabs/ssv/cli/config/configtest"
)

// Test_config_defaults_golden is the bootnode half of the defaults backward-compatibility guard.
// The golden was captured from the original tag-based defaults; this asserts ApplyDefaults
// reproduces them exactly. It snapshots ApplyDefaults directly (not Prepare) so it stays independent
// of any ambient SSV env vars on the host/CI runner.
//
// Regenerate intentionally with:
//
//	UPDATE_GOLDEN=1 go test ./cli/bootnode -run _golden
func Test_config_defaults_golden(t *testing.T) {
	var c config
	c.ApplyDefaults()

	configtest.AssertDefaultsGolden(t, filepath.Join("testdata", "defaults.golden.json"), &c)
}

// Test_config_envNames_golden pins the bootnode's env var names.
//
// Regenerate intentionally, only when an env var is deliberately added or renamed, with:
//
//	UPDATE_GOLDEN=1 go test ./cli/bootnode -run _golden
func Test_config_envNames_golden(t *testing.T) {
	configtest.AssertEnvNamesGolden(t, filepath.Join("testdata", "envnames.golden.json"), &config{})
}

func Test_config_envNames_matchCleanenv(t *testing.T) {
	configtest.AssertEnvNamesMatchCleanenv(t, &config{})
}

func Test_config_fields_wellFormed(t *testing.T) {
	configtest.AssertFieldsWellFormed(t, &config{})
}
