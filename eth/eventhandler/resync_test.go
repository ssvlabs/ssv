package eventhandler

import (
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
// node has run the validator since the last of them, the resync must keep the slashing records and let the validator
// attest right away. Otherwise it must bump them and delay the validator, as the first sync does.
func TestResyncSlashingProtection(t *testing.T) {
	// attestation is a step in which the validator performs its duties. All other steps are registry events.
	const attestation = "attestation"
	type step struct {
		epochsAgo phase0.Epoch // before the drop
		name      string
		missed    bool // the node hadn't processed the event when it dropped the registry
	}
	ago := func(epochs phase0.Epoch, name string) step { return step{epochsAgo: epochs, name: name} }
	missed := func(epochs phase0.Epoch, name string) step { return step{epochsAgo: epochs, name: name, missed: true} }

	tests := []struct {
		name     string
		timeline []step
		// resyncTime replaces the block times that the resync gets.
		resyncTime func(net *networkconfig.Network) uint64
		// bumped is whether the resync must bump the slashing records and delay the validator.
		bumped bool
	}{
		{
			name:     "attested since the registration",
			timeline: []step{ago(10, ValidatorAdded), ago(1, attestation)},
		},
		{
			name:     "attested since a reactivation",
			timeline: []step{ago(10, ValidatorAdded), ago(6, ClusterLiquidated), ago(5, ClusterReactivated), ago(1, attestation)},
		},
		{
			name:     "attested since another registration",
			timeline: []step{ago(10, ValidatorAdded), ago(6, ValidatorRemoved), ago(5, ValidatorAdded), ago(1, attestation)},
		},
		{
			name:     "reactivated after the last attestation",
			timeline: []step{ago(10, ValidatorAdded), ago(4, attestation), ago(3, ClusterLiquidated), ago(2, ClusterReactivated)},
			bumped:   true,
		},
		{
			name:     "registered again after the last attestation",
			timeline: []step{ago(10, ValidatorAdded), ago(4, attestation), ago(3, ValidatorRemoved), ago(2, ValidatorAdded)},
			bumped:   true,
		},
		{
			name:     "reactivated in the epoch of the last attestation",
			timeline: []step{ago(10, ValidatorAdded), ago(4, attestation), ago(4, ClusterLiquidated), ago(4, ClusterReactivated)},
			bumped:   true,
		},
		{
			name:     "never attested",
			timeline: []step{ago(10, ValidatorAdded)},
			bumped:   true,
		},
		{
			name:     "never attested, reactivated since the registration",
			timeline: []step{ago(10, ValidatorAdded), ago(6, ClusterLiquidated), ago(5, ClusterReactivated)},
			bumped:   true,
		},
		{
			name:     "attested since a reactivation that the node hadn't processed",
			timeline: []step{ago(10, ValidatorAdded), missed(6, ClusterLiquidated), missed(5, ClusterReactivated), ago(1, attestation)},
			bumped:   true,
		},
		{
			// Nothing was processed before the drop, so this is a first sync. The bump for the first registration
			// leaves records for a later epoch than the second registration's.
			name:     "registered twice before the first sync",
			timeline: []step{missed(10, ValidatorAdded), missed(6, ValidatorRemoved), missed(5, ValidatorAdded)},
			bumped:   true,
		},
		{
			name:       "unknown block time",
			timeline:   []step{ago(10, ValidatorAdded), ago(1, attestation)},
			resyncTime: func(*networkconfig.Network) uint64 { return 0 },
			bumped:     true,
		},
		{
			name:     "block time before genesis",
			timeline: []step{ago(10, ValidatorAdded), ago(1, attestation)},
			resyncTime: func(net *networkconfig.Network) uint64 {
				return uint64(net.GenesisTime.Unix()) - 1 // #nosec G115 -- test value
			},
			bumped: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			eh, ops, operatorIDs := setupValidatorAddedTest(t, t.Context())
			net := eh.networkConfig
			km := eh.keyManager.(*ekm.LocalKeyManager)
			dropEpoch := net.EstimatedCurrentEpoch() + 10

			validator, err := createNewValidator(ops)
			require.NoError(t, err)

			logs := make([]ethtypes.Log, len(tc.timeline))
			nonce := 0
			for i, step := range tc.timeline {
				switch step.name {
				case attestation:
				case ValidatorAdded:
					logs[i] = validatorAddedLog(t, validatorAddedEvent(t, validator, ops, testAddr, nonce))
					nonce++
				case ValidatorRemoved:
					logs[i] = clusterEventLog(t, step.name, testAddr, operatorIDs, validator.masterPubKey.Serialize())
				default:
					logs[i] = clusterEventLog(t, step.name, testAddr, operatorIDs)
				}
			}

			var signed slashingProtection
			for i, step := range tc.timeline {
				if step.missed {
					continue
				}
				epoch := dropEpoch - step.epochsAgo
				advanceToEpoch(eh, epoch)
				if step.name == attestation {
					signed = signDuties(t, km, ownSharePubKey(validator), epoch, net.FirstSlotAtEpoch(epoch))
					continue
				}
				processBlock(t, eh, i+1, lastSecondOfEpoch(net, epoch), logs[i])
			}

			advanceToEpoch(eh, dropEpoch)
			require.NoError(t, eh.nodeStorage.DropRegistryData())
			saveOperators(t, eh, ops)

			resyncedFrom := net.EstimatedCurrentSlot()
			for i, step := range tc.timeline {
				if step.name == attestation {
					continue
				}
				blockTime := lastSecondOfEpoch(net, dropEpoch-step.epochsAgo)
				if tc.resyncTime != nil {
					blockTime = tc.resyncTime(net)
				}
				processBlock(t, eh, i+1, blockTime, logs[i])
			}

			requireShareKeyImported(t, km, ownSharePubKey(validator), true)
			if tc.bumped {
				requireBumpedAndDelayed(t, eh, km, validator, resyncedFrom)
			} else {
				requireRunsOn(t, eh, km, validator, signed)
			}
		})
	}
}

// TestResyncReactivatesEachValidatorByItsRecords syncs the reactivation of a cluster again in which only some
// validators attested since. Those must run on, and the others must be bumped and delayed.
func TestResyncReactivatesEachValidatorByItsRecords(t *testing.T) {
	eh, ops, operatorIDs := setupValidatorAddedTest(t, t.Context())
	net := eh.networkConfig
	km := eh.keyManager.(*ekm.LocalKeyManager)

	// The validators are reactivated in random order. With 8 of them, a loop that stops at the first one that
	// attested passes in 1 of 70 runs.
	validators := make([]*testValidatorData, 8)
	registrations := make([]ethtypes.Log, len(validators))
	for i := range validators {
		var err error
		validators[i], err = createNewValidator(ops)
		require.NoError(t, err)
		registrations[i] = validatorAddedLog(t, validatorAddedEvent(t, validators[i], ops, testAddr, i))
	}
	attested := func(i int) bool { return i%2 == 0 }

	// The reactivation is in a later epoch than the registrations, so that its bump counts as an attestation since
	// them. The resync then doesn't bump any validator before it gets to the reactivation.
	registered := net.EstimatedCurrentEpoch()
	reactivated := registered + 2
	syncRegistrations := func() {
		processBlock(t, eh, 1, lastSecondOfEpoch(net, registered), registrations...)
	}
	syncReactivation := func() {
		processBlock(t, eh, 2, lastSecondOfEpoch(net, reactivated), clusterEventLog(t, ClusterLiquidated, testAddr, operatorIDs))
		processBlock(t, eh, 3, lastSecondOfEpoch(net, reactivated), clusterEventLog(t, ClusterReactivated, testAddr, operatorIDs))
	}

	syncRegistrations()
	advanceToEpoch(eh, reactivated)
	syncReactivation()
	advanceToEpoch(eh, reactivated+5)
	signed := make([]slashingProtection, len(validators))
	for i, validator := range validators {
		if attested(i) {
			signed[i] = signPreviousDuties(t, eh, km, ownSharePubKey(validator))
		}
	}

	require.NoError(t, eh.nodeStorage.DropRegistryData())
	saveOperators(t, eh, ops)
	resyncedFrom := net.EstimatedCurrentSlot()
	syncRegistrations()
	syncReactivation()

	for i, validator := range validators {
		if attested(i) {
			requireRunsOn(t, eh, km, validator, signed[i])
		} else {
			requireBumpedAndDelayed(t, eh, km, validator, resyncedFrom)
		}
	}
}

// requireRunsOn checks that the validator's slashing records are still as signed, and that it can perform its current
// duties.
func requireRunsOn(t *testing.T, eh *EventHandler, km *ekm.LocalKeyManager, validator *testValidatorData, signed slashingProtection) {
	t.Helper()

	requireSlashingProtection(t, km, ownSharePubKey(validator), signed)
	requireCurrentDutiesSignable(t, eh, km, ownSharePubKey(validator))

	share, found := eh.nodeStorage.Shares().Get(nil, validator.masterPubKey.Serialize())
	require.True(t, found)
	require.Zero(t, share.MinParticipationEpoch())
}

// requireBumpedAndDelayed checks that the validator's slashing records were bumped since the slot from, and that it
// waits for the epoch after the bump.
func requireBumpedAndDelayed(t *testing.T, eh *EventHandler, km *ekm.LocalKeyManager, validator *testValidatorData, from phase0.Slot) {
	t.Helper()

	to := eh.networkConfig.EstimatedCurrentSlot()
	requireSlashingProtectionBumpedBetween(t, eh, km, ownSharePubKey(validator), from, to)

	share, found := eh.nodeStorage.Shares().Get(nil, validator.masterPubKey.Serialize())
	require.True(t, found)
	require.GreaterOrEqual(t, share.MinParticipationEpoch(), eh.networkConfig.EstimatedEpochAtSlot(from)+1)
	require.LessOrEqual(t, share.MinParticipationEpoch(), eh.networkConfig.EstimatedEpochAtSlot(to)+1)
}

// ownSharePubKey returns the validator's share public key for the operator that the event handler runs as.
func ownSharePubKey(validator *testValidatorData) phase0.BLSPubKey {
	return phase0.BLSPubKey(validator.operatorsShares[0].pub.Serialize())
}

// advanceToEpoch moves the clock of the event handler and its key manager to epoch (see advanceEpochs).
func advanceToEpoch(eh *EventHandler, epoch phase0.Epoch) {
	advanceEpochs(eh, int(epoch)-int(eh.networkConfig.EstimatedCurrentEpoch())) // #nosec G115 -- test value
}

func lastSecondOfEpoch(net *networkconfig.Network, epoch phase0.Epoch) uint64 {
	return uint64(net.EpochStartTime(epoch+1).Unix()) - 1 // #nosec G115 -- test value
}

// processBlock processes a block with the given logs.
func processBlock(t *testing.T, eh *EventHandler, number int, timestamp uint64, logs ...ethtypes.Log) {
	t.Helper()

	block := executionclient.BlockLogs{BlockNumber: uint64(number), Timestamp: timestamp} // #nosec G115 -- test value
	for _, log := range logs {
		log.BlockNumber = block.BlockNumber
		block.Logs = append(block.Logs, log)
	}
	_, err := eh.processBlockEvents(t.Context(), block)
	require.NoError(t, err)
}

// clusterEventLog returns the raw log of an event about owner's cluster. The inputs are the event's data fields before
// the cluster itself.
func clusterEventLog(t *testing.T, name string, owner ethcommon.Address, inputs ...any) ethtypes.Log {
	t.Helper()

	contractABI, err := contract.ContractMetaData.GetAbi()
	require.NoError(t, err)
	event := contractABI.Events[name]
	cluster := contract.ISSVNetworkCoreCluster{Balance: big.NewInt(0)}
	data, err := event.Inputs.NonIndexed().Pack(append(inputs, cluster)...)
	require.NoError(t, err)
	return ethtypes.Log{
		Topics: []ethcommon.Hash{event.ID, ethcommon.BytesToHash(owner.Bytes())},
		Data:   data,
	}
}
