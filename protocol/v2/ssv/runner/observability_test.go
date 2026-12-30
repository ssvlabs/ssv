package runner

import (
	"context"
	"testing"
	"time"

	"github.com/attestantio/go-eth2-client/spec/phase0"
	"github.com/ssvlabs/ssv-spec/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/networkconfig"
	"github.com/ssvlabs/ssv/observability"
)

func TestEpochMetricRecorder(t *testing.T) {
	reader := metric.NewManualReader()
	provider := metric.NewMeterProvider(metric.WithReader(reader))
	testMeter := provider.Meter("test")

	const gaugeName = "test_gauge"
	gauge, err := testMeter.Int64Gauge(gaugeName)
	assert.NoError(t, err)

	sut := EpochMetricRecorder{
		data:  make(map[types.BeaconRole]epochCounter),
		gauge: gauge,
	}

	t.Run("records gauge per epoch per role", func(t *testing.T) {
		epoch := phase0.Epoch(1)

		sut.Record(t.Context(), 10, epoch, types.BNRoleAggregator)
		sut.Record(t.Context(), 20, epoch, types.BNRoleAggregator)

		sut.Record(t.Context(), 20, epoch, types.BNRoleAttester)
		sut.Record(t.Context(), 40, epoch, types.BNRoleAttester)

		aggregatorCounter := sut.data[types.BNRoleAggregator]
		assert.Equal(t, int64(30), aggregatorCounter.count)
		assert.Equal(t, epoch, aggregatorCounter.epoch)

		attesterCounter := sut.data[types.BNRoleAttester]
		assert.Equal(t, int64(60), attesterCounter.count)
		assert.Equal(t, epoch, attesterCounter.epoch)

		nextEpoch := phase0.Epoch(2)
		sut.Record(t.Context(), 1, nextEpoch, types.BNRoleAttester)

		var rm metricdata.ResourceMetrics
		err := reader.Collect(t.Context(), &rm)
		require.NoError(t, err)

		for _, scopeMetrics := range rm.ScopeMetrics {
			assert.Equal(t, 1, len(scopeMetrics.Metrics))
			metric := scopeMetrics.Metrics[0]

			require.Equal(t, gaugeName, metric.Name)

			gaugeData, ok := metric.Data.(metricdata.Gauge[int64])
			require.True(t, ok)

			assert.Equal(t, 2, len(gaugeData.DataPoints))

			for _, data := range gaugeData.DataPoints {
				val, exist := data.Attributes.Value("ssv.beacon.role")
				require.True(t, exist)

				if val.AsString() == types.BNRoleAggregator.String() {
					assert.Equal(t, int64(30), data.Value)
				} else if val.AsString() == types.BNRoleAttester.String() {
					assert.Equal(t, int64(60), data.Value)
				} else {
					assert.Fail(t, "could not find metric recording for roles")
				}
			}
		}
	})
}

func TestPartialDutyMissingMetrics(t *testing.T) {
	prev := otel.GetMeterProvider()
	reader := metric.NewManualReader()
	provider := metric.NewMeterProvider(metric.WithReader(reader))
	otel.SetMeterProvider(provider)
	t.Cleanup(func() {
		otel.SetMeterProvider(prev)
		_ = provider.Shutdown(context.Background())
	})

	collectMetric := func(t *testing.T, name string) (metricdata.Metrics, bool) {
		t.Helper()
		var rm metricdata.ResourceMetrics
		require.NoError(t, reader.Collect(t.Context(), &rm))
		for _, sm := range rm.ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name == name {
					return m, true
				}
			}
		}
		return metricdata.Metrics{}, false
	}

	t.Run("full completion does not record partial missing metrics", func(t *testing.T) {
		b := &BaseRunner{
			RunnerRoleType: types.RoleCommittee,
			NetworkConfig: &networkconfig.Network{
				Beacon: &networkconfig.Beacon{
					GenesisTime:  time.Now(),
					SlotDuration: 50 * time.Millisecond,
				},
			},
		}
		b.watchDutyOutcome(context.Background(), zap.NewNop())
		b.noteDutyProgress(9, 9, nil, false)
		b.dutyConcluded <- dutyConclusion{outcome: dutyOutcomeSucceeded}

		require.Eventually(t, func() bool {
			m, ok := collectMetric(t, "ssv.runner.duty.outcome")
			if !ok {
				return false
			}
			sum := m.Data.(metricdata.Sum[int64])
			return len(sum.DataPoints) > 0
		}, time.Second, 5*time.Millisecond)

		_, ok := collectMetric(t, "ssv.runner.duty.partial.missing_duties")
		require.False(t, ok, "full completion must not record partial missing counter")
		_, ok = collectMetric(t, "ssv.runner.duty.partial.missing_duties.distribution")
		require.False(t, ok, "full completion must not record partial missing histogram")
	})

	t.Run("partial completion records exact counter and distinct histogram buckets", func(t *testing.T) {
		recordPartialDutyMissing(t.Context(), types.RoleCommittee, 1)  // 1 missing out of 100
		recordPartialDutyMissing(t.Context(), types.RoleCommittee, 90) // 90 missing out of 100

		counterMetric, ok := collectMetric(t, "ssv.runner.duty.partial.missing_duties")
		require.True(t, ok)
		counterSum := counterMetric.Data.(metricdata.Sum[int64])
		require.Len(t, counterSum.DataPoints, 1)
		require.Equal(t, int64(91), counterSum.DataPoints[0].Value)
		roleAttr, hasRole := counterSum.DataPoints[0].Attributes.Value("ssv.runner.role")
		require.True(t, hasRole)
		require.Equal(t, observability.RunnerRoleAttribute(types.RoleCommittee).Value.AsString(), roleAttr.AsString())

		histMetric, ok := collectMetric(t, "ssv.runner.duty.partial.missing_duties.distribution")
		require.True(t, ok)
		histData := histMetric.Data.(metricdata.Histogram[int64])
		require.Len(t, histData.DataPoints, 1)
		dp := histData.DataPoints[0]
		require.Equal(t, uint64(2), dp.Count)
		require.Equal(t, int64(91), dp.Sum)

		// Verify 1 and 90 landed in distinct histogram buckets.
		nonZeroBuckets := 0
		for _, c := range dp.BucketCounts {
			if c > 0 {
				nonZeroBuckets++
			}
		}
		require.Equal(t, 2, nonZeroBuckets, "1 missing and 90 missing should fall into different histogram buckets")
	})
}
