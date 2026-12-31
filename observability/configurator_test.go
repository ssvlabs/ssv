package observability

import (
	"context"
	"sync"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"

	"github.com/ssvlabs/ssv/observability/metrics"
)

// initializeOnce registers a test counter's baseline and calls Initialize. Repeated runs (-count) share the
// call: a counter reports only to the first meter provider installed.
var initializeOnce = sync.OnceValue(func() error {
	metrics.RegisterBaseline(metrics.New(otel.Meter("ssv.test").Int64Counter("ssv.test.baseline")))
	_, err := Initialize(context.Background(), "ssv-node", "v0.0.0", WithMetrics())
	return err
})

func TestInitialize_StartsRegisteredCountersAtZero(t *testing.T) {
	require.NoError(t, initializeOnce())

	families, err := prometheus.DefaultGatherer.Gather()
	require.NoError(t, err)
	for _, family := range families {
		if family.GetName() == "ssv_test_baseline_total" {
			require.Len(t, family.GetMetric(), 1)
			require.Zero(t, family.GetMetric()[0].GetCounter().GetValue())
			return
		}
	}
	t.Fatal("the counter isn't exposed before its first event")
}
