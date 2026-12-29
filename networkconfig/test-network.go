package networkconfig

import (
	"maps"
	"math"
	"math/big"
	"os"
	"strings"
	"time"

	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	ethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"

	spectypes "github.com/ssvlabs/ssv-spec/types"
)

// TestNetworkWithGloas returns a copy of TestNetwork with the Gloas (ePBS) fork scheduled at
// forkEpoch, for tests that exercise Gloas fork-gated behavior. TestNetwork itself has no Gloas fork.
// Forks TestNetwork schedules after forkEpoch move to it, so the forks stay in order and ForkAtEpoch
// agrees with IsGloas.
func TestNetworkWithGloas(forkEpoch phase0.Epoch) *Network {
	beacon := *TestNetwork.Beacon
	beacon.Forks = maps.Clone(TestNetwork.Beacon.Forks)
	for version, fork := range beacon.Forks {
		if fork.Epoch > forkEpoch {
			fork.Epoch = forkEpoch
			beacon.Forks[version] = fork
		}
	}
	beacon.Forks[DataVersionGloas] = phase0.Fork{Epoch: forkEpoch}

	network := *TestNetwork
	network.Beacon = &beacon
	return &network
}

var TestNetwork = &Network{
	Beacon: &Beacon{
		Name:                                 string(spectypes.BeaconTestNetwork),
		SlotDuration:                         spectypes.BeaconTestNetwork.SlotDurationSec(),
		SlotsPerEpoch:                        spectypes.BeaconTestNetwork.SlotsPerEpoch(),
		EpochsPerSyncCommitteePeriod:         256,
		SyncCommitteeSize:                    512,
		SyncCommitteeSubnetCount:             4,
		TargetAggregatorsPerSyncSubcommittee: 16,
		TargetAggregatorsPerCommittee:        16,
		GenesisForkVersion:                   spectypes.BeaconTestNetwork.ForkVersion(),
		GenesisTime:                          time.Unix(int64(spectypes.BeaconTestNetwork.MinGenesisTime()), 0), // #nosec G115 -- time should not exceed int64
		GenesisValidatorsRoot:                phase0.Root(hexutil.MustDecode("0x043db0d9a83813551ee2f33450d23797757d430911a9320530ad8a0eabc43efb")),
		Forks: map[spec.DataVersion]phase0.Fork{
			spec.DataVersionPhase0: {
				Epoch:           phase0.Epoch(0),
				PreviousVersion: phase0.Version{0, 0, 0, 0},
				CurrentVersion:  phase0.Version{0, 0, 0, 0},
			},
			spec.DataVersionAltair: {
				Epoch:           phase0.Epoch(1),
				PreviousVersion: phase0.Version{0, 0, 0, 0},
				CurrentVersion:  phase0.Version{1, 0, 0, 0},
			},
			spec.DataVersionBellatrix: {
				Epoch:           phase0.Epoch(2),
				PreviousVersion: phase0.Version{1, 0, 0, 0},
				CurrentVersion:  phase0.Version{2, 0, 0, 0},
			},
			spec.DataVersionCapella: {
				Epoch:           phase0.Epoch(3),
				PreviousVersion: phase0.Version{2, 0, 0, 0},
				CurrentVersion:  phase0.Version{3, 0, 0, 0},
			},
			spec.DataVersionDeneb: {
				Epoch:           phase0.Epoch(4),
				PreviousVersion: phase0.Version{3, 0, 0, 0},
				CurrentVersion:  phase0.Version{4, 0, 0, 0},
			},
			spec.DataVersionElectra: {
				Epoch:           phase0.Epoch(5),
				PreviousVersion: phase0.Version{4, 0, 0, 0},
				CurrentVersion:  phase0.Version{5, 0, 0, 0},
			},
			spec.DataVersionFulu: {
				Epoch:           phase0.Epoch(6),
				PreviousVersion: phase0.Version{5, 0, 0, 0},
				CurrentVersion:  phase0.Version{6, 0, 0, 0},
			},
		},
	},
	SSV: &SSV{
		Name:                 "testnet",
		DomainType:           spectypes.DomainType{0x0, 0x0, spectypes.JatoNetworkID.Byte(), 0x2},
		NextDomainType:       spectypes.DomainType{0x0, 0x0, spectypes.JatoNetworkID.Byte(), 0x3},
		RegistrySyncOffset:   new(big.Int).SetInt64(9015219),
		RegistryContractAddr: ethcommon.HexToAddress("0x4B133c68A084B8A88f72eDCd7944B69c8D545f03"),
		Bootnodes: []string{
			"enr:-Li4QFIQzamdvTxGJhvcXG_DFmCeyggSffDnllY5DiU47pd_K_1MRnSaJimWtfKJ-MD46jUX9TwgW5Jqe0t4pH41RYWGAYuFnlyth2F0dG5ldHOIAAAAAAAAAACEZXRoMpD1pf1CAAAAAP__________gmlkgnY0gmlwhCLdu_SJc2VjcDI1NmsxoQN4v-N9zFYwEqzGPBBX37q24QPFvAVUtokIo1fblIsmTIN0Y3CCE4uDdWRwgg-j",
		},
		TotalEthereumValidators: 1_000_000, // just some high enough value, so we never accidentally reach the message-limits derived from it while testing something with local testnet
		Forks: SSVForks{
			// Default the shared TestNetwork to pre-Boole-fork so the existing (Alan-oriented)
			// fixtures remain valid. Post-fork behavior is exercised either via SSV_TEST_BOOLE_FORK=post
			// (see init below) or via explicit per-test post-fork configs.
			Boole: phase0.Epoch(math.MaxUint64),
		},
	},
}

func init() {
	// Tests sometimes need to validate behavior both pre- and post-fork. This env var allows CI to
	// flip the effective fork activation for the global TestNetwork without changing code.
	//
	// Supported values:
	// - "pre":  disables the Boole fork (sets it to max epoch)
	// - "post": enables the Boole fork from genesis (epoch 0)
	switch strings.ToLower(strings.TrimSpace(os.Getenv("SSV_TEST_BOOLE_FORK"))) {
	case "":
		// keep default from code
	case "pre", "pre-fork", "prefork":
		TestNetwork.SSV.Forks.Boole = phase0.Epoch(math.MaxUint64)
	case "post", "post-fork", "postfork":
		TestNetwork.SSV.Forks.Boole = 0
	}
}
