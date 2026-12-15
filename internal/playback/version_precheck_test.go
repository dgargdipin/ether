package playback

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
)

type precheckCall struct {
	key      core.RatingKey
	selector string
	offer    string
	limit    int
}

// precheckResolver is the harness resolver plus resolver.PrecheckVersions.
type precheckResolver struct {
	*fakeResolver
	calls chan precheckCall
}

func (r *precheckResolver) PrecheckVersions(_ context.Context, req core.ResolveRequest, selector string, offer core.Release, limit int) int {
	r.calls <- precheckCall{key: req.Title.Key, selector: selector, offer: offer.ID, limit: limit}
	return 1
}

func withPrecheckResolver(r **precheckResolver) harnessOpt {
	return func(h *harness, _ *Options) {
		*r = &precheckResolver{fakeResolver: h.resolver, calls: make(chan precheckCall, 8)}
		h.testResolver = *r
	}
}

func expectPrecheck(t *testing.T, r *precheckResolver) precheckCall {
	t.Helper()
	select {
	case c := <-r.calls:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("no version pre-check ran")
	}
	return precheckCall{}
}

func expectNoPrecheck(t *testing.T, r *precheckResolver) {
	t.Helper()
	select {
	case c := <-r.calls:
		t.Fatalf("unexpected version pre-check %+v", c)
	case <-time.After(100 * time.Millisecond):
	}
}

// An opened detail page pre-checks its filled version slots beside Auto's
// warm-up, at most detailVersionPrechecks of them and once per cooldown; a
// reopened page does not ask again.
func TestDetailWarmPrechecksVersionSlotsBounded(t *testing.T) {
	var pre *precheckResolver
	h := newHarness(t, []*fakeRelease{mkv("r1", 2<<30, 90*time.Minute)}, []string{"r1"}, withPrecheckResolver(&pre))
	caps := defaultCaps("slots-client")
	user := &core.User{ID: 41, Username: "slots"}
	if !h.m.Prewarm(context.Background(), user, movieKey, caps, core.PrewarmOptions{Reason: core.PrewarmDetail}) {
		t.Fatal("detail warm skipped")
	}
	c := expectPrecheck(t, pre)
	if c.key != movieKey || c.selector != "" || c.limit != detailVersionPrechecks {
		t.Fatalf("detail pre-check = %+v", c)
	}
	// The page is opened again: Auto's warm entry exists and the pre-check
	// is inside its cooldown.
	h.m.Prewarm(context.Background(), user, movieKey, caps, core.PrewarmOptions{Reason: core.PrewarmDetail})
	expectNoPrecheck(t, pre)
}

// Owners who turned detail warm-ups off get no pre-checks either.
func TestVersionPrecheckFollowsDetailWarmupSetting(t *testing.T) {
	var pre *precheckResolver
	off := func(h *harness, _ *Options) { h.cfg.Cache.DetailWarmup = "off" }
	h := newHarness(t, []*fakeRelease{mkv("r1", 2<<30, 90*time.Minute)}, []string{"r1"}, withPrecheckResolver(&pre), off)
	caps := defaultCaps("off-client")
	user := &core.User{ID: 42, Username: "off"}
	h.m.Prewarm(context.Background(), user, movieKey, caps, core.PrewarmOptions{Reason: core.PrewarmDetail})
	if h.m.PrecheckVersion(context.Background(), user, movieKey, caps, core.VersionSelectorPrefix+"eyJrIjoidGllciJ9", core.Release{}) {
		t.Fatal("pre-check scheduled with detail warm-ups off")
	}
	expectNoPrecheck(t, pre)
}

// A picked version's item read pre-checks that version only. It makes no
// warm entry (Auto's warm-up and Auto plays cannot take it), refuses Auto,
// series and plugin items, and a client reading items like a library sync.
func TestPickedVersionPrecheckMakesNoWarmEntryAndIsGated(t *testing.T) {
	var pre *precheckResolver
	h := newHarness(t, []*fakeRelease{mkv("r1", 2<<30, 90*time.Minute)}, []string{"r1"}, withPrecheckResolver(&pre))
	caps := defaultCaps("pick-client")
	user := &core.User{ID: 43, Username: "pick"}
	slot := core.VersionSelectorPrefix + "eyJrIjoidGllciJ9"
	ctx := context.Background()

	if h.m.PrecheckVersion(ctx, user, movieKey, caps, core.KindAutoVersionID, core.Release{}) || h.m.PrecheckVersion(ctx, user, movieKey, caps, "", core.Release{}) {
		t.Fatal("Auto was pre-checked as a picked version")
	}
	if h.m.PrecheckVersion(ctx, user, core.ShowKey(1396), caps, slot, core.Release{}) {
		t.Fatal("a series was pre-checked")
	}
	if !h.m.PrecheckVersion(ctx, user, movieKey, caps, slot, core.Release{ID: "r-slot"}) {
		t.Fatal("picked version not pre-checked")
	}
	c := expectPrecheck(t, pre)
	if c.key != movieKey || c.selector != slot || c.offer != "r-slot" || c.limit != 1 {
		t.Fatalf("picked pre-check = %+v", c)
	}
	h.m.mu.Lock()
	warm := len(h.m.warm)
	h.m.mu.Unlock()
	if warm != 0 {
		t.Fatalf("picked version pre-check made %d warm entries", warm)
	}
	if h.m.PrecheckVersion(ctx, user, movieKey, caps, slot, core.Release{ID: "r-slot"}) {
		t.Fatal("same pick pre-checked twice inside the cooldown")
	}

	crawler := defaultCaps("crawler-client")
	for i := range 10 {
		core.DetailBurst(user.ID, crawler.ClientID, core.MovieKey(int64(7000+i)))
	}
	if h.m.PrecheckVersion(ctx, user, movieKey, crawler, slot, core.Release{}) {
		t.Fatal("a library-sync client got a pre-check")
	}
	expectNoPrecheck(t, pre)
}

type warmRaceIndexer struct {
	reviewAudioIndexer
	searches atomic.Int32
}

func (i *warmRaceIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	i.searches.Add(1)
	return i.reviewAudioIndexer.Search(ctx, req)
}

func TestJellyfinPlayJoinsRunningDetailWarm(t *testing.T) {
	h := newHarness(t, []*fakeRelease{mkv("r1", 2<<30, 90*time.Minute)}, []string{"r1"})
	name := "The.Signal.1999.ENGLISH.1080p.BluRay.x264-GROUP"
	releases := []core.Release{{ID: "r1", Name: name, Size: 2 << 30, Info: releaseparse.Parse(name)}}
	indexer := &warmRaceIndexer{reviewAudioIndexer: reviewAudioIndexer{releases: &releases}}
	r := resolver.New(indexer, reviewAudioHealth{}, nil, h.cfg, resolver.Options{Now: h.clock.Now})
	t.Cleanup(func() { _ = r.Close() })
	h.m.deps.Resolver = r
	engine := &lateWarmOpenEngine{Engine: h.engine, started: make(chan struct{})}
	h.m.deps.Engine = engine
	caps := defaultCaps("jf-join")
	caps.Protocol = "jellyfin"
	user := &core.User{ID: 44, Username: "jf"}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if !h.m.Prewarm(ctx, user, movieKey, caps, core.PrewarmOptions{Reason: core.PrewarmDetail}) {
		t.Fatal("detail warm skipped")
	}
	select {
	case <-engine.started:
	case <-ctx.Done():
		t.Fatal("warm-up never tried to open the release")
	}
	id := identity{userID: user.ID, clientID: caps.ClientID, key: movieKey, surface: h.m.playbackSurface(string(caps.Protocol))}
	h.m.mu.Lock()
	warm := h.m.warm[id]
	h.m.mu.Unlock()
	if warm == nil {
		t.Fatal("warm-up disappeared before Play")
	}
	ps, err := h.m.PrepareSurface(core.WithPlaybackDelivery(ctx), user, movieKey, caps, "", false)
	if err != nil || ps == nil || ps.Resolution == nil || ps.Resolution.Release.ID != "r1" {
		t.Fatalf("Play = %+v, %v", ps, err)
	}
	select {
	case <-warm.finished:
	case <-ctx.Done():
		t.Fatal("Play did not retire the losing warm-up")
	}
	if _, probes := counts(h); indexer.searches.Load() != 1 || probes != 1 {
		t.Fatalf("Jellyfin Play repeated warm work: searches=%d probes=%d", indexer.searches.Load(), probes)
	}
	h.engine.mu.Lock()
	defer h.engine.mu.Unlock()
	if sources := h.engine.sources; len(sources) != 2 || sources[0].closed.Load() || !sources[1].closed.Load() {
		t.Fatalf("expected one kept Play open and one closed late warm open, got %d sources", len(sources))
	}
}
