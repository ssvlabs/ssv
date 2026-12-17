package migrations

import (
	"context"

	"go.uber.org/zap"
)

// migration_9_migrate_committee_duty_role_field only marks itself completed.
//
// It used to rewrite the committee duty traces stored under legacy keys (slot + committee ID) under role-aware keys
// (slot + role + committee ID). On an archive exporter that's hundreds of millions of records, and the rewrite
// needed about as much free disk as the traces took (#3272). The trace store reads legacy records in place now, so
// nothing needs rewriting. The migration keeps its name, so that a database it marked completed doesn't start the
// rewrite when opened by a binary that still has it (v2.5.2).
var migration_9_migrate_committee_duty_role_field = Migration{
	Name: "migration_9_migrate_committee_duty_role_field",
	Run: func(ctx context.Context, logger *zap.Logger, opt Options, key []byte, completed CompletedFunc) error {
		return completed(opt.Db)
	},
}
