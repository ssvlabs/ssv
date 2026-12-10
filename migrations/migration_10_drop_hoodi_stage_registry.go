package migrations

import (
	"context"
	"fmt"

	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/networkconfig"
)

// migration_10_drop_hoodi_stage_registry drops the registry data of a hoodi-stage database, as hoodi-stage moved
// to a new registry contract. Otherwise the node would keep the previous contract's operators and validators, and
// resume syncing from its last processed block, past the new contract's first events. The event sync rebuilds the
// registry from the new contract's deployment block. The rest of the database (slashing protection, the p2p key,
// an exporter's duty history) stays.
//
// Databases of other networks, fresh ones (no stored config yet) and local-events ones (whose registry doesn't
// come from the contract) are left as they are.
var migration_10_drop_hoodi_stage_registry = Migration{
	Name: "migration_10_drop_hoodi_stage_registry",
	Run: func(ctx context.Context, logger *zap.Logger, opt Options, key []byte, completed CompletedFunc) error {
		nodeStorage, err := opt.nodeStorage(logger)
		if err != nil {
			return fmt.Errorf("failed to get node storage: %w", err)
		}

		config, found, err := nodeStorage.GetConfig(nil)
		if err != nil {
			return fmt.Errorf("failed to get config: %w", err)
		}

		hoodiStage := networkconfig.Network{SSV: networkconfig.HoodiStageSSV}.StorageName()
		if found && config.NetworkName == hoodiStage && !config.UsingLocalEvents {
			logger.Info("hoodi-stage moved to a new registry contract, " +
				"dropping the registry data to sync it again from scratch")
			if err := nodeStorage.DropRegistryData(); err != nil {
				return fmt.Errorf("failed to drop registry data: %w", err)
			}
		}

		return completed(opt.Db)
	},
}
