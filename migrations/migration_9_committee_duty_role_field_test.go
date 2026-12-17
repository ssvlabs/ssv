package migrations

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/ssvlabs/ssv/observability/log"
)

// TestMigration9LeavesCommitteeDutiesInPlace checks that migration_9 marks itself completed without touching a
// legacy committee duty, which the trace store reads in place.
func TestMigration9LeavesCommitteeDutiesInPlace(t *testing.T) {
	opt, err := setupOptions(t.Context(), t)
	require.NoError(t, err)

	// A legacy key: "cd" + slot (4 bytes) + committee ID (32 bytes).
	prefix := []byte("cd")
	legacyKey := append([]byte{0x7b, 0, 0, 0}, make([]byte, 32)...)
	legacyValue := []byte{0x01, 0x02, 0x03}
	require.NoError(t, opt.Db.Set(prefix, legacyKey, legacyValue))

	applied, err := Migrations{migration_9_migrate_committee_duty_role_field}.Run(t.Context(), log.TestLogger(t), opt)
	require.NoError(t, err)
	require.Equal(t, 1, applied)

	obj, found, err := opt.Db.Get(prefix, legacyKey)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, legacyValue, obj.Value)

	obj, found, err = opt.Db.Get(migrationsPrefix, []byte(migration_9_migrate_committee_duty_role_field.Name))
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, migrationCompleted, obj.Value)
}
