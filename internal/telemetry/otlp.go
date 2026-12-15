package telemetry

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/instrumentation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// This file holds a small OTLP/HTTP trace exporter and the POST code the
// metric exporter (otlp_metrics.go) shares. The official otlptracehttp and
// otlpmetrichttp exporters link google.golang.org/grpc into the binary (their
// shared option struct imports it, and so does the proto collector package),
// which adds several megabytes for a transport Ether never uses. Here the
// telemetry is converted with the OTLP proto types and POSTed as
// application/x-protobuf. The collector request messages are a repeated
// message at field 1, so they are written by hand with protowire to keep
// the grpc-bearing collector package out of the build.

const (
	defaultOTLPEndpoint = "http://localhost:4318"
	defaultOTLPTimeout  = 10 * time.Second
	tracesPath          = "/v1/traces"
	maxOTLPResponseSize = 64 << 10
	// Field 1 of ExportTraceServiceRequest is `repeated ResourceSpans resource_spans`.
	exportRequestResourceSpansField = protowire.Number(1)
)

// otlpClient POSTs protobuf export requests to one OTLP/HTTP signal endpoint.
// Traces and metrics share it; only the endpoint, headers and error label differ.
type otlpClient struct {
	signal   string
	endpoint string
	headers  map[string]string
	timeout  time.Duration
	client   *http.Client
	lifetime context.Context
	closed   atomic.Bool
}

// newOTLPClient reads one signal's settings. The signal-specific endpointVar
// and headersVar win over the shared base (the configured endpoint, else
// OTEL_EXPORTER_OTLP_ENDPOINT) and OTEL_EXPORTER_OTLP_HEADERS; a shared base
// gets path appended. TIMEOUT is shared and in milliseconds.
func newOTLPClient(signal, base, endpointVar, headersVar, path string) *otlpClient {
	endpoint := strings.TrimSpace(os.Getenv(endpointVar))
	if endpoint == "" {
		if base == "" {
			base = strings.TrimSpace(os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
		}
		if base == "" {
			base = defaultOTLPEndpoint
		}
		endpoint = strings.TrimRight(strings.TrimSpace(base), "/") + path
	}
	headers := os.Getenv(headersVar)
	if headers == "" {
		headers = os.Getenv("OTEL_EXPORTER_OTLP_HEADERS")
	}
	timeout := envMilliseconds("OTEL_EXPORTER_OTLP_TIMEOUT", defaultOTLPTimeout)
	return &otlpClient{
		signal:   signal,
		endpoint: endpoint,
		headers:  parseHeaders(headers),
		timeout:  timeout,
		client: &http.Client{
			Timeout:       timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// envMilliseconds checks the range before multiplying into a time.Duration.
func envMilliseconds(name string, fallback time.Duration) time.Duration {
	ms, err := strconv.ParseInt(os.Getenv(name), 10, 64)
	if err != nil || ms <= 0 || ms > math.MaxInt64/int64(time.Millisecond) {
		return fallback
	}
	return time.Duration(ms) * time.Millisecond
}

// spanExporter implements sdktrace.SpanExporter over OTLP/HTTP protobuf.
type spanExporter struct {
	*otlpClient
}

// newSpanExporter reads OTEL_EXPORTER_OTLP_TRACES_ENDPOINT (plus /v1/traces
// when derived from the shared endpoint) and OTEL_EXPORTER_OTLP_TRACES_HEADERS.
func newSpanExporter(base string) *spanExporter {
	return &spanExporter{newOTLPClient("traces", base,
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", "OTEL_EXPORTER_OTLP_TRACES_HEADERS", tracesPath)}
}

// parseHeaders reads "k1=v1,k2=v2" with percent-encoded values, as the OTLP spec says.
func parseHeaders(s string) map[string]string {
	h := map[string]string{}
	for _, pair := range strings.Split(s, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(pair), "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" {
			continue
		}
		if dec, err := url.PathUnescape(strings.TrimSpace(v)); err == nil { // keeps a literal + (Base64)
			v = dec
		}
		h[k] = v
	}
	return h
}

// ExportSpans sends one batch of ended spans.
func (e *spanExporter) ExportSpans(ctx context.Context, spans []sdktrace.ReadOnlySpan) error {
	if e.closed.Load() {
		return sdkmetric.ErrExporterShutdown
	}
	if len(spans) == 0 {
		return nil
	}
	body, err := encodeRepeated(exportRequestResourceSpansField, buildResourceSpans(spans))
	if err != nil {
		return fmt.Errorf("otlp traces request could not be encoded: %w", err)
	}
	return e.post(ctx, body)
}

// Shutdown closes the exporter after its SDK reader or batcher has drained.
func (c *otlpClient) Shutdown(context.Context) error {
	c.closed.Store(true)
	c.client.CloseIdleConnections()
	return nil
}

// post sends one encoded export request and treats any non-2xx reply as an error.
func (c *otlpClient) post(ctx context.Context, body []byte) error {
	if c.closed.Load() {
		return sdkmetric.ErrExporterShutdown
	}
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	if c.lifetime != nil {
		if err := c.lifetime.Err(); err != nil {
			return err
		}
		defer context.AfterFunc(c.lifetime, cancel)()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("otlp %s request could not be created", c.signal)
	}
	req.Header.Set("Content-Type", "application/x-protobuf")
	for k, v := range c.headers {
		req.Header.Set(k, v)
	}
	resp, err := c.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// net/http wraps transport errors with the full request URL.
		return fmt.Errorf("otlp %s transport failed", c.signal)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxOTLPResponseSize))
		return fmt.Errorf("otlp %s export: HTTP %d", c.signal, resp.StatusCode)
	}
	reply, err := io.ReadAll(io.LimitReader(resp.Body, maxOTLPResponseSize+1))
	if err != nil {
		return fmt.Errorf("otlp %s export reply could not be read", c.signal)
	}
	if len(reply) > maxOTLPResponseSize {
		return fmt.Errorf("otlp %s export reply is too large", c.signal)
	}
	rejected, warning, ok := exportPartialSuccess(reply)
	if !ok {
		return fmt.Errorf("otlp %s export reply is invalid", c.signal)
	}
	// The SDK reports this error and does not retry the accepted records.
	if rejected > 0 {
		unit := "spans"
		if c.signal == "metrics" {
			unit = "data points"
		}
		return fmt.Errorf("otlp %s export: collector rejected %d %s", c.signal, rejected, unit)
	}
	if warning {
		return fmt.Errorf("otlp %s export: collector accepted the batch with a warning", c.signal)
	}
	return nil
}

// Both collector responses use field 1 for partial_success. Its fields are
// rejected item count (1) and error message (2). Read them without linking gRPC.
func exportPartialSuccess(reply []byte) (rejected int64, warning, ok bool) {
	for len(reply) != 0 {
		num, typ, n := protowire.ConsumeTag(reply)
		if n < 0 {
			return 0, false, false
		}
		reply = reply[n:]
		if num != 1 || typ != protowire.BytesType {
			n = protowire.ConsumeFieldValue(num, typ, reply)
			if n < 0 {
				return 0, false, false
			}
			reply = reply[n:]
			continue
		}
		var partial []byte
		partial, n = protowire.ConsumeBytes(reply)
		if n < 0 {
			return 0, false, false
		}
		reply = reply[n:]
		for len(partial) != 0 {
			num, typ, n = protowire.ConsumeTag(partial)
			if n < 0 {
				return 0, false, false
			}
			partial = partial[n:]
			switch {
			case num == 1 && typ == protowire.VarintType:
				var count uint64
				count, n = protowire.ConsumeVarint(partial)
				if count > math.MaxInt64 {
					return 0, false, false
				}
				rejected = int64(count)
			case num == 2 && typ == protowire.BytesType:
				var message []byte
				message, n = protowire.ConsumeBytes(partial)
				if !utf8.Valid(message) {
					return 0, false, false
				}
				warning = len(message) != 0
			default:
				n = protowire.ConsumeFieldValue(num, typ, partial)
			}
			if n < 0 {
				return 0, false, false
			}
			partial = partial[n:]
		}
	}
	return rejected, warning, true
}

// encodeRepeated writes a request message whose only content is a repeated
// message field num, such as ExportTraceServiceRequest{resource_spans} or
// ExportMetricsServiceRequest{resource_metrics}, by hand. Each element is
// marshaled on its own, so the grpc-bearing collector package is not needed.
func encodeRepeated[M proto.Message](num protowire.Number, msgs []M) ([]byte, error) {
	var b []byte
	for _, m := range msgs {
		raw, err := proto.Marshal(m)
		if err != nil {
			return nil, err
		}
		b = protowire.AppendTag(b, num, protowire.BytesType)
		b = protowire.AppendBytes(b, raw)
	}
	return b, nil
}

// scopeKey groups spans under one ResourceSpans by instrumentation scope.
type scopeKey struct {
	rs                    *tracepb.ResourceSpans
	name, version, schema string
	attributes            attribute.Distinct
}

// buildResourceSpans groups spans by resource and instrumentation scope.
func buildResourceSpans(spans []sdktrace.ReadOnlySpan) []*tracepb.ResourceSpans {
	var out []*tracepb.ResourceSpans
	byRes := map[*resource.Resource]*tracepb.ResourceSpans{}
	byScope := map[scopeKey]*tracepb.ScopeSpans{}
	for _, s := range spans {
		res := s.Resource()
		rs := byRes[res]
		if rs == nil {
			rs = &tracepb.ResourceSpans{
				Resource:  &resourcepb.Resource{Attributes: toKeyValues(res.Attributes())},
				SchemaUrl: otlpString(res.SchemaURL()),
			}
			byRes[res] = rs
			out = append(out, rs)
		}
		sc := s.InstrumentationScope()
		key := scopeKey{rs: rs, name: sc.Name, version: sc.Version, schema: sc.SchemaURL, attributes: sc.Attributes.Equivalent()}
		ss := byScope[key]
		if ss == nil {
			scope, schema := toScope(sc)
			ss = &tracepb.ScopeSpans{Scope: scope, SchemaUrl: schema}
			byScope[key] = ss
			rs.ScopeSpans = append(rs.ScopeSpans, ss)
		}
		ss.Spans = append(ss.Spans, toSpan(s))
	}
	return out
}

func toScope(sc instrumentation.Scope) (*commonpb.InstrumentationScope, string) {
	return &commonpb.InstrumentationScope{
		Name:       otlpString(sc.Name),
		Version:    otlpString(sc.Version),
		Attributes: toKeyValues(sc.Attributes.ToSlice()),
	}, otlpString(sc.SchemaURL)
}

func remoteContextFlags(remote bool) uint32 {
	flags := uint32(tracepb.SpanFlags_SPAN_FLAGS_CONTEXT_HAS_IS_REMOTE_MASK)
	if remote {
		flags |= uint32(tracepb.SpanFlags_SPAN_FLAGS_CONTEXT_IS_REMOTE_MASK)
	}
	return flags
}

func toSpan(s sdktrace.ReadOnlySpan) *tracepb.Span {
	sc := s.SpanContext()
	tid := sc.TraceID()
	sid := sc.SpanID()
	// The span's remoteness bits describe the parent context.
	flags := uint32(sc.TraceFlags()) | remoteContextFlags(s.Parent().IsRemote())
	sp := &tracepb.Span{
		TraceId:                tid[:],
		TraceState:             sc.TraceState().String(),
		SpanId:                 sid[:],
		Flags:                  flags,
		Name:                   otlpString(s.Name()),
		Kind:                   tracepb.Span_SpanKind(s.SpanKind()),
		StartTimeUnixNano:      uint64(s.StartTime().UnixNano()),
		EndTimeUnixNano:        uint64(s.EndTime().UnixNano()),
		Attributes:             toKeyValues(s.Attributes()),
		DroppedAttributesCount: uint32(s.DroppedAttributes()),
		DroppedEventsCount:     uint32(s.DroppedEvents()),
		DroppedLinksCount:      uint32(s.DroppedLinks()),
		Status:                 toStatus(s.Status().Code, s.Status().Description),
	}
	if parent := s.Parent(); parent.IsValid() {
		pid := parent.SpanID()
		sp.ParentSpanId = pid[:]
	}
	for _, ev := range s.Events() {
		sp.Events = append(sp.Events, &tracepb.Span_Event{
			TimeUnixNano:           uint64(ev.Time.UnixNano()),
			Name:                   otlpString(ev.Name),
			Attributes:             toKeyValues(ev.Attributes),
			DroppedAttributesCount: uint32(ev.DroppedAttributeCount),
		})
	}
	for _, l := range s.Links() {
		ltid := l.SpanContext.TraceID()
		lsid := l.SpanContext.SpanID()
		sp.Links = append(sp.Links, &tracepb.Span_Link{
			TraceId:                ltid[:],
			TraceState:             l.SpanContext.TraceState().String(),
			Flags:                  uint32(l.SpanContext.TraceFlags()) | remoteContextFlags(l.SpanContext.IsRemote()),
			SpanId:                 lsid[:],
			Attributes:             toKeyValues(l.Attributes),
			DroppedAttributesCount: uint32(l.DroppedAttributeCount),
		})
	}
	return sp
}

func toStatus(c codes.Code, desc string) *tracepb.Status {
	st := &tracepb.Status{Message: otlpString(desc)}
	switch c {
	case codes.Ok:
		st.Code = tracepb.Status_STATUS_CODE_OK
	case codes.Error:
		st.Code = tracepb.Status_STATUS_CODE_ERROR
	default:
		st.Code = tracepb.Status_STATUS_CODE_UNSET
	}
	return st
}

func toKeyValues(attrs []attribute.KeyValue) []*commonpb.KeyValue {
	if len(attrs) == 0 {
		return nil
	}
	out := make([]*commonpb.KeyValue, 0, len(attrs))
	for _, kv := range attrs {
		out = append(out, &commonpb.KeyValue{Key: otlpString(string(kv.Key)), Value: toAnyValue(kv.Value)})
	}
	return out
}

func toAnyValue(v attribute.Value) *commonpb.AnyValue {
	switch v.Type() {
	case attribute.BOOL:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: v.AsBool()}}
	case attribute.INT64:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: v.AsInt64()}}
	case attribute.FLOAT64:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: v.AsFloat64()}}
	case attribute.STRING:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: otlpString(v.AsString())}}
	case attribute.BYTESLICE:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_BytesValue{BytesValue: v.AsByteSlice()}}
	case attribute.SLICE:
		items := v.AsSlice()
		vals := make([]*commonpb.AnyValue, 0, len(items))
		for _, item := range items {
			vals = append(vals, toAnyValue(item))
		}
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: vals}}}
	case attribute.MAP:
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_KvlistValue{KvlistValue: &commonpb.KeyValueList{Values: toKeyValues(v.AsMap())}}}
	case attribute.BOOLSLICE:
		var vals []*commonpb.AnyValue
		for _, x := range v.AsBoolSlice() {
			vals = append(vals, &commonpb.AnyValue{Value: &commonpb.AnyValue_BoolValue{BoolValue: x}})
		}
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: vals}}}
	case attribute.INT64SLICE:
		var vals []*commonpb.AnyValue
		for _, x := range v.AsInt64Slice() {
			vals = append(vals, &commonpb.AnyValue{Value: &commonpb.AnyValue_IntValue{IntValue: x}})
		}
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: vals}}}
	case attribute.FLOAT64SLICE:
		var vals []*commonpb.AnyValue
		for _, x := range v.AsFloat64Slice() {
			vals = append(vals, &commonpb.AnyValue{Value: &commonpb.AnyValue_DoubleValue{DoubleValue: x}})
		}
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: vals}}}
	case attribute.STRINGSLICE:
		var vals []*commonpb.AnyValue
		for _, x := range v.AsStringSlice() {
			vals = append(vals, &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: otlpString(x)}})
		}
		return &commonpb.AnyValue{Value: &commonpb.AnyValue_ArrayValue{ArrayValue: &commonpb.ArrayValue{Values: vals}}}
	}
	return &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: otlpString(v.String())}}
}

// otlpString repairs malformed text at the protobuf boundary so one invalid
// field cannot prevent export of the other records in the batch.
func otlpString(s string) string {
	return strings.ToValidUTF8(s, "\uFFFD")
}
