package migrations

import (
	"encoding/base64"
	"fmt"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	spectypes "github.com/ssvlabs/ssv-spec/types"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability/log"
	opstorage "github.com/ssvlabs/ssv/operator/storage"
	"github.com/ssvlabs/ssv/protocol/v2/types"
	registrystorage "github.com/ssvlabs/ssv/registry/storage"
	"github.com/ssvlabs/ssv/storage/basedb"
)

func TestDropMovedRegistry(t *testing.T) {
	hoodiStage := networkconfig.Network{SSV: networkconfig.HoodiStageSSV}.StorageName()
	hoodi := networkconfig.Network{SSV: networkconfig.HoodiSSV}.StorageName()

	for _, mt := range []struct {
		migration Migration
		moved     string // the stored network name of the network that moved
		other     string // another network's
	}{
		{migration: migration_10_drop_hoodi_stage_registry, moved: hoodiStage, other: hoodi},
		{migration: migration_11_drop_hoodi_registry, moved: hoodi, other: hoodiStage},
	} {
		t.Run(mt.migration.Name, func(t *testing.T) {
			tests := []struct {
				name        string
				config      *opstorage.ConfigLock // nil: no stored config
				wantDropped bool
			}{
				{
					name:        "moved network",
					config:      &opstorage.ConfigLock{NetworkName: mt.moved},
					wantDropped: true,
				},
				{
					name:        "moved network with ssv-signer",
					config:      &opstorage.ConfigLock{NetworkName: mt.moved, UsingSSVSigner: true},
					wantDropped: true,
				},
				{
					name:   "moved network with local events",
					config: &opstorage.ConfigLock{NetworkName: mt.moved, UsingLocalEvents: true},
				},
				{
					name:   "another network",
					config: &opstorage.ConfigLock{NetworkName: mt.other},
				},
				{
					name: "no stored config",
				},
			}
			for _, tt := range tests {
				t.Run(tt.name, func(t *testing.T) {
					logger := log.TestLogger(t)
					opt := setupDropMovedRegistryOptions(t)

					nodeStorage, err := opt.nodeStorage(logger)
					require.NoError(t, err)
					if tt.config != nil {
						require.NoError(t, nodeStorage.SaveConfig(nil, tt.config))
					}
					// The registry was dropped once before, at a block that the storage keeps.
					seedRegistry(t, nodeStorage)
					require.NoError(t, nodeStorage.DropRegistryData())
					seedRegistry(t, nodeStorage)

					completed := false
					err = mt.migration.Run(t.Context(), logger, opt, []byte(mt.migration.Name), func(basedb.ReadWriter) error {
						completed = true
						return nil
					})
					require.NoError(t, err)
					require.True(t, completed)

					// Open the storage again, as the node does after the migrations.
					nodeStorage, err = opt.nodeStorage(logger)
					require.NoError(t, err)

					_, found, err := nodeStorage.GetOperatorData(nil, 1)
					require.NoError(t, err)
					require.Equal(t, !tt.wantDropped, found, "operator kept")
					wantShares := 1
					if tt.wantDropped {
						wantShares = 0
					}
					require.Len(t, nodeStorage.Shares().List(nil), wantShares)
					_, found, err = nodeStorage.GetLastProcessedBlock(nil)
					require.NoError(t, err)
					require.Equal(t, !tt.wantDropped, found, "last processed block kept")
					_, found, err = nodeStorage.RegistryDroppedAtBlock(nil)
					require.NoError(t, err)
					require.Equal(t, !tt.wantDropped, found, "block of a drop kept, though the new contract's events are all new")

					config, found, err := nodeStorage.GetConfig(nil)
					require.NoError(t, err)
					require.Equal(t, tt.config != nil, found)
					if tt.config != nil {
						require.Equal(t, tt.config, config)
					}
				})
			}
		})
	}

	t.Run("completion error", func(t *testing.T) {
		logger := log.TestLogger(t)
		opt := setupDropMovedRegistryOptions(t)
		nodeStorage, err := opt.nodeStorage(logger)
		require.NoError(t, err)
		require.NoError(t, nodeStorage.SaveConfig(nil, &opstorage.ConfigLock{NetworkName: hoodi}))

		err = dropMovedRegistry(logger, opt, func(basedb.ReadWriter) error {
			return fmt.Errorf("fail complete")
		}, networkconfig.HoodiSSV)
		require.ErrorContains(t, err, "fail complete")
	})
}

func setupDropMovedRegistryOptions(t *testing.T) Options {
	t.Helper()
	opt, err := setupOptions(t.Context(), t)
	require.NoError(t, err)
	opt.BeaconConfig = networkconfig.TestNetwork.Beacon
	return opt
}

// seedRegistry saves an operator, a share and the last processed block.
func seedRegistry(t *testing.T, nodeStorage opstorage.Storage) {
	t.Helper()

	_, err := nodeStorage.SaveOperatorData(nil, &registrystorage.OperatorData{
		ID:           1,
		PublicKey:    base64.StdEncoding.EncodeToString([]byte("publicKey")),
		OwnerAddress: common.Address{1},
	})
	require.NoError(t, err)

	pk := make([]byte, 48)
	pk[0] = 1
	require.NoError(t, nodeStorage.Shares().Save(nil, &types.SSVShare{
		Share: spectypes.Share{
			SharePubKey:     pk,
			ValidatorPubKey: spectypes.ValidatorPK(pk),
		},
	}))

	require.NoError(t, nodeStorage.SaveLastProcessedBlock(nil, big.NewInt(100)))
}
