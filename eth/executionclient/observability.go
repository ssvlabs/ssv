package executionclient

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	semconv "go.opentelemetry.io/otel/semconv/v1.43.0"
	"go.uber.org/zap"

	"github.com/ssvlabs/ssv/observability"
	"github.com/ssvlabs/ssv/observability/log/fields"
	"github.com/ssvlabs/ssv/observability/metrics"
)

const (
	observabilityName      = "github.com/ssvlabs/ssv/eth/executionclient"
	observabilityNamespace = "ssv.el"
)

type executionClientStatus string

const (
	statusSyncing executionClientStatus = "syncing"
	statusFailure executionClientStatus = "failure"
	statusReady   executionClientStatus = "ready"
)

// bloom cross-check outcomes reported via bloomCheckCounter.
const (
	bloomOutcomeRecovery      = "recovery"
	bloomOutcomeFalsePositive = "false_positive"
)

var (
	meter = otel.Meter(observabilityName)

	requestDurationHistogram = metrics.New(
		meter.Float64Histogram(
			observability.InstrumentName(observabilityNamespace, "request.duration"),
			metric.WithUnit("s"),
			metric.WithDescription("execution client request duration in seconds"),
			metric.WithExplicitBucketBoundaries(metrics.SecondsHistogramBuckets...)))

	syncDistanceGauge = metrics.New(
		meter.Int64Gauge(
			observability.InstrumentName(observabilityNamespace, "sync.distance"),
			metric.WithUnit("{block}"),
			metric.WithDescription("execution client sync distance which is a delta between highest and current blocks")))

	clientStatusGauge = metrics.New(
		meter.Int64Gauge(
			observability.InstrumentName(observabilityNamespace, "sync.status"),
			metric.WithDescription("execution client sync status")))

	lastProcessedBlockGauge = metrics.New(
		meter.Int64Gauge(
			observability.InstrumentName(observabilityNamespace, "sync.last_processed_block"),
			metric.WithUnit("{block_number}"),
			metric.WithDescription("last processed block by execution client")))

	// MultiClient metrics
	clientSwitchCounter = metrics.New(
		meter.Int64Counter(
			observability.InstrumentName(observabilityNamespace, "client.switch"),
			metric.WithDescription("number of times the execution client has been switched")))

	multiClientMethodCallsCounter = metrics.New(
		meter.Int64Counter(
			observability.InstrumentName(observabilityNamespace, "multi_client.method_calls"),
			metric.WithDescription("number of method calls to the multi client")))

	multiClientMethodErrorsCounter = metrics.New(
		meter.Int64Counter(
			observability.InstrumentName(observabilityNamespace, "multi_client.method_errors"),
			metric.WithDescription("number of method call errors in the multi client")))

	multiClientMethodDurationHistogram = metrics.New(
		meter.Float64Histogram(
			observability.InstrumentName(observabilityNamespace, "multi_client.method_duration"),
			metric.WithUnit("s"),
			metric.WithDescription("multi client method call duration in seconds"),
			metric.WithExplicitBucketBoundaries(metrics.SecondsHistogramBuckets...)))

	healthyClientsGauge = metrics.New(
		meter.Int64Gauge(
			observability.InstrumentName(observabilityNamespace, "multi_client.healthy_clients"),
			metric.WithUnit("{clients}"),
			metric.WithDescription("number of healthy clients in the multi client")))

	allClientsGauge = metrics.New(
		meter.Int64Gauge(
			observability.InstrumentName(observabilityNamespace, "multi_client.all_clients"),
			metric.WithUnit("{clients}"),
			metric.WithDescription("number of clients in the multi client")))

	clientInitCounter = metrics.New(
		meter.Int64Counter(
			observability.InstrumentName(observabilityNamespace, "client.init"),
			metric.WithDescription("number of times a client was initialized")))

	bloomCheckCounter = metrics.New(
		meter.Int64Counter(
			observability.InstrumentName(observabilityNamespace, "bloom.checks"),
			metric.WithDescription("number of bloom cross-check outcomes by type")))
)

func init() {
	metrics.RegisterBaseline(multiClientMethodErrorsCounter)
	metrics.RegisterBaseline(bloomCheckCounter, bloomOutcomeAttribute(bloomOutcomeRecovery))
	metrics.RegisterBaseline(bloomCheckCounter, bloomOutcomeAttribute(bloomOutcomeFalsePositive))
}

func recordRequest(
	ctx context.Context,
	logger *zap.Logger,
	routeName string,
	client interface{ Address() string },
	duration time.Duration,
	err error,
) {
	// Log the request, but only if it has errored or if it took long enough that we want to pay attention
	// to it (there are too many requests being made to log them every time, some requests don't even result
	// into a network-based call due to caching implemented for some routes).
	if err != nil || duration > 1*time.Millisecond {
		success := "true"
		if err != nil {
			success = "false"
			if errors.Is(err, context.Canceled) {
				success = "unknown" // we don't know the outcome of this request
			}
		}
		logger.Debug("EL request done",
			zap.String("route_name", routeName),
			zap.String("client_addr", client.Address()),
			fields.Took(duration),
			zap.String("success", success),
			zap.Error(err),
		)
	}

	// Build metric attributes, add error-code attribute in case there is an error (treat context.Canceled
	// as non-error since it means we've canceled the request ourselves).
	attr := []attribute.KeyValue{
		semconv.ServerAddress(client.Address()),
		attribute.String("rpc.route_name", routeName),
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		// Error code of 0 signifies the presence of some error, see if we can clarify if further by checking
		// for rpc error codes.
		errCode := 0
		var rpcErr rpc.Error
		if errors.As(err, &rpcErr) {
			errCode = rpcErr.ErrorCode()
		}
		attr = append(attr, attribute.Int("rpc.response.error_status_code", errCode))
	}
	// Record the request as a metric.
	requestDurationHistogram.Record(
		ctx,
		duration.Seconds(),
		metric.WithAttributes(attr...))
}

func executionClientStatusAttribute(value executionClientStatus) attribute.KeyValue {
	eventNameAttrName := fmt.Sprintf("%s.status", observabilityNamespace)
	return attribute.String(eventNameAttrName, string(value))
}

func recordExecutionClientStatus(ctx context.Context, status executionClientStatus, nodeAddr string) {
	resetExecutionClientStatusGauge(ctx, nodeAddr)

	clientStatusGauge.Record(ctx, 1,
		metric.WithAttributes(semconv.ServerAddress(nodeAddr)),
		metric.WithAttributes(executionClientStatusAttribute(status)),
	)
}

func resetExecutionClientStatusGauge(ctx context.Context, nodeAddr string) {
	for _, status := range []executionClientStatus{statusReady, statusSyncing, statusFailure} {
		clientStatusGauge.Record(ctx, 0,
			metric.WithAttributes(semconv.ServerAddress(nodeAddr)),
			metric.WithAttributes(executionClientStatusAttribute(status)),
		)
	}
}

// startClientSwitchCounter starts the switch counter at zero for every switch the multi client can make, which
// is always to the next address in the list (see metrics.RegisterBaseline).
func startClientSwitchCounter(ctx context.Context, addrs []string) {
	for i, addr := range addrs {
		clientSwitchCounter.Add(ctx, 0, clientSwitchAttributes(addr, addrs[(i+1)%len(addrs)]))
	}
}

// recordClientSwitch records a client switch event
func recordClientSwitch(ctx context.Context, fromAddr, toAddr string) {
	clientSwitchCounter.Add(ctx, 1, clientSwitchAttributes(fromAddr, toAddr))
}

func clientSwitchAttributes(fromAddr, toAddr string) metric.MeasurementOption {
	return metric.WithAttributes(
		executionClientFromAddrAttribute(fromAddr),
		executionClientToAddrAttribute(toAddr),
	)
}

func executionClientFromAddrAttribute(value string) attribute.KeyValue {
	eventNameAttrName := fmt.Sprintf("%s.from_addr", observabilityNamespace)
	return attribute.String(eventNameAttrName, value)
}

func executionClientToAddrAttribute(value string) attribute.KeyValue {
	eventNameAttrName := fmt.Sprintf("%s.to_addr", observabilityNamespace)
	return attribute.String(eventNameAttrName, value)
}

// recordMultiClientMethodCall records metrics for multi client method calls
func recordMultiClientMethodCall(ctx context.Context, method string, nodeAddr string, duration time.Duration, err error) {
	attrs := []attribute.KeyValue{
		executionMultiClientMethodAttribute(method),
		semconv.ServerAddress(nodeAddr),
	}

	multiClientMethodCallsCounter.Add(ctx, 1, metric.WithAttributes(attrs...))
	multiClientMethodDurationHistogram.Record(ctx, duration.Seconds(), metric.WithAttributes(attrs...))

	if err != nil {
		multiClientMethodErrorsCounter.Add(ctx, 1)
	}
}

func executionMultiClientMethodAttribute(value string) attribute.KeyValue {
	eventNameAttrName := fmt.Sprintf("%s.method", observabilityNamespace)
	return attribute.String(eventNameAttrName, value)
}

// recordHealthyClientsCount records the number of healthy clients
func recordHealthyClientsCount(ctx context.Context, count int64) {
	healthyClientsGauge.Record(ctx, count)
}

// recordAllClientsCount records the number of clients
func recordAllClientsCount(ctx context.Context, count int64) {
	allClientsGauge.Record(ctx, count)
}

// recordClientInitStatus records metrics for client initialization
func recordClientInitStatus(ctx context.Context, nodeAddr string, success bool) {
	attrs := []attribute.KeyValue{
		semconv.ServerAddress(nodeAddr),
		executionClientInitStatusAttribute(success),
	}

	clientInitCounter.Add(ctx, 1, metric.WithAttributes(attrs...))
}

func executionClientInitStatusAttribute(value bool) attribute.KeyValue {
	eventNameAttrName := fmt.Sprintf("%s.init.status", observabilityNamespace)
	return attribute.Bool(eventNameAttrName, value)
}

func bloomOutcomeAttribute(outcome string) attribute.KeyValue {
	return attribute.String(fmt.Sprintf("%s.bloom.outcome", observabilityNamespace), outcome)
}

func recordBloomRecovery(ctx context.Context) {
	bloomCheckCounter.Add(ctx, 1, metric.WithAttributes(bloomOutcomeAttribute(bloomOutcomeRecovery)))
}

func recordBloomFalsePositive(ctx context.Context) {
	bloomCheckCounter.Add(ctx, 1, metric.WithAttributes(bloomOutcomeAttribute(bloomOutcomeFalsePositive)))
}
