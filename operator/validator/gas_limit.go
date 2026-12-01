package validator

import (
	"fmt"

	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability/log/fields"
)

// warnGasLimitAboveSchedule warns when the operator's configured gas limit (ExperimentalGasLimit) exceeds the
// network's GAS_LIMIT_SCHEDULE (EIP-8261) value at the current epoch or at any upcoming entry. Proposer preferences
// target the configured value regardless (operator preferences are always honored). The condition is node-wide, so
// it is checked once, when the validator controller is set up, and logged with the node's logger: the node's beacon
// config, schedule included, is fixed for as long as it runs.
func warnGasLimitAboveSchedule(logger *zap.Logger, beaconCfg *networkconfig.Beacon, configured uint64) {
	if configured == 0 || beaconCfg == nil {
		return
	}
	epoch := beaconCfg.EstimatedCurrentEpoch()
	schedule := beaconCfg.EffectiveGasLimitSchedule(epoch)
	var exceeded []string
	if schedule.Current != 0 && configured > schedule.Current {
		exceeded = append(exceeded, fmt.Sprintf("current: %d", schedule.Current))
	}
	for _, entry := range schedule.Upcoming {
		if configured > entry.GasLimit {
			exceeded = append(exceeded, fmt.Sprintf("from epoch %d: %d", entry.Epoch, entry.GasLimit))
		}
	}
	if len(exceeded) == 0 {
		return
	}
	logger.Warn("configured gas limit (ExperimentalGasLimit) exceeds the network's scheduled gas limit "+
		"(GAS_LIMIT_SCHEDULE); proposer preferences target the configured value",
		zap.Uint64("configured_gas_limit", configured),
		zap.Strings("exceeded_schedule_entries", exceeded),
		fields.Epoch(epoch),
	)
}
