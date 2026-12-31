package eventhandler

import (
	"context"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ssvlabs/ssv/observability"
	"github.com/ssvlabs/ssv/observability/metrics"
)

const (
	observabilityName      = "github.com/ssvlabs/ssv/eth/eventhandler"
	observabilityNamespace = "ssv.event_syncer.handler"
)

var (
	meter = otel.Meter(observabilityName)

	eventsProcessSuccessCounter = metrics.New(
		meter.Int64Counter(
			observability.InstrumentName(observabilityNamespace, "events_processed"),
			metric.WithUnit("{event}"),
			metric.WithDescription("total number of successfully processed events(logs)")))

	eventsProcessFailureCounter = metrics.New(
		meter.Int64Counter(
			observability.InstrumentName(observabilityNamespace, "events_failed"),
			metric.WithUnit("{event}"),
			metric.WithDescription("total number of failures during event(log) processing")))

	lastProcessedBlockGauge = metrics.New(
		meter.Int64Gauge(
			observability.InstrumentName(observabilityNamespace, "last_processed_block"),
			metric.WithUnit("{block_number}"),
			metric.WithDescription("last processed block by event handler")))
)

func init() {
	for _, eventName := range []string{
		OperatorAdded,
		OperatorRemoved,
		ValidatorAdded,
		ValidatorRemoved,
		ClusterLiquidated,
		ClusterReactivated,
		FeeRecipientAddressUpdated,
		ValidatorExited,
	} {
		metrics.RegisterBaseline(eventsProcessSuccessCounter, eventNameAttribute(eventName))
		metrics.RegisterBaseline(eventsProcessFailureCounter, eventNameAttribute(eventName))
	}
}

func eventNameAttribute(eventName string) attribute.KeyValue {
	const eventNameAttrName = "ssv.event_syncer.event_name"
	return attribute.String(eventNameAttrName, eventName)
}

func recordEventProcessFailure(ctx context.Context, eventName string) {
	eventsProcessFailureCounter.Add(ctx, 1, metric.WithAttributes(eventNameAttribute(eventName)))
}
