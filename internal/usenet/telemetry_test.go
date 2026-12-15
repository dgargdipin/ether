package usenet

import (
	"context"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"github.com/braedonsaunders/ether/internal/usenet/nntptest"
	"github.com/braedonsaunders/ether/internal/yenc"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

// installSpanRecorder makes a global tracer provider that records ended
// spans, and restores the previous provider when the test ends.
func installSpanRecorder(t *testing.T) *tracetest.SpanRecorder {
	t.Helper()
	prev := otel.GetTracerProvider()
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	})
	return sr
}

// bodySpansNamed returns the usenet.body spans recorded so far.
func bodySpansNamed(sr *tracetest.SpanRecorder) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range sr.Ended() {
		if s.Name() == "usenet.body" {
			out = append(out, s)
		}
	}
	return out
}

func spanAttrs(s sdktrace.ReadOnlySpan) map[string]attribute.Value {
	m := map[string]attribute.Value{}
	for _, kv := range s.Attributes() {
		m[string(kv.Key)] = kv.Value
	}
	return m
}

func TestTelemetryBodySpanRecordsProviderAndOutcome(t *testing.T) {
	sr := installSpanRecorder(t)
	restore := telemetry.SetEnabledForTest(true)
	t.Cleanup(restore)

	srv := nntptest.Start(t, nntptest.Options{})
	const msgID = "telemetry-body-1@example"
	if _, err := srv.AddYenc(msgID, []byte("telemetry-body"), yenc.EncodeOptions{Name: "t.bin"}); err != nil {
		t.Fatalf("AddYenc: %v", err)
	}
	f := New([]config.UsenetProvider{srv.Provider("tel-provider", 2)}, Options{
		MinIdle: -1, KeepAlive: -1,
	})
	defer f.Close()

	if _, err := f.Body(context.Background(), msgID, nil, core.PriorityLive); err != nil {
		t.Fatalf("Body: %v", err)
	}

	spans := bodySpansNamed(sr)
	if len(spans) != 1 {
		t.Fatalf("recorded %d usenet.body spans, want 1", len(spans))
	}
	s := spans[0]
	attrs := spanAttrs(s)
	if got := attrs["usenet.provider"].AsString(); got != telemetryProvider(f.pools[0]) {
		t.Errorf("usenet.provider = %q, want opaque provider label", got)
	}
	if got := attrs["usenet.outcome"].AsString(); got != "ok" {
		t.Errorf("usenet.outcome = %q, want ok", got)
	}
	if got := attrs["usenet.prio"].AsInt64(); got != int64(core.PriorityLive) {
		t.Errorf("usenet.prio = %d, want %d", got, core.PriorityLive)
	}
	if got := attrs["usenet.decoded_bytes"].AsInt64(); got != int64(len("telemetry-body")) {
		t.Errorf("usenet.decoded_bytes = %d, want %d", got, len("telemetry-body"))
	}
	for _, kv := range s.Attributes() {
		if strings.Contains(string(kv.Key), "message") || strings.Contains(kv.Value.String(), msgID) {
			t.Fatalf("span carries the message id in %s=%s", kv.Key, kv.Value.String())
		}
	}
}

func TestTelemetryBodySpanOffRecordsNothing(t *testing.T) {
	sr := installSpanRecorder(t)
	restore := telemetry.SetEnabledForTest(false)
	t.Cleanup(restore)

	srv := nntptest.Start(t, nntptest.Options{})
	const msgID = "telemetry-off-1@example"
	if _, err := srv.AddYenc(msgID, []byte("off-body"), yenc.EncodeOptions{Name: "o.bin"}); err != nil {
		t.Fatalf("AddYenc: %v", err)
	}
	f := New([]config.UsenetProvider{srv.Provider("off-provider", 2)}, Options{
		MinIdle: -1, KeepAlive: -1,
	})
	defer f.Close()

	if _, err := f.Body(context.Background(), msgID, nil, core.PriorityLive); err != nil {
		t.Fatalf("Body: %v", err)
	}
	if n := len(bodySpansNamed(sr)); n != 0 {
		t.Fatalf("telemetry off recorded %d usenet.body spans", n)
	}
}
