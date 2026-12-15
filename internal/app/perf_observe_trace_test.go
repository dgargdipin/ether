package app

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/braedonsaunders/ether/internal/telemetry"
)

func TestPerfObserveTraceServerSpan(t *testing.T) {
	prev := otel.GetTracerProvider()
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	otel.SetTracerProvider(tp)
	defer telemetry.SetEnabledForTest(true)()
	t.Cleanup(func() {
		otel.SetTracerProvider(prev)
		_ = tp.Shutdown(context.Background())
	})

	p := newPerfObserver(slog.New(slog.NewTextHandler(io.Discard, nil)))
	var inner trace.SpanContext
	h := p.wrap("webdav", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner = trace.SpanContextFromContext(r.Context())
		if r.URL.Path == "/dav/fail/hunter2" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))

	const incomingTrace = "4bf92f3577b34da6a3ce929d0e0e4736"
	const incomingParent = "00f067aa0ba902b7"
	ok := httptest.NewRequest(http.MethodGet, "/dav/movies/alice", nil)
	ok.Header.Set("traceparent", "00-"+incomingTrace+"-"+incomingParent+"-01")
	h.ServeHTTP(httptest.NewRecorder(), ok)
	if !inner.IsValid() || inner.TraceID().String() != incomingTrace {
		t.Fatalf("handler context span = %v, want trace %s", inner, incomingTrace)
	}

	fail := httptest.NewRequest("PrivateToken", "/dav/fail/hunter2", nil)
	h.ServeHTTP(httptest.NewRecorder(), fail)

	ended := sr.Ended()
	if len(ended) != 2 {
		t.Fatalf("recorded %d spans, want 2", len(ended))
	}
	byStatus := map[int]int{}
	for i, s := range ended {
		if s.SpanKind() != trace.SpanKindServer {
			t.Errorf("span kind = %v, want server", s.SpanKind())
		}
		attrs := map[string]attribute.Value{}
		for _, kv := range s.Attributes() {
			attrs[string(kv.Key)] = kv.Value
		}
		route := attrs["http.route"].AsString()
		byStatus[int(attrs["http.response.status_code"].AsInt64())] = i
		if route != "/:path" {
			t.Errorf("http.route = %q carries the raw path", route)
		}
		if attrs["ether.surface"].AsString() != "webdav" {
			t.Errorf("ether.surface = %v, want webdav", attrs["ether.surface"])
		}
		wantMethod := "GET"
		if attrs["http.response.status_code"].AsInt64() == http.StatusServiceUnavailable {
			wantMethod = "_OTHER"
		}
		if want := "http " + wantMethod + " webdav"; s.Name() != want {
			t.Errorf("span name = %q, want %q", s.Name(), want)
		}
		if got := attrs["http.request.method"].AsString(); got != wantMethod {
			t.Errorf("method attribute = %q, want %q", got, wantMethod)
		}
	}

	i, ok2 := byStatus[http.StatusOK]
	if !ok2 {
		t.Fatalf("no span with status 200; statuses = %v", byStatus)
	}
	okSpan := ended[i]
	if got := okSpan.SpanContext().TraceID().String(); got != incomingTrace {
		t.Errorf("trace id = %s, want incoming %s", got, incomingTrace)
	}
	if got := okSpan.Parent().SpanID().String(); got != incomingParent {
		t.Errorf("parent span id = %s, want incoming %s", got, incomingParent)
	}
	if got := okSpan.Attributes(); attrInt(got, "http.response.status_code") != http.StatusOK {
		t.Errorf("status_code = %d, want 200", attrInt(got, "http.response.status_code"))
	}
	if okSpan.Status().Code == codes.Error {
		t.Errorf("200 response set Error status")
	}

	j, ok3 := byStatus[http.StatusServiceUnavailable]
	if !ok3 {
		t.Fatalf("no span with status 503; statuses = %v", byStatus)
	}
	failSpan := ended[j]
	if got := attrInt(failSpan.Attributes(), "http.response.status_code"); got != http.StatusServiceUnavailable {
		t.Errorf("503 span status_code = %d", got)
	}
	if failSpan.Status().Code != codes.Error {
		t.Errorf("503 response status code = %v, want Error", failSpan.Status().Code)
	}
	if failSpan.Parent().SpanID().IsValid() {
		t.Errorf("request without traceparent got parent %s", failSpan.Parent().SpanID())
	}
}

func attrInt(attrs []attribute.KeyValue, key string) int {
	for _, kv := range attrs {
		if string(kv.Key) == key {
			return int(kv.Value.AsInt64())
		}
	}
	return -1
}
