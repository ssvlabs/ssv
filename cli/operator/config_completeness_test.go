package operator

import (
	"testing"

	"github.com/ssvlabs/ssv/cli/config/configtest"
)

// Test_config_defaults_complete fails if an operator config field has no default and isn't listed below
// as intentionally having none.
func Test_config_defaults_complete(t *testing.T) {
	// yamlPath of every env-backed field that legitimately has no non-zero default.
	intentionallyZero := []string{
		// opt-in / disable flags (default off)
		"AllowDangerousProposerDelay", "LegacyProposerRoundTimeout", "EnableDoppelgangerProtection", "EnableProfile", "EnableTraces",
		"WithPing", "db.Reporting", "exporter.Enabled", "eth2.WithParallelSubmissions",
		"eth2.WithWeightedAttestationData", "p2p.DisableIPRateLimit", "p2p.DiscoveryTrace",
		"p2p.Libp2pTrace", "p2p.PubSubTrace", "ssv.ValidatorOptions.FullNode",
		// optional values / paths / keys (no default)
		"LocalEventsPath", "NetworkPrivateKey", "OperatorPrivateKey", "SSVAPIAddress",
		"KeyStore.PasswordFile", "KeyStore.PrivateKeyFile", "SSVSigner.Endpoint", "SSVSigner.KeystoreFile",
		"SSVSigner.KeystorePasswordFile", "SSVSigner.ServerCertFile", "p2p.Bootnodes", "p2p.HostAddress",
		"p2p.HostDNS", "p2p.Subnets", "p2p.TrustedPeers", "ssv.CustomDomainType", "ssv.CustomNetwork",
		// optional ports / sizes / timeouts (0 = disabled, or a library/runtime default applies later)
		"MetricsAPIPort", "SSVAPIPort", "WebSocketAPIPort", "ProposerDelay", "ProposerDelayEPBS",
		"eth2.CommonTimeout", "eth2.LongTimeout", "eth2.ProposalSoftTimeout",
		"p2p.PubsubMsgCacheTTL", "p2p.PubsubOutQueueSize", "p2p.PubsubValidateThrottle",
		"p2p.PubsubValidationQueueSize", "ssv.ValidatorOptions.ExperimentalGasLimit",
		"ssv.ValidatorOptions.ExperimentalGasLimitEPBS",
	}

	var c config
	c.ApplyDefaults()
	configtest.AssertDefaultsComplete(t, &c, intentionallyZero)
}
