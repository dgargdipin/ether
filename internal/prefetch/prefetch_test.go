package prefetch

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/lifecycle"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/store"
)

type fakeCatalog struct {
	core.Catalog
	mu     sync.Mutex
	next   map[core.RatingKey]*core.Title
	titles map[core.RatingKey]*core.Title
}

func (c *fakeCatalog) Get(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := c.titles[key]; ok {
		cp := *t
		return &cp, nil
	}
	return nil, core.ErrNotFound
}

func (c *fakeCatalog) NextEpisode(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t, ok := c.next[key]; ok {
		cp := *t
		return &cp, nil
	}
	return nil, core.ErrNotFound
}

type fakeResolver struct {
	mu      sync.Mutex
	calls   []core.ResolveRequest
	err     error
	resolve func(context.Context, core.ResolveRequest) (*core.Resolution, error)
}

func (r *fakeResolver) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, req)
	if r.resolve != nil {
		return r.resolve(ctx, req)
	}
	if r.err != nil {
		return nil, r.err
	}
	id := fmt.Sprintf("rel-%d", req.Title.Key)
	return &core.Resolution{Title: req.Title.Key, Release: core.Release{ID: id, Name: id, Size: 1 << 30}, NZB: []byte("nzb-" + id)}, nil
}
func (r *fakeResolver) MarkBad(ctx context.Context, id, reason string) error { return nil }
func (r *fakeResolver) Available(ctx context.Context, key core.RatingKey) (bool, bool) {
	return false, false
}
func (r *fakeResolver) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func (r *fakeResolver) requests() []core.ResolveRequest {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]core.ResolveRequest(nil), r.calls...)
}

type call struct {
	ID             string
	NZB            string
	Offset, Length int64
}

type fakeEngine struct {
	mu       sync.Mutex
	calls    []call
	block    chan struct{} // when set, Prefetch waits on it
	cur, max atomic.Int32
}

func (e *fakeEngine) Open(ctx context.Context, id string, nzb []byte) (core.MediaSource, error) {
	return nil, errors.New("not used")
}

func (e *fakeEngine) Prefetch(ctx context.Context, id string, nzb []byte, off, n int64) error {
	c := e.cur.Add(1)
	defer e.cur.Add(-1)
	for {
		m := e.max.Load()
		if c <= m || e.max.CompareAndSwap(m, c) {
			break
		}
	}
	if e.block != nil {
		select {
		case <-e.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, call{id, string(nzb), off, n})
	core.AddPrefetchBytes(ctx, int(n))
	return nil
}

func (e *fakeEngine) got() []call {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]call(nil), e.calls...)
}

type fakeHints struct {
	onResume   func(context.Context)
	mu         sync.Mutex
	points     map[[2]int64]*playback.ResumePoint
	remembered []core.RatingKey
	caps       core.ClientCaps
	live       map[core.RatingKey]bool
}

func (h *fakeHints) ResumePoint(ctx context.Context, userID int64, key core.RatingKey) (*playback.ResumePoint, error) {
	if h.onResume != nil {
		h.onResume(ctx)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.points[[2]int64{userID, int64(key)}], nil
}

func (h *fakeHints) ResumeFor(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps) (*playback.ResumePoint, error) {
	return h.ResumePoint(ctx, user.ID, key)
}

func (h *fakeHints) Remember(ctx context.Context, user *core.User, key core.RatingKey, caps core.ClientCaps, res *core.Resolution) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.remembered = append(h.remembered, key)
	return nil
}

func (h *fakeHints) ClientCaps(userID int64, key core.RatingKey) (core.ClientCaps, bool, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.caps, h.live[key], true
}

type fakeProvenance struct {
	mu   sync.Mutex
	seen []core.CacheProvenance
}

func (f *fakeProvenance) RecordProvenance(p core.CacheProvenance) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, p)
}

func (f *fakeProvenance) has(releaseID, cause string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.seen {
		if p.ReleaseID == releaseID && p.Cause == cause {
			return true
		}
	}
	return false
}

type fakeState struct {
	core.State
	byUser map[int64][]core.WatchStatus
}

func (s *fakeState) InProgress(ctx context.Context, userID int64, limit int) ([]core.WatchStatus, error) {
	return s.byUser[userID], nil
}

func (s *fakeState) Get(_ context.Context, userID int64, key core.RatingKey) (core.WatchStatus, error) {
	for _, state := range s.byUser[userID] {
		if state.Key == key {
			return state, nil
		}
	}
	return core.WatchStatus{}, nil
}

type fakeAuth struct {
	core.Auth
	users []core.User
}

func (a *fakeAuth) Users(ctx context.Context) ([]core.User, error) { return a.users, nil }

var (
	user = &core.User{ID: 7, Username: "u"}
	ep1  = core.EpisodeKey(100, 1, 1)
	ep2  = core.EpisodeKey(100, 1, 2)
	ep3  = core.EpisodeKey(100, 1, 3)
)

type fixture struct {
	p        *Prefetcher
	catalog  *fakeCatalog
	resolver *fakeResolver
	engine   *fakeEngine
	hints    *fakeHints
	state    *fakeState
	auth     *fakeAuth
}

func newFixture(t *testing.T, opts Options, mod func(*fixture)) *fixture {
	t.Helper()
	f := &fixture{
		catalog: &fakeCatalog{next: map[core.RatingKey]*core.Title{
			ep1: {Key: ep2, Type: core.TypeEpisode, Title: "Two"},
			ep2: {Key: ep3, Type: core.TypeEpisode, Title: "Three", Released: time.Now().Add(240 * time.Hour)},
		}},
		resolver: &fakeResolver{},
		engine:   &fakeEngine{},
		hints: &fakeHints{
			points: map[[2]int64]*playback.ResumePoint{},
			live:   map[core.RatingKey]bool{},
			caps:   core.ClientCaps{ClientID: "tv", MaxHeight: 2160},
		},
		state: &fakeState{byUser: map[int64][]core.WatchStatus{}},
		auth:  &fakeAuth{},
	}
	if mod != nil {
		mod(f)
	}
	cfg := config.Defaults(t.TempDir()).Cache
	p, err := New(Deps{Catalog: f.catalog, Resolver: f.resolver, Engine: f.engine, Hints: f.hints, State: f.state, Auth: f.auth}, cfg, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	f.p = p
	return f
}

func (f *fixture) wait(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := f.p.waitIdle(ctx); err != nil {
		t.Fatal("prefetcher never went idle")
	}
}

func TestBrowseResumeLinkWarmsOnlyInProgressWithoutOpening(t *testing.T) {
	f := newFixture(t, Options{}, func(f *fixture) {
		f.state.byUser[user.ID] = []core.WatchStatus{{Key: ep1, ViewOffset: time.Minute}}
		f.hints.points[[2]int64{user.ID, int64(ep1)}] = &playback.ResumePoint{NZB: []byte("remembered")}
		f.hints.points[[2]int64{user.ID + 1, int64(ep2)}] = &playback.ResumePoint{NZB: []byte("next episode")}
	})
	cfg := f.p.config()
	cfg.Mode, cfg.KeepInProgressWarm = "off", false
	f.p.SetConfig(cfg)
	var payloads []string
	f.p.deps.WarmResumeLink = func(_ context.Context, payload []byte) {
		payloads = append(payloads, string(payload))
	}
	f.p.QueueResumeLink(user.ID+1, ep2)
	f.wait(t)
	if len(payloads) != 0 {
		t.Fatal("a title without progress warmed a link")
	}
	for range 3 {
		f.p.QueueResumeLink(user.ID, ep1)
	}
	f.wait(t)
	if len(payloads) != 1 || payloads[0] != "remembered" || f.resolver.count() != 0 || len(f.engine.got()) != 0 {
		t.Fatalf("unexpected browse warm work, callbacks=%v resolves=%d reads=%d", payloads, f.resolver.count(), len(f.engine.got()))
	}
}

func TestNextEpisodeTriggerAndDedupe(t *testing.T) {
	f := newFixture(t, Options{}, nil)
	// Isolate next-episode jobs from timeline-triggered resume warming.
	cfg := f.p.config()
	cfg.KeepInProgressWarm = false
	f.p.SetConfig(cfg)

	dur := 50 * time.Minute

	f.p.OnTimeline(user, ep1, 10*time.Minute, dur, "playing") // 20%: nothing
	f.wait(t)
	if f.resolver.count() != 0 {
		t.Fatal("prefetched too early")
	}
	for i := 0; i < 5; i++ {
		f.p.OnTimeline(user, ep1, 41*time.Minute+time.Duration(i)*time.Second, dur, "playing")
	}
	f.wait(t)
	if n := f.resolver.count(); n != 1 {
		t.Fatalf("Resolve calls = %d", n)
	}
	req := f.resolver.calls[0]
	if req.Title.Key != ep2 || req.Client.ClientID != "tv" || req.User.ID != user.ID {
		t.Fatalf("resolve req = %+v", req)
	}
	calls := f.engine.got()
	want := call{fmt.Sprintf("rel-%d", ep2), fmt.Sprintf("nzb-rel-%d", ep2), 0, 64 << 20}
	if len(calls) != 1 || calls[0] != want {
		t.Fatalf("prefetch calls = %+v, want %+v", calls, want)
	}
	if len(f.hints.remembered) != 1 || f.hints.remembered[0] != ep2 {
		t.Fatalf("remembered = %v", f.hints.remembered)
	}
	if s := f.p.Stats(); s.Completed != 1 || s.Failed != 0 {
		t.Fatalf("stats = %+v", s)
	}

	// Unaired next episode: no resolve. Finales and movies: nothing.
	f.p.OnTimeline(user, ep2, 45*time.Minute, dur, "playing")
	f.p.OnTimeline(user, ep3, 45*time.Minute, dur, "playing")
	f.p.OnTimeline(user, core.MovieKey(5), 45*time.Minute, dur, "playing")
	f.wait(t)
	if n := f.resolver.count(); n != 1 {
		t.Fatalf("Resolve calls = %d", n)
	}
}

func TestSiloResolvesNextEpisodeWithMediaCacheOff(t *testing.T) {
	owner := &core.User{ID: user.ID, IsOwner: true}
	f := newFixture(t, Options{}, func(f *fixture) {
		f.hints.caps.Protocol = "silo"
		f.hints.live[ep1] = true
		f.resolver.resolve = func(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
			previous, allowAdd := core.NextEpisodePreparation(ctx)
			if previous != ep1 || allowAdd != nil || !core.IsBackgroundCheck(ctx) || !core.ContinuationSearch(ctx) || req.Title.Key != ep2 || req.Client.ClientID != "tv" {
				t.Errorf("unexpected preparation for %s with client %q and predecessor %s", req.Title.Key, req.Client.ClientID, previous)
			}
			if !errors.Is(core.SpendBackground(ctx, "grab", "example", 1), core.ErrBudgetExhausted) {
				t.Error("next-episode resolve admitted an indexer grab")
			}
			payload := debrid.Payload{Kind: config.DebridTorBox, InfoHash: strings.Repeat("a", 40), Path: "next.mkv", Size: 128, URL: "https://edge.tb-cdn.pw/dld/signed"}
			return &core.Resolution{Title: ep2, Release: core.Release{ID: "next"}, NZB: payload.Encode()}, nil
		}
	})
	f.p.deps.ResolveNextSilo = func() bool { return true }
	var log bytes.Buffer
	f.p.log = slog.New(slog.NewTextHandler(&log, nil))
	cfg := f.p.config()
	cfg.Mode, cfg.PrefetchNextEpisode = "off", false
	f.p.SetConfig(cfg)
	f.p.OnTimeline(owner, ep1, 39*time.Minute, 50*time.Minute, "playing")
	f.p.OnTimeline(owner, ep1, 41*time.Minute, 50*time.Minute, "paused")
	f.p.OnTimeline(user, ep1, 41*time.Minute, 50*time.Minute, "playing")
	f.wait(t)
	if f.resolver.count() != 0 {
		t.Fatal("resolved before an eligible playback reached the threshold")
	}
	for range 3 {
		f.p.OnTimeline(owner, ep1, 41*time.Minute, 50*time.Minute, "playing")
	}
	f.wait(t)
	if f.resolver.count() != 1 || len(f.engine.got()) != 0 || len(f.hints.remembered) != 0 {
		t.Fatal("next-episode preparation fetched media, changed resume state, or repeated the resolve")
	}
	if err := f.p.Close(); err != nil {
		t.Fatal(err)
	}
	output := log.String()
	for _, want := range []string{"next episode resolve queued", "next episode resolve finished", "outcome=torbox_link_prepared", "release=next"} {
		if !strings.Contains(output, want) {
			t.Errorf("missing log field %q in %s", want, output)
		}
	}
	if strings.Contains(output, "/dld/signed") {
		t.Fatal("next-episode log exposed a signed link")
	}
}

func TestNextEpisodeUsesStoredRelease(t *testing.T) {
	f := newFixture(t, Options{}, func(f *fixture) {
		f.hints.points[[2]int64{user.ID, int64(ep2)}] = &playback.ResumePoint{
			Release: core.Release{ID: "stored"}, NZB: []byte("n"), Size: 10 << 20,
		}
	})
	f.p.OnTimeline(user, ep1, 49*time.Minute, 50*time.Minute, "playing")
	f.wait(t)
	if f.resolver.count() != 0 {
		t.Fatal("resolved despite a stored release")
	}
	if c := f.engine.got(); len(c) != 1 || c[0].ID != "stored" || c[0].Length != 10<<20 {
		t.Fatalf("calls = %+v", c)
	}
}

func TestNextEpisodePreparesProbeThroughPlayback(t *testing.T) {
	f := newFixture(t, Options{}, nil)
	w := &fakePrewarmer{}
	f.p.deps.Prewarmer = w
	f.p.OnTimeline(user, ep1, 41*time.Minute, 50*time.Minute, "playing")
	f.wait(t)
	calls := w.got()
	if len(calls) != 1 || calls[0].key != ep2 || calls[0].caps.ClientID != "tv" || calls[0].opts.Reason != core.PrewarmNextEpisode || !calls[0].opts.DuringPlayback || calls[0].opts.PrefetchBytes != f.p.config().PrefetchBytes {
		t.Fatalf("next episode preparation = %+v", calls)
	}
	if f.resolver.count() != 0 || len(f.engine.got()) != 0 {
		t.Fatal("duplicated playback's source preparation")
	}
}

func TestNextEpisodeDisabledAndThreshold(t *testing.T) {
	f := newFixture(t, Options{}, nil)
	cfg := config.Defaults(t.TempDir()).Cache
	cfg.NextEpisodeAt = 0.95
	f.p.SetConfig(cfg)
	f.p.OnTimeline(user, ep1, 45*time.Minute, 50*time.Minute, "playing") // 90%
	f.wait(t)
	if f.resolver.count() != 0 {
		t.Fatal("threshold ignored")
	}
	cfg.PrefetchNextEpisode = false
	f.p.SetConfig(cfg)
	f.p.OnTimeline(user, ep1, 49*time.Minute, 50*time.Minute, "playing")
	f.wait(t)
	if f.resolver.count() != 0 {
		t.Fatal("disabled prefetch ran")
	}
}

func TestFailedJobRetriesAfterCooloff(t *testing.T) {
	var (
		mu  sync.Mutex
		now = time.Now()
	)
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	f := newFixture(t, Options{Now: clock, RetryAfter: time.Minute}, func(f *fixture) {
		f.resolver.err = errors.New("indexer down")
	})
	f.p.OnTimeline(user, ep1, 49*time.Minute, 50*time.Minute, "playing")
	f.wait(t)
	f.p.OnTimeline(user, ep1, 49*time.Minute, 50*time.Minute, "playing")
	f.wait(t)
	if n := f.resolver.count(); n != 1 {
		t.Fatalf("retried within cool-off: %d", n)
	}
	mu.Lock()
	now = now.Add(2 * time.Minute)
	mu.Unlock()
	f.p.OnTimeline(user, ep1, 49*time.Minute, 50*time.Minute, "playing")
	f.wait(t)
	if n := f.resolver.count(); n != 2 {
		t.Fatalf("not retried after cool-off: %d", n)
	}
	if s := f.p.Stats(); s.Failed != 2 {
		t.Fatalf("stats = %+v", s)
	}
}

func TestConcurrencyLimitAndNonBlocking(t *testing.T) {
	f := newFixture(t, Options{Concurrency: 2, QueueSize: 3}, func(f *fixture) {
		f.engine.block = make(chan struct{})
		for i := 1; i <= 10; i++ {
			f.catalog.next[core.EpisodeKey(200, 1, i)] = &core.Title{Key: core.EpisodeKey(200, 1, i+1), Type: core.TypeEpisode}
		}
	})
	// Isolate next-episode jobs from timeline-triggered resume warming.
	cfg := f.p.config()
	cfg.KeepInProgressWarm = false
	f.p.SetConfig(cfg)

	for i := 1; i <= 2; i++ {
		f.p.OnTimeline(user, core.EpisodeKey(200, 1, i), 49*time.Minute, 50*time.Minute, "playing")
	}
	// Wait for both workers to be busy, then overfill the queue.
	deadline := time.Now().Add(5 * time.Second)
	for f.engine.cur.Load() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("workers never started")
		}
		time.Sleep(time.Millisecond)
	}
	for i := 3; i <= 10; i++ {
		f.p.OnTimeline(user, core.EpisodeKey(200, 1, i), 49*time.Minute, 50*time.Minute, "playing")
	}
	if s := f.p.Stats(); s.Dropped != 5 || s.Running != 2 || s.Queued != 3 {
		t.Fatalf("stats = %+v", s)
	}
	close(f.engine.block)
	f.wait(t)
	if m := f.engine.max.Load(); m != 2 {
		t.Fatalf("max concurrent prefetches = %d", m)
	}
	if n := len(f.engine.got()); n != 5 { // 2 running + 3 queued; the rest dropped
		t.Fatalf("prefetches = %d", n)
	}
}

func TestStatsNamesCurrentWarm(t *testing.T) {
	f := newFixture(t, Options{}, nil)
	f.p.setCurrent(context.WithValue(t.Context(), jobOutcomeKey{}, &jobOutcome{}), ep2, "Show · S01E02 · Two", core.CacheCauseNextEpisode)
	s := f.p.Stats()
	if s.Current == nil || s.Current.Title != "Show · S01E02 · Two" || s.Current.Cause != core.CacheCauseNextEpisode {
		t.Fatalf("current = %+v", s.Current)
	}
}

func TestBackgroundWarmsRecordCauses(t *testing.T) {
	f := newFixture(t, Options{}, nil)
	rec := &fakeProvenance{}
	f.p.deps.Cache = rec
	f.p.OnTimeline(user, ep1, 41*time.Minute, 50*time.Minute, "playing")
	f.wait(t)
	if !rec.has(fmt.Sprintf("rel-%d", ep2), core.CacheCauseNextEpisode) {
		t.Fatalf("next-episode cause missing: %+v", rec.seen)
	}

	movie := core.MovieKey(42)
	f.hints.points[[2]int64{user.ID, int64(movie)}] = &playback.ResumePoint{
		Release: core.Release{ID: "m", Name: "Movie.Release"}, NZB: []byte("nzb-m"), Size: 1000 << 20, Duration: 100 * time.Minute,
	}
	f.state.byUser[user.ID] = []core.WatchStatus{{Key: movie, ViewOffset: 50 * time.Minute, LastViewedAt: time.Now()}}
	f.auth.users = []core.User{*user}
	if err := f.p.warmPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.wait(t)
	if !rec.has("m", core.CacheCauseResumeWarm) {
		t.Fatalf("resume-warm cause missing: %+v", rec.seen)
	}
}

func TestKeepWarm(t *testing.T) {
	movie := core.MovieKey(42)
	f := newFixture(t, Options{WarmBehind: 1 << 20}, func(f *fixture) {
		f.hints.points[[2]int64{user.ID, int64(movie)}] = &playback.ResumePoint{
			Release: core.Release{ID: "m"}, NZB: []byte("nzb-m"), Size: 1000 << 20, Duration: 100 * time.Minute,
		}
		f.hints.points[[2]int64{user.ID, int64(ep1)}] = &playback.ResumePoint{
			Release: core.Release{ID: "e"}, NZB: []byte("nzb-e"), Size: 100 << 20, Duration: 50 * time.Minute,
		}
		f.hints.live[ep1] = true // being watched right now
		f.state.byUser[user.ID] = []core.WatchStatus{
			{Key: movie, ViewOffset: 50 * time.Minute, LastViewedAt: time.Now()},
			{Key: ep1, ViewOffset: 10 * time.Minute},
			{Key: ep2},                                        // on deck, not started
			{Key: core.MovieKey(43), ViewOffset: time.Minute}, // no stored release
		}
		f.auth.users = []core.User{*user}
	})

	if err := f.p.warmPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.wait(t)
	calls := f.engine.got()
	want := call{"m", "nzb-m", 500<<20 - 1<<20, 1<<20 + ((1000<<20)*25+3000)/6000}
	if len(calls) != 1 || calls[0] != want {
		t.Fatalf("warm calls = %+v, want %+v", calls, want)
	}
	// A second pass within the interval is deduplicated.
	if err := f.p.warmPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.wait(t)
	if n := len(f.engine.got()); n != 1 {
		t.Fatalf("warm repeated: %d", n)
	}
	// WarmNow runs a pass through the loop (still deduplicated).
	f.p.WarmNow()
	time.Sleep(50 * time.Millisecond)
	f.wait(t)
	if n := len(f.engine.got()); n != 1 {
		t.Fatalf("WarmNow repeated: %d", n)
	}
}

// The keep-warm boundary is deliberately independent of the resolver: neither
// periodic on-deck entries nor timeline hints may search for an absent source.
func TestKeepWarmNeverSearches(t *testing.T) {
	movie := core.MovieKey(42)
	f := newFixture(t, Options{}, func(f *fixture) {
		f.auth.users = []core.User{*user}
		f.state.byUser[user.ID] = []core.WatchStatus{
			{Key: movie, ViewOffset: time.Minute, LastViewedAt: time.Now()},
			{Key: ep2}, // never started
		}
	})
	if err := f.p.warmPass(context.Background()); err != nil {
		t.Fatal(err)
	}
	f.p.OnTimeline(user, movie, 2*time.Minute, time.Hour, "paused")
	f.wait(t)
	if n := f.resolver.count(); n != 0 {
		t.Fatalf("keep-warm searched %d times", n)
	}
	if n := len(f.engine.got()); n != 0 {
		t.Fatalf("warmed %d missing sources", n)
	}
}

func TestKeepWarmTimelineUsesNewPosition(t *testing.T) {
	movie := core.MovieKey(42)
	f := newFixture(t, Options{WarmBehind: 1}, func(f *fixture) {
		f.hints.points[[2]int64{user.ID, int64(movie)}] = &playback.ResumePoint{
			Release: core.Release{ID: "resume"}, NZB: []byte("nzb"), Size: 600000, Duration: 600 * time.Second,
			Keyframes: []core.KeyframePoint{{Time: 100 * time.Second, Offset: 100000}, {Time: 200 * time.Second, Offset: 200000}},
		}
	})
	for _, state := range []string{"playing", "paused", "stopped"} {
		f.p.OnTimeline(user, movie, 210*time.Second, 600*time.Second, state)
		f.wait(t)
	}
	calls := f.engine.got()
	if len(calls) != 2 {
		t.Fatalf("timeline warm calls = %v", calls)
	}
	for _, c := range calls {
		if c != (call{"resume", "nzb", 200000, 35000}) {
			t.Fatalf("resume keyframe window = %+v", c)
		}
	}
	if f.resolver.count() != 0 {
		t.Fatal("resume triggered a search")
	}
}

func TestWarmWindow(t *testing.T) {
	start, n := WarmWindow(30*time.Second, time.Minute, 1000, 100, 200)
	if start != 400 || n != 300 {
		t.Fatalf("window = %d+%d", start, n)
	}
	start, n = WarmWindow(time.Second, time.Minute, 6000, 500, 200)
	if start != 0 || n != 300 {
		t.Fatalf("clamped start = %d+%d", start, n)
	}
	start, n = WarmWindow(59*time.Second, time.Minute, 6000, 100, 500)
	if start != 5800 || n != 200 {
		t.Fatalf("clamped end = %d+%d", start, n)
	}
}

func TestWarmWindowUsesVBRKeyframeMap(t *testing.T) {
	// The second half of this VBR file carries 80% of its bytes. A CBR
	// estimate maps 50s to byte 500; the container index maps it to 800.
	tm := playback.TimeMap{Size: 1000, Duration: 100 * time.Second, Points: []playback.IndexPoint{
		{Offset: 200, Time: 20 * time.Second}, {Offset: 800, Time: 50 * time.Second},
	}}
	start, length := WarmWindowFor(50*time.Second, tm, 100, 200)
	if start != 700 || length != 300 {
		t.Fatalf("indexed warm window = %d+%d, want 700+300", start, length)
	}
}

func TestCloseIsIdempotent(t *testing.T) {
	f := newFixture(t, Options{}, nil)
	f.p.Close()
	f.p.Close()
	f.p.OnTimeline(user, ep1, 49*time.Minute, 50*time.Minute, "playing") // ignored
	if f.resolver.count() != 0 {
		t.Fatal("ran after close")
	}
}

// preferenceResolver adds the owner's preference and strict pin to fakeResolver.
type preferenceResolver struct {
	*fakeResolver
	preferred, pinned string
	eligible          bool
	mu                sync.Mutex
	asked             []core.ResolveRequest
}

func (r *preferenceResolver) PreferredRelease(req core.ResolveRequest) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, req)
	return r.preferred, r.eligible
}
func (r *preferenceResolver) PinnedReleaseID(core.ResolveRequest) string { return r.pinned }

// Resume warming fetches the remembered release only when the next Auto play
// would use it under the owner's preference.
func TestWarmResumeFollowsOwnerPreference(t *testing.T) {
	movie := core.MovieKey(42)
	slot1080 := core.VersionSelectorPrefix + "eyJrIjoidGllciIsImgiOjEwODB9"
	for _, tc := range []struct {
		name, preferred, pinned, selector string
		eligible                          bool
		fetches                           int
		// skip marks the rows that warmed before the preference was read;
		// only they check how the preference was looked up.
		skip bool
	}{
		{name: "eligible preference is remembered", preferred: "m", eligible: true, fetches: 1},
		{name: "eligible preference elsewhere", preferred: "other", eligible: true, skip: true},
		{name: "ineligible preference is remembered", preferred: "m", skip: true},
		{name: "ineligible preference elsewhere", preferred: "other", fetches: 1},
		{name: "no preference", fetches: 1},
		{name: "strict pin unchanged", pinned: "other", fetches: 1},
		{name: "explicit slot ignores preference", preferred: "other", eligible: true, selector: slot1080, fetches: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t, Options{WarmBehind: 1 << 20}, func(f *fixture) {
				f.hints.points[[2]int64{user.ID, int64(movie)}] = &playback.ResumePoint{
					Release: core.Release{ID: "m"}, NZB: []byte("nzb-m"), Size: 1000 << 20, Duration: 100 * time.Minute, VersionSelector: tc.selector,
				}
			})
			res := &preferenceResolver{fakeResolver: f.resolver, preferred: tc.preferred, pinned: tc.pinned, eligible: tc.eligible}
			p, err := New(Deps{Catalog: f.catalog, Resolver: res, Engine: f.engine, Hints: f.hints, State: f.state, Auth: f.auth}, config.Defaults(t.TempDir()).Cache, Options{WarmBehind: 1 << 20})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { p.Close() })
			if err := p.warmResume(context.Background(), user.ID, movie, 50*time.Minute, 100*time.Minute); err != nil {
				t.Fatal(err)
			}
			calls := f.engine.got()
			if len(calls) != tc.fetches || (tc.fetches == 1 && calls[0].NZB != "nzb-m") {
				t.Fatalf("warm calls = %+v, want %d of the remembered release", calls, tc.fetches)
			}
			if n := f.resolver.count(); n != 0 {
				t.Fatalf("resume warming resolved %d times", n)
			}
			res.mu.Lock()
			asked := append([]core.ResolveRequest(nil), res.asked...)
			res.mu.Unlock()
			if tc.selector != "" && len(asked) != 0 {
				t.Fatalf("explicit slot asked the preference %d times", len(asked))
			}
			if !tc.skip {
				return
			}
			if len(asked) != 1 {
				t.Fatalf("preference asked %d times", len(asked))
			}
			if q := asked[0]; q.Prefer != "" || q.User == nil || q.User.ID != user.ID || q.Client.ClientID != f.hints.caps.ClientID || q.Title == nil || q.Title.Key != movie {
				t.Fatalf("preference request = %+v", q)
			}
		})
	}
}

func TestTimelineStopResumeLookupKeepsQueryStats(t *testing.T) {
	db := store.OpenTest(t)
	lookup := make(chan error, 1)
	entered, release := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	f := newFixture(t, Options{}, func(f *fixture) {
		f.hints.onResume = func(ctx context.Context) {
			close(entered)
			<-release
			var one int
			lookup <- db.QueryRowContext(ctx, "SELECT 1").Scan(&one)
		}
	})
	cfg := f.p.config()
	cfg.KeepInProgressWarm = true
	f.p.SetConfig(cfg)

	ctx, cancel := context.WithCancel(t.Context())
	ctx, queries := store.WithQueryStats(ctx)
	queries.TrackOpenStatements()
	var work lifecycle.Activity
	cancel()
	f.p.OnTimelineContext(perftrace.WithBackgroundWork(ctx, &work), user, ep1, time.Second, time.Minute, "stopped")
	wait, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	select {
	case <-entered:
	case <-wait.Done():
		t.Fatal("timeline stop never started looking up the resume point")
	}
	idle := work.Idle()
	if idle == nil {
		t.Fatal("request settled before its queued resume lookup completed")
	}
	var duplicate lifecycle.Activity
	f.p.OnTimelineContext(perftrace.WithBackgroundWork(ctx, &duplicate), user, ep1, time.Second, time.Minute, "stopped")
	if duplicate.Idle() != nil {
		t.Fatal("duplicate resume lookup kept a measurement pending")
	}
	unblock()
	select {
	case <-idle:
	case <-wait.Done():
		t.Fatal("resume lookup never settled")
	}
	select {
	case err := <-lookup:
		if err != nil || queries.Queries() != 1 {
			t.Fatalf("resume lookup = %v, request SQL = %d", err, queries.Queries())
		}
	default:
		t.Fatal("timeline stop never looked up the resume point")
	}
	statements := queries.Statements()
	if len(statements) != 1 || statements[0].Count != 1 || statements[0].Open != 0 {
		t.Fatalf("settled resume statements = %+v", statements)
	}
}

// Two devices and two viewers near the end of the same episode share what
// preparing the next one may cost at the indexers.
func TestNextEpisodeAllowanceIsPerEpisode(t *testing.T) {
	start := time.Date(2026, 12, 22, 20, 0, 0, 0, time.UTC)
	var passed atomic.Int64
	f := newFixture(t, Options{Now: func() time.Time { return start.Add(time.Duration(passed.Load())) }}, nil)
	w := &fakePrewarmer{}
	f.p.deps.Prewarmer = w
	near := func(u *core.User) {
		f.p.OnTimeline(u, ep1, 41*time.Minute, 50*time.Minute, "playing")
		f.wait(t)
	}
	near(user)
	near(&core.User{ID: 77})
	passed.Add(int64(2 * recheckInterval)) // the first attempt prepared nothing
	near(user)
	passed.Add(int64(6 * time.Hour))
	near(user)
	calls := w.got()
	if len(calls) != 4 {
		t.Fatalf("preparations = %d, want 4", len(calls))
	}
	first := calls[0].allowance
	if first == nil || calls[1].allowance != first || calls[2].allowance != first {
		t.Fatal("attempts for one episode do not share its allowance")
	}
	if calls[3].allowance == first {
		t.Fatal("the allowance never renews")
	}
}

func TestNextEpisodeHiddenFromTheViewerIsNotPrepared(t *testing.T) {
	f := newFixture(t, Options{}, nil)
	w := &fakePrewarmer{}
	f.p.deps.Prewarmer = w
	f.p.deps.Allowed = func(_ context.Context, u *core.User, title *core.Title) bool {
		return u.ID != user.ID || title.Key != ep2
	}
	f.p.OnTimeline(user, ep1, 41*time.Minute, 50*time.Minute, "playing")
	f.wait(t)
	if calls := w.got(); len(calls) != 0 {
		t.Fatalf("prepared %+v for a viewer who may not see it", calls)
	}
}
