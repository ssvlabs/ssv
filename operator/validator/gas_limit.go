package validator

import (
	"fmt"

	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability/log/fields"
)

// warnGasLimitDiffersFromSchedule warns when the operator's configured gas limit (ExperimentalGasLimit) differs from
// the SSV network config's gas-limit schedule at the current epoch or at any upcoming entry. Proposer preferences
// target the configured value regardless, and the operators of a committee only reach a signing threshold on one
// value: an override on some of them, below the schedule as much as above it, leaves the committee without a
// published preference. A value above the schedule also goes past what EIP-8261 recommends, which the message
// says. The schedule ships with the binary, so the condition is node-wide and fixed while the node runs: it is
// checked once, when the validator controller is set up.
func warnGasLimitDiffersFromSchedule(logger *zap.Logger, network *networkconfig.Network, configured uint64) {
	if configured == 0 || network == nil || network.SSV == nil || network.Beacon == nil {
		return
	}
	epoch := network.EstimatedCurrentEpoch()
	var differing, exceeded []string
	compare := func(label string, scheduled uint64) {
		if configured == scheduled {
			return
		}
		entry := fmt.Sprintf("%s: %d", label, scheduled)
		differing = append(differing, entry)
		if configured > scheduled {
			exceeded = append(exceeded, entry)
		}
	}
	if current, ok := network.ScheduledGasLimit(epoch); ok {
		compare("current", current)
	}
	for _, entry := range network.GasLimitSchedule {
		if entry.Epoch > epoch {
			compare(fmt.Sprintf("from epoch %d", entry.Epoch), entry.GasLimit)
		}
	}
	if len(differing) == 0 {
		return
	}
	relation := "differs from"
	if len(exceeded) > 0 {
		relation = "exceeds"
	}
	logFields := []zap.Field{
		zap.Uint64("configured_gas_limit", configured),
		zap.Strings("differing_schedule_entries", differing),
		fields.Epoch(epoch),
	}
	if len(exceeded) > 0 {
		logFields = append(logFields, zap.Strings("exceeded_schedule_entries", exceeded))
	}
	logger.Warn("configured gas limit (ExperimentalGasLimit) "+relation+" the network's scheduled gas limit; "+
		"proposer preferences target the configured value, so every operator in this node's validators' committees "+
		"has to configure the same value, or the committee publishes no preference",
		logFields...,
	)
}
