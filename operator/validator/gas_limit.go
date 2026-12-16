package validator

import (
	"fmt"

	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability/log/fields"
)

// warnPreGloasGasLimitIgnored warns when ExperimentalGasLimit is set on a network already past the Gloas fork: it
// applies only to validator registrations, which Gloas replaces with proposer preferences (ExperimentalGasLimitEPBS).
// It includes the schedule's current value, which preferences sign unless ExperimentalGasLimitEPBS is set.
// Checked once, at startup, so a node started before the fork doesn't warn when it passes it.
func warnPreGloasGasLimitIgnored(logger *zap.Logger, network *networkconfig.Network, configured uint64) {
	if configured == 0 || network == nil || network.SSV == nil || network.Beacon == nil {
		return
	}
	epoch := network.EstimatedCurrentEpoch()
	if !network.IsGloas(epoch) {
		return
	}
	logFields := []zap.Field{zap.Uint64("configured_gas_limit", configured), fields.Epoch(epoch)}
	if scheduled, ok := network.ScheduledGasLimit(epoch); ok {
		logFields = append(logFields, zap.Uint64("scheduled_gas_limit", scheduled))
	}
	logger.Warn("configured gas limit (ExperimentalGasLimit) has no effect from the Gloas fork on: it applies only to "+
		"validator registrations; use ExperimentalGasLimitEPBS for the proposer preferences that replace them",
		logFields...,
	)
}

// warnGasLimitDiffersFromSchedule warns when ExperimentalGasLimitEPBS differs from the network's gas-limit schedule at
// the current epoch or any upcoming entry. Proposer preferences sign the configured value regardless, and a committee
// reaches its threshold only if enough of its operators sign the same value; above the schedule the value also
// exceeds what EIP-8261 recommends. The schedule ships with the binary, so this is checked once, at startup.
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
	logger.Warn("configured gas limit (ExperimentalGasLimitEPBS) "+relation+" the network's scheduled gas limit; "+
		"proposer preferences target the configured value, so every operator in this node's validators' committees "+
		"has to configure the same value, or the committee publishes no preference",
		logFields...,
	)
}
