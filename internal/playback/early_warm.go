package playback

import (
	"bytes"
	"context"
	"crypto/sha256"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/logredact"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// Early source warm-up.
//
// A fresh Usenet release's health check builds its stream plan (main file,
// layout, head bytes) well before its article sample ends. Play then opened
// the source and ran the native probe only after the verdict, reading the
// container headers and the Matroska tail cold. While a Play's own health
// check samples, the warm-up below opens the planned file on the background
// lane, runs the same native probe over it (pulling those bytes into the
// engine's hot buffer and segment cache) while warming the container
// keyframe index (MKV Cues / MP4 moov) and opening encoder input bytes in
// parallel. The normal open and probe run unchanged after the verdict and
// find warm bytes; if the early keyframe index already finished for the same
// file, probeGenerationFile adopts it directly so StartHLS never waits on a
// cold tail scan. A failed verdict cancels it.
const (
	// earlyWarmLimit bounds one warm-up's reads.
	earlyWarmLimit = 15 * time.Second
	// At most this many warm-ups run at once, and start, per selection; a
	// ranked window checks several candidates and only one plays.
	earlyWarmConcurrent = 2
	earlyWarmTotal      = 6
	// Match the normal FFmpeg input probe's byte budget. Only one candidate
	// per interactive Play can pull these extra bytes before its verdict.
	earlyOpeningBytes = 5_000_000
)

const (
	earlyVerdictPending = iota
	earlyVerdictPassed
	earlyVerdictFailed
)

// shouldWarmOpening reports whether an initial selection may prefetch the
// opening bytes of one candidate before its health verdict.
func shouldWarmOpening(ctx context.Context, caps core.ClientCaps) bool {
	return !caps.Download && !caps.OriginalDownload && caps.BroadcastBitrateKbps == 0 && core.ExplicitPlay(ctx) && !core.DiscNavigation(ctx)
}

func indexableContainer(container string) bool {
	switch container {
	case "mkv", "matroska", "webm", "mp4", "mov":
		return true
	default:
		return false
	}
}

type earlyWarm struct {
	ref            string // logredact fingerprint of the release ID
	hooked         time.Time
	planAfter      time.Duration
	payloadHash    [sha256.Size]byte
	cancel         context.CancelFunc
	done           chan struct{}
	opened         chan struct{} // closed after a nonempty source opens successfully
	indexDone      chan struct{}
	admissionIndex bool

	probeStarted atomic.Int64 // unix nanoseconds; 0 until the probe starts

	// Written by the warm-up goroutine before done closes.
	openDur, probeDur time.Duration
	ok                bool
	remoteMP4         *core.MediaInfo
	remoteName        string
	remoteSize        int64
	skipped           bool // the shared probe cache already knows this release

	// Written by the early index task before indexDone closes.
	size         int64
	name         string
	points       []IndexPoint
	pointsSource core.KeyframeIndexSource

	// Guarded by earlyWarms.mu.
	verdict  int
	used     bool
	retained bool
}

// earlyWarms belongs to one initial source selection.
type earlyWarms struct {
	m              *Manager
	opener         core.NZBProbeOpener
	ctx            context.Context
	wg             sync.WaitGroup
	warmOpening    bool
	admissionIndex bool

	mu             sync.Mutex
	closed         bool
	active         int
	started        int
	openingStarted bool
	byID           map[string]*earlyWarm
}

type earlyWarmsKey struct{}

// withEarlyWarms installs the plan-ready hook for the health checks of one
// selection. The returned controller cancels warm-ups the generation has
// not adopted.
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
	w := &earlyWarms{m: m, opener: opener, ctx: m.ctx, warmOpening: warmOpening, byID: map[string]*earlyWarm{}}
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
	ew := &earlyWarm{
		ref:            logredact.Fingerprint(releaseID),
		hooked:         time.Now(),
		planAfter:      planAfter,
		payloadHash:    sha256.Sum256(nzb),
		cancel:         cancel,
		done:           make(chan struct{}),
		opened:         make(chan struct{}),
		indexDone:      make(chan struct{}),
		admissionIndex: w.admissionIndex && w.started == 0 && !debrid.IsPayload(nzb),
	}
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
	var indexOnce sync.Once
	closeIndex := func() { indexOnce.Do(func() { close(ew.indexDone) }) }
	defer closeIndex()
	log := w.m.log
	ctx = core.WithReadOrigin(core.WithPlaybackProbe(ctx), "playback.early_probe", "container facts before the health verdict")
	log.Info("early source warm started", "release_ref", ew.ref,
		"plan_ms", ew.planAfter.Milliseconds(), "after_plan_ms", time.Since(ew.hooked).Milliseconds())
	openStarted := time.Now()
	src, err := w.opener.OpenForProbe(debrid.WithDeferredMP4Tail(ctx), releaseID, nzb)
	ew.openDur = time.Since(openStarted)
	if err == nil && src != nil && src.Size() > 0 && ctx.Err() == nil {
		close(ew.opened)
	}
	var info *core.MediaInfo
	if src != nil {
		defer src.Close()
	}
	if debrid.IsPayload(nzb) {
		if err == nil && src != nil && debrid.IsMP4Name(src.Name()) {
			probeStarted := time.Now()
			ew.probeStarted.Store(probeStarted.UnixNano())
			ew.remoteName, ew.remoteSize = src.Name(), src.Size()
			ew.remoteMP4, err = w.m.probeRemoteMP4(ctx, src)
			ew.probeDur = time.Since(probeStarted)
			ew.ok = err == nil && ew.remoteMP4 != nil
			close(ew.done)
			if ew.ok {
				if len(ew.remoteMP4.Keyframes) > 0 {
					ew.size, ew.name = ew.remoteSize, ew.remoteName
					ew.points = indexPointsOf(ew.remoteMP4.Keyframes)
					ew.pointsSource = ew.remoteMP4.KeyframesSource
				} else {
					w.warmIndex(ctx, ew, src, ew.remoteMP4)
				}
			}
		} else {
			if err == nil && src != nil {
				w.warmIndex(ctx, ew, src, &core.MediaInfo{Container: containerFromName(src.Name())})
				ew.ok = len(ew.points) > 0
			}
			close(ew.done)
		}
		return
	}
	var postWG sync.WaitGroup
	indexStarted := err == nil && src != nil && indexableContainer(containerFromName(src.Name()))
	if indexStarted {
		postWG.Go(func() {
			defer closeIndex()
			w.warmIndex(ctx, ew, src, &core.MediaInfo{Container: containerFromName(src.Name())})
		})
	}
	if err == nil && src != nil && src.Size() > 0 {
		// Start the first media read as soon as the plan opens. The native
		// probe and health sample continue alongside it using the same cache.
		postWG.Go(func() { w.prefetchOpening(ctx, ew, src, nil) })
		probeStarted := time.Now()
		ew.probeStarted.Store(probeStarted.UnixNano())
		info, err = w.m.deps.NativeProbe(ctx, earlyProbeSource{MediaSource: src})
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
	if ew.ok && info != nil && !info.Estimated && src != nil && src.Size() > 0 && ctx.Err() == nil {
		if !indexStarted {
			postWG.Go(func() {
				defer closeIndex()
				w.warmIndex(ctx, ew, src, info)
			})
		}
		w.prefetchOpening(ctx, ew, src, info)
	} else if !indexStarted {
		closeIndex()
	}
	postWG.Wait()
}

// probeRemoteMP4 adopts the seek tables from the native probe's moov.
func (m *Manager) probeRemoteMP4(ctx context.Context, src core.MediaSource) (*core.MediaInfo, error) {
	var points []IndexPoint
	var source core.KeyframeIndexSource
	ctx = transcode.WithMP4MovieBox(ctx, func(moov []byte) {
		p, kind, err := mp4MoovIndex(moov, src.Size())
		points, source, _ = normalizeContainerIndex(p, kind, src.Size(), err)
	})
	info, err := m.deps.NativeProbe(ctx, src)
	if err == nil && info != nil && len(points) != 0 {
		info.Keyframes = keyframesOf(points)
		info.KeyframesSource = source
	}
	return info, err
}

func (w *earlyWarms) remoteMP4Probe(ctx context.Context, res *core.Resolution, src core.MediaSource) *core.MediaInfo {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	ew := w.byID[res.Release.ID]
	if ew == nil || w.closed || ew.verdict == earlyVerdictFailed || ew.payloadHash != sha256.Sum256(res.NZB) {
		w.mu.Unlock()
		return nil
	}
	ew.used = true
	w.mu.Unlock()
	select {
	case <-ew.done:
		if ew.remoteMP4 != nil && ew.remoteSize == src.Size() && ew.remoteName == src.Name() {
			return new(core.CloneMediaInfo(*ew.remoteMP4))
		}
	case <-ctx.Done():
	}
	return nil
}

func (w *earlyWarms) warmIndex(ctx context.Context, ew *earlyWarm, src core.MediaSource, info *core.MediaInfo) {
	if ctx.Err() != nil || info == nil || info.Estimated || len(info.Keyframes) > 0 || src == nil || src.Size() <= 0 {
		return
	}
	container := info.Container
	if container == "" {
		container = containerFromName(src.Name())
	}
	if !indexableContainer(container) {
		return
	}
	w.mu.Lock()
	rejected := (w.closed && !ew.retained) || ew.verdict == earlyVerdictFailed
	w.mu.Unlock()
	if rejected {
		return
	}
	ictx := core.WithReadOrigin(ctx, "playback.early_index", "container keyframes before the health verdict")
	start := time.Now()
	reader := earlyProbeSource{MediaSource: src}
	// Give the first Android Matroska admission's index bounded reads a
	// foreground lane while the independent native probe runs.
	if ew.admissionIndex && (container == "mkv" || container == "matroska") {
		if priority, ok := src.(interface {
			ReadAdmissionIndexAtContext(context.Context, []byte, int64) (int, error)
		}); ok {
			reader.admissionRead = priority.ReadAdmissionIndexAtContext
		}
	}
	pts, ptsSrc, err := containerIndexWithSourceErr(ictx, reader, src.Size())
	if err == nil && len(pts) > 0 {
		ew.size = src.Size()
		ew.name = src.Name()
		ew.points = pts
		ew.pointsSource = ptsSrc
	}
	w.m.log.Debug("early container keyframe index", "release_ref", ew.ref, "keyframes", len(pts),
		"source", ptsSrc, "elapsed_ms", time.Since(start).Milliseconds(), "outcome", logredact.ErrorKind(err))
}

func (w *earlyWarms) prefetchOpening(ctx context.Context, ew *earlyWarm, src core.MediaSource, info *core.MediaInfo) {
	if !w.warmOpening || ctx.Err() != nil {
		return
	}
	container := containerFromName(src.Name())
	if info != nil && !info.Estimated && info.Container != "" {
		container = info.Container
	}
	reader, ok := src.(core.PrefetchReaderAt)
	if !ok || !indexableContainer(container) {
		return
	}
	w.mu.Lock()
	if w.closed || w.openingStarted || ew.verdict == earlyVerdictFailed {
		w.mu.Unlock()
		return
	}
	w.openingStarted = true
	w.mu.Unlock()
	ctx = core.WithReadOrigin(ctx, "playback.early_opening", "first playback bytes")
	start := time.Now()
	n, err := reader.ReadAtPrefetchContext(ctx, make([]byte, min(src.Size(), earlyOpeningBytes)), 0)
	w.m.log.Debug("early playback opening prefetch", "release_ref", ew.ref, "bytes", n,
		"elapsed_ms", time.Since(start).Milliseconds(), "since_plan_ms", time.Since(ew.hooked).Milliseconds(),
		"outcome", logredact.ErrorKind(err))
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

// indexPoints returns the container keyframe index captured by the early
// warm-up for releaseID when it has already finished for the same file. It
// never blocks and does not mark the warm-up used.
func (w *earlyWarms) indexPoints(releaseID string, size int64, name string) ([]IndexPoint, core.KeyframeIndexSource) {
	if w == nil || releaseID == "" || size <= 0 {
		return nil, ""
	}
	w.mu.Lock()
	ew := w.byID[releaseID]
	w.mu.Unlock()
	return ew.completedIndex(size, name)
}

func (ew *earlyWarm) completedIndex(size int64, name string) ([]IndexPoint, core.KeyframeIndexSource) {
	if ew == nil || ew.indexDone == nil {
		return nil, ""
	}
	select {
	case <-ew.indexDone:
	default:
		return nil, ""
	}
	if ew.size != size || len(ew.points) == 0 || (ew.name != "" && name != "" && ew.name != name) {
		return nil, ""
	}
	return slices.Clone(ew.points), ew.pointsSource
}

// retainIndex transfers an in-flight warm-up to the selected generation.
func (w *earlyWarms) retainIndex(releaseID string, payload []byte) *earlyWarm {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	ew := w.byID[releaseID]
	if ew == nil || w.closed || ew.verdict == earlyVerdictFailed || ew.payloadHash != sha256.Sum256(payload) {
		return nil
	}
	ew.retained, ew.used = true, true
	return ew
}

// close cancels the selection’s remaining warm-ups. It does not wait:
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
	var cancel []*earlyWarm
	for _, ew := range w.byID {
		if !ew.retained {
			cancel = append(cancel, ew)
		}
		if !ew.used && ew.verdict != earlyVerdictFailed {
			unused = append(unused, ew)
		}
	}
	w.mu.Unlock()
	for _, warm := range cancel {
		warm.cancel()
	}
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
type earlyProbeSource struct {
	core.MediaSource
	admissionRead func(context.Context, []byte, int64) (int, error)
}

func (s earlyProbeSource) ReadMetadataAtContext(ctx context.Context, p []byte, off int64) (int, error) {
	if s.admissionRead != nil {
		return s.admissionRead(ctx, p, off)
	}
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
	m.log.InfoContext(ctx, "playback probe", attrs...)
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
	m.log.InfoContext(ctx, "playback source open", attrs...)
}

func probeSourceName(prober string) string {
	switch prober {
	case "cache":
		return "session cache"
	}
	return prober
}
