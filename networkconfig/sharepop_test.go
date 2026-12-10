package networkconfig

import (
	"math"
	"strconv"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
)

func sharePoPTestNetwork(fork *GlamsterdamFork, chainID uint64) Network {
	beacon := *TestNetwork.Beacon
	beacon.GenesisTime = time.Unix(1_700_000_000, 0)
	ssv := *TestNetwork.SSV
	ssv.ChainID = chainID
	ssv.Forks.Glamsterdam = fork
	return Network{Beacon: &beacon, SSV: &ssv}
}

func TestSharePoPAtBlockTime(t *testing.T) {
	n := sharePoPTestNetwork(&GlamsterdamFork{Epoch: 5}, 1)
	require.True(t, n.GlamsterdamForkScheduled())
	require.True(t, n.SharePoPForkScheduled())
	start := func(e phase0.Epoch) uint64 { return uint64(n.EpochStartTime(e).Unix()) } // #nosec G115 -- test values

	require.False(t, n.SharePoPAtBlockTime(0))
	require.False(t, n.SharePoPAtBlockTime(start(4)))
	require.False(t, n.SharePoPAtBlockTime(start(5)-1), "one second before the fork epoch")
	require.True(t, n.SharePoPAtBlockTime(start(5)), "exactly at the fork epoch")
	require.True(t, n.SharePoPAtBlockTime(start(5)+1))
	require.True(t, n.SharePoPAtBlockTime(start(5000)), "well after")
	require.True(t, n.SharePoPAtBlockTime(math.MaxUint64))

	genesis := sharePoPTestNetwork(&GlamsterdamFork{Epoch: 0}, 1)
	require.True(t, genesis.SharePoPAtBlockTime(uint64(genesis.GenesisTime.Unix())), "a fork at genesis covers every block from genesis") // #nosec G115 -- test value
	require.False(t, genesis.SharePoPAtBlockTime(uint64(genesis.GenesisTime.Unix())-1))                                                   // #nosec G115 -- test value

	unscheduled := sharePoPTestNetwork(nil, 0)
	require.False(t, unscheduled.GlamsterdamForkScheduled())
	require.False(t, unscheduled.SharePoPForkScheduled())
	require.False(t, unscheduled.SharePoPAtBlockTime(0))
	require.False(t, unscheduled.SharePoPAtBlockTime(math.MaxUint64))
}

func TestSharePoPValidate(t *testing.T) {
	require.NoError(t, sharePoPTestNetwork(nil, 0).Validate(), "no fork needs no ChainID")
	require.NoError(t, sharePoPTestNetwork(&GlamsterdamFork{Epoch: 0}, 1).Validate())
	require.NoError(t, sharePoPTestNetwork(&GlamsterdamFork{Epoch: 5}, 1).Validate())
	require.ErrorContains(t, sharePoPTestNetwork(&GlamsterdamFork{Epoch: 5}, 0).Validate(), "ChainID")
	require.ErrorContains(t, sharePoPTestNetwork(&GlamsterdamFork{Epoch: math.MaxUint64}, 1).Validate(), "overflows")

	// The highest epoch convertible to a slot can still overflow the time conversion.
	n := sharePoPTestNetwork(nil, 1)
	n.SSV.Forks.Glamsterdam = &GlamsterdamFork{Epoch: n.maxEpochConvertibleToSlot()}
	require.ErrorContains(t, n.Validate(), "overflows time conversion")
}

func TestSharePoPConfigRoundTrip(t *testing.T) {
	base := `
Name: pop
DomainType: "0x00000502"
RegistrySyncOffset: 1
RegistryContractAddr: "0xBFfF570853d97636b78ebf262af953308924D3D8"
DiscoveryProtocolID: "0x737376647635"
`
	for _, epoch := range []phase0.Epoch{0, 6} {
		t.Run("scheduled at "+itoa(epoch), func(t *testing.T) {
			var ssv SSV
			require.NoError(t, yaml.Unmarshal([]byte(base+"ChainID: 3151908\nForks:\n  Boole: 9\n  Glamsterdam: "+itoa(epoch)+"\n"), &ssv))
			require.EqualValues(t, 3151908, ssv.ChainID)
			require.Equal(t, &GlamsterdamFork{Epoch: epoch}, ssv.Forks.Glamsterdam)
			require.EqualValues(t, 9, ssv.Forks.Boole)

			out, err := yaml.Marshal(&ssv)
			require.NoError(t, err)
			require.Contains(t, string(out), "Glamsterdam: "+itoa(epoch))
			var back SSV
			require.NoError(t, yaml.Unmarshal(out, &back))
			require.Equal(t, ssv, back)

			js, err := ssv.MarshalJSON()
			require.NoError(t, err)
			require.Contains(t, string(js), `"glamsterdam":"`+itoa(epoch)+`"`, "phase0.Epoch is a JSON string, as for boole")
			var backJSON SSV
			require.NoError(t, backJSON.UnmarshalJSON(js))
			require.Equal(t, ssv, backJSON)
		})
	}
	t.Run("omitted", func(t *testing.T) {
		var ssv SSV
		require.NoError(t, yaml.Unmarshal([]byte(base+"Forks:\n  Boole: 9\n"), &ssv))
		require.Nil(t, ssv.Forks.Glamsterdam)
		require.Zero(t, ssv.ChainID)

		out, err := yaml.Marshal(&ssv)
		require.NoError(t, err)
		require.NotContains(t, string(out), "Glamsterdam")
		js, err := ssv.MarshalJSON()
		require.NoError(t, err)
		require.NotContains(t, string(js), "glamsterdam")
		var backJSON SSV
		require.NoError(t, backJSON.UnmarshalJSON(js))
		require.Nil(t, backJSON.Forks.Glamsterdam)
	})
}

func itoa(e phase0.Epoch) string {
	return strconv.FormatUint(uint64(e), 10)
}

func TestBuiltinNetworksChainID(t *testing.T) {
	want := map[string]uint64{
		"mainnet":       1,
		"holesky":       17000,
		"holesky-stage": 17000,
		"hoodi":         560048,
		"hoodi-stage":   560048,
		"sepolia":       11155111,
		"local-testnet": 3151908,
	}
	require.Len(t, supportedSSVConfigs, len(want), "every built-in network is listed here")
	for name, chainID := range want {
		cfg, err := SSVConfigByName(name)
		require.NoError(t, err, name)
		require.Equal(t, chainID, cfg.ChainID, name)
	}

	// The SSV Glamsterdam fork is at each network's Gloas fork epoch; hoodi-stage runs on the Hoodi
	// chain, so it shares Hoodi's. Mainnet has none yet, and the other networks stay unscheduled.
	forkEpochs := map[string]phase0.Epoch{
		"hoodi":       143616,
		"hoodi-stage": 143616,
		"sepolia":     353024,
	}
	require.Equal(t, HoodiSSV.Forks.Glamsterdam.Epoch, HoodiStageSSV.Forks.Glamsterdam.Epoch,
		"hoodi-stage forks with the Hoodi chain")
	for name := range want {
		cfg, err := SSVConfigByName(name)
		require.NoError(t, err, name)
		epoch, scheduled := forkEpochs[name]
		if !scheduled {
			require.Nil(t, cfg.Forks.Glamsterdam, "%s must not schedule the Glamsterdam fork", name)
			continue
		}
		require.NotNil(t, cfg.Forks.Glamsterdam, name)
		require.Equal(t, epoch, cfg.Forks.Glamsterdam.Epoch, name)
	}
}
