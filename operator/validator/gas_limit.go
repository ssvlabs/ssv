package validator

import (
	"fmt"

	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability/log/fields"
)

// warnGasLimitAboveSchedule warns when the operator's configured gas limit (ExperimentalGasLimit) exceeds the SSV
// network config's gas-limit schedule at the current epoch or at any upcoming entry, as EIP-8261 recommends.
// Proposer preferences target the configured value regardless. The schedule ships with the binary, so the condition
// is node-wide and fixed while the node runs: it is checked once, when the validator controller is set up.
func warnGasLimitAboveSchedule(logger *zap.Logger, network *networkconfig.Network, configured uint64) {
	if configured == 0 || network == nil || network.SSV == nil || network.Beacon == nil {
		return
	}
	epoch := network.EstimatedCurrentEpoch()
	var exceeded []string
	if current, ok := network.ScheduledGasLimit(epoch); ok && configured > current {
		exceeded = append(exceeded, fmt.Sprintf("current: %d", current))
	}
	for _, entry := range network.GasLimitSchedule {
		if entry.Epoch > epoch && configured > entry.GasLimit {
			exceeded = append(exceeded, fmt.Sprintf("from epoch %d: %d", entry.Epoch, entry.GasLimit))
		}
	}
	if len(exceeded) == 0 {
		return
	}
	logger.Warn("configured gas limit (ExperimentalGasLimit) exceeds the network's scheduled gas limit; "+
		"proposer preferences target the configured value",
		zap.Uint64("configured_gas_limit", configured),
		zap.Strings("exceeded_schedule_entries", exceeded),
		fields.Epoch(epoch),
	)
}
