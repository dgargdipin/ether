package telemetry

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"go.opentelemetry.io/otel"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// useRecorder installs a tracer provider that records ended spans, and
// restores the previous global provider when the test ends.
func useRecorder(t *testing.T) *tracetest.SpanRecorder {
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

func TestInitDisabledIsNoop(t *testing.T) {
	shutdown, err := Init(context.Background(), nil, "test", Settings{})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if Enabled() {
		t.Fatal("Enabled after Init with telemetry off")
	}
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
}

func TestInitBadSamplerArgErrors(t *testing.T) {
	t.Setenv(envSamplerArg, "not-a-number")
	if _, err := Init(context.Background(), nil, "test", Settings{Enabled: true}); err == nil {
		t.Fatal("Init with a bad OTEL_TRACES_SAMPLER_ARG returned no error")
	}
	if Enabled() {
		t.Fatal("Enabled after a failed Init")
	}
}

func TestInitEnabledUsesConfiguredEndpointUntilShutdown(t *testing.T) {
	clearOTLPEnv(t)
	t.Setenv(envSamplerArg, "")
	prevTP, prevMP := otel.GetTracerProvider(), otel.GetMeterProvider()
	t.Cleanup(func() {
		otel.SetTracerProvider(prevTP)
		otel.SetMeterProvider(prevMP)
	})
	got := make(chan string, 4)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got <- r.URL.Path
	}))
	defer srv.Close()
	shutdown, err := Init(context.Background(), nil, "test", Settings{Enabled: true, Endpoint: srv.URL + "/"})
	if err != nil {
		t.Fatalf("Init: %v", err)
	}
	if !Enabled() {
		t.Fatal("Enabled() = false after Init with telemetry on")
	}
	_, span := Start(context.Background(), Interactive, "configured")
	span.End()
	if err := shutdown(context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if Enabled() {
		t.Fatal("Enabled() = true after shutdown")
	}
	paths := map[string]bool{}
	for len(got) > 0 {
		paths[<-got] = true
	}
	if !paths[tracesPath] {
		t.Fatalf("no trace export to the configured endpoint; saw %v", paths)
	}
}

func TestSamplerRatio(t *testing.T) {
	cases := []struct {
		arg     string
		want    float64
		wantErr bool
	}{
		{arg: "", want: 1.0},
		{arg: " 0.25 ", want: 0.25},
		{arg: "0", want: 0},
		{arg: "x", wantErr: true},
	}
	for _, c := range cases {
		got, err := samplerRatio(c.arg)
		if (err != nil) != c.wantErr {
			t.Fatalf("samplerRatio(%q) err = %v, want error %v", c.arg, err, c.wantErr)
		}
		if err == nil && got != c.want {
			t.Fatalf("samplerRatio(%q) = %v, want %v", c.arg, got, c.want)
		}
	}
}

func TestBulkNotRecording(t *testing.T) {
	sr := useRecorder(t)
	ctx, span := Start(context.Background(), Bulk, "hot")
	if span.IsRecording() {
		t.Fatal("Bulk span is recording")
	}
	if ctx != context.Background() {
		t.Fatal("Bulk changed the context")
	}
	span.End()
	if n := len(sr.Ended()); n != 0 {
		t.Fatalf("Bulk recorded %d spans", n)
	}
}

func TestInteractiveChild(t *testing.T) {
	sr := useRecorder(t)
	ctx, parent := Start(context.Background(), Interactive, "request")
	_, child := Start(ctx, Interactive, "step")
	child.End()
	parent.End()

	ended := sr.Ended()
	if len(ended) != 2 {
		t.Fatalf("recorded %d spans, want 2", len(ended))
	}
	c := ended[0]
	p := parent.SpanContext()
	if c.Parent().SpanID() != p.SpanID() || c.SpanContext().TraceID() != p.TraceID() {
		t.Fatalf("interactive child is not under the parent: parent=%s child parent=%s",
			p.SpanID(), c.Parent().SpanID())
	}
}

func TestBackgroundNewRootWithLink(t *testing.T) {
	sr := useRecorder(t)
	ctx, parent := Start(context.Background(), Interactive, "request")
	_, bg := Start(ctx, Background, "sync")
	bg.End()
	parent.End()

	var got sdktrace.ReadOnlySpan
	for _, s := range sr.Ended() {
		if s.Name() == "sync" {
			got = s
		}
	}
	if got == nil {
		t.Fatal("background span not recorded")
	}
	if got.Parent().IsValid() {
		t.Fatalf("background span has parent %s, want a new root", got.Parent().SpanID())
	}
	links := got.Links()
	if len(links) != 1 || links[0].SpanContext.SpanID() != parent.SpanContext().SpanID() {
		t.Fatalf("background span links = %v, want one link to the parent", links)
	}
}

func TestWrapHandlerAddsIDs(t *testing.T) {
	useRecorder(t)
	var buf bytes.Buffer
	log := slog.New(WrapHandler(slog.NewJSONHandler(&buf, nil)))

	ctx, span := Start(context.Background(), Interactive, "work")
	log.InfoContext(ctx, "inside")
	span.End()
	log.InfoContext(context.Background(), "outside")

	lines := bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n"))
	if len(lines) != 2 {
		t.Fatalf("got %d log lines, want 2", len(lines))
	}
	var inside, outside map[string]any
	if err := json.Unmarshal(lines[0], &inside); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(lines[1], &outside); err != nil {
		t.Fatal(err)
	}
	sc := span.SpanContext()
	if inside["trace_id"] != sc.TraceID().String() || inside["span_id"] != sc.SpanID().String() {
		t.Fatalf("record under span has ids %v/%v, want %s/%s",
			inside["trace_id"], inside["span_id"], sc.TraceID(), sc.SpanID())
	}
	if _, ok := outside["trace_id"]; ok {
		t.Fatal("record without a span got a trace_id")
	}
}

func TestSpanExporterPostsProtobuf(t *testing.T) {
	sr := useRecorder(t)
	_, span := Start(context.Background(), Interactive, "exported")
	span.End()

	var gotPath, gotType string
	var gotSpans []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotType = r.URL.Path, r.Header.Get("Content-Type")
		body, _ := io.ReadAll(r.Body)
		for len(body) > 0 {
			num, typ, n := protowire.ConsumeTag(body)
			if n < 0 || num != 1 || typ != protowire.BytesType {
				t.Errorf("unexpected field %d type %d", num, typ)
				break
			}
			body = body[n:]
			raw, m := protowire.ConsumeBytes(body)
			body = body[m:]
			var rs tracepb.ResourceSpans
			if err := proto.Unmarshal(raw, &rs); err != nil {
				t.Errorf("unmarshal ResourceSpans: %v", err)
				continue
			}
			for _, ss := range rs.ScopeSpans {
				for _, sp := range ss.Spans {
					gotSpans = append(gotSpans, sp.Name)
				}
			}
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_HEADERS", "")
	t.Setenv("OTEL_EXPORTER_OTLP_TRACES_HEADERS", "")
	exp := newSpanExporter("")
	if err := exp.ExportSpans(context.Background(), sr.Ended()); err != nil {
		t.Fatalf("ExportSpans: %v", err)
	}
	if gotPath != "/v1/traces" || gotType != "application/x-protobuf" {
		t.Fatalf("request %s %q, want /v1/traces application/x-protobuf", gotPath, gotType)
	}
	if len(gotSpans) != 1 || gotSpans[0] != "exported" {
		t.Fatalf("server received spans %v, want [exported]", gotSpans)
	}
}
