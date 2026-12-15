package playback

import (
	"bytes"
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// Early source warm-up.
//
// A fresh Usenet release's health check builds its stream plan (main file,
// layout, head bytes) well before its article sample ends. Play then opened
// the source and ran the native probe only after the verdict, reading the
// container headers and the Matroska tail cold. While a Play's own health
// check samples, the warm-up below opens the planned file on the background
// lane and runs the same native probe over it, which pulls exactly the bytes
// that probe reads into the engine's hot buffer and segment cache. Nothing
// it produces is used directly: the normal open and probe run unchanged
// after the verdict and find warm bytes. A failed verdict cancels it.
const (
	// earlyWarmLimit bounds one warm-up's reads.
	earlyWarmLimit = 15 * time.Second
	// At most this many warm-ups run at once, and start, per selection; a
	// ranked window checks several candidates and only one plays.
	earlyWarmConcurrent = 2
	earlyWarmTotal      = 6
	// Match the normal FFmpeg input probe's byte budget. Only one candidate
	// per Vela Play can pull these extra bytes before its verdict.
	earlyOpeningBytes = 5_000_000
)

const (
	earlyVerdictPending = iota
	earlyVerdictPassed
	earlyVerdictFailed
)

type earlyWarm struct {
	ref       string // logredact fingerprint of the release ID
	hooked    time.Time
	planAfter time.Duration
	cancel    context.CancelFunc
	done      chan struct{}

	probeStarted atomic.Int64 // unix nanoseconds; 0 until the probe starts

	// Written by the warm-up goroutine before done closes.
	openDur, probeDur time.Duration
	ok                bool
	skipped           bool // the shared probe cache already knows this release

	// Guarded by earlyWarms.mu.
	verdict int
	used    bool
}

// earlyWarms belongs to one initial source selection.
type earlyWarms struct {
	m           *Manager
	opener      core.NZBProbeOpener
	ctx         context.Context
	cancel      context.CancelFunc
	wg          sync.WaitGroup
	warmOpening bool

	mu             sync.Mutex
	closed         bool
	active         int
	started        int
	openingStarted bool
	byID           map[string]*earlyWarm
}

type earlyWarmsKey struct{}

// withEarlyWarms installs the plan-ready hook for the health checks of one
// selection. The returned controller's close cancels every warm-up.
func (m *Manager) withEarlyWarms(ctx context.Context, warmOpening bool) (context.Context, *earlyWarms) {
	if m == nil || m.deps.NativeProbe == nil || core.PlanReady(ctx) != nil {
		return ctx, nil
	}
	opener, ok := m.deps.Engine.(core.NZBProbeOpener)
	if !ok {
		return ctx, nil
	}
	// The warm-up outlives no selection and carries none of its values: its
	// reads are attributed to it alone and never mark the Play's source.
	wctx, cancel := context.WithCancel(m.ctx)
	w := &earlyWarms{m: m, opener: opener, ctx: wctx, cancel: cancel, warmOpening: warmOpening, byID: map[string]*earlyWarm{}}
	ctx = context.WithValue(ctx, earlyWarmsKey{}, w)
	return core.WithPlanReady(ctx, w.planReady), w
}

func earlyWarmsFrom(ctx context.Context) *earlyWarms {
	w, _ := ctx.Value(earlyWarmsKey{}).(*earlyWarms)
	return w
}

// planReady runs on the health check's goroutine: it only starts work.
func (w *earlyWarms) planReady(releaseID string, nzb []byte, planAfter time.Duration) func(bool, time.Duration) {
	if releaseID == "" || len(nzb) == 0 {
		return nil
	}
	w.mu.Lock()
	if w.closed || w.active >= earlyWarmConcurrent || w.started >= earlyWarmTotal || w.byID[releaseID] != nil {
		w.mu.Unlock()
		return nil
	}
	w.m.mu.Lock()
	if w.m.closed {
		w.m.mu.Unlock()
		w.mu.Unlock()
		return nil
	}
	w.m.wg.Add(1)
	w.m.mu.Unlock()
	ctx, cancel := context.WithTimeout(w.ctx, earlyWarmLimit)
	ew := &earlyWarm{ref: logredact.Fingerprint(releaseID), hooked: time.Now(), planAfter: planAfter, cancel: cancel, done: make(chan struct{})}
	w.byID[releaseID] = ew
	w.active++
	w.started++
	w.wg.Add(1)
	w.mu.Unlock()
	go w.run(ctx, ew, releaseID, bytes.Clone(nzb))
	return func(healthy bool, elapsed time.Duration) { w.verdict(ew, healthy, elapsed) }
}

func (w *earlyWarms) run(ctx context.Context, ew *earlyWarm, releaseID string, nzb []byte) {
	defer w.m.wg.Done()
	defer w.wg.Done()
	defer func() {
		w.mu.Lock()
		w.active--
		w.mu.Unlock()
	}()
	defer ew.cancel()
	log := w.m.log
	ctx = core.WithReadOrigin(core.WithPlaybackProbe(ctx), "playback.early_probe", "container facts before the health verdict")
	log.Info("early source warm started", "release_ref", ew.ref,
		"plan_ms", ew.planAfter.Milliseconds(), "after_plan_ms", time.Since(ew.hooked).Milliseconds())
	openStarted := time.Now()
	src, err := w.opener.OpenForProbe(ctx, releaseID, nzb)
	ew.openDur = time.Since(openStarted)
	var info *core.MediaInfo
	if src != nil {
		defer src.Close()
	}
	if err == nil && src != nil && src.Size() > 0 {
		probeStarted := time.Now()
		ew.probeStarted.Store(probeStarted.UnixNano())
		info, err = w.m.deps.NativeProbe(ctx, earlyProbeSource{src})
		ew.probeDur = time.Since(probeStarted)
		ew.ok = err == nil
	}
	w.mu.Lock()
	verdict := ew.verdict
	w.mu.Unlock()
	log.Info("early source warm finished", "release_ref", ew.ref, "ok", ew.ok,
		"open_ms", ew.openDur.Milliseconds(), "probe_ms", ew.probeDur.Milliseconds(),
		"since_plan_ms", time.Since(ew.hooked).Milliseconds(), "verdict", earlyVerdictName(verdict),
		"outcome", logredact.ErrorKind(err))
	close(ew.done)
	if ew.ok {
		w.prefetchOpening(ctx, ew, src, info)
	}
}

func (w *earlyWarms) prefetchOpening(ctx context.Context, ew *earlyWarm, src core.MediaSource, info *core.MediaInfo) {
	if !w.warmOpening || ctx.Err() != nil || info == nil || info.Estimated ||
		(info.Container != "mkv" && info.Container != "matroska") {
		return
	}
	video := info.Video()
	reader, ok := src.(core.PrefetchReaderAt)
	if !ok || video == nil || video.Codec != "hevc" || (video.Width < 3840 && video.Height < 2160) {
		return
	}
	w.mu.Lock()
	if w.closed || w.openingStarted || ew.verdict == earlyVerdictFailed {
		w.mu.Unlock()
		return
	}
	w.openingStarted = true
	w.mu.Unlock()
	ctx = core.WithReadOrigin(ctx, "playback.early_opening", "Matroska encoder input")
	start := time.Now()
	n, err := reader.ReadAtPrefetchContext(ctx, make([]byte, min(src.Size(), earlyOpeningBytes)), 0)
	w.m.log.Debug("early encoder input prefetch", "release_ref", ew.ref, "bytes", n,
		"elapsed_ms", time.Since(start).Milliseconds(), "outcome", logredact.ErrorKind(err))
}

func (w *earlyWarms) verdict(ew *earlyWarm, healthy bool, elapsed time.Duration) {
	w.mu.Lock()
	if healthy {
		ew.verdict = earlyVerdictPassed
	} else {
		ew.verdict = earlyVerdictFailed
	}
	w.mu.Unlock()
	w.m.log.Info("health verdict with early source warm", "release_ref", ew.ref, "healthy", healthy,
		"verdict_ms", elapsed.Milliseconds(), "plan_ms", ew.planAfter.Milliseconds(), "warm", ew.progress())
	if !healthy {
		ew.cancel()
		w.m.log.Info("early source warm discarded", "release_ref", ew.ref, "reason", "health verdict failed",
			"since_plan_ms", time.Since(ew.hooked).Milliseconds())
	}
}

// progress reports how far the warm-up got: running, ready, failed or
// skipped.
func (ew *earlyWarm) progress() string {
	select {
	case <-ew.done:
	default:
		return "running"
	}
	switch {
	case ew.skipped:
		return "skipped"
	case ew.ok:
		return "ready"
	}
	return "failed"
}

func earlyVerdictName(v int) string {
	switch v {
	case earlyVerdictPassed:
		return "passed"
	case earlyVerdictFailed:
		return "failed"
	}
	return "pending"
}

// lookup returns the warm-up of releaseID, marking it used.
func (w *earlyWarms) lookup(releaseID string) *earlyWarm {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	ew := w.byID[releaseID]
	if ew != nil {
		ew.used = true
	}
	return ew
}

// close cancels every warm-up of the selection. It does not wait for them:
// cancelled reads end on their own and Play must not wait on them.
func (w *earlyWarms) close() {
	if w == nil {
		return
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	var unused []*earlyWarm
	for _, ew := range w.byID {
		if !ew.used && ew.verdict != earlyVerdictFailed {
			unused = append(unused, ew)
		}
	}
	w.mu.Unlock()
	w.cancel()
	for _, ew := range unused {
		w.m.log.Info("early source warm discarded", "release_ref", ew.ref, "reason", "release not played",
			"since_plan_ms", time.Since(ew.hooked).Milliseconds())
	}
}

// wait joins every warm-up goroutine (tests).
func (w *earlyWarms) wait() { w.wg.Wait() }

// earlyProbeSource keeps the native probe's metadata reads on the
// background (prefetch) lane, so the warm-up yields to the health check's
// live article sample and to every playing stream.
type earlyProbeSource struct{ core.MediaSource }

func (s earlyProbeSource) ReadMetadataAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if pr, ok := s.MediaSource.(prefetchReaderAt); ok {
		return pr.ReadAtPrefetchContext(ctx, p, off)
	}
	if cr, ok := s.MediaSource.(core.ContextReaderAt); ok {
		return cr.ReadAtContext(ctx, p, off)
	}
	return s.MediaSource.ReadAt(p, off)
}

// noteLiveProbe logs the real probe of a Play: where its facts came from,
// how long it took and what the early warm-up and shared cache saved.
func (m *Manager) noteLiveProbe(ctx context.Context, sessionID string, res *core.Resolution, prober string, ok bool, probeStarted time.Time, probeDur time.Duration) {
	if res == nil {
		return
	}
	attrs := []any{"session", sessionID, "release_ref", logredact.Fingerprint(res.Release.ID),
		"source", probeSourceName(prober), "ok", ok, "probe_ms", probeDur.Milliseconds()}
	if ew := earlyWarmsFrom(ctx).lookup(res.Release.ID); ew != nil {
		state := ew.progress()
		attrs = append(attrs, "early_warm", state)
		switch state {
		case "ready":
			attrs = append(attrs, "warm_open_ms", ew.openDur.Milliseconds(), "warm_probe_ms", ew.probeDur.Milliseconds())
			if prober == "native" {
				attrs = append(attrs, "saved_ms_est", max(ew.probeDur-probeDur, 0).Milliseconds())
			}
		case "running":
			// The live probe joined reads the warm-up already had in flight.
			if at := ew.probeStarted.Load(); at > 0 && probeStarted.UnixNano() > at {
				attrs = append(attrs, "head_start_ms", time.Duration(probeStarted.UnixNano()-at).Milliseconds())
			}
		}
	}
	m.log.Info("playback probe", attrs...)
}

// noteLiveOpen logs the real source open of a Play and whether an early
// warm-up of the same release ran before it.
func (m *Manager) noteLiveOpen(ctx context.Context, sessionID string, res *core.Resolution, openDur time.Duration, err error) {
	if res == nil {
		return
	}
	attrs := []any{"session", sessionID, "release_ref", logredact.Fingerprint(res.Release.ID),
		"ok", err == nil, "open_ms", openDur.Milliseconds()}
	if w := earlyWarmsFrom(ctx); w != nil {
		w.mu.Lock()
		ew := w.byID[res.Release.ID]
		w.mu.Unlock()
		if ew != nil {
			attrs = append(attrs, "early_warm", ew.progress())
		}
	}
	if err != nil {
		attrs = append(attrs, "outcome", logredact.ErrorKind(err))
	}
	m.log.Info("playback source open", attrs...)
}

func probeSourceName(prober string) string {
	switch prober {
	case "cache":
		return "session cache"
	}
	return prober
}
