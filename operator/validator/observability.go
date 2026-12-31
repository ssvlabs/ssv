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
			metric.WithDescription("total number of removed validators")))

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

func init() {
	metrics.RegisterBaseline(validatorsRemovedCounter)
	metrics.RegisterBaseline(validatorErrorsCounter)
	metrics.RegisterBaseline(routerDroppedMessagesCounter, routerDropReasonAttribute(routerDropReasonContextCanceled))
	metrics.RegisterBaseline(routerDroppedMessagesCounter, routerDropReasonAttribute(routerDropReasonBufferFull))
}

func routerDropReasonAttribute(reason string) attribute.KeyValue {
	return attribute.String("ssv.validator.router.drop_reason", reason)
}

func validatorStatusAttribute(value validatorStatus) attribute.KeyValue {
	attrName := fmt.Sprintf("%s.status", observabilityNamespace)
	return attribute.String(attrName, string(value))
}

func recordValidatorStatus(ctx context.Context, count uint32, status validatorStatus) {
	validatorStatusGauge.Record(ctx, int64(count),
		metric.WithAttributes(validatorStatusAttribute(status)),
	)
}
