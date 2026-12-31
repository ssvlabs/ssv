package datastore

import (
	"context"

	spectypes "github.com/ssvlabs/ssv-spec/types"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ssvlabs/ssv/observability"
	"github.com/ssvlabs/ssv/observability/metrics"
)

const (
	observabilityName      = "github.com/ssvlabs/ssv/operator/datastore"
	observabilityNamespace = "ssv.operator"
)

var (
	meter = otel.Meter(observabilityName)

	operatorInfoGauge = metrics.New(
		meter.Int64Gauge(
			observability.InstrumentName(observabilityNamespace, "info"),
			metric.WithUnit("{operator}"),
			metric.WithDescription("always 1, labeled with the ID of the operator this node runs")))
)

// recordOperatorInfo reports the operator's ID. It's a metric of its own, to be joined with the others in a
// query, since the ID isn't known yet when the node starts recording metrics.
func recordOperatorInfo(id spectypes.OperatorID) {
	operatorInfoGauge.Record(context.Background(), 1, metric.WithAttributes(attribute.KeyValue{
		Key:   "ssv.operator.id",
		Value: observability.Uint64AttributeValue(id),
	}))
}
