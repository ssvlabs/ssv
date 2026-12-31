package metrics

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type baseline struct {
	counter metric.Int64Counter
	attrs   []attribute.KeyValue
}

var baselines []baseline

// RegisterBaseline registers one of the counter's series, the one with exactly these attributes, to start at
// zero when the node starts. Without it the series appears in Prometheus with its first event already
// counted, so increase() and rate() miss that event.
//
// Call it from an init function, for the counters of rare events whose attributes are known upfront. A series
// whose attributes are known only later can be started where they are, by adding zero to its counter.
func RegisterBaseline(counter metric.Int64Counter, attrs ...attribute.KeyValue) {
	baselines = append(baselines, baseline{counter: counter, attrs: attrs})
}

// EmitBaselines starts the registered series at zero. The meter provider must be installed by then.
func EmitBaselines(ctx context.Context) {
	for _, b := range baselines {
		b.counter.Add(ctx, 0, metric.WithAttributes(b.attrs...))
	}
}
