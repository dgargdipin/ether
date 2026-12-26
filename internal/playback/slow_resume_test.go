package playback

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type slowMemoryResolver struct {
	core.Resolver
	mu           sync.Mutex
	slow         map[string]bool
	slowObs      []string
	recoveredObs []string
}

func newSlowMemoryResolver(base core.Resolver) *slowMemoryResolver {
	return &slowMemoryResolver{
		Resolver: base,
		slow:     map[string]bool{},
	}
}

func (r *slowMemoryResolver) ObserveSlowPlaybackSource(_ core.RatingKey, rel core.Release) {
	r.mu.Lock()
	r.slow[rel.ID] = true
	r.slowObs = append(r.slowObs, rel.ID)
	r.mu.Unlock()
}

func (r *slowMemoryResolver) ObserveRecoveredPlaybackSource(_ core.RatingKey, rel core.Release) {
	r.mu.Lock()
	delete(r.slow, rel.ID)
	r.recoveredObs = append(r.recoveredObs, rel.ID)
	r.mu.Unlock()
}

func (r *slowMemoryResolver) PlaybackSourceWasSlow(_ context.Context, _ core.RatingKey, rel core.Release) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.slow[rel.ID]
}

func (r *slowMemoryResolver) setSlow(id string, slow bool) {
	r.mu.Lock()
	if slow {
		r.slow[id] = true
	} else {
		delete(r.slow, id)
	}
	r.mu.Unlock()
}

func (r *slowMemoryResolver) counts() (slowCount, recoveredCount int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.slowObs), len(r.recoveredObs)
}

func TestSlowVerdictRequiresWaitingEvidenceAndBurstClearsIt(t *testing.T) {
	// Media rate is 800_000 B/s (6.4 Mbps).
	h := newHarness(t, []*fakeRelease{
		mkv("A", 80_000_000, 100*time.Second),
		mkv("B", 10_000_000, 100*time.Second),
	}, []string{"A", "B"}, func(h *harness, o *Options) {
		o.SpeedCheckInterval = time.Hour
		o.SpeedGrace = 6 * time.Second
		o.SpeedSlowChecks = 2
		// This test is about the persisted slow verdict, not adaptation:
		// disabling down-failover keeps the blocked source serving so the
		// later burst can prove its recovery on the same generation.
		o.MaxDownFailovers = -1
	})
	mem := newSlowMemoryResolver(h.m.deps.Resolver)
	h.m.deps.Resolver = mem

	ps := h.prepare(owner, movieKey, "direct-paced")
	s := h.m.lookup(ps.ID)
	g := s.current()
	select {
	case <-g.indexReady:
	case <-time.After(10 * time.Second):
		t.Fatal("index fill never finished")
	}
	s.mu.Lock()
	s.viewerState = "playing"
	// The phases below are steady playback after the first picture, not
	// startup: without a picture/startupReady, checkSpeed routes a blocked
	// read to startup-starvation recovery and never reaches the slow
	// verdict this test is about.
	s.startupReady = true
	s.exp.pictureAt = h.clock.Now()
	s.mu.Unlock()
	// A Prepare on its own never serves bytes, so the session has no
	// direct-play decision yet and checkSpeed bails out before sampling.
	// Serving bytes is what marks it in production.
	s.markDirectPlay()

	src := &controlledDeliverySource{MediaSource: g.src}
	g.src = src

	// 1. Consumer-paced direct-play reads below mediaBps (400 KB/s < 800 KB/s)
	// with no blocked reads, no stalls, and no draining buffer must never record
	// a slow verdict or trigger rememberedSourceSlow via throughputSamples.
	src.set(core.SourceDelivery{Bytes: 0, Fetches: 0, Busy: 0, Parallel: 4, InFlight: 0})
	s.recordDelivery(src.SourceDelivery(), h.clock.Now())
	h.clock.Advance(8 * time.Second)
	for i := range 6 {
		h.clock.Advance(time.Second)
		s.noteFetch(200_000, 500*time.Millisecond, h.clock.Now())
		src.set(core.SourceDelivery{
			Bytes:    int64(i+1) * 200_000,
			Fetches:  int64(i + 1),
			Busy:     time.Duration(i+1) * 500 * time.Millisecond,
			Parallel: 4,
			InFlight: 0,
		})
		h.m.checkSpeeds()
	}
	if slowN, _ := mem.counts(); slowN != 0 {
		t.Fatalf("consumer-paced reads recorded %d slow verdicts, want 0", slowN)
	}
	if h.m.rememberedSourceSlow(context.Background(), movieKey, core.Release{ID: "A", Protocol: core.ProtocolHTTP}) {
		t.Fatal("rate-only throughput sample caused rememberedSourceSlow without a slow verdict")
	}

	// 2. Real waiting on the source: an unanswered read blocked >= 6s records
	// ObserveSlowPlaybackSource once sustained across SpeedSlowChecks.
	endBlocked := g.reads.begin(h.clock.Now())
	// Sustain the checks at 6s and 7s blocked. At 8s a Usenet read with no
	// progress is a dead source and checkSpeed diverts to hard-stall
	// recovery instead of the slow verdict this phase is about.
	h.clock.Advance(6 * time.Second)
	h.m.checkSpeeds()
	h.clock.Advance(time.Second)
	h.m.checkSpeeds()
	endBlocked()

	if slowN, _ := mem.counts(); slowN != 1 || !mem.PlaybackSourceWasSlow(context.Background(), movieKey, core.Release{ID: "A"}) {
		t.Fatalf("blocked source read did not record slow verdict: slowObs=%d", slowN)
	}

	// 3. Steady 1x consumer-paced wall-clock playback (8 MB over 10s = 800 KB/s)
	// whose active fetch burst is fast (8 MB in 2s Busy = 4 MB/s >= 1.15x media)
	// proves source capacity recovered and clears the prior slow verdict.
	h.clock.Advance(25 * time.Second)
	baseBytes := int64(20_000_000)
	baseBusy := 5 * time.Second
	src.set(core.SourceDelivery{Bytes: baseBytes, Fetches: 20, Busy: baseBusy, Parallel: 4, InFlight: 0})
	s.recordDelivery(src.SourceDelivery(), h.clock.Now())
	h.clock.Advance(10 * time.Second)
	src.set(core.SourceDelivery{Bytes: baseBytes + 8_000_000, Fetches: 28, Busy: baseBusy + 2*time.Second, Parallel: 4, InFlight: 0})
	h.m.checkSpeeds()

	if _, recN := mem.counts(); recN != 1 || mem.PlaybackSourceWasSlow(context.Background(), movieKey, core.Release{ID: "A"}) {
		t.Fatalf("active burst throughput did not clear slow verdict: recoveredObs=%d stillSlow=%v",
			recN, mem.PlaybackSourceWasSlow(context.Background(), movieKey, core.Release{ID: "A"}))
	}
}

func TestResumeTriesSavedSourceFirstAndSetAsideSlowUsesDedicatedField(t *testing.T) {
	savedRel := mkv("SAVED", 80_000_000, 100*time.Second)
	altRel := mkv("ALT", 40_000_000, 100*time.Second)
	h := newHarness(t, []*fakeRelease{savedRel, altRel}, []string{"SAVED", "ALT"})
	mem := newSlowMemoryResolver(h.m.deps.Resolver)
	h.m.deps.Resolver = mem
	ctx := context.Background()
	title, err := h.catalog.Get(ctx, movieKey)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Viewer is resuming (ViewOffset > 0) with SAVED persisted in playback_resume,
	// and SAVED carries a slow verdict. Resume must still try SAVED first across
	// both AutomaticSourceMatchesPin and Prepare.
	caps := defaultCaps("resume-client")
	h.state.set(owner.ID, movieKey, 20*time.Minute)
	// Persist SAVED the way a played session does (Manager.Remember writes
	// the profile identity resumeResolution requires). The bare h.saveResume
	// helper leaves the profile blank, which resume loading deliberately
	// never matches, so it cannot set up a real saved resume source.
	if err := h.m.Remember(ctx, owner, movieKey, caps, &core.Resolution{Release: core.Release{ID: "SAVED"}, NZB: []byte("nzb-SAVED")}); err != nil {
		t.Fatal(err)
	}
	mem.setSlow("SAVED", true)
	if !h.m.AutomaticSourceMatchesPin(ctx, title, owner, caps, "SAVED") {
		t.Fatal("AutomaticSourceMatchesPin rejected viewer's saved resume source due to slow verdict")
	}
	ps := h.prepare(owner, movieKey, "resume-client")
	if ps.Resolution.Release.ID != "SAVED" {
		t.Fatalf("resume picked %s, want SAVED", ps.Resolution.Release.ID)
	}
	if calls := h.resolver.callCount(); calls != 0 {
		t.Fatalf("resume made %d resolver calls when saved source opened cleanly", calls)
	}
	h.m.Stop(ps.ID)

	// If SAVED genuinely fails on open during resume, failover moves to ALT.
	savedRel.OpenErr = errors.New("upstream 503")
	psFailover := h.prepare(owner, movieKey, "resume-failover")
	if psFailover.Resolution.Release.ID != "ALT" {
		t.Fatalf("resume failover picked %s, want ALT", psFailover.Resolution.Release.ID)
	}
	h.m.Stop(psFailover.ID)
	savedRel.OpenErr = nil

	// 2. Non-resume fresh play (ViewOffset == 0) with SAVED prepared warm and
	// later marked slow: AutomaticSourceMatchesPin returns false, and Prepare
	// sets SAVED aside via SetAsideSlow (not Exclude) without marking failover.
	h.state.set(owner.ID, movieKey, 0)
	h.m.mu.Lock()
	delete(h.m.openFailures, movieKey)
	h.m.mu.Unlock()

	// The failover play above remembered ALT as the serving source, so a
	// prewarm would reuse ALT. This phase needs SAVED itself prepared
	// warm: drop the remembered source so the prewarm resolves afresh
	// and takes SAVED, the resolver's first candidate.
	h.m.waitResumeSaves()
	if err := h.m.resume.delete(ctx, owner.ID, movieKey); err != nil {
		t.Fatal(err)
	}

	warmCaps := defaultCaps("warm-fresh")
	mem.setSlow("SAVED", false)
	if !h.m.Prewarm(ctx, owner, movieKey, warmCaps, core.PrewarmOptions{Reason: core.PrewarmDetail}) {
		t.Fatal("Prewarm skipped")
	}
	h.m.mu.Lock()
	we := h.m.warm[identity{userID: owner.ID, clientID: warmCaps.ClientID, key: movieKey}]
	h.m.mu.Unlock()
	select {
	case <-we.done:
	case <-time.After(2 * time.Second):
		t.Fatal("warm did not finish")
	}
	if we.res == nil || we.res.Release.ID != "SAVED" {
		t.Fatalf("warm prepared %v, want SAVED", we.res)
	}

	mem.setSlow("SAVED", true)
	if h.m.AutomaticSourceMatchesPin(ctx, title, owner, warmCaps, "SAVED") {
		t.Fatal("AutomaticSourceMatchesPin accepted slow source on fresh non-resume start")
	}

	beforeCalls := h.resolver.callCount()
	psFresh, err := h.m.Prepare(ctx, owner, movieKey, warmCaps)
	if err != nil {
		t.Fatal(err)
	}
	h.m.waitResumeSaves()
	if psFresh.Resolution.Release.ID != "ALT" {
		t.Fatalf("fresh play with slow prepared source picked %s, want ALT", psFresh.Resolution.Release.ID)
	}
	h.resolver.mu.Lock()
	afterCalls := h.resolver.calls
	var lastExclude, lastSetAside []string
	if afterCalls > beforeCalls {
		lastExclude = slices.Clone(h.resolver.excludes[afterCalls-1])
		lastSetAside = slices.Clone(h.resolver.setAsideSlow[afterCalls-1])
	}
	h.resolver.mu.Unlock()
	if afterCalls <= beforeCalls {
		t.Fatal("expected resolver call when setting aside slow prepared source")
	}
	if !slices.Contains(lastSetAside, "SAVED") {
		t.Fatalf("SetAsideSlow = %v, want SAVED", lastSetAside)
	}
	if slices.Contains(lastExclude, "SAVED") {
		t.Fatalf("Exclude = %v, must not report set-aside slow source as already tried", lastExclude)
	}
	if sFresh := h.m.lookup(psFresh.ID); sFresh != nil && sFresh.current().historyFailover {
		t.Fatal("set-aside slow replacement marked historyFailover=true without an open failure")
	}
	h.m.Stop(psFresh.ID)
}

func TestDiscPrewarmDoesNotOverwriteSavedResumeOrEmitLifecycle(t *testing.T) {
	savedRel := mkv("SAVED", 80_000_000, 100*time.Second)
	discRel := mkv("DISC", 40_000_000, 100*time.Second)
	h := newHarness(t, []*fakeRelease{savedRel, discRel}, []string{"SAVED", "DISC"})
	ctx := context.Background()

	h.state.set(owner.ID, movieKey, 25*time.Minute)
	h.saveResume(owner.ID, movieKey, "SAVED", savedRel.Size, h.clock.Now())

	var mu sync.Mutex
	var events []string
	unsub := h.m.Subscribe(func(e Event) {
		mu.Lock()
		events = append(events, e.Kind)
		mu.Unlock()
	})
	defer unsub()

	velaCaps := defaultCaps("vela-appletv")
	velaCaps.Protocol = "vela"
	ps, err := h.m.PrepareSurface(core.WithDiscPrewarm(ctx), owner, movieKey, velaCaps, "DISC", true)
	if err != nil {
		t.Fatal(err)
	}
	h.m.Stop(ps.ID)
	h.m.waitResumeSaves()

	rp, err := h.m.ResumePoint(ctx, owner.ID, movieKey)
	if err != nil {
		t.Fatal(err)
	}
	if rp == nil || rp.Release.ID != "SAVED" {
		t.Fatalf("disc prewarm overwrote saved resume point: got %+v, want SAVED", rp)
	}
	if h.cache.hasCause("DISC", core.CacheCausePlaying) {
		t.Fatal("disc prewarm recorded CacheCausePlaying provenance")
	}
	mu.Lock()
	gotEvents := slices.Clone(events)
	mu.Unlock()
	if slices.Contains(gotEvents, "start") || slices.Contains(gotEvents, "stop") {
		t.Fatalf("disc prewarm emitted playback lifecycle events: %v", gotEvents)
	}
}
