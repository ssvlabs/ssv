package goclient

import (
	"os"
	"testing"

	"go.opentelemetry.io/otel"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
)

// pkgTestMetricReader exposes the package-global counters created at init time (e.g.
// attestationDataRefetchSkippedCounter) to tests that assert on them. otel.Meter() returns a delegating
// proxy, so setting the provider before the tests run makes the package globals forward to this reader.
var pkgTestMetricReader *sdkmetric.ManualReader

func TestMain(m *testing.M) {
	pkgTestMetricReader = sdkmetric.NewManualReader()
	// No cardinality limit: each fake beacon node records its requests under its own address, so a repeated
	// run (-count) passes OTel's default of 2000 series per instrument, and past it a request lands in the
	// overflow series, where recordedCLRequests doesn't see it.
	otel.SetMeterProvider(sdkmetric.NewMeterProvider(
		sdkmetric.WithReader(pkgTestMetricReader),
		sdkmetric.WithCardinalityLimit(0),
	))
	os.Exit(m.Run())
}
