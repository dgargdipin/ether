package transcode

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	progressiveReadSize   = 32 << 10
	progressiveProbeAhead = 64 << 10
	progressiveWindow     = 16 << 20
)

// progressiveMux keeps the most recent output in a memory ring, allocating
// pages as needed. The producer stops at reader demand and cannot overwrite
// bytes a reader still needs.
type progressiveMux struct {
	etag    string
	ctx     context.Context
	cancel  context.CancelFunc
	encoder *core.EncoderStatus

	mu      sync.Mutex
	changed chan struct{}
	pages   [progressiveWindow / progressiveReadSize][]byte
	written int64
	want    int64
	readers map[*int64]context.Context // non-nil after an open-ended reader writes media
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
		if err := p.ctx.Err(); err != nil {
			p.mu.Unlock()
			return written, err
		}
		limit := p.want
		for off := range p.readers {
			limit = min(limit, *off+progressiveWindow)
		}
		if limit <= p.written {
			changed := p.changed
			p.mu.Unlock()
			select {
			case <-p.ctx.Done():
				return written, p.ctx.Err()
			case <-changed:
			}
			continue
		}
		index, offset := progressivePage(p.written)
		if p.pages[index] == nil {
			p.pages[index] = make([]byte, progressiveReadSize)
		}
		n := copy(p.pages[index][offset:], b[:min(int64(len(b)), limit-p.written)])
		p.written += int64(n)
		p.notifyLocked()
		p.mu.Unlock()
		written += n
		b = b[n:]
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

func progressivePage(off int64) (index, offset int64) {
	return off % progressiveWindow / progressiveReadSize, off % progressiveReadSize
}

func (s *httpSession) closeProgressiveMuxesLocked() {
	for p := range s.muxes {
		p.cancel()
	}
	s.muxes = nil
	s.mux = nil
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
	if err != nil || x >= math.MaxInt64-progressiveWindow {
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
	unsupported := !ranged && rangeStartsAfterZero(rangeHeader)

	s.mu.Lock()
	if s.closed || s.life.isSealed() || s.req.LiveInput || s.forceCPU || s.req.Info.Video() == nil ||
		!s.req.Decision.VideoCopy || s.req.Decision.Container != ContainerMatroska {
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

	p := s.mux
	var written int64
	var done, replay, keepCurrent bool
	if p != nil {
		p.mu.Lock()
		written, done = p.written, p.done
		if ifRange := r.Header.Get("If-Range"); ranged && ifRange != "" && ifRange != p.etag {
			start, end, ranged = 0, 0, false
		}
		if end == 0 && !done {
			// A live open-ended request has no exact last byte for a 206.
			start, ranged = 0, false
		}
		failed := done && p.err != nil
		if unsupported && !failed {
			p.mu.Unlock()
			s.mu.Unlock()
			return false
		}
		if failed && start > written {
			p.mu.Unlock()
			s.mu.Unlock()
			s.rejectProgressiveRange(w, start, written, done)
			return true
		}
		replay = failed || start < written-progressiveWindow
		if replay {
			active := len(p.readers) > 0
			keepCurrent = !failed && active
			p.mu.Unlock()
			if !keepCurrent {
				s.mux = nil
				if !active {
					p.cancel()
					delete(s.muxes, p)
				}
			}
			p = nil
		}
	}
	if p == nil {
		if (!replay && (start > 0 || unsupported)) || s.proc != nil || s.pipe != nil {
			s.mu.Unlock()
			return false
		}
		p, err = s.startProgressiveMuxLocked()
		if err != nil {
			s.mu.Unlock()
			http.Error(w, "transcode unavailable", http.StatusServiceUnavailable)
			return true
		}
		if !keepCurrent {
			s.mux = p
		}
		p.mu.Lock()
		written, done = 0, false
		if r.Header.Get("If-Range") != "" || end == 0 {
			start, end, ranged = 0, 0, false
		}
	}

	// Reject speculative forward seeks, but allow a replacement mux to
	// regenerate an offset that belonged to the previous representation.
	if !replay && start > written && (done || start >= progressiveProbeAhead) {
		if !done && p.ctx.Err() == nil {
			for _, ctx := range p.readers {
				if ctx != nil && ctx.Err() == nil {
					w.Header().Set("X-Ether-Media-Error", "range_while_streaming")
					break
				}
			}
		}
		p.mu.Unlock()
		s.mu.Unlock()
		s.rejectProgressiveRange(w, start, written, done)
		return true
	}
	if end > 0 {
		end = min(end, max(written, start+progressiveProbeAhead))
	}
	paced := !done && (!ranged || end == 0 || end > written)
	cursor := start
	p.readers[&cursor] = nil
	p.mu.Unlock()
	s.lastAccess = s.m.now()
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		p.mu.Lock()
		delete(p.readers, &cursor)
		p.notifyLocked()
		idle := len(p.readers) == 0
		p.mu.Unlock()
		if idle && p != s.mux {
			p.cancel()
			delete(s.muxes, p)
		}
		s.mu.Unlock()
	}()

	want := start + 1
	demand := start + progressiveReadSize
	if end > 0 {
		want, demand = end, end
	}
	written, done, err = p.wait(r.Context(), want, demand)
	if r.Context().Err() != nil {
		return true
	}
	if p.ctx.Err() != nil {
		// Retrying lets the player open the new representation without
		// carrying over headers or bytes from the retired mux.
		w.Header().Set("Retry-After", "1")
		http.Error(w, "video stream interrupted; try again", http.StatusServiceUnavailable)
		return true
	}
	if done && err != nil {
		if errors.Is(err, errSoftwareEncoderBusy) {
			status, message, retryAfter := mediaStartErrorResponse(err)
			writeMediaStartResponse(w, status, message, retryAfter)
			return true
		}
		http.Error(w, "transcode failed", http.StatusBadGateway)
		return true
	}
	if written <= start {
		s.rejectProgressiveRange(w, start, written, done && err == nil)
		return true
	}

	core.SetMediaPaced(w, paced)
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
		s.writeProgressiveMux(w, r, p, &cursor, end, http.StatusPartialContent)
		return true
	}
	w.WriteHeader(http.StatusOK)
	s.writeProgressiveMux(w, r, p, &cursor, 0, http.StatusOK)
	return true
}

func (s *httpSession) rejectProgressiveRange(w http.ResponseWriter, start, written int64, complete bool) {
	s.log.Warn("progressive byte range unavailable", "offset", start, "produced", written)
	if complete {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", written))
	}
	http.Error(w, "progressive byte range unavailable", http.StatusRequestedRangeNotSatisfiable)
}

func (s *httpSession) writeProgressiveMux(w http.ResponseWriter, r *http.Request, p *progressiveMux, cursor *int64, end int64, status int) {
	fw := flushWriter{ResponseWriter: w, s: s, timeout: s.m.opts.httpWriteTimeout, method: r.Method, status: status, encoder: p.encoder}
	buf := make([]byte, progressiveReadSize)
	started := false
	for off := *cursor; end == 0 || off < end; {
		index, offset := progressivePage(off)
		demand := off + int64(len(buf)) - offset
		if end > 0 {
			demand = min(demand, end)
		}
		written, done, err := p.wait(r.Context(), off+1, demand)
		if r.Context().Err() != nil {
			return
		}
		if p.ctx.Err() != nil {
			// Headers are committed. A clean EOF would look like the end of playback.
			panic(http.ErrAbortHandler)
		}
		if err != nil && off >= written {
			panic(http.ErrAbortHandler)
		}
		if off >= written && done {
			return
		}
		limit := min(written, demand)
		p.mu.Lock()
		n := copy(buf, p.pages[index][offset:offset+limit-off])
		off += int64(n)
		*cursor = off
		p.notifyLocked()
		p.mu.Unlock()
		if _, err := fw.Write(buf[:n]); err != nil {
			return
		}
		if end == 0 && n > 0 && !started {
			p.mu.Lock()
			p.readers[cursor] = r.Context()
			p.mu.Unlock()
			started = true
		}
	}
}

func (s *httpSession) startProgressiveMuxLocked() (*progressiveMux, error) {
	ctx, cancel := context.WithCancel(context.Background())
	req := s.req
	p := &progressiveMux{
		etag: `"mkv-` + randomHex(16) + `"`, ctx: ctx, cancel: cancel,
		changed: make(chan struct{}), readers: make(map[*int64]context.Context),
		encoder: deliveredEncoderStatus(req.Decision, req.Info, false),
	}
	work, err := s.life.reserve(1)
	if err != nil {
		cancel()
		return nil, err
	}
	if s.muxes == nil {
		s.muxes = make(map[*progressiveMux]struct{})
	}
	s.muxes[p] = struct{}{}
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
	hw := s.hardware()
	spec := runSpec{
		Input: req.InputURL, InputHeaders: req.InputHeaders, InputScopeHeaders: scope,
		CopyTimestamps: req.CopyTimestamps, Info: req.Info, Decision: req.Decision,
		Start: req.StartOffset, Features: hw.feat, Protocol: core.ProtocolHTTP, InputTimeout: s.m.opts.stallTimeout,
	}
	if needsCopyKeyframe(spec) {
		spec.SeekFrom, spec.HasSeekFrom = s.m.copyKeyframeBeforeFor(p.ctx, hw.ffprobe, spec)
	}
	for attempt := 0; attempt < 2; attempt++ {
		err = s.runProgressiveMuxAttempt(p, spec)
		if errors.Is(err, errSoftwareEncoderBusy) {
			return err
		}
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
	proc, err := startHardwareCommand(ctx, s.m.runner, Command{
		Path: s.hardware().ffmpeg, Args: buildArgs(spec), hardwareLoad: spec.hardwareLoad(), hardwareOwner: hardwareOwner{s.m, s.id}, hardwareDevice: spec.Accel.Device, Stdout: progressiveMuxWriter{p, ctx}, Background: true,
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
				coolDownHardwareProcess(proc)
				cancel()
				proc.Stop()
				return errors.New("transcode: HTTP startup stalled")
			}
		}
	}
}
