package usenet

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/telemetry"
	"github.com/braedonsaunders/ether/internal/yenc"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// bodyWire partitions the socket reads between successive BODY replies. A
// buffered read can contain bytes for a later reply; those bytes belong to the
// attempt that performed the read. Every socket byte is counted at most once.
type bodyWire struct {
	conn *Conn
	mark int64
}

func newBodyWire(c *Conn) bodyWire {
	return bodyWire{conn: c, mark: c.wireBytes()}
}

func (w *bodyWire) take() int64 {
	now := w.conn.wireBytes()
	n := now - w.mark
	w.mark = now
	return n
}

// bodySpan describes one physical attempt. A caller waiting on a shared
// result has its own wait span and does not own any socket reads.
type bodySpan struct {
	span     trace.Span
	provider string
	prio     core.Priority
	start    time.Time
}

func startBodyTrace(ctx context.Context, prio core.Priority, name, provider string) (context.Context, trace.Span) {
	class := telemetry.Interactive
	if prio == core.PriorityPrefetch || core.IsBackgroundCheck(ctx) {
		class = telemetry.Background
	}
	return telemetry.Start(ctx, class, name,
		attribute.String("usenet.provider", provider),
		attribute.Int("usenet.prio", int(prio)),
	)
}

func beginBodySpan(ctx context.Context, p *pool, prio core.Priority, hedged bool) *bodySpan {
	if !telemetry.Enabled() {
		return nil
	}
	provider := telemetryProvider(p)
	_, span := startBodyTrace(ctx, prio, "usenet.body", provider)
	span.SetAttributes(attribute.Bool("usenet.hedged", hedged))
	return &bodySpan{span: span, provider: provider, prio: prio, start: time.Now()}
}

func bodyTraceOutcome(ctx context.Context, err error) string {
	switch {
	case errors.Is(err, context.Canceled) && errors.Is(context.Cause(ctx), errBodyRaceSettled):
		return "canceled-by-hedge"
	case errors.Is(err, context.Canceled) && errors.Is(context.Cause(ctx), core.ErrArticleSuperseded):
		return "superseded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return bodyOutcome(err)
	}
}

func finishBodyTrace(span trace.Span, outcome string) {
	span.SetAttributes(attribute.String("usenet.outcome", outcome))
	switch outcome {
	case "ok", "canceled", "canceled-by-hedge", "superseded":
	default:
		span.SetStatus(codes.Error, outcome)
	}
	span.End()
}

// end settles the measured portion of the attempt, including partial reads.
// The returned delta can also be used as input to a separate budget charge.
func (b *bodySpan) end(ctx context.Context, w *bodyWire, part *yenc.Part, poolWait time.Duration, err error) int64 {
	var wire int64
	if w != nil {
		wire = w.take()
	}
	if b == nil {
		return wire
	}
	outcome := bodyTraceOutcome(ctx, err)
	decoded := 0
	if part != nil {
		decoded = len(part.Data)
	}
	b.span.SetAttributes(
		attribute.Int64("usenet.wire_bytes", wire),
		attribute.Int("usenet.decoded_bytes", decoded),
		attribute.Int64("usenet.pool_wait_ms", poolWait.Milliseconds()),
	)
	ins := bodyInstruments()
	attrs := metric.WithAttributes(attribute.String("provider", b.provider), attribute.Int("prio", int(b.prio)))
	ins.duration.Record(ctx, time.Since(b.start).Seconds(), metric.WithAttributes(
		attribute.String("provider", b.provider),
		attribute.Int("prio", int(b.prio)),
		attribute.String("outcome", outcome),
	))
	ins.poolWait.Record(ctx, poolWait.Seconds(), attrs)
	ins.bytes.Add(ctx, wire, attrs)
	finishBodyTrace(b.span, outcome)
	return wire
}

func bodyFlightTraceContext(base, caller context.Context) context.Context {
	if telemetry.Enabled() {
		return trace.ContextWithSpanContext(base, trace.SpanContextFromContext(caller))
	}
	return base
}

func noteJoinedBody(ctx context.Context) {
	if telemetry.Enabled() {
		trace.SpanFromContext(ctx).SetAttributes(attribute.Bool("usenet.shared_result", true))
	}
}

// latencyBuckets are the explicit bounds, in seconds, for the body latency
// and pool wait histograms.
var latencyBuckets = []float64{0.05, 0.1, 0.25, 0.5, 1, 2, 4, 8, 16}

type usenetInstruments struct {
	duration    metric.Float64Histogram
	poolWait    metric.Float64Histogram
	bytes       metric.Int64Counter
	transitions metric.Int64Counter
}

var (
	instrOnce sync.Once
	instr     usenetInstruments
)

// bodyInstruments creates the usenet instruments once, on first use. The
// create calls ignore their errors: OpenTelemetry hands back a no-op
// instrument when creation fails, so the fetch path never has to check.
func bodyInstruments() *usenetInstruments {
	instrOnce.Do(func() {
		m := telemetry.Meter("ether")
		instr.duration, _ = m.Float64Histogram("ether.usenet.body.duration",
			metric.WithUnit("s"),
			metric.WithDescription("Duration of one provider attempt at a body fetch."),
			metric.WithExplicitBucketBoundaries(latencyBuckets...),
		)
		instr.poolWait, _ = m.Float64Histogram("ether.usenet.pool.wait",
			metric.WithUnit("s"),
			metric.WithDescription("Time a body fetch waited for a pool connection."),
			metric.WithExplicitBucketBoundaries(latencyBuckets...),
		)
		instr.bytes, _ = m.Int64Counter("ether.usenet.bytes",
			metric.WithUnit("By"),
			metric.WithDescription("Wire bytes read for body fetches."),
		)
		instr.transitions, _ = m.Int64Counter("ether.usenet.breaker.transitions",
			metric.WithDescription("Provider breaker state transitions."),
		)
	})
	return &instr
}

// recordBreakerTransition counts one provider breaker state change. Callers
// check telemetry.Enabled first.
func recordBreakerTransition(provider, state string) {
	bodyInstruments().transitions.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("provider", provider),
		attribute.String("state", state),
	))
}

// noteHedgeStarted adds a hedge.started event, naming the hedge's target
// provider, to the span carried by ctx. Callers check telemetry.Enabled first.
func noteHedgeStarted(ctx context.Context, race *hedgeRace) {
	race.mu.Lock()
	target := race.target
	race.mu.Unlock()
	if target == nil {
		return
	}
	trace.SpanFromContext(ctx).AddEvent("hedge.started", trace.WithAttributes(
		attribute.String("usenet.provider", telemetryProvider(target)),
	))
}

// Derive a stable label without exporting operator-provided names or hosts.
func telemetryProvider(p *pool) string {
	sum := sha256.Sum256([]byte(cmp.Or(p.cfg.ID, p.cfg.Host)))
	return hex.EncodeToString(sum[:8])
}
