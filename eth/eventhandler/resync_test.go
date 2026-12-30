package eventhandler

import (
	"context"
	"math/big"
	"testing"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	ethcommon "github.com/ethereum/go-ethereum/common"
	ethtypes "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/ssvlabs/ssv/eth/contract"
	"github.com/ssvlabs/ssv/eth/executionclient"
	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/ssvsigner/ekm"
)

// TestResyncSlashingProtection runs a validator, drops the registry and syncs the validator's events again. If the
// node attested since the last of them, the sync must keep the slashing records and let the validator attest right
// away. Otherwise it must bump them and delay the validator, as the first sync does.
func TestResyncSlashingProtection(t *testing.T) {
	// blockTime returns the timestamp of an event's block, given the current epoch.
	type blockTime func(net *networkconfig.Network, now phase0.Epoch) uint64
	type event struct {
		name string
		at   blockTime
	}
	// ago returns the last second of the epoch that many epochs before the current one.
	ago := func(epochs phase0.Epoch) blockTime {
		return func(net *networkconfig.Network, now phase0.Epoch) uint64 {
			return uint64(net.EpochStartTime(now-epochs+1).Unix()) - 1 // #nosec G115 -- test value
		}
	}
	unknown := func(*networkconfig.Network, phase0.Epoch) uint64 { return 0 }
	beforeGenesis := func(net *networkconfig.Network, _ phase0.Epoch) uint64 {
		return uint64(net.GenesisTime.Unix()) - 1 // #nosec G115 -- test value
	}

	tests := []struct {
		name string
		// attested is how many epochs ago the node last attested with the validator, 0 if it never did.
		attested phase0.Epoch
		// events are synced after the drop.
		events []event
		// bumped is whether the sync must bump the slashing records and delay the validator.
		bumped bool
	}{
		{
			name:     "attested since the registration",
			attested: 1,
			events:   []event{{ValidatorAdded, ago(10)}},
		},
		{
			name:     "attested since a reactivation",
			attested: 1,
			events:   []event{{ValidatorAdded, ago(10)}, {ClusterLiquidated, ago(6)}, {ClusterReactivated, ago(5)}},
		},
		{
			name:     "attested since another registration",
			attested: 1,
			events:   []event{{ValidatorAdded, ago(10)}, {ValidatorRemoved, ago(6)}, {ValidatorAdded, ago(5)}},
		},
		{
			name:     "reactivated after the last attestation",
			attested: 4,
			events:   []event{{ValidatorAdded, ago(10)}, {ClusterLiquidated, ago(3)}, {ClusterReactivated, ago(2)}},
			bumped:   true,
		},
		{
			name:     "registered again after the last attestation",
			attested: 4,
			events:   []event{{ValidatorAdded, ago(10)}, {ValidatorRemoved, ago(3)}, {ValidatorAdded, ago(2)}},
			bumped:   true,
		},
		{
			name:     "reactivated in the epoch of the last attestation",
			attested: 4,
			events:   []event{{ValidatorAdded, ago(10)}, {ClusterLiquidated, ago(4)}, {ClusterReactivated, ago(4)}},
			bumped:   true,
		},
		{
			name:   "never attested",
			events: []event{{ValidatorAdded, ago(10)}},
			bumped: true,
		},
		{
			// The registration's bump counts as an attestation since the reactivation. The delay must stay.
			name:   "never attested, reactivated since the registration",
			events: []event{{ValidatorAdded, ago(10)}, {ClusterLiquidated, ago(6)}, {ClusterReactivated, ago(5)}},
			bumped: true,
		},
		{
			name:     "unknown block time",
			attested: 1,
			events:   []event{{ValidatorAdded, unknown}},
			bumped:   true,
		},
		{
			name:     "block time before genesis",
			attested: 1,
			events:   []event{{ValidatorAdded, beforeGenesis}},
			bumped:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			eh, ops, operatorIDs := setupValidatorAddedTest(t, ctx)
			net := eh.networkConfig
			km := eh.keyManager.(*ekm.LocalKeyManager)

			validatorData, err := createNewValidator(ops)
			require.NoError(t, err)
			validatorPubKey := validatorData.masterPubKey.Serialize()
			sharePubKey := phase0.BLSPubKey(validatorData.operatorsShares[0].pub.Serialize())

			// syncEvents processes the validator's events, each in a block of its own.
			syncEvents := func(events ...event) {
				now := net.EstimatedCurrentEpoch()
				cluster := contract.ISSVNetworkCoreCluster{Balance: big.NewInt(0)}
				nonce := 0
				for i, ev := range events {
					var log ethtypes.Log
					switch ev.name {
					case ValidatorAdded:
						log = validatorAddedLog(t, validatorAddedEvent(t, validatorData, ops, testAddr, nonce))
						nonce++
					case ValidatorRemoved:
						log = ownerEventLog(t, ev.name, testAddr, operatorIDs, validatorPubKey, cluster)
					default:
						log = ownerEventLog(t, ev.name, testAddr, operatorIDs, cluster)
					}
					_, err := eh.processBlockEvents(ctx, executionclient.BlockLogs{
						BlockNumber: uint64(i + 1), // #nosec G115 -- test value
						Timestamp:   ev.at(net, now),
						Logs:        []ethtypes.Log{log},
					})
					require.NoError(t, err)
				}
			}

			syncEvents(event{ValidatorAdded, ago(0)})
			advanceEpochs(eh, 10)
			var signed slashingProtection
			if tc.attested != 0 {
				target := net.EstimatedCurrentEpoch() - tc.attested
				signed = signDuties(t, km, sharePubKey, target, net.FirstSlotAtEpoch(target))
			}

			require.NoError(t, eh.nodeStorage.DropRegistryData())
			saveOperators(t, eh, ops)
			syncedFrom := net.EstimatedCurrentSlot()
			syncEvents(tc.events...)
			syncedTo := net.EstimatedCurrentSlot()

			share, found := eh.nodeStorage.Shares().Get(nil, validatorPubKey)
			require.True(t, found)
			requireShareKeyImported(t, km, sharePubKey, true)
			if tc.bumped {
				requireSlashingProtectionBumpedBetween(t, eh, km, sharePubKey, syncedFrom, syncedTo)
				require.GreaterOrEqual(t, share.MinParticipationEpoch(), net.EstimatedEpochAtSlot(syncedFrom)+1)
				require.LessOrEqual(t, share.MinParticipationEpoch(), net.EstimatedEpochAtSlot(syncedTo)+1)
			} else {
				requireSlashingProtection(t, km, sharePubKey, signed)
				requireCurrentDutiesSignable(t, eh, km, sharePubKey)
				require.Zero(t, share.MinParticipationEpoch())
			}
		})
	}
}

// ownerEventLog returns the raw log of an event of owner with the given non-indexed inputs.
func ownerEventLog(t *testing.T, name string, owner ethcommon.Address, inputs ...any) ethtypes.Log {
	t.Helper()
	contractABI, err := contract.ContractMetaData.GetAbi()
	require.NoError(t, err)
	event := contractABI.Events[name]
	data, err := event.Inputs.NonIndexed().Pack(inputs...)
	require.NoError(t, err)
	return ethtypes.Log{
		Topics: []ethcommon.Hash{event.ID, ethcommon.BytesToHash(owner.Bytes())},
		Data:   data,
	}
}
