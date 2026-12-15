package playback

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// warmProbeEngine is the fake engine plus the background-lane probe open
// the early warm-up uses. Probe opens never count as Play opens.
type warmProbeEngine struct {
	*fakeEngine
	mu            sync.Mutex
	probeOpens    []string
	prefetchReads atomic.Int64
}

func (e *warmProbeEngine) OpenForProbe(ctx context.Context, id string, nzb []byte) (core.MediaSource, error) {
	e.mu.Lock()
	e.probeOpens = append(e.probeOpens, id)
	e.mu.Unlock()
	e.fakeEngine.mu.Lock()
	r := e.fakeEngine.releases[id]
	e.fakeEngine.mu.Unlock()
	if r == nil || string(nzb) != "nzb-"+id {
		return nil, fmt.Errorf("unknown release %s", id)
	}
	return &prefetchLaneSource{fakeSource: &fakeSource{rel: r}, lane: &e.prefetchReads}, nil
}

func (e *warmProbeEngine) probeOpened() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.probeOpens)
}

type prefetchLaneSource struct {
	*fakeSource
	lane *atomic.Int64
}

func (s *prefetchLaneSource) ReadAtPrefetchContext(_ context.Context, p []byte, off int64) (int, error) {
	s.lane.Add(1)
	return s.fakeSource.ReadAt(p, off)
}

// healthHookResolver checks its candidates in order like the real
// resolver: each check reports its ready plan through core.PlanReady, then
// runs beforeVerdict (the article sample still running), then its verdict.
type healthHookResolver struct {
	*fakeResolver
	unhealthy     map[string]bool
	beforeVerdict func(ctx context.Context, id string)
}

func (r *healthHookResolver) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	r.mu.Lock()
	r.calls++
	cands := slices.Clone(r.candidates)
	r.mu.Unlock()
	var failed []string
	for i, c := range cands {
		if slices.Contains(req.Exclude, c.ID) {
			continue
		}
		nzb := []byte("nzb-" + c.ID)
		var verdict func(bool, time.Duration)
		if hook := core.PlanReady(ctx); hook != nil {
			verdict = hook(c.ID, nzb, 5*time.Millisecond)
		}
		if r.beforeVerdict != nil {
			r.beforeVerdict(ctx, c.ID)
		}
		healthy := !r.unhealthy[c.ID]
		if verdict != nil {
			verdict(healthy, 10*time.Millisecond)
		}
		if !healthy {
			failed = append(failed, c.ID)
			continue
		}
		return &core.Resolution{Title: req.Title.Key, Release: c, NZB: nzb, Alternates: slices.Clone(cands[i+1:]), FailedReleases: failed, ResolvedAt: time.Now()}, nil
	}
	return nil, core.ErrNotAvailable
}

type warmEvents struct {
	mu  sync.Mutex
	all []string
}

func (e *warmEvents) add(s string) {
	e.mu.Lock()
	e.all = append(e.all, s)
	e.mu.Unlock()
}

func (e *warmEvents) index(s string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Index(e.all, s)
}

func earlyProbeCtx(ctx context.Context) bool {
	return core.SourceReadOrigin(ctx).Component == "playback.early_probe"
}

// earlyWarmScenario plays a title whose first candidate fails its health
// check and whose second passes; warm says whether the engine can warm.
func earlyWarmScenario(t *testing.T, warm bool) (*harness, *core.PlaySession, *warmEvents, *logRecorder, *warmProbeEngine) {
	t.Helper()
	events := &warmEvents{}
	badCancelled := make(chan struct{})
	rels := []*fakeRelease{mkv("bad", 10000, time.Minute), mkv("good", 10000, time.Minute)}
	var probeEngine *warmProbeEngine
	h := newHarness(t, rels, []string{"bad", "good"}, func(h *harness, _ *Options) {
		if warm {
			probeEngine = &warmProbeEngine{fakeEngine: h.engine}
			h.testEngine = probeEngine
		}
		h.nativeProbe = func(ctx context.Context, src core.MediaSource) (*core.MediaInfo, error) {
			id := src.ReleaseID()
			if earlyProbeCtx(ctx) {
				if !core.IsPlaybackProbe(ctx) {
					t.Errorf("early probe of %s is not a playback probe", id)
				}
				events.add("early-probe-start:" + id)
				if id == "bad" {
					// Hold the warm-up until the failed verdict discards it.
					<-ctx.Done()
					close(badCancelled)
					return nil, ctx.Err()
				}
				mr, ok := src.(interface {
					ReadMetadataAtContext(context.Context, []byte, int64) (int, error)
				})
				if !ok {
					t.Error("early probe source has no metadata reader")
				} else if _, err := mr.ReadMetadataAtContext(ctx, make([]byte, 64), 0); err != nil {
					return nil, err
				}
				events.add("early-probe-done:" + id)
				return nativeInfo(src), nil
			}
			events.add("live-probe:" + id)
			return nativeInfo(src), nil
		}
	})
	logs := &logRecorder{}
	h.m.log = slog.New(logs)
	resolver := &healthHookResolver{fakeResolver: h.resolver, unhealthy: map[string]bool{"bad": true}}
	resolver.beforeVerdict = func(ctx context.Context, id string) {
		// Nothing a client can see exists before the verdict: no Play open,
		// no generation token.
		if n := h.engine.openCount(); n != 0 {
			t.Errorf("Play opened %d sources before %s's verdict", n, id)
		}
		h.m.mu.Lock()
		tokens := len(h.m.tokens)
		h.m.mu.Unlock()
		if tokens != 0 {
			t.Errorf("%d generations published before %s's verdict", tokens, id)
		}
		w := earlyWarmsFrom(ctx)
		if !warm {
			if w != nil {
				t.Error("early warm-up installed without a probe opener")
			}
			events.add("verdict:" + id)
			return
		}
		if w == nil {
			t.Error("no early warm-up on the Play's resolve")
			events.add("verdict:" + id)
			return
		}
		w.mu.Lock()
		ew := w.byID[id]
		w.mu.Unlock()
		if ew == nil {
			t.Errorf("no early warm-up for %s", id)
			events.add("verdict:" + id)
			return
		}
		deadline := time.After(5 * time.Second)
		if id == "good" {
			select {
			case <-ew.done:
			case <-deadline:
				t.Error("early warm-up of good did not finish")
			}
		} else {
			for events.index("early-probe-start:"+id) < 0 {
				select {
				case <-deadline:
					t.Errorf("early probe of %s never started", id)
					events.add("verdict:" + id)
					return
				case <-time.After(time.Millisecond):
				}
			}
		}
		events.add("verdict:" + id)
	}
	h.m.deps.Resolver = resolver
	ps := h.prepare(owner, movieKey, "early-warm")
	if warm {
		select {
		case <-badCancelled:
		case <-time.After(5 * time.Second):
			t.Fatal("failed verdict did not cancel the early warm-up")
		}
	}
	return h, ps, events, logs, probeEngine
}

func TestEarlyWarmRunsBeforeVerdictAndPlayReusesIt(t *testing.T) {
	_, ps, events, logs, engine := earlyWarmScenario(t, true)
	if got := ps.Resolution.Release.ID; got != "good" {
		t.Fatalf("played %s, want good", got)
	}
	// (a) The warm-up opened and probed before the verdict, on the
	// background lane; Play's own open and probe ran after it.
	if got := engine.probeOpened(); !slices.Equal(got, []string{"bad", "good"}) {
		t.Fatalf("early probe opens = %v", got)
	}
	if engine.prefetchReads.Load() == 0 {
		t.Fatal("early probe did not read on the prefetch lane")
	}
	warmDone, verdict, live := events.index("early-probe-done:good"), events.index("verdict:good"), events.index("live-probe:good")
	if warmDone < 0 || verdict < 0 || live < 0 || !(warmDone < verdict && verdict < live) {
		t.Fatalf("event order = %v", events.all)
	}
	ref := logredact.Fingerprint("good")
	if !logs.has(slog.LevelInfo, "early source warm started", map[string]string{"release_ref": ref}) {
		t.Fatal("warm-up start not logged")
	}
	if !logs.has(slog.LevelInfo, "early source warm finished", map[string]string{"release_ref": ref, "ok": "true"}) {
		t.Fatal("warm-up finish not logged")
	}
	if !logs.has(slog.LevelInfo, "health verdict with early source warm", map[string]string{"release_ref": ref, "healthy": "true", "warm": "ready"}) {
		t.Fatal("verdict not logged with a ready warm-up")
	}
	if !logs.has(slog.LevelInfo, "playback probe", map[string]string{"release_ref": ref, "source": "native", "early_warm": "ready"}) {
		t.Fatal("Play's probe did not find the ready warm-up")
	}
	if !logs.has(slog.LevelInfo, "playback source open", map[string]string{"release_ref": ref, "early_warm": "ready"}) {
		t.Fatal("Play's open not logged with its warm-up")
	}
}

func TestEarlyWarmDiscardedOnFailedVerdict(t *testing.T) {
	h, ps, events, logs, _ := earlyWarmScenario(t, true)
	// (b) The failed release's warm-up was cancelled and discarded; it was
	// never opened for Play, and the next candidate played as before.
	if got := ps.Resolution.Release.ID; got != "good" {
		t.Fatalf("played %s, want good", got)
	}
	h.engine.mu.Lock()
	opens := slices.Clone(h.engine.opens)
	h.engine.mu.Unlock()
	if slices.Contains(opens, "bad") {
		t.Fatalf("Play opened the release that failed its check: %v", opens)
	}
	if events.index("live-probe:bad") >= 0 {
		t.Fatalf("Play probed the release that failed its check: %v", events.all)
	}
	if !logs.has(slog.LevelInfo, "early source warm discarded", map[string]string{"release_ref": logredact.Fingerprint("bad"), "reason": "health verdict failed"}) {
		t.Fatal("discarded warm-up not logged")
	}
	if !logs.has(slog.LevelInfo, "health verdict with early source warm", map[string]string{"release_ref": logredact.Fingerprint("bad"), "healthy": "false"}) {
		t.Fatal("failed verdict not logged")
	}
}

func TestEarlyWarmChoosesSameReleaseAsWithout(t *testing.T) {
	_, with, _, _, _ := earlyWarmScenario(t, true)
	_, without, events, _, _ := earlyWarmScenario(t, false)
	if with.Resolution.Release.ID != without.Resolution.Release.ID {
		t.Fatalf("early warm-up changed the release: %s vs %s", with.Resolution.Release.ID, without.Resolution.Release.ID)
	}
	if events.index("live-probe:good") < 0 {
		t.Fatalf("Play without a warm-up did not probe: %v", events.all)
	}
	if with.Info.Video() == nil || without.Info.Video() == nil || with.Info.Video().Codec != without.Info.Video().Codec || with.Info.Duration != without.Info.Duration {
		t.Fatalf("media facts differ: %+v vs %+v", with.Info, without.Info)
	}
}

func TestEarlyOpeningPrefetchRunsOnceOnBackgroundLane(t *testing.T) {
	h := newHarness(t, nil, nil)
	var reads atomic.Int64
	src := &prefetchLaneSource{fakeSource: &fakeSource{rel: mkv("uhd", 2*earlyOpeningBytes, time.Minute)}, lane: &reads}
	info := &core.MediaInfo{Container: "mkv", Streams: []core.StreamInfo{{Type: "video", Codec: "hevc", Width: 3840, Height: 2160}}}
	w := &earlyWarms{m: h.m, warmOpening: true}
	w.prefetchOpening(t.Context(), &earlyWarm{verdict: earlyVerdictFailed}, src, info)
	if reads.Load() != 0 {
		t.Fatal("prefetched a rejected candidate")
	}
	w.prefetchOpening(t.Context(), &earlyWarm{}, src, info)
	w.prefetchOpening(t.Context(), &earlyWarm{}, src, info)
	if got := reads.Load(); got != 1 {
		t.Fatalf("prefetch calls = %d, want one", got)
	}
}

func TestEarlyWarmsBoundedAndClosed(t *testing.T) {
	h := newHarness(t, nil, nil)
	engine := &warmProbeEngine{fakeEngine: newFakeEngine(
		mkv("a", 1000, time.Minute), mkv("b", 1000, time.Minute), mkv("c", 1000, time.Minute))}
	h.m.deps.Engine = engine
	release := make(chan struct{})
	h.m.deps.NativeProbe = func(ctx context.Context, src core.MediaSource) (*core.MediaInfo, error) {
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return nativeInfo(src), nil
	}
	ctx, w := h.m.withEarlyWarms(context.Background(), false)
	if w == nil {
		t.Fatal("no warm-up controller")
	}
	hook := core.PlanReady(ctx)
	// (d) Concurrent checks may report plans at once.
	var wg sync.WaitGroup
	verdicts := make([]func(bool, time.Duration), 3)
	for i, id := range []string{"a", "b", "c"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			verdicts[i] = hook(id, []byte("nzb-"+id), time.Millisecond)
		}()
	}
	wg.Wait()
	started := 0
	for _, v := range verdicts {
		if v != nil {
			started++
		}
	}
	if started != earlyWarmConcurrent {
		t.Fatalf("started %d warm-ups, want %d at once", started, earlyWarmConcurrent)
	}
	if again := hook("a", []byte("nzb-a"), time.Millisecond); again != nil {
		t.Fatal("a release was warmed twice")
	}
	for _, v := range verdicts {
		if v != nil {
			wg.Add(1)
			go func() {
				defer wg.Done()
				v(true, 2*time.Millisecond)
			}()
		}
	}
	w.close()
	wg.Wait()
	w.wait()
	if hook("c", []byte("nzb-c"), time.Millisecond) != nil {
		t.Fatal("closed selection started a warm-up")
	}
	close(release)
}
