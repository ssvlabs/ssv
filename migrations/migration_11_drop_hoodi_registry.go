package migrations

import (
	"context"

	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/networkconfig"
)

// migration_11_drop_hoodi_registry drops the registry data of a hoodi database, as hoodi moved to a new registry
// contract (see dropMovedRegistry).
var migration_11_drop_hoodi_registry = Migration{
	Name: "migration_11_drop_hoodi_registry",
	Run: func(ctx context.Context, logger *zap.Logger, opt Options, key []byte, completed CompletedFunc) error {
		return dropMovedRegistry(logger, opt, completed, networkconfig.HoodiSSV)
	},
}
