package migrations

import (
	"context"

	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/networkconfig"
)

// migration_10_drop_hoodi_stage_registry drops the registry data of a hoodi-stage database, as hoodi-stage moved
// to a new registry contract (see dropMovedRegistry).
var migration_10_drop_hoodi_stage_registry = Migration{
	Name: "migration_10_drop_hoodi_stage_registry",
	Run: func(ctx context.Context, logger *zap.Logger, opt Options, key []byte, completed CompletedFunc) error {
		return dropMovedRegistry(logger, opt, completed, networkconfig.HoodiStageSSV)
	},
}
