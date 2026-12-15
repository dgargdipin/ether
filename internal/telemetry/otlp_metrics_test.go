package telemetry

import (
	"context"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"
	"go.opentelemetry.io/otel/sdk/resource"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	metricspb "go.opentelemetry.io/proto/otlp/metrics/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// decodeMetricsRequest reads an ExportMetricsServiceRequest from its wire
// bytes: field 1 is a repeated ResourceMetrics. The collector package is not
// imported because its grpc-gateway dependency is missing from go.sum, and
// adding it would change the module graph; the wire layout is the same.
func decodeMetricsRequest(body []byte) ([]*metricspb.ResourceMetrics, error) {
	var out []*metricspb.ResourceMetrics
	for len(body) > 0 {
		num, typ, n := protowire.ConsumeTag(body)
		if n < 0 || num != 1 || typ != protowire.BytesType {
			return nil, errors.New("unexpected field in ExportMetricsServiceRequest")
		}
		body = body[n:]
		raw, m := protowire.ConsumeBytes(body)
		if m < 0 {
			return nil, errors.New("truncated ResourceMetrics")
		}
		body = body[m:]
		var rm metricspb.ResourceMetrics
		if err := proto.Unmarshal(raw, &rm); err != nil {
			return nil, err
		}
		out = append(out, &rm)
	}
	return out, nil
}

// clearOTLPEnv blanks every OTLP variable the exporters read, so a developer's
// shell cannot change what these tests resolve.
func clearOTLPEnv(t *testing.T) {
	t.Helper()
	for _, k := range []string{
		"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_HEADERS", "OTEL_EXPORTER_OTLP_TIMEOUT",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_HEADERS",
		"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_HEADERS",
		envMetricInterval,
	} {
		t.Setenv(k, "")
	}
}

func TestMetricExporterPostsCounterAndHistogram(t *testing.T) {
	clearOTLPEnv(t)
	var (
		gotPath, gotType, gotHeader string
		resourceMetrics             []*metricspb.ResourceMetrics
		decodeErr                   error
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotType, gotHeader = r.URL.Path, r.Header.Get("Content-Type"), r.Header.Get("X-Test")
		body, _ := io.ReadAll(r.Body)
		resourceMetrics, decodeErr = decodeMetricsRequest(body)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "X-Test=abc")

	res := resource.NewSchemaless(attribute.String("service.name", "ether"))
	// A PeriodicReader with a one-hour interval exports only when ForceFlush runs.
	exp := newMetricExporter("")
	mp := sdkmetric.NewMeterProvider(sdkmetric.WithResource(res),
		sdkmetric.WithReader(sdkmetric.NewPeriodicReader(exp, sdkmetric.WithInterval(time.Hour))))
	t.Cleanup(func() { _ = mp.Shutdown(context.Background()) })

	ctx := context.Background()
	meter := mp.Meter("ether/test")
	counter, err := meter.Int64Counter("ether.usenet.bytes", metric.WithUnit("By"))
	if err != nil {
		t.Fatal(err)
	}
	counter.Add(ctx, 42, metric.WithAttributes(attribute.String("direction", "down")))
	hist, err := meter.Float64Histogram("ether.usenet.body.duration", metric.WithUnit("s"),
		metric.WithExplicitBucketBoundaries(0.1, 1, 10))
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range []float64{0.05, 0.5, 5, 50} {
		hist.Record(ctx, v, metric.WithAttributes(attribute.String("result", "ok")))
	}
	if err := mp.ForceFlush(ctx); err != nil {
		t.Fatalf("ForceFlush: %v", err)
	}

	if gotPath != "/v1/metrics" || gotType != "application/x-protobuf" || gotHeader != "abc" {
		t.Fatalf("request path=%q type=%q X-Test=%q; want /v1/metrics application/x-protobuf abc",
			gotPath, gotType, gotHeader)
	}
	if decodeErr != nil {
		t.Fatalf("decode ExportMetricsServiceRequest: %v", decodeErr)
	}
	if len(resourceMetrics) != 1 {
		t.Fatalf("got %d ResourceMetrics, want 1", len(resourceMetrics))
	}
	rm := resourceMetrics[0]
	if got := attrString(rm.GetResource().GetAttributes(), "service.name"); got != "ether" {
		t.Fatalf("resource service.name = %q, want ether", got)
	}
	if len(rm.ScopeMetrics) != 1 || rm.ScopeMetrics[0].GetScope().GetName() != "ether/test" {
		t.Fatalf("scope metrics = %v, want one scope ether/test", rm.ScopeMetrics)
	}

	byName := map[string]*metricspb.Metric{}
	for _, m := range rm.ScopeMetrics[0].Metrics {
		byName[m.Name] = m
	}
	if len(byName) != 2 {
		t.Fatalf("got metrics %v, want exactly the counter and the histogram", keys(byName))
	}

	c := byName["ether.usenet.bytes"]
	if c == nil {
		t.Fatal("counter ether.usenet.bytes not exported")
	}
	if c.Unit != "By" {
		t.Fatalf("counter unit = %q, want By", c.Unit)
	}
	sum := c.GetSum()
	if sum == nil || !sum.IsMonotonic || sum.AggregationTemporality != metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE {
		t.Fatalf("counter data = %v, want monotonic cumulative sum", c.Data)
	}
	if len(sum.DataPoints) != 1 {
		t.Fatalf("counter has %d points, want 1", len(sum.DataPoints))
	}
	dp := sum.DataPoints[0]
	if dp.GetAsInt() != 42 {
		t.Fatalf("counter value = %d, want 42", dp.GetAsInt())
	}
	if got := attrString(dp.Attributes, "direction"); got != "down" {
		t.Fatalf("counter attribute direction = %q, want down", got)
	}
	if dp.TimeUnixNano == 0 || dp.StartTimeUnixNano == 0 {
		t.Fatalf("counter timestamps not set: start=%d time=%d", dp.StartTimeUnixNano, dp.TimeUnixNano)
	}

	h := byName["ether.usenet.body.duration"]
	if h == nil {
		t.Fatal("histogram ether.usenet.body.duration not exported")
	}
	hg := h.GetHistogram()
	if hg == nil || hg.AggregationTemporality != metricspb.AggregationTemporality_AGGREGATION_TEMPORALITY_CUMULATIVE {
		t.Fatalf("histogram data = %v, want cumulative histogram", h.Data)
	}
	if len(hg.DataPoints) != 1 {
		t.Fatalf("histogram has %d points, want 1", len(hg.DataPoints))
	}
	hp := hg.DataPoints[0]
	if hp.Count != 4 {
		t.Fatalf("histogram count = %d, want 4", hp.Count)
	}
	if math.Abs(hp.GetSum()-55.55) > 1e-9 {
		t.Fatalf("histogram sum = %v, want 55.55", hp.GetSum())
	}
	wantBounds := []float64{0.1, 1, 10}
	if !equalFloats(hp.ExplicitBounds, wantBounds) {
		t.Fatalf("explicit bounds = %v, want %v", hp.ExplicitBounds, wantBounds)
	}
	// 0.05 -> (-inf,0.1], 0.5 -> (0.1,1], 5 -> (1,10], 50 -> (10,+inf).
	wantCounts := []uint64{1, 1, 1, 1}
	if len(hp.BucketCounts) != len(wantCounts) {
		t.Fatalf("bucket counts = %v, want %v", hp.BucketCounts, wantCounts)
	}
	for i := range wantCounts {
		if hp.BucketCounts[i] != wantCounts[i] {
			t.Fatalf("bucket counts = %v, want %v", hp.BucketCounts, wantCounts)
		}
	}
	if hp.GetMin() != 0.05 || hp.GetMax() != 50 {
		t.Fatalf("histogram min/max = %v/%v, want 0.05/50", hp.GetMin(), hp.GetMax())
	}
	if got := attrString(hp.Attributes, "result"); got != "ok" {
		t.Fatalf("histogram attribute result = %q, want ok", got)
	}
}

func TestMetricEndpointResolution(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string
	}{
		{
			name: "default",
			env:  map[string]string{},
			want: "http://localhost:4318/v1/metrics",
		},
		{
			name: "shared base gets the metrics path",
			env:  map[string]string{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://collector:4318/"},
			want: "http://collector:4318/v1/metrics",
		},
		{
			name: "metrics endpoint is used as given",
			env: map[string]string{
				"OTEL_EXPORTER_OTLP_ENDPOINT":         "http://collector:4318",
				"OTEL_EXPORTER_OTLP_METRICS_ENDPOINT": "http://metrics.local/custom",
			},
			want: "http://metrics.local/custom",
		},
		{
			name: "traces endpoint does not affect metrics",
			env: map[string]string{
				"OTEL_EXPORTER_OTLP_ENDPOINT":        "http://collector:4318",
				"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "http://traces.local/v1/traces",
			},
			want: "http://collector:4318/v1/metrics",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			clearOTLPEnv(t)
			for k, v := range c.env {
				t.Setenv(k, v)
			}
			if got := newMetricExporter("").endpoint; got != c.want {
				t.Fatalf("endpoint = %q, want %q", got, c.want)
			}
			// A configured base wins over the shared variable but not over
			// the metrics-specific one.
			want := "http://configured:4318/v1/metrics"
			if c.env["OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"] != "" {
				want = c.want
			}
			if got := newMetricExporter("http://configured:4318").endpoint; got != want {
				t.Fatalf("configured endpoint = %q, want %q", got, want)
			}
		})
	}
}

func TestMetricHeadersAndTimeoutResolution(t *testing.T) {
	clearOTLPEnv(t)
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "X-Shared=1,X-Auth=shared")
	t.Setenv("OTEL_EXPORTER_OTLP_METRICS_HEADERS", "X-Auth=metrics%20token")
	t.Setenv("OTEL_EXPORTER_OTLP_TIMEOUT", "2500")
	exp := newMetricExporter("")
	if len(exp.headers) != 1 || exp.headers["X-Auth"] != "metrics token" {
		t.Fatalf("headers = %v, want only the metrics header (it replaces the shared set)", exp.headers)
	}
	if exp.timeout != 2500*time.Millisecond {
		t.Fatalf("timeout = %v, want 2.5s", exp.timeout)
	}
}

func TestMetricInterval(t *testing.T) {
	cases := map[string]time.Duration{
		"":      30 * time.Second,
		"5000":  5 * time.Second,
		"0":     30 * time.Second,
		"-3":    30 * time.Second,
		"abc":   30 * time.Second,
		"1500 ": 30 * time.Second, // Atoi rejects the space, so the default applies.
	}
	for v, want := range cases {
		clearOTLPEnv(t)
		t.Setenv(envMetricInterval, v)
		if got := metricInterval(); got != want {
			t.Fatalf("metricInterval(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestMetricExporterAfterShutdown(t *testing.T) {
	clearOTLPEnv(t)
	exp := newMetricExporter("")
	if err := exp.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := exp.Export(context.Background(), &metricdata.ResourceMetrics{}); !errors.Is(err, sdkmetric.ErrExporterShutdown) {
		t.Fatalf("Export after Shutdown = %v, want ErrExporterShutdown", err)
	}
}

func attrString(kvs []*commonpb.KeyValue, key string) string {
	for _, kv := range kvs {
		if kv.GetKey() == key {
			return kv.GetValue().GetStringValue()
		}
	}
	return ""
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func equalFloats(a, b []float64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
