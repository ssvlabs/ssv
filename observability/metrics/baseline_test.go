package metrics

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/metric/metricdata/metricdatatest"
)

// Only the registered series start at zero: a counter registered with attributes gets no series without them.
func TestEmitBaselines(t *testing.T) {
	reader := sdkmetric.NewManualReader()
	meter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader)).Meter("ssv.test")
	errorCounter, err := meter.Int64Counter("ssv.test.errors")
	require.NoError(t, err)
	dropCounter, err := meter.Int64Counter("ssv.test.drops")
	require.NoError(t, err)
	bufferFull, canceled := attribute.String("reason", "buffer_full"), attribute.String("reason", "canceled")

	RegisterBaseline(errorCounter)
	RegisterBaseline(dropCounter, bufferFull)
	RegisterBaseline(dropCounter, canceled)
	EmitBaselines(t.Context())

	var rm metricdata.ResourceMetrics
	require.NoError(t, reader.Collect(t.Context(), &rm))
	require.Len(t, rm.ScopeMetrics, 1)
	counter := func(name string, series ...attribute.Set) metricdata.Metrics {
		sum := metricdata.Sum[int64]{Temporality: metricdata.CumulativeTemporality, IsMonotonic: true}
		for _, attrs := range series {
			sum.DataPoints = append(sum.DataPoints, metricdata.DataPoint[int64]{Attributes: attrs, Value: 0})
		}
		return metricdata.Metrics{Name: name, Data: sum}
	}
	metricdatatest.AssertEqual(t, metricdata.ScopeMetrics{
		Scope: rm.ScopeMetrics[0].Scope,
		Metrics: []metricdata.Metrics{
			counter("ssv.test.errors", attribute.NewSet()),
			counter("ssv.test.drops", attribute.NewSet(bufferFull), attribute.NewSet(canceled)),
		},
	}, rm.ScopeMetrics[0], metricdatatest.IgnoreTimestamp())
}
