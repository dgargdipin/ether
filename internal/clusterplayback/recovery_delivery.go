package clusterplayback

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/remotetranscode"
)

// recoverySession is a stable public session: its optional methods remain the
// negotiated remote contract, while media resolves the current encoder on each
// request. Published historical segments keep their exact original bytes.
type recoverySession struct{ *bufferedSession }

func (r *Runtime) recoveryDelivery(s *bufferedSession) core.HLSSession {
	r.mu.Lock()
	x := r.executions[s.route.Fence.Session]
	enabled := x != nil && (r.o.LocalRecovery != nil || x.localFallback != nil || x.initial != nil && encoderRecoverySupported(x.initial.request, x.route.Encoder))
	r.mu.Unlock()
	if enabled {
		return &recoverySession{s}
	}
	return s
}
func (s *recoverySession) resolve(ctx context.Context, n int) (*bufferedSession, error) {
	ctx, cancel := context.WithTimeout(ctx, s.r.o.EncoderSegmentWait)
	defer cancel()
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	for {
		s.r.mu.Lock()
		x := s.r.executions[s.route.Fence.Session]
		if x == nil || x.stopping || x.retired || s.r.closed {
			s.r.mu.Unlock()
			return nil, ErrDenied
		}
		if x.localFallback != nil {
			s.r.mu.Unlock()
			return nil, errLocalFallbackActive
		}
		for _, old := range x.previous {
			if n >= 0 && int64(n) < old.supersededAt {
				s.r.mu.Unlock()
				return old, nil
			}
		}
		if x.replacement == nil && x.output != nil {
			out := x.output
			s.r.mu.Unlock()
			return out, nil
		}
		if n >= 0 && x.output != nil && int64(n) < x.output.supersededAt {
			out := x.output
			s.r.mu.Unlock()
			return out, nil
		}
		s.r.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-tick.C:
		}
	}
}

func (s *recoverySession) ServeSegment(w http.ResponseWriter, q *http.Request, n int) {
	s.fetch(w, q, "", n)
}
func (s *recoverySession) ServeRungSegment(w http.ResponseWriter, q *http.Request, rung string, n int) {
	s.fetch(w, q, rung, n)
}
func (s *recoverySession) fetch(w http.ResponseWriter, q *http.Request, rung string, n int) {
	if s.serveLocalFallbackSegment(w, q, rung, n) {
		return
	}
	ctx, cancel := context.WithTimeout(q.Context(), s.r.o.EncoderSegmentWait)
	defer cancel()
	select {
	case s.r.deliveryScratch <- struct{}{}:
		defer func() { <-s.r.deliveryScratch }()
	case <-ctx.Done():
		w.Header().Set("Retry-After", "1")
		http.Error(w, "encoder recovery pending", http.StatusServiceUnavailable)
		return
	}
	for ctx.Err() == nil {
		if s.serveLocalFallbackSegment(w, q, rung, n) {
			return
		}
		out, err := s.resolve(ctx, n)
		if errors.Is(err, errLocalFallbackActive) {
			if s.serveLocalFallbackSegment(w, q, rung, n) {
				return
			}
			break
		}
		if err != nil {
			break
		}
		attempt, cancelAttempt := context.WithTimeout(ctx, 2*time.Second)
		response := &pendingSegment{headers: make(http.Header), limit: s.r.o.MaxSegmentBytes}
		if rung == "" {
			out.ServeSegment(response, q.WithContext(attempt), n)
		} else {
			out.ServeRungSegment(response, q.WithContext(attempt), rung, n)
		}
		finished := attempt.Err() == nil && response.complete(q.Method)
		cancelAttempt()
		// Validate AFTER receiving the complete representation, before any client
		// bytes. A partitioned former encoder cannot win a late response race.
		// 502 is the adapter's own answer when no worker response arrived (dial,
		// TLS or transport failure). 410 (session closed on a preempted worker),
		// 409, 504, 503 and 404 are retried until recovery completes or the wait
		// expires: 410 is terminal for HLS players and must never leak during
		// the gap before recovery finishes.
		retry := response.status == 0 ||
			response.status == http.StatusServiceUnavailable ||
			response.status == http.StatusNotFound ||
			response.status == http.StatusBadGateway ||
			response.status == http.StatusConflict ||
			response.status == http.StatusGatewayTimeout ||
			response.status == http.StatusGone
		rec, lookupErr := s.r.o.Placement.Lookup(ctx, s.route.Fence.Session)
		if lookupErr == nil && rec.Authority && !rec.Retired && out.allowedFence(rec.Fence, n) && finished && !response.overflow && !retry {
			guarded := s.r.fencedDeliveryResolved(w, q, out.route, func() (Route, error) { return out.retainedDeliveryRoute(ctx, n) })
			defer guarded.Close()
			w = guarded
			for k, v := range response.headers {
				w.Header()[k] = v
			}
			w.WriteHeader(response.status)
			_, _ = io.Copy(w, bytes.NewReader(response.body.Bytes()))
			return
		}
		if retry && s.r.o.LocalRecovery != nil && ctx.Err() == nil {
			_ = s.r.recoverSessionNow(ctx, s.route.Fence.Session, response.status == http.StatusGone)
		}
		if s.serveLocalFallbackSegment(w, q, rung, n) {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(25 * time.Millisecond):
		}
	}
	w.Header().Set("Retry-After", "1")
	http.Error(w, "encoder recovery pending", http.StatusServiceUnavailable)
}

type pendingSegment struct {
	headers  http.Header
	body     bytes.Buffer
	limit    int64
	status   int
	overflow bool
}

func (w *pendingSegment) Header() http.Header { return w.headers }
func (w *pendingSegment) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}
func (w *pendingSegment) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = 200
	}
	if int64(len(p)) > w.limit-int64(w.body.Len()) {
		w.overflow = true
		return 0, io.ErrShortBuffer
	}
	return w.body.Write(p)
}

func (s *recoverySession) ServePlaylist(w http.ResponseWriter, q *http.Request) {
	if local := s.localFallbackSession(); local != nil {
		local.ServePlaylist(w, q)
		return
	}
	out, err := s.resolve(q.Context(), -1)
	if errors.Is(err, errLocalFallbackActive) {
		if local := s.localFallbackSession(); local != nil {
			local.ServePlaylist(w, q)
			return
		}
	}
	if err != nil {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "encoder recovery pending", http.StatusServiceUnavailable)
		return
	}
	if s.r.o.LocalRecovery == nil {
		guarded := s.r.fencedDelivery(w, q, out.route)
		defer guarded.Close()
		out.ServePlaylist(guarded, q)
		return
	}
	fw := &fallbackResponseWriter{dst: w, headers: make(http.Header)}
	guarded := s.r.fencedDelivery(fw, q, out.route)
	out.ServePlaylist(guarded, q)
	guarded.Close()
	if !fw.intercepted && fw.status != 0 {
		return
	}
	if q.Context().Err() == nil {
		_ = s.r.recoverSessionNow(q.Context(), s.route.Fence.Session, fw.status == http.StatusGone)
		if local := s.localFallbackSession(); local != nil {
			local.ServePlaylist(w, q)
			return
		}
	}
	status := fw.status
	if status == 0 || (status == http.StatusGone && s.r.isExecutionActive(s.route.Fence.Session)) {
		status = http.StatusServiceUnavailable
	}
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "1")
	}
	http.Error(w, "encoder recovery pending", status)
}

func (w *pendingSegment) complete(method string) bool {
	if method == http.MethodHead || w.status == http.StatusNotModified || w.status >= 400 {
		return true
	}
	length, err := strconv.ParseInt(w.headers.Get("Content-Length"), 10, 64)
	return err == nil && length >= 0 && length == int64(w.body.Len())
}

func (s *recoverySession) current() *bufferedSession {
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	if x := s.r.executions[s.route.Fence.Session]; x != nil {
		return x.output
	}
	return nil
}
func (s *recoverySession) LastAccess() time.Time {
	if local := s.localFallbackSession(); local != nil {
		return local.LastAccess()
	}
	if out := s.current(); out != nil {
		return out.LastAccess()
	}
	return s.bufferedSession.LastAccess()
}
func (s *recoverySession) ServeRungPlaylist(w http.ResponseWriter, q *http.Request, rung string) {
	serveLocal := func(local core.HLSSession) {
		if ladder, ok := local.(core.HLSLadderSession); ok {
			ladder.ServeRungPlaylist(w, q, rung)
			return
		}
		local.ServePlaylist(w, q)
	}
	if local := s.localFallbackSession(); local != nil {
		serveLocal(local)
		return
	}
	out, err := s.resolve(q.Context(), -1)
	if errors.Is(err, errLocalFallbackActive) {
		if local := s.localFallbackSession(); local != nil {
			serveLocal(local)
			return
		}
	}
	if err != nil {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "encoder recovery pending", http.StatusServiceUnavailable)
		return
	}
	if s.r.o.LocalRecovery == nil {
		guarded := s.r.fencedDelivery(w, q, out.route)
		defer guarded.Close()
		out.Session.ServeRungPlaylist(guarded, q, rung)
		return
	}
	fw := &fallbackResponseWriter{dst: w, headers: make(http.Header)}
	guarded := s.r.fencedDelivery(fw, q, out.route)
	out.Session.ServeRungPlaylist(guarded, q, rung)
	guarded.Close()
	if !fw.intercepted && fw.status != 0 {
		return
	}
	if q.Context().Err() == nil {
		_ = s.r.recoverSessionNow(q.Context(), s.route.Fence.Session, fw.status == http.StatusGone)
		if local := s.localFallbackSession(); local != nil {
			serveLocal(local)
			return
		}
	}
	status := fw.status
	if status == 0 || (status == http.StatusGone && s.r.isExecutionActive(s.route.Fence.Session)) {
		status = http.StatusServiceUnavailable
	}
	if status == http.StatusServiceUnavailable {
		w.Header().Set("Retry-After", "1")
	}
	http.Error(w, "encoder recovery pending", status)
}
func (s *recoverySession) Rungs() []core.HLSRung {
	if local := s.localFallbackSession(); local != nil {
		if ladder, ok := local.(core.HLSLadderSession); ok {
			return ladder.Rungs()
		}
		return nil
	}
	if out := s.current(); out != nil {
		return out.Rungs()
	}
	return nil
}
func (s *recoverySession) IndependentSegments() bool {
	if local := s.localFallbackSession(); local != nil {
		if ind, ok := local.(core.HLSIndependentSegments); ok {
			return ind.IndependentSegments()
		}
		return false
	}
	if out := s.current(); out != nil {
		return out.IndependentSegments()
	}
	return false
}
func (s *recoverySession) Touch() {
	if local := s.localFallbackSession(); local != nil {
		if t, ok := local.(interface{ Touch() }); ok {
			t.Touch()
		}
		return
	}
	if out := s.current(); out != nil {
		out.Touch()
	}
}
func (s *recoverySession) PlaybackState(state string) {
	if local := s.localFallbackSession(); local != nil {
		if p, ok := local.(interface{ PlaybackState(string) }); ok {
			p.PlaybackState(state)
		}
		return
	}
	if out := s.current(); out != nil {
		out.PlaybackState(state)
	}
}
func (s *recoverySession) PlaybackDelivered() bool {
	if local := s.localFallbackSession(); local != nil {
		if d, ok := local.(interface{ PlaybackDelivered() bool }); ok && d.PlaybackDelivered() {
			return true
		}
	}
	if s.Session != nil && s.Session.PlaybackDelivered() {
		return true
	}
	if out := s.current(); out != nil {
		return out.PlaybackDelivered()
	}
	return false
}
func (s *recoverySession) EncoderRetirement() core.EncoderRetirement {
	if token, ok := s.r.EncoderRetirement(s.route.Fence.Session); ok {
		return token
	}
	return s
}
func (s *recoverySession) EncoderDone() <-chan struct{} {
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	if x := s.r.executions[s.route.Fence.Session]; x != nil {
		return x.done
	}
	// Only a retired execution ever leaves the map (see forgetTerminal).
	return alreadyDone
}
func (s *recoverySession) EncoderErr() error {
	s.r.mu.Lock()
	defer s.r.mu.Unlock()
	if x := s.r.executions[s.route.Fence.Session]; x == nil || x.retired {
		return nil // only a retired execution ever leaves the map
	}
	return core.ErrEncoderPending
}
func (s *recoverySession) Close() error { return s.RetireEncoder() }
func (s *recoverySession) RetireEncoder() error {
	s.r.Stop(s.route.Fence.Session)
	return s.EncoderErr()
}
func (s *recoverySession) RetireEncoderContext(ctx context.Context) error {
	s.r.stop(ctx, s.route.Fence.Session)
	return s.EncoderErr()
}

func (s *recoverySession) Observe(ctx context.Context) (*remotetranscode.ObservedSession, error) {
	return s.r.ObserveExecution(ctx, s.route.Fence.Session, time.Minute)
}
