package validator

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
)

// collectStatusGauge returns the last recorded value per status.
func collectStatusGauge(t *testing.T, reader *metric.ManualReader, name string) map[string]int64 {
	t.Helper()

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))

	got := make(map[string]int64)
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != name {
				continue
			}
			g, ok := m.Data.(metricdata.Gauge[int64])
			require.True(t, ok, "expected gauge, got %T", m.Data)
			for _, dp := range g.DataPoints {
				v, ok := dp.Attributes.Value("ssv.validator.status")
				require.True(t, ok)
				got[v.AsString()] = dp.Value
			}
		}
	}
	return got
}

func TestRecordValidatorStatusCounts_ResetsStatusesThatDropToZero(t *testing.T) {
	reader := metric.NewManualReader()
	provider := metric.NewMeterProvider(metric.WithReader(reader))
	gauge, err := provider.Meter("test").Int64Gauge("test_validators_per_status")
	require.NoError(t, err)

	// First tick: 3 validators pending, 2 active, and the 2 active ones counted as participating.
	recordValidatorStatusCounts(t.Context(), gauge, map[validatorStatus]uint32{
		statusPending:       3,
		statusActive:        2,
		statusParticipating: 2,
	})
	got := collectStatusGauge(t, reader, "test_validators_per_status")
	require.Equal(t, int64(3), got["pending"])
	require.Equal(t, int64(2), got["active"])

	// Second tick: the pending validators activated. Pending must read 0, not 3.
	recordValidatorStatusCounts(t.Context(), gauge, map[validatorStatus]uint32{
		statusActive:        5,
		statusParticipating: 5,
	})
	got = collectStatusGauge(t, reader, "test_validators_per_status")
	require.Equal(t, int64(0), got["pending"])
	require.Equal(t, int64(5), got["active"])
	require.Equal(t, int64(5), got["participating"])

	// Third tick: the operator has no validators left. Nothing may keep its old count.
	recordValidatorStatusCounts(t.Context(), gauge, nil)
	got = collectStatusGauge(t, reader, "test_validators_per_status")
	require.Equal(t, map[string]int64{
		"attesting": 0, "participating": 0, "not_found": 0, "active": 0, "slashed": 0,
		"exiting": 0, "not_activated": 0, "pending": 0, "no_index": 0, "unknown": 0,
	}, got)
}
