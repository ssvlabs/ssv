package validator

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/ssvlabs/ssv/observability"
	"github.com/ssvlabs/ssv/observability/metrics"
)

const (
	observabilityName      = "github.com/ssvlabs/ssv/operator/validator"
	observabilityNamespace = "ssv.validator"
)

type validatorStatus string

const (
	statusAttesting     validatorStatus = "attesting"
	statusParticipating validatorStatus = "participating"
	statusNotFound      validatorStatus = "not_found"
	statusActive        validatorStatus = "active"
	statusSlashed       validatorStatus = "slashed"
	statusExiting       validatorStatus = "exiting"
	statusNotActivated  validatorStatus = "not_activated"
	statusPending       validatorStatus = "pending"
	statusNoIndex       validatorStatus = "no_index"
	statusUnknown       validatorStatus = "unknown"
)

// allValidatorStatuses lists every status ReportValidatorStatuses counts.
var allValidatorStatuses = []validatorStatus{
	statusAttesting,
	statusParticipating,
	statusNotFound,
	statusActive,
	statusSlashed,
	statusExiting,
	statusNotActivated,
	statusPending,
	statusNoIndex,
	statusUnknown,
}

// router drop reasons reported via routerDroppedMessagesCounter.
const (
	routerDropReasonContextCanceled = "context_canceled"
	routerDropReasonBufferFull      = "buffer_full"
)

var (
	tracer = otel.Tracer(observabilityName)
	meter  = otel.Meter(observabilityName)

	validatorStatusGauge = metrics.New(
		meter.Int64Gauge(
			observability.InstrumentName(observabilityNamespace, "validators.per_status"),
			metric.WithDescription("total number of validators by status")))

	validatorsRemovedCounter = metrics.New(
		meter.Int64Counter(
			observability.InstrumentName(observabilityNamespace, "validators.removed"),
			metric.WithUnit("{validator}"),
			metric.WithDescription("total number of validator errors")))

	validatorErrorsCounter = metrics.New(
		meter.Int64Counter(
			observability.InstrumentName(observabilityNamespace, "errors"),
			metric.WithUnit("{validator}"),
			metric.WithDescription("total number of validator errors")))
	routerDroppedMessagesCounter = metrics.New(
		meter.Int64Counter(
			observability.InstrumentName(observabilityNamespace, "router.messages.dropped"),
			metric.WithUnit("{message}"),
			metric.WithDescription("total number of router-dropped messages by reason")))

	routerBufferFillGauge = metrics.New(
		meter.Int64Gauge(
			observability.InstrumentName(observabilityNamespace, "router.buffer.fill"),
			metric.WithUnit("{message}"),
			metric.WithDescription("current number of buffered messages in the router channel")))
)

func validatorStatusAttribute(value validatorStatus) attribute.KeyValue {
	attrName := fmt.Sprintf("%s.status", observabilityNamespace)
	return attribute.String(attrName, string(value))
}

// recordValidatorStatusCounts records the count of every known status, including those
// with no validators (count 0). The gauge keeps the last value of an attribute set until it
// is overwritten, so skipping a status once its last validator leaves would leave its old
// count reported until the node restarts.
func recordValidatorStatusCounts(ctx context.Context, gauge metric.Int64Gauge, counts map[validatorStatus]uint32) {
	for _, status := range allValidatorStatuses {
		gauge.Record(ctx, int64(counts[status]),
			metric.WithAttributes(validatorStatusAttribute(status)),
		)
	}
}
