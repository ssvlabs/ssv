package bootnode

import (
	"testing"

	"github.com/ssvlabs/ssv/cli/config/configtest"
)

// Test_config_defaults_complete fails if a bootnode config field has no default and isn't listed below
// as intentionally having none.
func Test_config_defaults_complete(t *testing.T) {
	intentionallyZero := []string{
		"bootnode.ExternalIP", // optional external IP override
		"bootnode.PrivateKey", // optional; generated if empty
	}

	var c config
	c.ApplyDefaults()
	configtest.AssertDefaultsComplete(t, &c, intentionallyZero)
}
