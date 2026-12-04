package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"
	"runtime"
	"runtime/pprof"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5/middleware"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/diagnostics"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

// PerfTraceEnv names a file that receives one JSON line per HTTP request
// (surface, path, status, duration and its database work). cmd/etherperf
// sets it; production leaves it unset.
const PerfTraceEnv = "ETHER_PERF_TRACE"

// ETHER_PERF_PHASES adds request phases to slow-request logs. Trace files
// include phases automatically. Route-only mode is for live trace captures.
const perfPhasesEnv = "ETHER_PERF_PHASES"
const perfRouteOnlyEnv = "ETHER_PERF_TRACE_ROUTE_ONLY"

// PerfAllocEnv enables process-wide allocation sampling for tagged traces.
// ReadMemStats stops the runtime briefly, so ordinary traces and the scale
// gate leave it off; etherperf enables it for its isolated measurements.
const PerfAllocEnv = "ETHER_PERF_ALLOC"

// PerfTraceDepthEnv sets how many callers each traced statement's site
// records (default 1).
const PerfTraceDepthEnv = "ETHER_PERF_TRACE_DEPTH"

// PerfTagHeader is copied into the trace record of the request carrying it.
const PerfTagHeader = "X-Ether-Perf-Tag"

// Request budgets. A request over either database bound, or a non-streaming
// request over the wall-clock bound, is logged with its most expensive
// statements so a hot path that has started to scale with the library is
// visible in the owner's logs, not only on a device that hangs.
const (
	perfSlowRequest   = 2 * time.Second
	perfSlowDBTime    = 500 * time.Millisecond
	perfChattyQueries = 300
	perfWarnInterval  = time.Minute
	// requestProviderWait is the most one request waits on TMDB in all.
	requestProviderWait = 1500 * time.Millisecond
)

// perfObserver gives every request a store.QueryStats.
type perfObserver struct {
	log *slog.Logger

	mu        sync.Mutex
	lastWarn  map[string]time.Time
	trace     *os.File
	encoder   *json.Encoder
	alloc     bool
	phases    bool
	routeOnly bool
	// settleTrace is set only by the performance gate, under mu. A blocking
	// hydration can retain request statistics after its handler stops waiting.
	// Settle that work before freezing a tagged trace; production leaves nil.
	settleTrace func(context.Context)
	// asyncTrace is gate-only: settlement must not hold the HTTP response.
	asyncTrace bool
	pending    sync.WaitGroup
}

func newPerfObserver(log *slog.Logger) *perfObserver {
	p := &perfObserver{log: log, lastWarn: make(map[string]time.Time), alloc: os.Getenv(PerfAllocEnv) == "1",
		phases: os.Getenv(perfPhasesEnv) == "1", routeOnly: os.Getenv(perfRouteOnlyEnv) == "1"}
	if path := strings.TrimSpace(os.Getenv(PerfTraceEnv)); path != "" {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			log.Warn("performance trace unavailable", "err", err)
		} else {
			p.trace, p.encoder = f, json.NewEncoder(f)
			store.CaptureCallSites(true)
			if depth, err := strconv.Atoi(os.Getenv(PerfTraceDepthEnv)); err == nil {
				store.SetCallSiteDepth(depth)
			}
		}
	}
	return p
}

func (p *perfObserver) waitTraces() { p.pending.Wait() }

func (p *perfObserver) close() {
	p.waitTraces()
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.trace != nil {
		_ = p.trace.Close()
		p.trace, p.encoder = nil, nil
	}
}

// PerfTraceRecord is one line of the ETHER_PERF_TRACE file.
type PerfTraceRecord struct {
	// Tag echoes the X-Ether-Perf-Tag request header, so the harness can
	// join a trace line to the step that sent it.
	Work       string                    `json:"work,omitempty"`
	ParentTag  string                    `json:"parentTag,omitempty"`
	MaxRows    int64                     `json:"maxRows,omitempty"`
	Tag        string                    `json:"tag,omitempty"`
	Surface    string                    `json:"surface"`
	Method     string                    `json:"method"`
	Path       string                    `json:"path"`
	Status     int                       `json:"status"`
	Bytes      int                       `json:"bytes"`
	Start      time.Time                 `json:"start"`
	Duration   time.Duration             `json:"duration"`
	FirstBody  time.Duration             `json:"firstBody,omitempty"`
	RequestID  uint64                    `json:"requestId,omitempty"`
	Phases     map[string]core.WaitPhase `json:"phases,omitempty"`
	Queries    int64                     `json:"queries"`
	Writes     int64                     `json:"writes"`
	Rows       int64                     `json:"rows"`
	DBTime     time.Duration             `json:"dbTime"`
	LockWait   time.Duration             `json:"lockWait"`
	AllocBytes uint64                    `json:"allocBytes,omitempty"`
	Allocs     uint64                    `json:"allocs,omitempty"`
	Statements []store.StatementStat     `json:"statements,omitempty"`
}

// perfTestRequest, set only by the performance gate's own test, runs inside
// a measured request before its handler (to prove the gate catches work a
// path should not do).
var perfTestRequest func(context.Context, *http.Request)

type perfRequestTag struct{}

type firstBodyWrite struct {
	start   time.Time
	elapsed time.Duration
}

func (f *firstBodyWrite) Write(p []byte) (int, error) {
	if f.elapsed == 0 && len(p) > 0 {
		f.elapsed = time.Since(f.start)
	}
	return len(p), nil
}

// wrap measures next as surface. Without a trace file the response writer
// is passed through untouched.
func (p *perfObserver) wrap(surface string, next http.Handler) http.Handler {
	if p == nil || next == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx, stats := store.WithQueryStats(r.Context())
		if tag := r.Header.Get(PerfTagHeader); tag != "" {
			ctx = context.WithValue(ctx, perfRequestTag{}, tag)
		}
		ctx = catalog.WithReadWaitBudget(ctx, requestProviderWait)
		if perfTestRequest != nil {
			perfTestRequest(ctx, r)
		}
		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			ctx = reqmemo.With(ctx)
		}
		start := time.Now()
		var recorder middleware.WrapResponseWriter
		var profile *core.WaitProfile
		firstBody := firstBodyWrite{start: start}
		p.mu.Lock()
		tracing := p.encoder != nil
		settleTrace := p.settleTrace
		asyncTrace := p.asyncTrace
		p.mu.Unlock()
		if tracing {
			recorder = middleware.NewWrapResponseWriter(w, r.ProtoMajor)
			recorder.Tee(&firstBody)
			w = recorder
		}
		if tracing || p.phases {
			ctx, profile = core.WithWaitProfile(ctx)
		}
		var before runtime.MemStats
		if tracing && p.alloc && r.Header.Get(PerfTagHeader) != "" {
			runtime.ReadMemStats(&before)
		}
		deferred := tracing && settleTrace != nil && asyncTrace && r.Header.Get(PerfTagHeader) != ""
		transferred := false
		if deferred {
			// Register before the handler can flush a complete response. The
			// next sequential request may start before ServeHTTP returns.
			p.pending.Add(1)
			defer func() {
				if !transferred {
					p.pending.Done()
				}
			}()
		}
		if profile != nil {
			route := routeShape(logredact.String(r.URL.Path))
			pprof.Do(ctx, pprof.Labels("surface", surface, "route", route), func(ctx context.Context) {
				next.ServeHTTP(w, r.WithContext(ctx))
			})
		} else {
			next.ServeHTTP(w, r.WithContext(ctx))
		}
		elapsed := time.Since(start)
		contentType := w.Header().Get("Content-Type")
		finish := func() {
			if tracing && settleTrace != nil && r.Header.Get(PerfTagHeader) != "" {
				settleTrace(context.WithoutCancel(ctx))
			}
			if tracing {
				var after runtime.MemStats
				if p.alloc && r.Header.Get(PerfTagHeader) != "" {
					runtime.ReadMemStats(&after)
				}
				status := recorder.Status()
				if status == 0 {
					// net/http sends 200 when a handler returns without writing a
					// body or an explicit status, including header-only responses.
					status = http.StatusOK
				}
				tag, path := r.Header.Get(PerfTagHeader), r.URL.Path
				statements := stats.Statements()
				if p.routeOnly {
					tag, path = "", routeShape(logredact.String(path))
					statements = nil
				}
				p.writeTrace(PerfTraceRecord{
					Tag: tag, Surface: surface, Method: r.Method, Path: path, Status: status, Bytes: recorder.BytesWritten(),
					FirstBody: firstBody.elapsed, RequestID: profile.ID, Phases: profile.Snapshot(),
					Start: start, Duration: elapsed, Queries: stats.Queries(), Writes: stats.Writes(), Rows: stats.Rows(), MaxRows: stats.MaxRows(), DBTime: stats.DBTime(), LockWait: stats.LockWait(),
					Statements: statements,
					AllocBytes: after.TotalAlloc - before.TotalAlloc, Allocs: after.Mallocs - before.Mallocs,
				})
			}
			p.budget(surface, r, contentType, elapsed, stats, profile)
		}
		if deferred {
			// The sequential gate joins this trace before
			// its next request and before closing the App. Retain every query,
			// but let net/http finish the response at the handler boundary.
			transferred = true
			go func() { defer p.pending.Done(); finish() }()
		} else {
			finish()
		}
	})
}

func (p *perfObserver) observeLineupBuild(ctx context.Context, build func(context.Context) error) error {
	if p == nil {
		return build(ctx)
	}
	p.mu.Lock()
	tracing := p.encoder != nil
	p.mu.Unlock()
	if !tracing {
		return build(ctx)
	}
	parent, _ := ctx.Value(perfRequestTag{}).(string)
	ctx, stats := store.WithQueryStats(ctx)
	start := time.Now()
	err := build(ctx)
	status := http.StatusOK
	if err != nil {
		status = http.StatusServiceUnavailable
	}
	statements := stats.Statements()
	if p.routeOnly {
		parent, statements = "", nil
	}
	p.writeTrace(PerfTraceRecord{
		Work: "background build", ParentTag: parent, Surface: "xtream", Method: http.MethodGet, Path: "/xtream/get.php",
		Status: status, Start: start, Duration: time.Since(start), Queries: stats.Queries(), Rows: stats.Rows(),
		Writes: stats.Writes(), MaxRows: stats.MaxRows(), DBTime: stats.DBTime(), Statements: statements,
	})
	return err
}

func (p *perfObserver) writeTrace(rec PerfTraceRecord) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.encoder != nil {
		_ = p.encoder.Encode(rec)
	}
}

// budget logs a request over budget, at most once a minute per route shape.
func (p *perfObserver) budget(surface string, r *http.Request, contentType string, elapsed time.Duration, stats *store.QueryStats, profile *core.WaitProfile) {
	slowDB := stats.DBTime() > perfSlowDBTime || stats.Queries() > perfChattyQueries
	slowWall := elapsed > perfSlowRequest && !streamingResponse(contentType, r)
	if !slowDB && !slowWall {
		return
	}
	shape := surface + " " + r.Method + " " + routeShape(r.URL.Path)
	now := time.Now()
	p.mu.Lock()
	if last, ok := p.lastWarn[shape]; ok && now.Sub(last) < perfWarnInterval {
		p.mu.Unlock()
		return
	}
	if len(p.lastWarn) > 1024 {
		clear(p.lastWarn)
	}
	p.lastWarn[shape] = now
	p.mu.Unlock()
	attrs := []any{"surface", surface, "method", r.Method, "route", routeShape(r.URL.Path), "duration", elapsed.Round(time.Millisecond),
		"queries", stats.Queries(), "writes", stats.Writes(), "rows", stats.Rows(), "db_time", stats.DBTime().Round(time.Millisecond), "lock_wait", stats.LockWait().Round(time.Millisecond)}
	if profile != nil {
		attrs = append(attrs, "request_id", profile.ID, "phases", profile.Snapshot())
	}
	if q := diagnostics.SafeQuery(r.URL.Query()); q != "" {
		attrs = append(attrs, "query", q)
	}
	for i, st := range stats.Statements() {
		if i == 3 {
			break
		}
		attrs = append(attrs, "top"+string(rune('1'+i)), summarizeStatement(st))
	}
	p.log.Warn("request over performance budget", attrs...)
}

// streamingResponse reports media, event and socket responses whose
// duration is the client's viewing time, not server work.
func streamingResponse(contentType string, r *http.Request) bool {
	if strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return true
	}
	ct := strings.ToLower(contentType)
	for _, prefix := range []string{"video/", "audio/", "image/", "text/event-stream", "text/x-ssa", "application/octet-stream", "application/vnd.apple.mpegurl", "application/x-mpegurl", "application/dash+xml"} {
		if strings.HasPrefix(ct, prefix) {
			return true
		}
	}
	// Live soft-subtitle streams (/subtitles/:/transcode/universal/start and
	// /video/:/transcode/universal/subtitles) may stream SRT/VTT incrementally
	// for the viewer's playback duration.
	if (strings.HasPrefix(ct, "application/x-subrip") || strings.HasPrefix(ct, "text/vtt")) &&
		(r.URL.Path == "/subtitles/:/transcode/universal/start" || r.URL.Path == "/video/:/transcode/universal/subtitles") {
		return true
	}
	return false
}

// routeShape replaces identifiers and opaque tokens in a path with
// placeholders, so a log line never carries a credential and repeated
// requests for different items share one shape.
func routeShape(path string) string {
	parts := strings.Split(path, "/")
	for i, part := range parts {
		if part == "" {
			continue
		}
		if opaqueSegment(part) {
			parts[i] = ":id"
		}
	}
	return strings.Join(parts, "/")
}

func opaqueSegment(s string) bool {
	digits, letters := 0, 0
	for _, c := range s {
		switch {
		case c >= '0' && c <= '9':
			digits++
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z':
			letters++
		}
	}
	if digits > 0 && letters == 0 {
		return true
	}
	return len(s) >= 16 && digits > 0
}

func summarizeStatement(st store.StatementStat) string {
	sql := strings.Join(strings.Fields(st.SQL), " ")
	if len(sql) > 160 {
		sql = sql[:160] + "…"
	}
	return sql + " ×" + strconv.FormatInt(st.Count, 10) + " rows=" + strconv.FormatInt(st.Rows, 10) + " " + st.Time.Round(time.Millisecond).String()
}
