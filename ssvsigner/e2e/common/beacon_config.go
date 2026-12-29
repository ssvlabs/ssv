package common

import (
	"time"

	"github.com/attestantio/go-eth2-client/spec"
	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/ethereum/go-ethereum/common/hexutil"

	"github.com/ssvlabs/ssv/ssvsigner/internal/beaconcfg"
)

type BeaconConfig = beaconcfg.Config

// MainnetBeaconConfig is the beacon configuration for the mainnet.
var MainnetBeaconConfig = beaconcfg.MainnetConfig

// HoodiBeaconConfig is the beacon configuration for Hoodi, up to Fulu (eth-clients/hoodi metadata).
var HoodiBeaconConfig = &BeaconConfig{
	Name:                  "hoodi",
	SlotDuration:          12 * time.Second,
	SlotsPerEpoch:         32,
	GenesisTime:           time.Unix(1742213400, 0),
	GenesisValidatorsRoot: phase0.Root(hexutil.MustDecode("0x212f13fc4df078b6cb7db228f1c8307566dcecf900867401a92023d7ba99cb5f")),
	Forks: map[spec.DataVersion]phase0.Fork{
		spec.DataVersionPhase0:    {Epoch: 0, PreviousVersion: phase0.Version{0x10, 0x00, 0x09, 0x10}, CurrentVersion: phase0.Version{0x10, 0x00, 0x09, 0x10}},
		spec.DataVersionAltair:    {Epoch: 0, PreviousVersion: phase0.Version{0x10, 0x00, 0x09, 0x10}, CurrentVersion: phase0.Version{0x20, 0x00, 0x09, 0x10}},
		spec.DataVersionBellatrix: {Epoch: 0, PreviousVersion: phase0.Version{0x20, 0x00, 0x09, 0x10}, CurrentVersion: phase0.Version{0x30, 0x00, 0x09, 0x10}},
		spec.DataVersionCapella:   {Epoch: 0, PreviousVersion: phase0.Version{0x30, 0x00, 0x09, 0x10}, CurrentVersion: phase0.Version{0x40, 0x00, 0x09, 0x10}},
		spec.DataVersionDeneb:     {Epoch: 0, PreviousVersion: phase0.Version{0x40, 0x00, 0x09, 0x10}, CurrentVersion: phase0.Version{0x50, 0x00, 0x09, 0x10}},
		spec.DataVersionElectra:   {Epoch: 2048, PreviousVersion: phase0.Version{0x50, 0x00, 0x09, 0x10}, CurrentVersion: phase0.Version{0x60, 0x00, 0x09, 0x10}},
		spec.DataVersionFulu:      {Epoch: 50688, PreviousVersion: phase0.Version{0x60, 0x00, 0x09, 0x10}, CurrentVersion: phase0.Version{0x70, 0x00, 0x09, 0x10}},
	},
}
