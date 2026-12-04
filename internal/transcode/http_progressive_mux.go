package transcode

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	progressiveReadSize   = 32 << 10
	progressiveProbeAhead = 64 << 10
)

// progressiveMux retains one copy mux's byte address space in a session-owned
// file. Its producer advances only when a reader needs more bytes. A probe or
// disconnected socket leaves the same mux available for a continuation.
type progressiveMux struct {
	file   *os.File
	etag   string
	ctx    context.Context
	cancel context.CancelFunc

	mu      sync.Mutex
	changed chan struct{}
	written int64
	want    int64
	readers int
	done    bool
	err     error
}

func (p *progressiveMux) notifyLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

type progressiveMuxWriter struct {
	*progressiveMux
	ctx context.Context
}

func (p progressiveMuxWriter) Write(b []byte) (int, error) {
	var written int
	for len(b) > 0 {
		p.mu.Lock()
		off, need, changed := p.written, p.want-p.written, p.changed
		p.mu.Unlock()
		if err := p.ctx.Err(); err != nil {
			return written, err
		}
		if need <= 0 {
			select {
			case <-p.ctx.Done():
				return written, p.ctx.Err()
			case <-changed:
			}
			continue
		}
		n, err := p.file.WriteAt(b[:min(int64(len(b)), need)], off)
		p.mu.Lock()
		p.written += int64(n)
		p.notifyLocked()
		p.mu.Unlock()
		written += n
		b = b[n:]
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

func (p *progressiveMux) wait(ctx context.Context, until, demand int64) (written int64, done bool, err error) {
	for {
		p.mu.Lock()
		written, done, err = p.written, p.done, p.err
		if written >= until || done {
			p.mu.Unlock()
			return
		}
		if demand > p.want {
			p.want = demand
			p.notifyLocked()
		}
		changed := p.changed
		p.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return 0, false, ctx.Err()
		case <-p.ctx.Done():
			return 0, false, p.ctx.Err()
		}
	}
}

func (p *progressiveMux) close() {
	if p == nil {
		return
	}
	p.cancel()
	_ = p.file.Close()
	_ = os.Remove(p.file.Name())
}

// progressiveRange uses an exclusive end. End zero denotes an unbounded read.
func progressiveRange(value string) (start, end int64, ok bool) {
	spec, ok := strings.CutPrefix(strings.TrimSpace(value), "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return 0, 0, false
	}
	a, b, ok := strings.Cut(spec, "-")
	if !ok || a == "" {
		return 0, 0, false
	}
	x, err := strconv.ParseUint(a, 10, 63)
	if err != nil || x >= math.MaxInt64-progressiveProbeAhead {
		return 0, 0, false
	}
	if b != "" {
		y, err := strconv.ParseUint(b, 10, 63)
		if err != nil || y < x || y >= math.MaxInt64 {
			return 0, 0, false
		}
		end = int64(y) + 1
	}
	return int64(x), end, true
}

func (s *httpSession) serveProgressiveMux(w http.ResponseWriter, r *http.Request) bool {
	if r.Method != http.MethodGet {
		return false
	}
	rangeHeader := r.Header.Get("Range")
	start, end, ranged := progressiveRange(rangeHeader)
	if !ranged && rangeStartsAfterZero(rangeHeader) {
		return false
	}

	s.mu.Lock()
	if s.closed || s.life.isSealed() || s.req.LiveInput || s.forceCPU || s.req.Info.Video() == nil ||
		!s.req.Decision.VideoCopy || s.req.Decision.Container != ContainerMatroska {
		s.mu.Unlock()
		return false
	}
	p := s.mux
	if p != nil && start == 0 && end == 0 {
		p.mu.Lock()
		failed := p.done && p.err != nil && p.readers == 0
		p.mu.Unlock()
		if failed {
			p.close()
			s.mux = nil
			p = nil
		}
	}
	if p == nil && (start > 0 || s.proc != nil || s.pipe != nil) {
		s.mu.Unlock()
		return false
	}
	work, err := s.life.reserve(1)
	if err != nil {
		s.mu.Unlock()
		http.Error(w, "transcode unavailable", http.StatusServiceUnavailable)
		return true
	}
	defer work[0].finish()
	if p == nil {
		p, err = s.startProgressiveMuxLocked()
		if err != nil {
			s.mu.Unlock()
			s.log.Warn("progressive range storage unavailable; using a single response")
			return false
		}
	}
	if ifRange := r.Header.Get("If-Range"); ranged && ifRange != "" && ifRange != p.etag {
		start, end, ranged = 0, 0, false
	}
	p.mu.Lock()
	written, done, muxErr := p.written, p.done, p.err
	p.readers++
	p.mu.Unlock()
	s.lastAccess = s.m.now()
	s.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.readers--
		p.mu.Unlock()
	}()

	// An active reader can resume at the write frontier. Outside the
	// startup probes, prevent a request from forcing a large forward seek.
	if start > written && (done || start >= progressiveProbeAhead) {
		s.rejectProgressiveRange(w, start, written, done)
		return true
	}
	if end > 0 {
		// A finite probe can ask for a little data beyond the frontier.
		// For a larger speculative request, serve the available subrange.
		end = min(end, max(written, start+progressiveProbeAhead))
	} else if !done || muxErr != nil {
		// A live open-ended request has no exact last byte for a 206.
		// Ignore Range and start the response at byte zero.
		if start > 0 {
			s.log.Warn("progressive mux length unknown; serving from byte zero", "requestedOffset", start)
		}
		start, ranged = 0, false
	}
	want := start + 1
	demand := start + progressiveReadSize
	if end > 0 {
		want, demand = end, end
	}
	written, done, err = p.wait(r.Context(), want, demand)
	if r.Context().Err() != nil || p.ctx.Err() != nil {
		return true
	}
	if written == 0 && done && err != nil {
		http.Error(w, "transcode failed", http.StatusBadGateway)
		return true
	}
	if written <= start {
		s.rejectProgressiveRange(w, start, written, done && err == nil)
		return true
	}

	h := w.Header()
	h.Set("ETag", p.etag)
	h.Set("Accept-Ranges", "none")
	h.Set("Content-Type", "video/x-matroska")
	h.Set("Cache-Control", "no-store")
	h.Set("Connection", "close")
	if ranged && (end > 0 || (done && err == nil && start > 0)) {
		if end == 0 {
			end = written
		} else if done {
			end = min(written, end)
		}
		length := "*"
		if done && err == nil {
			length = strconv.FormatInt(written, 10)
		}
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%s", start, end-1, length))
		h.Set("Content-Length", strconv.FormatInt(end-start, 10))
		w.WriteHeader(http.StatusPartialContent)
		s.writeProgressiveMux(w, r, p, start, end)
		return true
	}
	w.WriteHeader(http.StatusOK)
	s.writeProgressiveMux(w, r, p, 0, 0)
	return true
}

func (s *httpSession) rejectProgressiveRange(w http.ResponseWriter, start, written int64, complete bool) {
	s.log.Warn("progressive byte range unavailable", "offset", start, "produced", written)
	if complete {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", written))
	}
	http.Error(w, "progressive byte range unavailable", http.StatusRequestedRangeNotSatisfiable)
}

func (s *httpSession) writeProgressiveMux(w http.ResponseWriter, r *http.Request, p *progressiveMux, off, end int64) {
	fw := flushWriter{ResponseWriter: w, s: s, timeout: s.m.opts.httpWriteTimeout}
	buf := make([]byte, progressiveReadSize)
	for end == 0 || off < end {
		demand := off + int64(len(buf))
		if end > 0 {
			demand = min(demand, end)
		}
		written, done, err := p.wait(r.Context(), off+1, demand)
		if r.Context().Err() != nil || p.ctx.Err() != nil {
			return
		}
		if err != nil && off >= written {
			panic(http.ErrAbortHandler)
		}
		if off >= written && done {
			return
		}
		limit := min(written, off+int64(len(buf)))
		if end > 0 {
			limit = min(limit, end)
		}
		n, err := p.file.ReadAt(buf[:limit-off], off)
		if err != nil {
			if p.ctx.Err() != nil {
				return
			}
			s.log.Warn("progressive mux storage could not be read", "offset", off)
			panic(http.ErrAbortHandler)
		}
		if _, err := fw.Write(buf[:n]); err != nil {
			return
		}
		off += int64(n)
	}
}

func (s *httpSession) startProgressiveMuxLocked() (*progressiveMux, error) {
	if err := os.MkdirAll(s.dir, 0o700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(s.dir, "video-*.stream")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	p := &progressiveMux{file: f, etag: `"mkv-` + randomHex(16) + `"`, ctx: ctx, cancel: cancel, changed: make(chan struct{})}
	work, err := s.life.reserve(1)
	if err != nil {
		p.close()
		return nil, err
	}
	req := s.req
	s.mux = p
	go func() {
		defer work[0].finish()
		err := s.runProgressiveMux(p, req)
		p.mu.Lock()
		p.done, p.err = true, err
		p.notifyLocked()
		p.mu.Unlock()
	}()
	return p, nil
}

func (s *httpSession) runProgressiveMux(p *progressiveMux, req core.HLSRequest) error {
	scope, err := encoderScopeHeaders(req.InputLease, req.InputURL)
	if err != nil {
		return err
	}
	spec := runSpec{
		Input: req.InputURL, InputHeaders: req.InputHeaders, InputScopeHeaders: scope,
		CopyTimestamps: req.CopyTimestamps, Info: req.Info, Decision: req.Decision,
		Start: req.StartOffset, Features: s.m.feat, Protocol: core.ProtocolHTTP, InputTimeout: s.m.opts.stallTimeout,
	}
	if needsCopyKeyframe(spec) {
		spec.SeekFrom, spec.HasSeekFrom = s.m.copyKeyframeBefore(p.ctx, spec)
	}
	for attempt := 0; attempt < 2; attempt++ {
		err = s.runProgressiveMuxAttempt(p, spec)
		p.mu.Lock()
		produced := p.written > 0
		p.mu.Unlock()
		if err == nil && produced {
			return nil
		}
		if p.ctx.Err() != nil {
			return p.ctx.Err()
		}
		if produced {
			s.log.Warn("progressive mux interrupted after writing media")
			return err
		}
		if err == nil {
			err = errors.New("transcode: progressive mux produced no media")
		}
		if attempt == 0 {
			s.log.Warn("progressive mux produced no media; retrying")
		}
	}
	return err
}

func (s *httpSession) runProgressiveMuxAttempt(p *progressiveMux, spec runSpec) error {
	if err := p.ctx.Err(); err != nil {
		return err
	}
	work, err := s.life.runWork(false)
	if err != nil {
		return err
	}
	defer work[0].finish()
	defer work[1].finish()
	ctx, cancel := context.WithCancel(p.ctx)
	defer cancel()
	proc, err := s.m.runner.Start(Command{
		Path: s.m.ffmpeg, Args: buildArgs(spec), Stdout: progressiveMuxWriter{p, ctx}, Background: true,
	})
	if err != nil {
		work[2].finish()
		return err
	}
	s.life.markStarted()
	s.life.fenceProcess(proc, work[2])
	// A stalled first packet has the same startup budget as the pipe path.
	var deadline <-chan time.Time
	if timeout := s.m.opts.stallTimeout; timeout > 0 {
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		deadline = timer.C
	}
	for {
		select {
		case <-proc.Done():
			return proc.Err()
		case <-p.ctx.Done():
			proc.Stop()
			return p.ctx.Err()
		case <-deadline:
			deadline = nil
			p.mu.Lock()
			empty := p.written == 0
			p.mu.Unlock()
			if empty {
				cancel()
				proc.Stop()
				return errors.New("transcode: HTTP startup stalled")
			}
		}
	}
}
