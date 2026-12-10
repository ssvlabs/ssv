package networkconfig

import (
	"math"
	"math/big"

	ethcommon "github.com/ethereum/go-ethereum/common"

	spectypes "github.com/ssvlabs/ssv-spec/types"
)

var HoodiSSV = &SSV{
	Name: "hoodi",
	// Changed from 0x00000553/0x00000554 with the move to a new registry contract: its operator IDs start again
	// from 1, so nodes still on the previous contract, whose operators hold the same IDs, must not share a p2p network.
	DomainType:           spectypes.DomainType{0x0, 0x0, 0x5, 0x5},
	NextDomainType:       spectypes.DomainType{0x0, 0x0, 0x5, 0x6},
	RegistrySyncOffset:   new(big.Int).SetInt64(4186799), // the contract's deployment block
	RegistryContractAddr: ethcommon.HexToAddress("0x80b1D93D1b27d0C2f6Bf11F8A29337537De575d2"),
	DiscoveryProtocolID:  [6]byte{'s', 's', 'v', 'd', 'v', '5'},
	Bootnodes: []string{
		// SSV Labs
		"enr:-Ja4QIKlyNFuFtTOnVoavqwmpgSJXfhSmhpdSDOUhf5-FBr7bBxQRvG6VrpUvlkr8MtpNNuMAkM33AseduSaOhd9IeWGAZWjRbnvgmlkgnY0gmlwhCNVVTCJc2VjcDI1NmsxoQNTTyiJPoZh502xOZpHSHAfR-94NaXLvi5J4CNHMh2tjoNzc3YBg3RjcIITioN1ZHCCD6I",
	},
	TotalEthereumValidators: 1107955, // active_validators from https://hoodi.beaconcha.in/index/data on Apr 18, 2025
	ChainID:                 560048,
	Forks: SSVForks{
		Boole: math.MaxUint64,
		// Hoodi's Gloas fork epoch (GLOAS_FORK_EPOCH), 2026-12-15 19:12:24 UTC.
		Glamsterdam: &GlamsterdamFork{Epoch: 143616},
	},
	GasLimitSchedule: HoodiGasLimitSchedule,
}

// HoodiGasLimitSchedule is Hoodi's GAS_LIMIT_SCHEDULE, copied from eth-clients/hoodi metadata/config.yaml:
// 200M from the Gloas fork epoch.
var HoodiGasLimitSchedule = []GasLimitScheduleEntry{
	{Epoch: 143616, GasLimit: 200_000_000},
}
