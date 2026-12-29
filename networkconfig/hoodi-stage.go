package networkconfig

import (
	"math"
	"math/big"

	ethcommon "github.com/ethereum/go-ethereum/common"
)

var HoodiStageSSV = &SSV{
	Name: "hoodi-stage",
	// Changed from 0x00003114/0x00003115 with the move to a new registry contract: its operator IDs start again
	// from 1, so nodes still on the previous contract, whose operators hold the same IDs, must not share a p2p network.
	DomainType:           [4]byte{0x00, 0x00, 0x31, 0x16},
	NextDomainType:       [4]byte{0x00, 0x00, 0x31, 0x17},
	RegistrySyncOffset:   new(big.Int).SetInt64(4185889), // the contract's deployment block
	RegistryContractAddr: ethcommon.HexToAddress("0xA1563c18f5d95E82c5BA0512416722EA8243Ae27"),
	DiscoveryProtocolID:  [6]byte{'s', 's', 'v', 'd', 'v', '5'},
	Bootnodes: []string{
		// SSV Labs
		"enr:-Ja4QJZcaYfS0GpX-5xREVBa26a-E-QHMFek-EndsJdgM6loIM7pfbJwPDCNK1VzPkUhMjwcTTuNASiHU6X-sjsrxFmGAZWjNu06gmlkgnY0gmlwhErcGnyJc2VjcDI1NmsxoQP_bBE-ZYvaXKBR3dRYMN5K_lZP-q-YsBzDZEtxH_4T_YNzc3YBg3RjcIITioN1ZHCCD6I",
	},
	TotalEthereumValidators: HoodiSSV.TotalEthereumValidators,
	ChainID:                 560048,
	Forks: SSVForks{
		Boole: math.MaxUint64,
		// Stage runs on the Hoodi chain, so it forks with Hoodi at its Gloas fork epoch
		// (GLOAS_FORK_EPOCH), 2026-12-15 19:12:24 UTC.
		Glamsterdam: &GlamsterdamFork{Epoch: 143616},
	},
	GasLimitSchedule: HoodiGasLimitSchedule, // stage runs on the Hoodi chain
}
