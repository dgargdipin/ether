package debrid

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/core"
)

type mediaRangeTraffic struct {
	requests, delivered, discarded atomic.Int64
}

type mediaRequestLogger struct {
	next http.RoundTripper
	e    *Engine
}

func (t mediaRequestLogger) RoundTrip(req *http.Request) (*http.Response, error) {
	t.e.noteMediaRequest(req)
	return t.next.RoundTrip(req)
}

func (e *Engine) noteMediaRequest(req *http.Request) {
	ctx := req.Context()
	mode, _ := ctx.Value(fetchModeKey{}).(fetchMode)
	e.rangeTraffic[mode].requests.Add(1)
	if !e.log.Enabled(ctx, slog.LevelDebug) {
		return
	}
	start, end, _ := strings.Cut(strings.TrimPrefix(req.Header.Get("Range"), "bytes="), "-")
	first, errFirst := strconv.ParseInt(start, 10, 64)
	last, errLast := strconv.ParseInt(end, 10, 64)
	var size int64
	if errFirst == nil && errLast == nil && last >= first {
		size = last - first + 1
	}
	e.log.DebugContext(ctx, "debrid media request", "mode", mode.String(), "host", req.URL.Hostname(),
		"origin", core.SourceReadOrigin(ctx).Component, "requestedBytes", size)
}

func (e *Engine) logRangeTraffic(ctx context.Context, mode fetchMode) {
	if !e.log.Enabled(ctx, slog.LevelDebug) {
		return
	}
	t := &e.rangeTraffic[mode]
	requests, delivered := t.requests.Load(), t.delivered.Load()
	var perGiB float64
	if delivered > 0 {
		perGiB = float64(requests) * (1 << 30) / float64(delivered)
	}
	e.log.DebugContext(ctx, "debrid range traffic", "mode", mode.String(), "requests", requests,
		"publishedBytes", delivered, "requestsPerGiB", perGiB, "discardedBytes", t.discarded.Load())
}

func (e *Engine) discardRange(ctx context.Context, n int64) {
	mode, _ := ctx.Value(fetchModeKey{}).(fetchMode)
	e.rangeTraffic[mode].discarded.Add(n)
}

func (e *Engine) drainRange(ctx context.Context, resp *http.Response) {
	n, _ := io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	e.discardRange(ctx, n)
	resp.Body.Close()
}
