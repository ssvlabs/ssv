package migrations

import (
	"fmt"

	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/networkconfig"
)

// dropMovedRegistry drops the registry data of a database of network, which moved to a new registry contract.
// Otherwise the node would keep the previous contract's operators and validators, and resume syncing from its last
// processed block, past the new contract's first events. The event sync rebuilds the registry from the new
// contract's deployment block. The rest of the database (slashing protection, the p2p key, an exporter's duty
// history) stays.
//
// Databases of other networks, fresh ones (no stored config yet) and local-events ones (whose registry doesn't
// come from the contract) are left as they are.
func dropMovedRegistry(logger *zap.Logger, opt Options, completed CompletedFunc, network *networkconfig.SSV) error {
	nodeStorage, err := opt.nodeStorage(logger)
	if err != nil {
		return fmt.Errorf("failed to get node storage: %w", err)
	}

	config, found, err := nodeStorage.GetConfig(nil)
	if err != nil {
		return fmt.Errorf("failed to get config: %w", err)
	}

	storageName := networkconfig.Network{SSV: network}.StorageName()
	if found && config.NetworkName == storageName && !config.UsingLocalEvents {
		logger.Info("the network moved to a new registry contract, dropping the registry data to sync it again from scratch",
			zap.String("network", network.Name))
		if err := nodeStorage.DropRegistryData(); err != nil {
			return fmt.Errorf("failed to drop registry data: %w", err)
		}
		if err := nodeStorage.ClearRegistryDroppedAtBlock(); err != nil {
			return fmt.Errorf("failed to clear the previous contract's last processed block: %w", err)
		}
	}

	return completed(opt.Db)
}
