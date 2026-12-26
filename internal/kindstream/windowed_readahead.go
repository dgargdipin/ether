package kindstream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Windowed read-ahead for plugin direct streams that cost one full round trip
// per request (Easynews: about 1.4 s to the first byte of every Range, then
// 5 to 7 MB/s once bytes flow). Playback and the loopback readers ask for
// 64 KiB to 1 MiB at a time, so without a window the delivered rate is
// request size / round trip (64 KiB / 1.4 s = 43 KB/s, below a FLAC's rate).
const (
	// WindowedReadAheadMin is the first window of a sequential run and the
	// window after a seek.
	WindowedReadAheadMin = 1 << 20
	// WindowedReadAheadMax caps window growth: one 4 MiB Range measured
	// 1.8 MB/s against a 1.4 s round trip, an order above audio bitrates.
	WindowedReadAheadMax = 4 << 20
	windowedSlots        = 2
	// windowedIdleTTL evicts cached windows after a stream goes idle so paused
	// or finished tracks do not retain up to 8 MiB each.
	windowedIdleTTL = 30 * time.Second
)

type windowedSlot struct {
	buf    []byte // valid bytes are buf[:len(buf)] starting at off; nil when empty
	off    int64
	window int
	used   uint64
}

func (s *windowedSlot) end() int64 { return s.off + int64(len(s.buf)) }

type windowedFetch struct {
	off    int64
	end    int64
	window int
	bg     bool
	prime  bool

	done   chan struct{}
	cancel context.CancelFunc
	buf    []byte // immutable once done is closed
	n      int
	err    error

	waiters   int  // guarded by w.mu
	cancelled bool // guarded by w.mu
}

type windowedReadAhead struct {
	ByteSource
	size           int64
	minWin, maxWin int
	idleTTL        time.Duration
	now            func() time.Time

	bgCtx    context.Context
	bgCancel context.CancelFunc

	mu           sync.Mutex
	closed       bool
	slots        [windowedSlots]windowedSlot
	inflight     []*windowedFetch
	tick         uint64
	lastActivity time.Time
	idleTimer    *time.Timer
}

// NewWindowedReadAhead wraps src so sequential reads of any size are served
// from large ranged reads of src. It keeps two independent windows (double
// buffering sequential playback or keeping a playhead and a tail read), grows
// a window 4x per sequential refill up to maxWin, and restarts at minWin after
// a seek. At most windowedSlots*maxWin bytes are retained while active, and
// both windows are evicted on idle or Close. Cache hits are served without
// waiting on in-flight upstream refills.
func NewWindowedReadAhead(src ByteSource, minWin, maxWin int) ByteSource {
	return newWindowedReadAhead(src, minWin, maxWin, windowedIdleTTL, time.Now)
}

func newWindowedReadAhead(src ByteSource, minWin, maxWin int, idleTTL time.Duration, now func() time.Time) ByteSource {
	if src == nil || src.Size() <= 0 {
		return src
	}
	switch src.(type) {
	case *windowedReadAhead, *rangeAudioSource:
		return src
	}
	maxWin = max(maxWin, 1)
	minWin = min(max(minWin, 1), maxWin)
	if now == nil {
		now = time.Now
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	w := &windowedReadAhead{
		ByteSource: src,
		size:       src.Size(),
		minWin:     minWin,
		maxWin:     maxWin,
		idleTTL:    idleTTL,
		now:        now,
		bgCtx:      bgCtx,
		bgCancel:   bgCancel,
	}
	for i := range w.slots {
		w.slots[i].off = -1
	}
	return w
}

func (w *windowedReadAhead) Close() error {
	w.mu.Lock()
	if !w.closed {
		w.closed = true
		w.bgCancel()
		if w.idleTimer != nil {
			w.idleTimer.Stop()
			w.idleTimer = nil
		}
		for i := range w.slots {
			w.slots[i] = windowedSlot{off: -1}
		}
	}
	w.mu.Unlock()
	return w.ByteSource.Close()
}

func (w *windowedReadAhead) ReadAt(p []byte, off int64) (int, error) {
	return w.ReadAtContext(context.Background(), p, off)
}

func (w *windowedReadAhead) inner(ctx context.Context, p []byte, off int64) (int, error) {
	if cr, ok := w.ByteSource.(core.ContextReaderAt); ok {
		return cr.ReadAtContext(ctx, p, off)
	}
	return w.ByteSource.ReadAt(p, off)
}

func (w *windowedReadAhead) ReadAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("kindstream: negative read offset %d", off)
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= w.size {
		return 0, io.EOF
	}

	total := 0
	for total < len(p) && off < w.size {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		w.mu.Lock()
		if w.closed {
			w.mu.Unlock()
			return total, errors.New("kindstream: source closed")
		}
		w.tick++
		if s := w.coveringLocked(off); s != nil {
			n := copy(p[total:], s.buf[off-s.off:])
			s.used = w.tick
			total += n
			off += int64(n)
			w.maybePrefetchLocked(s, off)
			w.resetIdleLocked()
			w.mu.Unlock()
			continue
		}
		if f := w.inflightCoveringLocked(off); f != nil {
			f.waiters++
			w.mu.Unlock()
			n, err := w.waitForFetch(ctx, f, p[total:], off)
			if f.prime && n == 0 && err != nil && ctx.Err() == nil {
				// Retry a failed speculative read with the foreground request.
				continue
			}
			total += n
			off += int64(n)
			if err != nil {
				return total, err
			}
			continue
		}
		want := len(p) - total
		if rem := w.size - off; int64(want) > rem {
			want = int(rem)
		}
		if want >= w.maxWin {
			// A request at least a full window long is already one
			// round trip; read it straight into the caller's buffer without
			// holding the window lock.
			w.mu.Unlock()
			n, err := w.inner(ctx, p[total:total+want], off)
			total += n
			off += int64(n)
			if err := readWindowError(n, want, want, err); err != nil {
				return total, err
			}
			continue
		}
		window := w.nextWindowLocked(off)
		fetchLen := max(window, want)
		if rem := w.size - off; int64(fetchLen) > rem {
			fetchLen = int(rem)
		}
		f := w.startFetchLocked(off, fetchLen, window, false, false)
		f.waiters = 1
		w.mu.Unlock()
		n, err := w.waitForFetch(ctx, f, p[total:], off)
		total += n
		off += int64(n)
		if err != nil {
			return total, err
		}
	}
	if off >= w.size && total < len(p) {
		return total, io.EOF
	}
	return total, nil
}

func (w *windowedReadAhead) prime() {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.startFetchLocked(0, int(min(w.size, int64(w.minWin))), w.minWin, true, true)
}

func (w *windowedReadAhead) startFetchLocked(off int64, fetchLen, window int, bg, prime bool) *windowedFetch {
	var fetchCtx context.Context
	var fetchCancel context.CancelFunc
	if prime {
		fetchCtx, fetchCancel = context.WithTimeout(w.bgCtx, 5*time.Second)
	} else {
		fetchCtx, fetchCancel = context.WithCancel(w.bgCtx)
	}
	f := &windowedFetch{
		off:    off,
		end:    off + int64(fetchLen),
		window: window,
		bg:     bg,
		prime:  prime,
		done:   make(chan struct{}),
		cancel: fetchCancel,
		buf:    make([]byte, fetchLen),
	}
	w.inflight = append(w.inflight, f)
	go w.runFetch(fetchCtx, f)
	return f
}

func (w *windowedReadAhead) runFetch(ctx context.Context, f *windowedFetch) {
	n, err := w.inner(ctx, f.buf, f.off)
	f.cancel()

	w.mu.Lock()
	w.removeInflightLocked(f)
	if f.prime && err != nil {
		n = 0
	}
	f.n, f.err = n, err
	if !w.closed && !f.cancelled && n > 0 {
		w.installSlotLocked(f.off, f.buf[:n], f.window)
		w.resetIdleLocked()
	} else if w.closed {
		f.buf = nil
	}
	close(f.done)
	w.mu.Unlock()
}

func (w *windowedReadAhead) waitForFetch(ctx context.Context, f *windowedFetch, dst []byte, off int64) (int, error) {
	select {
	case <-f.done:
		w.mu.Lock()
		f.waiters--
		w.mu.Unlock()
	case <-ctx.Done():
		w.mu.Lock()
		f.waiters--
		if !f.bg && f.waiters == 0 {
			f.cancelled = true
			w.removeInflightLocked(f)
			f.cancel()
		}
		w.mu.Unlock()
		return 0, ctx.Err()
	}
	if f.buf == nil {
		return 0, errors.New("kindstream: source closed")
	}
	offset := int(off - f.off)
	available := max(0, f.n-offset)
	copied := 0
	if available > 0 {
		copied = copy(dst, f.buf[offset:f.n])
	}
	want := int(min(int64(len(dst)), w.size-off))
	return copied, readWindowError(available, int(f.end-off), want, f.err)
}

func (w *windowedReadAhead) coveringLocked(off int64) *windowedSlot {
	for i := range w.slots {
		s := &w.slots[i]
		if s.off >= 0 && off >= s.off && off < s.end() {
			return s
		}
	}
	return nil
}

func (w *windowedReadAhead) inflightCoveringLocked(off int64) *windowedFetch {
	for _, f := range w.inflight {
		if !f.cancelled && off >= f.off && off < f.end {
			return f
		}
	}
	return nil
}

func (w *windowedReadAhead) removeInflightLocked(target *windowedFetch) {
	if idx := slices.Index(w.inflight, target); idx >= 0 {
		w.inflight = slices.Delete(w.inflight, idx, idx+1)
	}
}

func (w *windowedReadAhead) nextWindowLocked(off int64) int {
	for i := range w.slots {
		s := &w.slots[i]
		if s.off >= 0 && s.end() == off {
			return min(max(s.window, 1)*4, w.maxWin)
		}
	}
	return w.minWin
}

func (w *windowedReadAhead) maybePrefetchLocked(s *windowedSlot, nextReadOff int64) {
	if w.closed || len(s.buf) == 0 {
		return
	}
	// Only prefetch once sequential consumption passes the halfway point of
	// the current window, so small header/tail probes do not over-fetch.
	if nextReadOff <= s.off+int64(len(s.buf))/2 {
		return
	}
	nextOff := s.end()
	if nextOff >= w.size {
		return
	}
	if w.coveringLocked(nextOff) != nil || w.inflightCoveringLocked(nextOff) != nil {
		return
	}
	for _, f := range w.inflight {
		if f.bg {
			return
		}
	}
	window := min(max(s.window, 1)*4, w.maxWin)
	fetchLen := window
	if rem := w.size - nextOff; int64(fetchLen) > rem {
		fetchLen = int(rem)
	}
	w.startFetchLocked(nextOff, fetchLen, window, true, false)
}

func (w *windowedReadAhead) installSlotLocked(off int64, buf []byte, window int) {
	var target *windowedSlot
	for i := range w.slots {
		s := &w.slots[i]
		if s.off == off {
			target = s
			break
		}
		if target == nil || s.used < target.used {
			target = s
		}
	}
	w.tick++
	target.buf = buf
	target.off = off
	target.window = window
	target.used = w.tick
}

func (w *windowedReadAhead) hasBufferedLocked() bool {
	for i := range w.slots {
		if w.slots[i].buf != nil {
			return true
		}
	}
	return false
}

func (w *windowedReadAhead) bufferedBytes() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	total := 0
	for i := range w.slots {
		total += cap(w.slots[i].buf)
	}
	return total
}

func (w *windowedReadAhead) resetIdleLocked() {
	w.lastActivity = w.now()
	if w.idleTTL <= 0 || w.closed || !w.hasBufferedLocked() {
		return
	}
	if w.idleTimer != nil {
		w.idleTimer.Reset(w.idleTTL)
		return
	}
	w.idleTimer = time.AfterFunc(w.idleTTL, w.evictIdle)
}

func (w *windowedReadAhead) evictIdle() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.idleTimer == nil {
		return
	}
	if len(w.inflight) > 0 {
		w.idleTimer.Reset(w.idleTTL)
		return
	}
	if elapsed := w.now().Sub(w.lastActivity); elapsed < w.idleTTL {
		w.idleTimer.Reset(w.idleTTL - elapsed)
		return
	}
	for i := range w.slots {
		w.slots[i] = windowedSlot{off: -1}
	}
	w.idleTimer = nil
}
