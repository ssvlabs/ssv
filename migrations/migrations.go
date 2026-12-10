package migrations

import (
	"bytes"
	"context"
	"fmt"
	"time"

	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/ekmadapter"
	"github.com/ssvlabs/ssv/ssvsigner/ekm"
	"github.com/ssvlabs/ssv/ssvsigner/keys"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability/log"
	"github.com/ssvlabs/ssv/observability/log/fields"
	operatorstorage "github.com/ssvlabs/ssv/operator/storage"
	"github.com/ssvlabs/ssv/storage/basedb"
)

var (
	migrationsPrefix   = []byte("migrations/")
	migrationCompleted = []byte("migrationCompleted")

	defaultMigrations = Migrations{
		migration_0_example,
		migration_1_example,
		migration_2_encrypt_shares,
		migration_3_drop_registry_data,
		migration_4_configlock_add_alan_fork_to_network_name,
		migration_5_change_share_format_from_gob_to_ssz,
		migration_6_share_exit_epoch,
		migration_7_derive_signer_key_with_hkdf,
		migration_8_populate_validator_index_mapping,
		migration_9_migrate_committee_duty_role_field,
		migration_10_drop_hoodi_stage_registry,
		migration_11_drop_hoodi_registry,
	}
)

// Run executes the default migrations.
func Run(ctx context.Context, logger *zap.Logger, opt Options) (applied int, err error) {
	return defaultMigrations.Run(ctx, logger.Named(log.NameMigrations), opt)
}

// CompletedFunc is a function that marks a migration as completed.
type CompletedFunc func(rw basedb.ReadWriter) error

// MigrationFunc is a function that performs a migration.
type MigrationFunc func(ctx context.Context, logger *zap.Logger, opt Options, key []byte, completed CompletedFunc) error

// Migration is a named MigrationFunc.
type Migration struct {
	Name string
	Run  MigrationFunc
}

// Migrations is a slice of named migrations, meant to be executed
// from first to last (order is significant).
type Migrations []Migration

// Options is the options for running migrations.
type Options struct {
	Db              basedb.Database
	DbPath          string
	BeaconConfig    *networkconfig.Beacon
	OperatorPrivKey keys.OperatorPrivateKey
}

// nolint
func (o Options) nodeStorage(logger *zap.Logger) (operatorstorage.Storage, error) {
	return operatorstorage.NewNodeStorage(o.BeaconConfig, logger, o.Db)
}

// nolint
func (o Options) signerStorage(logger *zap.Logger) ekm.Storage {
	return ekm.NewSignerStorage(ekmadapter.NewDatabaseAdapter(o.Db), o.BeaconConfig.Name, logger)
}

// Run executes the migrations.
func (m Migrations) Run(ctx context.Context, logger *zap.Logger, opt Options) (applied int, err error) {
	logger.Info("applying migrations", fields.Count(len(m)))
	for _, migration := range m {
		// Skip the migration if it's already completed.
		obj, _, err := opt.Db.Get(migrationsPrefix, []byte(migration.Name))
		if err != nil {
			return applied, err
		}
		if bytes.Equal(obj.Value, migrationCompleted) {
			logger.Debug("migration already applied, skipping", fields.Name(migration.Name))
			continue
		}

		// Execute the migration.
		start := time.Now()
		err = migration.Run(
			ctx,
			logger,
			opt,
			[]byte(migration.Name),
			func(rw basedb.ReadWriter) error {
				return rw.Set(migrationsPrefix, []byte(migration.Name), migrationCompleted)
			},
		)
		if err != nil {
			return applied, fmt.Errorf("migration %q failed: %w", migration.Name, err)
		}
		applied++

		logger.Debug("migration applied successfully", fields.Name(migration.Name), fields.Took(time.Since(start)))
	}

	logger.Info("applied migrations successfully", fields.Count(applied))

	return applied, nil
}
