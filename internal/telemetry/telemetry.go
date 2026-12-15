// Package telemetry wires OpenTelemetry traces and metrics into Ether.
//
// It is off by default. The console's Telemetry settings (or ETHER_OTEL and
// OTEL_EXPORTER_OTLP_ENDPOINT, which lock them) turn it on and pick the
// OTLP/HTTP endpoint. Headers, timeouts and per-signal endpoints come from the
// standard OTEL_EXPORTER_OTLP_* variables, and the trace sampling ratio from
// OTEL_TRACES_SAMPLER_ARG (default 1.0). When it is off, Init installs nothing
// and every span is a no-op.
package telemetry

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"os"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/google/uuid"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const (
	instrumentationName = "ether"
	envSamplerArg       = "OTEL_TRACES_SAMPLER_ARG"
	maxQueueSize        = 2048
)

// Class says how a span relates to the span already in its context.
type Class int

const (
	// Interactive spans are normal children of the request that started them.
	Interactive Class = iota
	// Background spans start a new trace and link back to the parent span, so
	// long-running work does not stretch the trace of the request that spawned it.
	Background
	// Bulk spans are not recorded at all. Use them on paths too hot to trace.
	Bulk
)

func noop(context.Context) error { return nil }

// Settings are the telemetry choices from the config. Init reads them once at
// startup; a change takes effect when Ether restarts.
type Settings struct {
	// Enabled turns on span and metric export.
	Enabled bool
	// Endpoint is the OTLP/HTTP base URL; /v1/traces and /v1/metrics are
	// appended. Empty means OTEL_EXPORTER_OTLP_ENDPOINT, else
	// http://localhost:4318.
	Endpoint string
}

var enabledOn atomic.Bool

// Enabled reports whether Init turned telemetry on. It is one atomic load, so
// hot paths can call it freely. Guard any attribute or metric work with it so
// nothing is computed when telemetry is off.
func Enabled() bool {
	return enabledOn.Load()
}

// SetEnabledForTest overrides Enabled until the returned func runs.
func SetEnabledForTest(on bool) (restore func()) {
	prev := enabledOn.Swap(on)
	return func() { enabledOn.Store(prev) }
}

// Init turns telemetry on when s.Enabled and returns the shutdown func to call
// at exit. With telemetry off it returns a no-op shutdown and no error.
func Init(ctx context.Context, log *slog.Logger, version string, s Settings) (func(context.Context) error, error) {
	if !s.Enabled {
		return noop, nil
	}
	ratio, err := samplerRatio(os.Getenv(envSamplerArg))
	if err != nil {
		return noop, err
	}
	spans := newSpanExporter(s.Endpoint)
	metrics := newMetricExporter(s.Endpoint)
	for _, exporter := range []*otlpClient{spans.otlpClient, metrics.otlpClient} {
		if !config.TelemetryEndpointValid(exporter.endpoint) {
			return noop, fmt.Errorf("invalid OpenTelemetry %s endpoint", exporter.signal)
		}
	}
	instanceID, err := uuid.NewRandom()
	if err != nil {
		return noop, fmt.Errorf("could not create an OpenTelemetry instance ID: %w", err)
	}
	attrs := []attribute.KeyValue{
		attribute.String("service.name", instrumentationName),
		attribute.String("service.version", version),
		attribute.String("service.instance.id", instanceID.String()),
	}
	if host, err := os.Hostname(); err == nil && host != "" {
		attrs = append(attrs, attribute.String("host.name", host))
	}
	res := resource.NewSchemaless(attrs...)
	lifetime, cancel := context.WithCancel(context.Background())
	spans.lifetime, metrics.lifetime = lifetime, lifetime
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(ratio))),
		sdktrace.WithBatcher(spans,
			sdktrace.WithMaxQueueSize(maxQueueSize),
			sdktrace.WithMaxExportBatchSize(sdktrace.DefaultMaxExportBatchSize),
		),
	)
	reader := sdkmetric.NewPeriodicReader(metrics, sdkmetric.WithInterval(metricInterval()))
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithResource(res), sdkmetric.WithReader(reader), sdkmetric.WithCardinalityLimit(2000))
	otel.SetTracerProvider(tp)
	otel.SetMeterProvider(mp)
	enabledOn.Store(true)
	if log != nil {
		log.Info("telemetry enabled", "sampler_ratio", ratio)
	}
	return func(ctx context.Context) error {
		enabledOn.Store(false)
		// Let the SDK join its workers after the caller's deadline cancels
		// any in-flight exports, including the batch processor's final drain.
		defer cancel()
		defer context.AfterFunc(ctx, cancel)()
		if ctx.Err() != nil {
			cancel()
		}
		drain := context.WithoutCancel(ctx)
		return errors.Join(tp.Shutdown(drain), mp.Shutdown(drain), ctx.Err())
	}, nil
}

// samplerRatio parses OTEL_TRACES_SAMPLER_ARG. An empty value means 1.0.
func samplerRatio(arg string) (float64, error) {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return 1.0, nil
	}
	r, err := strconv.ParseFloat(arg, 64)
	if err != nil || math.IsNaN(r) || r < 0 || r > 1 {
		return 0, fmt.Errorf("%s: expected a ratio from 0 to 1", envSamplerArg)
	}
	return r, nil
}

// Tracer returns a tracer from the global provider (a no-op until Init succeeds).
func Tracer(name string) trace.Tracer {
	return otel.Tracer(name)
}

// Meter returns a meter from the global provider (a no-op until Init succeeds).
func Meter(name string) metric.Meter {
	return otel.Meter(name)
}

// Start opens a span according to class. Bulk returns ctx unchanged and a
// non-recording span.
func Start(ctx context.Context, class Class, name string, attrs ...attribute.KeyValue) (context.Context, trace.Span) {
	switch class {
	case Bulk:
		return ctx, trace.SpanFromContext(context.Background())
	case Background:
		opts := []trace.SpanStartOption{trace.WithNewRoot(), trace.WithAttributes(attrs...)}
		if parent := trace.SpanContextFromContext(ctx); parent.IsValid() {
			opts = append(opts, trace.WithLinks(trace.Link{SpanContext: parent}))
		}
		return Tracer(instrumentationName).Start(ctx, name, opts...)
	default:
		return Tracer(instrumentationName).Start(ctx, name, trace.WithAttributes(attrs...))
	}
}
