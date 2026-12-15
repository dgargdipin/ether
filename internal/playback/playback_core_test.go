package playback

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func waitWarm(t *testing.T, h *harness, userID int64, client string, key core.RatingKey) {
	t.Helper()
	h.m.mu.Lock()
	e := h.m.warm[identity{userID: userID, clientID: client, key: key}]
	h.m.mu.Unlock()
	if e == nil {
		t.Fatal("no warm entry")
	}
	select {
	case <-e.done:
	case <-time.After(5 * time.Second):
		t.Fatal("warm did not complete")
	}
}

func counts(h *harness) (resolves, probes int) {
	h.resolver.mu.Lock()
	resolves = h.resolver.calls
	h.resolver.mu.Unlock()
	h.tr.mu.Lock()
	probes = h.tr.probes
	h.tr.mu.Unlock()
	return
}

// #2: the detail request (no decision extras) resolves under the 4K
// profile; the Play request derives 1080p caps. Different profile names,
// but the warm 1080p release is acceptable, so Prepare reuses it with no
// resolve or probe.
func TestWarmReusedAcrossProfileChange(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("r1", 2<<30, 90*time.Minute)}, []string{"r1"})
	detailCaps := defaultCaps("client")
	detailCaps.MaxHeight = 2160 // SelectProfile -> "4K"
	if !h.m.Prewarm(context.Background(), owner, movieKey, detailCaps, core.PrewarmOptions{Reason: core.PrewarmDetail}) {
		t.Fatal("warm skipped")
	}
	waitWarm(t, h, owner.ID, "client", movieKey)

	playCaps := defaultCaps("client") // MaxHeight 1080 -> "1080p"
	playCaps.MaxBitrateKbps = 20000
	ps, err := h.m.Prepare(context.Background(), owner, movieKey, playCaps)
	if err != nil {
		t.Fatal(err)
	}
	if ps.Resolution.Release.ID != "r1" {
		t.Fatalf("wrong release %+v", ps)
	}
	if resolves, probes := counts(h); resolves != 1 || probes != 1 {
		t.Fatalf("warm miss across profile change: resolves=%d probes=%d", resolves, probes)
	}
}

// #2: a warm release that violates the Play-time cap is discarded.
func TestWarmDiscardedWhenTooTallForPlayCaps(t *testing.T) {
	rel := mkv("r1", 4<<30, 90*time.Minute)
	rel.Height = 2160
	h := newHarness(t, []*fakeRelease{rel}, []string{"r1"})
	detailCaps := defaultCaps("client")
	detailCaps.MaxHeight = 2160
	detailCaps.VideoCodecs = []string{"h264", "hevc"}
	if !h.m.Prewarm(context.Background(), owner, movieKey, detailCaps, core.PrewarmOptions{Reason: core.PrewarmDetail}) {
		t.Fatal("warm skipped")
	}
	waitWarm(t, h, owner.ID, "client", movieKey)

	playCaps := defaultCaps("client") // 1080 cap: warm 2160p release rejected
	if _, err := h.m.Prepare(context.Background(), owner, movieKey, playCaps); err != nil {
		t.Fatal(err)
	}
	if resolves, probes := counts(h); resolves != 2 || probes != 2 {
		t.Fatalf("unacceptable warm was reused: resolves=%d probes=%d", resolves, probes)
	}
}

// #2: after a warm detail page, Prepare makes no resolver/probe calls and
// does not pay their latency.
func TestInstantPrepareAfterWarm(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("r1", 2<<30, 90*time.Minute)}, []string{"r1"})
	caps := defaultCaps("client")
	if !h.m.Prewarm(context.Background(), owner, movieKey, caps, core.PrewarmOptions{Reason: core.PrewarmDetail}) {
		t.Fatal("warm skipped")
	}
	waitWarm(t, h, owner.ID, "client", movieKey)
	resolves0, probes0 := counts(h)

	ps, err := h.m.Prepare(context.Background(), owner, movieKey, caps)
	if err != nil {
		t.Fatal(err)
	}
	if ps.Resolution.Release.ID != "r1" {
		t.Fatalf("wrong release %+v", ps)
	}
	if resolves, probes := counts(h); resolves != resolves0 || probes != probes0 {
		t.Fatalf("warm Prepare called backends: resolves %d->%d probes %d->%d", resolves0, resolves, probes0, probes)
	}
}

// #2 shared contract: trailer/post-play prewarm runs during playback with
// a big clamped prefetch, while a detail warm is still blocked.
func TestPrewarmTrailerDuringPlayback(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("r1", 2<<30, 90*time.Minute)}, []string{"r1"})
	caps := defaultCaps("client")
	h.prepare(owner, movieKey, "client") // something is playing

	if h.m.Prewarm(context.Background(), owner, movie3, caps, core.PrewarmOptions{Reason: core.PrewarmDetail}) {
		t.Fatal("detail warm ran during playback")
	}
	// Another viewer opening a title page still warms it: only the
	// viewer's own playback holds a detail warm back.
	if !h.m.Prewarm(context.Background(), friend, movie3, defaultCaps("f2"), core.PrewarmOptions{Reason: core.PrewarmDetail}) {
		t.Fatal("another viewer's detail warm skipped while the owner plays")
	}
	waitWarm(t, h, friend.ID, "f2", movie3)
	// Other speculative warm-ups still wait for the playback to end.
	if h.m.Prewarm(context.Background(), friend, movie2, defaultCaps("f3"), core.PrewarmOptions{Reason: core.PrewarmBrowse}) {
		t.Fatal("browse warm ran during another viewer's playback")
	}
	if !h.m.Prewarm(context.Background(), owner, movie2, caps, core.PrewarmOptions{Reason: core.PrewarmTrailer, DuringPlayback: true}) {
		t.Fatal("trailer warm skipped during playback")
	}
	waitWarm(t, h, owner.ID, "client", movie2)

	if !h.m.Prewarm(context.Background(), friend, movie2, defaultCaps("f1"), core.PrewarmOptions{
		Reason: core.PrewarmPostPlay, DuringPlayback: true, PrefetchBytes: 1 << 30,
	}) {
		t.Fatal("postplay warm skipped")
	}
	waitWarm(t, h, friend.ID, "f1", movie2)

	// Prefetches complete after publish; wait for both background calls.
	deadline := time.Now().Add(2 * time.Second)
	for {
		h.engine.mu.Lock()
		n := len(h.engine.prefetch)
		h.engine.mu.Unlock()
		if n >= 3 || time.Now().After(deadline) {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.engine.mu.Lock()
	prefetch := append([]prefetchCall(nil), h.engine.prefetch...)
	h.engine.mu.Unlock()
	var lengths []int64
	for _, p := range prefetch {
		// The friend's detail warm makes its own opening prefetch.
		if p.Length == 48<<20 || p.Length == 64<<20 {
			lengths = append(lengths, p.Length)
		}
	}
	if len(lengths) != 2 || !((lengths[0] == 48<<20 && lengths[1] == 64<<20) || (lengths[0] == 64<<20 && lengths[1] == 48<<20)) {
		t.Fatalf("prefetch lengths = %v, want 48MiB and 64MiB(clamped) in either order", lengths)
	}
	// The trailer-warmed title then prepares without new backend calls.
	resolves0, probes0 := counts(h)
	ps, err := h.m.Prepare(context.Background(), owner, movie2, caps)
	if err != nil {
		t.Fatal(err)
	}
	if ps.Resolution.Release.ID != "r1" {
		t.Fatalf("wrong release %+v", ps)
	}
	if resolves, probes := counts(h); resolves != resolves0 || probes != probes0 {
		t.Fatalf("post-warm Prepare called backends: %d->%d, %d->%d", resolves0, resolves, probes0, probes)
	}
}

func TestSpeculativePrewarmsCannotConsumeDetailRateBudget(t *testing.T) {
	h := newHarness(t, nil, nil)
	caps := defaultCaps("c1")
	for i := int64(100); i < 106; i++ {
		key := core.RatingKey(i)
		if !h.m.Prewarm(context.Background(), owner, key, caps, core.PrewarmOptions{Reason: core.PrewarmTrailer, DuringPlayback: true}) {
			t.Fatalf("speculative request %d was unexpectedly rejected", i)
		}
		deadline := time.Now().Add(time.Second)
		for {
			h.m.mu.Lock()
			pending := h.m.warm[identity{userID: owner.ID, clientID: caps.ClientID, key: key}] != nil
			h.m.mu.Unlock()
			if !pending {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("failed speculative warm did not drain")
			}
			time.Sleep(time.Millisecond)
		}
	}
	if !h.m.Prewarm(context.Background(), owner, 200, caps, core.PrewarmOptions{Reason: core.PrewarmDetail}) {
		t.Fatal("six trailer prewarms exhausted the detail-page rate budget")
	}
}

// Shared contract: PrepareVariant resolves the picked release and
// replaces a session on a different one.
func TestPrepareVariantPicksAndReplaces(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute), mkv("B", 20000, time.Minute)}, []string{"A", "B"})
	caps := defaultCaps("c1")

	ps, err := h.m.PrepareVariant(context.Background(), owner, movieKey, caps, "B")
	if err != nil {
		t.Fatal(err)
	}
	if ps.Resolution.Release.ID != "B" {
		t.Fatalf("variant got %s", ps.Resolution.Release.ID)
	}
	h.resolver.mu.Lock()
	prefers := append([]string(nil), h.resolver.prefers...)
	h.resolver.mu.Unlock()
	if len(prefers) == 0 || prefers[0] != "B" {
		t.Fatalf("Prefer not passed to resolver: %v", prefers)
	}
	// Same pick again reuses the session.
	ps2, err := h.m.PrepareVariant(context.Background(), owner, movieKey, caps, "B")
	if err != nil || ps2.ID != ps.ID {
		t.Fatalf("same variant not reused: %v %v", ps2, err)
	}
	// A different pick replaces it.
	ps3, err := h.m.PrepareVariant(context.Background(), owner, movieKey, caps, "A")
	if err != nil {
		t.Fatal(err)
	}
	if ps3.ID == ps.ID || ps3.Resolution.Release.ID != "A" {
		t.Fatalf("variant not replaced: %+v", ps3)
	}
	if _, ok := h.m.Session(ps.ID); ok {
		t.Fatal("replaced session still live")
	}
}

func TestConcurrentPrepareVariantsDoNotLeaveDuplicateSessions(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute), mkv("B", 20000, time.Minute)}, []string{"A", "B"})
	h.resolver.delay = 100 * time.Millisecond // let the distinct preference flights overlap
	caps := defaultCaps("c1")
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			id := "A"
			if i%2 == 1 {
				id = "B"
			}
			_, _ = h.m.PrepareVariant(context.Background(), owner, movieKey, caps, id)
		}(i)
	}
	close(start)
	wg.Wait()
	h.m.mu.Lock()
	n := len(h.m.sessions)
	h.m.mu.Unlock()
	if n != 1 {
		t.Fatalf("concurrent version picks left %d sessions, want one", n)
	}
}

// Shared contract: a warm entry for another release is not consumed by a
// variant Prepare.
func TestPrepareVariantIgnoresWarmOfOtherRelease(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("A", 2<<30, 90*time.Minute), mkv("B", 2<<30, 90*time.Minute)}, []string{"A", "B"})
	caps := defaultCaps("c1")
	if !h.m.Prewarm(context.Background(), owner, movieKey, caps, core.PrewarmOptions{Reason: core.PrewarmDetail}) {
		t.Fatal("warm skipped")
	}
	waitWarm(t, h, owner.ID, "c1", movieKey) // warms A (rank 1)

	ps, err := h.m.PrepareVariant(context.Background(), owner, movieKey, caps, "B")
	if err != nil {
		t.Fatal(err)
	}
	if ps.Resolution.Release.ID != "B" {
		t.Fatalf("variant consumed warm A: %+v", ps)
	}
	h.m.mu.Lock()
	_, warmKept := h.m.warm[identity{userID: owner.ID, clientID: "c1", key: movieKey}]
	h.m.mu.Unlock()
	if !warmKept {
		t.Fatal("warm entry for A was consumed by variant B")
	}
}

// #5: with NZB fetching available, an exact-size repost is opened before
// a higher-ranked mismatched candidate.
func TestDirectFailoverSameSizeNeedsNewDecision(t *testing.T) {
	a := mkv("A", 200000, 100*time.Second)
	a.setFail(120000, 130000, nil)
	h := newHarness(t, []*fakeRelease{a, mkv("B", 400000, 100*time.Second), mkv("C", 200000, 100*time.Second)}, []string{"A", "B", "C"})
	for i, size := range []int64{200000, 400000, 200000} {
		h.resolver.candidates[i].Size = size
	}
	h.m.deps.FetchNZB = func(ctx context.Context, r core.Release) ([]byte, error) {
		return []byte("nzb-" + r.ID), nil
	}
	ps := h.prepare(owner, movieKey, "c1")
	srv := directPlayServer(t, h.m, ps.ID)
	_, body, err := get(t, srv.URL, nil)
	if err == nil || len(body) != int(a.FailFrom) {
		t.Fatalf("first response: bytes=%d err=%v", len(body), err)
	}
	st, _ := h.m.Session(ps.ID)
	if st.Resolution.Release.ID != "C" {
		t.Fatalf("exact-size repost not chosen: %+v", st)
	}
	if !st.RequiresRemux {
		t.Fatal("different bytes require a new remux decision even at equal size")
	}
	h.engine.mu.Lock()
	opens := append([]string(nil), h.engine.opens...)
	h.engine.mu.Unlock()
	if len(opens) < 2 || opens[1] != "C" {
		t.Fatalf("same-size candidate was not considered first: %v", opens)
	}

	// The old URL retains its identity; C requires a new decision.
	resp, body2, err := get(t, srv.URL, nil)
	if err != nil || resp.StatusCode != http.StatusConflict {
		t.Fatalf("re-request from C: %d %v len=%d", resp.StatusCode, err, len(body2))
	}
}

// #5: SetDecision(remux) satisfies a pending remux requirement.
func TestRequiresRemuxClearedByRemuxDecision(t *testing.T) {
	a := mkv("A", 200000, 100*time.Second)
	a.setFail(120000, 130000, nil)
	h := newHarness(t, []*fakeRelease{a, mkv("B", 400000, 100*time.Second)}, []string{"A", "B"})
	ps := h.prepare(owner, movieKey, "c1")
	srv := directPlayServer(t, h.m, ps.ID)
	if _, _, err := get(t, srv.URL, nil); err == nil {
		t.Fatal("expected response to end")
	}
	if !h.m.RequiresRemux(ps.ID) {
		t.Fatal("remux not required after mismatched swap")
	}
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true})
	if h.m.RequiresRemux(ps.ID) {
		t.Fatal("remux decision did not clear the flag")
	}
}

type fakeAligner struct {
	mapped time.Duration
	ok     bool
	delay  time.Duration
	calls  int
}

func (f *fakeAligner) AlignTime(ctx context.Context, req core.AlignRequest, at time.Duration) (time.Duration, bool) {
	f.calls++
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return 0, false
		}
	}
	return f.mapped, f.ok
}

// Shared contract: failover maps through TimelineAligner when wired, and
// falls back to duration alignment on a miss or timeout.
func TestFailoverUsesTimelineAligner(t *testing.T) {
	run := func(t *testing.T, aligner *fakeAligner) time.Duration {
		h := newHarness(t, []*fakeRelease{mkv("A", 100000, 100*time.Second), mkv("B", 100000, 100*time.Second)}, []string{"A", "B"})
		h.m.deps.Aligner = aligner
		ps := h.prepare(owner, movieKey, "c1")
		hls := h.tr.addHLS(ps.ID)
		if _, err := h.m.Failover(context.Background(), ps.ID, 30*time.Second); err != nil {
			t.Fatal(err)
		}
		select {
		case sw := <-hls.swapC:
			return sw.At
		default:
			t.Fatal("no HLS swap")
			return 0
		}
	}
	if got := run(t, &fakeAligner{mapped: 25 * time.Second, ok: true}); got != 25*time.Second {
		t.Fatalf("aligned swap at %v, want 25s", got)
	}
	if got := run(t, &fakeAligner{ok: false}); got != 30*time.Second {
		t.Fatalf("miss fallback at %v, want 30s", got)
	}
	if got := run(t, &fakeAligner{mapped: 5 * time.Second, ok: true, delay: 2 * time.Second}); got != 30*time.Second {
		t.Fatalf("timeout fallback at %v, want 30s", got)
	}
}

// ---------------------------------------------------------------------------
// #28 speed-coupled down-failover

func speedOpts(o *Options) {
	o.SpeedGrace = time.Second
	o.SpeedSlowChecks = 2
	o.SpeedCheckInterval = time.Hour // tests drive checkSpeeds directly
	o.SpeedThreshold = 0.8
}

func feedFetches(s *session, chunks, chunkBytes int, each time.Duration, now time.Time) {
	for i := 0; i < chunks; i++ {
		s.noteFetch(chunkBytes, each, now)
	}
}

type adaptiveDownFailoverHLS struct {
	*fakeHLS
	cappedInput string
	capKbps     int
	failed      bool
}

func (h *adaptiveDownFailoverHLS) CapAdaptiveBitrate(input string, kbps int) (core.Decision, error) {
	h.cappedInput, h.capKbps = input, kbps
	return core.Decision{Kind: core.DecisionTranscode}, nil
}

func (h *adaptiveDownFailoverHLS) RecoveryBuffer() core.RecoveryBuffer { return core.RecoveryBuffer{} }
func (h *adaptiveDownFailoverHLS) FailPlaybackStart()                  { h.failed = true }

func TestDownFailoverTriggersOnSlowSource(t *testing.T) {
	t.Run("automatic", func(t *testing.T) { testDownFailoverSlowStart(t, core.SourceBindingAuto) })
	t.Run("remembered", func(t *testing.T) { testDownFailoverSlowStart(t, core.SourceBindingRemembered) })
	t.Run("viewer choice", func(t *testing.T) { testDownFailoverSlowStart(t, core.SourceBindingExplicit) })
}

func testDownFailoverSlowStart(t *testing.T, binding core.SourceBinding) {
	h := newHarness(t, []*fakeRelease{
		mkv("A", 80_000_000, 100*time.Second),       // 6.4 Mbps
		mkv("Lighter", 60_000_000, 100*time.Second), // Still needs 600 KB/s.
		mkv("B", 10_000_000, 100*time.Second),       // Fits with headroom.
	}, []string{"A", "Lighter", "B"}, func(h *harness, o *Options) { speedOpts(o) })
	ps := h.prepare(owner, movieKey, "c1")
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux, VideoCopy: true, AudioCopy: true})
	hls := &adaptiveDownFailoverHLS{fakeHLS: h.tr.addHLS(ps.ID)}
	h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return hls, true }
	s := h.m.lookup(ps.ID)
	if binding != core.SourceBindingAuto {
		s.mu.Lock()
		s.exact, s.prefer, s.binding = true, "A", binding
		s.mu.Unlock()
	}
	stopped := make(chan struct{}, 1)
	defer h.m.Subscribe(func(event Event) {
		if event.Kind == "stop" {
			stopped <- struct{}{}
		}
	})()

	h.clock.Advance(2 * time.Second) // past the grace period
	// ~327 KB/s of fetch against an 800 KB/s media rate.
	feedFetches(s, 10, 64<<10, 200*time.Millisecond, h.clock.Now())

	h.m.checkSpeeds() // hysteresis: first slow check only counts
	select {
	case <-hls.swapC:
		t.Fatal("swapped on first slow check")
	default:
	}
	h.clock.Advance(time.Second)
	feedFetches(s, 1, 64<<10, 200*time.Millisecond, h.clock.Now())
	h.m.checkSpeeds()
	if binding == core.SourceBindingExplicit {
		select {
		case <-stopped:
		case <-hls.swapC:
			t.Fatal("swapped the version the viewer chose")
		case <-time.After(3 * time.Second):
			t.Fatal("playback did not stop")
		}
		if !hls.failed {
			t.Fatal("the chosen source must receive a playback error without a swap")
		}
		return
	}
	select {
	case <-hls.swapC:
	case <-time.After(3 * time.Second):
		t.Fatal("down-failover did not swap the HLS input")
	}
	if err := lock(t.Context(), s.failSem); err != nil {
		t.Fatal(err)
	}
	unlock(s.failSem)
	st, _ := h.m.Session(ps.ID)
	if st.Resolution.Release.ID != "B" || st.DownFailovers != 1 || st.Failovers != 1 {
		t.Fatalf("down-failover state: %+v", st)
	}
	if hls.capKbps <= 0 || hls.cappedInput != h.m.urlFor(s.current()) {
		t.Fatal("down-failover did not cap the adaptive master on the replacement generation")
	}
	if h.resolver.isBad("A") {
		t.Fatal("slow release marked bad")
	}
}

func TestDownFailoverSkipsFastSourceAndGraceAndUnsafe(t *testing.T) {
	for _, mode := range []string{"cold read", "cached delivery", "comfortable buffer"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t, []*fakeRelease{mkv("A", 80_000_000, 100*time.Second), mkv("B", 10_000_000, 100*time.Second)}, []string{"A", "B"}, func(h *harness, o *Options) { speedOpts(o) })
			ps := h.prepare(owner, movieKey, "evidence")
			s := h.m.lookup(ps.ID)
			f := &repairHLS{fakeHLS: h.tr.addHLS(ps.ID), buffer: core.RecoveryBuffer{Position: time.Second, ReadyUntil: 2 * time.Second}}
			if mode == "comfortable buffer" {
				f.buffer.ReadyUntil = 61 * time.Second
			}
			h.m.deps.HLSLookup = func(string) (core.HLSSession, bool) { return f, true }
			h.clock.Advance(30 * time.Second)
			s.noteFetch(1<<20, 2400*time.Millisecond, h.clock.Now())
			if mode == "cached delivery" {
				feedFetches(s, 20, 1<<20, time.Microsecond, h.clock.Now())
			}
			if mode == "comfortable buffer" {
				feedFetches(s, 10, 64<<10, 200*time.Millisecond, h.clock.Now())
			}
			for range 4 {
				h.m.checkSpeeds()
			}
			if s.current().backgroundFailover.Load() {
				t.Fatal("unnecessary down-failover started")
			}
			// A forbidden switch is scheduled asynchronously. Joining the manager's
			// work via Close makes this assertion deterministic.
			h.m.Close()
			select {
			case <-f.swapC:
				t.Fatal("insufficient evidence or buffered source switched")
			default:
			}
		})
	}
	t.Run("fast", func(t *testing.T) {
		h := newHarness(t, []*fakeRelease{mkv("A", 80_000_000, 100*time.Second), mkv("B", 10_000_000, 100*time.Second)}, []string{"A", "B"},
			func(h *harness, o *Options) { speedOpts(o) })
		ps := h.prepare(owner, movieKey, "c1")
		h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux})
		h.tr.addHLS(ps.ID)
		h.clock.Advance(2 * time.Second)
		feedFetches(h.m.lookup(ps.ID), 10, 1<<20, 100*time.Millisecond, h.clock.Now()) // 10 MiB/s
		h.m.checkSpeeds()
		h.m.checkSpeeds()
		if st, _ := h.m.Session(ps.ID); st.Resolution.Release.ID != "A" || st.DownFailovers != 0 {
			t.Fatalf("fast source down-failed: %+v", st)
		}
	})
	t.Run("grace", func(t *testing.T) {
		h := newHarness(t, []*fakeRelease{mkv("A", 80_000_000, 100*time.Second), mkv("B", 10_000_000, 100*time.Second)}, []string{"A", "B"},
			func(h *harness, o *Options) { speedOpts(o) })
		ps := h.prepare(owner, movieKey, "c1")
		h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux})
		h.tr.addHLS(ps.ID)
		// No clock advance: still in the start grace period.
		feedFetches(h.m.lookup(ps.ID), 10, 64<<10, 200*time.Millisecond, h.clock.Now())
		h.m.checkSpeeds()
		h.m.checkSpeeds()
		if st, _ := h.m.Session(ps.ID); st.Resolution.Release.ID != "A" {
			t.Fatalf("down-failed during grace: %+v", st)
		}
	})
	t.Run("no safe swap path", func(t *testing.T) {
		h := newHarness(t, []*fakeRelease{mkv("A", 80_000_000, 100*time.Second), mkv("B", 10_000_000, 100*time.Second)}, []string{"A", "B"},
			func(h *harness, o *Options) { speedOpts(o) })
		ps := h.prepare(owner, movieKey, "c1")
		// No decision recorded and no HLS session: nothing safe to swap.
		h.clock.Advance(2 * time.Second)
		feedFetches(h.m.lookup(ps.ID), 10, 64<<10, 200*time.Millisecond, h.clock.Now())
		h.m.checkSpeeds()
		h.m.checkSpeeds()
		if st, _ := h.m.Session(ps.ID); st.Resolution.Release.ID != "A" || st.DownFailovers != 0 {
			t.Fatalf("unsafe down-failover happened: %+v", st)
		}
	})
	t.Run("direct play moves to remux", func(t *testing.T) {
		h := newHarness(t, []*fakeRelease{mkv("A", 80_000_000, 100*time.Second), mkv("B", 10_000_000, 100*time.Second)}, []string{"A", "B"},
			func(h *harness, o *Options) { speedOpts(o) })
		ps := h.prepare(owner, movieKey, "c1")
		h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionDirectPlay})
		h.clock.Advance(2 * time.Second)
		feedFetches(h.m.lookup(ps.ID), 10, 64<<10, 200*time.Millisecond, h.clock.Now())
		h.m.checkSpeeds()
		h.clock.Advance(time.Second)
		feedFetches(h.m.lookup(ps.ID), 1, 64<<10, 200*time.Millisecond, h.clock.Now())
		h.m.checkSpeeds()
		deadline := time.Now().Add(3 * time.Second)
		for {
			st, _ := h.m.Session(ps.ID)
			if st != nil && st.Resolution.Release.ID == "B" {
				if !st.RequiresRemux || st.DownFailovers != 1 {
					t.Fatalf("direct down-failover state: %+v", st)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("direct down-failover did not swap: %+v", st)
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
}

// #28 end to end: a throttled fake source produces the fetch evidence
// through real reads, then the monitor swaps releases.
func TestDownFailoverFromThrottledReads(t *testing.T) {
	slow := mkv("A", 200_000_000, 100*time.Second) // 2 MB/s media rate
	slow.ReadDelay = 200 * time.Millisecond        // per 64 KiB chunk: ~327 KB/s
	h := newHarness(t, []*fakeRelease{slow, mkv("B", 10_000_000, 100*time.Second)}, []string{"A", "B"},
		func(h *harness, o *Options) { speedOpts(o); o.ChunkSize = 64 << 10 })
	ps := h.prepare(owner, movieKey, "c1")
	h.m.SetDecision(ps.ID, core.Decision{Kind: core.DecisionRemux})
	hls := h.tr.addHLS(ps.ID)
	srv := directPlayServer(t, h.m, ps.ID)
	if _, _, err := get(t, srv.URL, map[string]string{"Range": "bytes=0-524287"}); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(2 * time.Second)
	h.m.checkSpeeds()
	if _, _, err := get(t, srv.URL, map[string]string{"Range": "bytes=524288-1048575"}); err != nil {
		t.Fatal(err)
	}
	h.m.checkSpeeds()
	select {
	case <-hls.swapC:
	case <-time.After(3 * time.Second):
		st, _ := h.m.Session(ps.ID)
		t.Fatalf("throttled source did not down-fail over: %+v", st)
	}
	// The fake's notification is emitted inside SwapInput. The replacement
	// becomes current after that call completes, while failSem remains held.
	s := h.m.lookup(ps.ID)
	if err := lock(t.Context(), s.failSem); err != nil {
		t.Fatal(err)
	}
	unlock(s.failSem)
	if st, _ := h.m.Session(ps.ID); st.Resolution.Release.ID != "B" {
		t.Fatalf("wrong release after throttled down-failover: %+v", st)
	}
}

// ---------------------------------------------------------------------------
// #6 keyframe publication

func TestKeyframesPublishedInBackground(t *testing.T) {
	b, want := indexedMKV()
	rel := &fakeRelease{ID: "K", Name: "K.mkv", Size: int64(len(b)), Duration: 10 * time.Second, Content: b}
	h := newHarness(t, []*fakeRelease{rel}, []string{"K"})
	ps := h.prepare(owner, movieKey, "c1")
	s := h.m.lookup(ps.ID)
	g := s.current()
	<-g.indexReady
	st, _ := h.m.Session(ps.ID)
	if st == nil || len(st.Info.Keyframes) != len(want) {
		t.Fatalf("keyframes were not published: %+v", st)
	}
	for i, p := range want {
		if st.Info.Keyframes[i].Offset != p.Offset || st.Info.Keyframes[i].Time != p.Time {
			t.Fatalf("keyframe %d = %+v, want %+v", i, st.Info.Keyframes[i], p)
		}
	}
	// The virtual TimeMap uses them too.
	s.mu.Lock()
	pts := s.virtual.Points
	s.mu.Unlock()
	if len(pts) != len(want) {
		t.Fatalf("virtual points = %v", pts)
	}
	// The index fill and the initial resume save can finish in either order.
	g.fills.Wait()
	h.m.waitResumeSaves()
	rp, err := h.m.ResumePoint(t.Context(), owner.ID, movieKey)
	if err != nil || rp == nil || len(rp.Keyframes) != len(want) {
		t.Fatalf("resume keyframe index = %+v, %v", rp, err)
	}
	for i, p := range want {
		if rp.Keyframes[i].Offset != p.Offset || rp.Keyframes[i].Time != p.Time {
			t.Fatalf("resume keyframe %d = %+v, want %+v", i, rp.Keyframes[i], p)
		}
	}
	// Callers receive snapshots; mutating one must not corrupt the published
	// index used by later timeline mapping or snapshots.
	st, _ = h.m.Session(ps.ID)
	st.Info.Keyframes[0].Offset = -1
	st2, _ := h.m.Session(ps.ID)
	if st2.Info.Keyframes[0].Offset != want[0].Offset {
		t.Fatalf("snapshot mutation changed published index: %+v", st2.Info.Keyframes)
	}
}

func TestKeyframeOffsetAtSnapsToKeyframe(t *testing.T) {
	m := TimeMap{Size: 1000, Duration: 100 * time.Second, Points: []IndexPoint{{0, 0, 0}, {500, 20 * time.Second, 0}, {900, 80 * time.Second, 0}}}
	if got := m.KeyframeOffsetAt(50 * time.Second); got != 500 {
		t.Fatalf("snap = %d, want 500", got)
	}
	if got := m.KeyframeOffsetAt(10 * time.Second); got != 0 {
		t.Fatalf("snap before first point = %d, want 0", got)
	}
	plain := TimeMap{Size: 1000, Duration: 100 * time.Second}
	if got := plain.KeyframeOffsetAt(50 * time.Second); got != 500 {
		t.Fatalf("no-index snap = %d, want CBR 500", got)
	}
	info := core.MediaInfo{Size: 1000, Duration: 100 * time.Second, Keyframes: []core.KeyframePoint{{Offset: 500, Time: 20 * time.Second}}}
	if tm := TimeMapFor(info); tm.KeyframeOffsetAt(30*time.Second) != 500 {
		t.Fatalf("TimeMapFor lost keyframes: %+v", tm)
	}
}

func TestWarmCachesKeyframes(t *testing.T) {
	b, want := indexedMKV()
	rel := &fakeRelease{ID: "K", Name: "K.mkv", Size: int64(len(b)), Duration: 10 * time.Second, Content: b}
	h := newHarness(t, []*fakeRelease{rel}, []string{"K"})
	// The synthetic file is far smaller than any real release; drop the
	// profile's size floor so warm-acceptance checks the other rules.
	profile := config.DefaultQuality().Profiles[1]
	profile.MinSizeMBPerMin = 0
	h.m.deps.SelectProfile = func(core.ClientCaps, *core.User, string) core.QualityProfile { return profile }
	caps := defaultCaps("c1")
	if !h.m.Prewarm(context.Background(), owner, movieKey, caps, core.PrewarmOptions{Reason: core.PrewarmDetail}) {
		t.Fatal("warm skipped")
	}
	waitWarm(t, h, owner.ID, "c1", movieKey)
	// Readiness no longer waits for an optional seek index. Once it has
	// finished in the background, later Play should reuse it too.
	deadline := time.Now().Add(time.Second)
	for {
		h.m.mu.Lock()
		entry := h.m.warm[identity{userID: owner.ID, clientID: caps.ClientID, key: movieKey}]
		ready := entry != nil && entry.probe != nil && len(entry.probe.points) == len(want)
		h.m.mu.Unlock()
		if ready {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("warm keyframe cache never filled")
		}
		time.Sleep(time.Millisecond)
	}
	ps, err := h.m.Prepare(context.Background(), owner, movieKey, caps)
	if err != nil {
		t.Fatal(err)
	}
	if len(ps.Info.Keyframes) != len(want) {
		t.Fatalf("warm keyframes missing on Prepare: %+v", ps.Info.Keyframes)
	}
}

func TestBlockedWarmAndPersistedResumeResolveAgain(t *testing.T) {
	ctx := context.Background()
	h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute), mkv("B", 10000, time.Minute)}, []string{"A", "B"})
	ps := h.prepare(owner, movieKey, "first")
	h.m.Stop(ps.ID)
	if !h.m.Prewarm(ctx, owner, movieKey, defaultCaps("warm"), core.PrewarmOptions{Reason: core.PrewarmDetail}) {
		t.Fatal("warm skipped")
	}
	waitWarm(t, h, owner.ID, "warm", movieKey)
	if err := h.resolver.MarkBad(ctx, "A", "owner"); err != nil {
		t.Fatal(err)
	}
	if p, err := h.m.ResumePoint(ctx, owner.ID, movieKey); err != nil || p != nil {
		t.Fatalf("blocked resume point: %v %v", p, err)
	}
	ps = h.prepare(owner, movieKey, "warm")
	if ps.Resolution.Release.ID != "B" {
		t.Fatalf("blocked warm reused: %s", ps.Resolution.Release.ID)
	}
	h.m.Stop(ps.ID)
}
