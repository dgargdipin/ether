package playback

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestAudioFallbackCache(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := &Manager{
		now: func() time.Time { return now },
	}

	const (
		key       = core.RatingKey(1000000001595223)
		profile   = "4K|abc"
		releaseID = "3bf71c733706ef88413a18bcd9e33b2bdbcd3598"
	)
	scope := audioFallbackScope{langs: "fr,de", revision: "rev-1", eligibility: "caps-1"}

	if m.audioFallbackCached(t.Context(), key, profile, scope, releaseID) {
		t.Fatal("expected cache miss before rememberAudioFallback")
	}

	m.rememberAudioFallback(key, profile, scope, releaseID)

	if !m.audioFallbackCached(t.Context(), key, profile, scope, releaseID) {
		t.Fatal("expected cache hit for matching key")
	}
	with := func(f func(*audioFallbackScope)) audioFallbackScope { sc := scope; f(&sc); return sc }
	for name, hit := range map[string]bool{
		"release":     m.audioFallbackCached(t.Context(), key, profile, scope, "other-release"),
		"profile":     m.audioFallbackCached(t.Context(), key, "1080p|def", scope, releaseID),
		"language":    m.audioFallbackCached(t.Context(), key, profile, with(func(s *audioFallbackScope) { s.langs = "fr" }), releaseID),
		"revision":    m.audioFallbackCached(t.Context(), key, profile, with(func(s *audioFallbackScope) { s.revision = "rev-2" }), releaseID),
		"eligibility": m.audioFallbackCached(t.Context(), key, profile, with(func(s *audioFallbackScope) { s.eligibility = "caps-2" }), releaseID),
		"title":       m.audioFallbackCached(t.Context(), key+1, profile, scope, releaseID),
	} {
		if hit {
			t.Fatalf("expected cache miss for different %s", name)
		}
	}
	for name, sc := range map[string]audioFallbackScope{
		"revision":    with(func(s *audioFallbackScope) { s.revision = "" }),
		"eligibility": with(func(s *audioFallbackScope) { s.eligibility = "" }),
	} {
		m.rememberAudioFallback(key, profile, sc, releaseID)
		if m.audioFallbackCached(t.Context(), key, profile, sc, releaseID) {
			t.Fatalf("a verdict without a %s must not be cached", name)
		}
	}

	// Expire after audioFallbackTTL.
	now = now.Add(audioFallbackTTL + time.Second)
	if m.audioFallbackCached(t.Context(), key, profile, scope, releaseID) {
		t.Fatal("expected cache miss after TTL expiry")
	}
}

func TestAudioFallbackCacheStaysBounded(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	m := &Manager{now: func() time.Time { return now }}
	scope := audioFallbackScope{langs: "fr", revision: "rev", eligibility: "caps"}
	for i := range audioFallbackMaxLen + 10 {
		m.rememberAudioFallback(core.RatingKey(i+1), "p", scope, "rel")
		if n := len(m.audioFallbacks); n > audioFallbackMaxLen {
			t.Fatalf("cache grew to %d entries, want at most %d", n, audioFallbackMaxLen)
		}
	}
}

// revisionResolver wraps the fake resolver the way the real one reports on a
// search: it records the digest of the pool it ranked (indexer candidates plus
// any feed or library releases) and notes a coverage gap when told an indexer
// went missing.
type revisionResolver struct {
	*fakeResolver
	mu       sync.Mutex
	disabled bool
	// feed holds releases only the feed or vault supplies: they join the
	// ranked pool without touching the cached indexer results.
	feed []core.Release
	// partial makes every resolve note a missed indexer, as a rescue that
	// failed to reach one does, then report the candidates exhausted.
	partial bool
	// partialOnce does the same for the first exhausted resolve only.
	partialOnce bool
	// bumpOnExhaust publishes a new candidate set the moment a resolve
	// reports the candidates exhausted: a refresh landing mid-play.
	bumpOnExhaust bool
	bumped        bool
}

func (r *revisionResolver) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	// Match the real ranker's probe feedback. A locally rejected result
	// from a fake resolver cannot attest that its pool is exhausted.
	r.fakeResolver.mu.Lock()
	candidates := slices.Clone(r.fakeResolver.candidates)
	r.fakeResolver.mu.Unlock()
	for _, candidate := range candidates {
		if core.PlaybackAudioSearch(ctx).KnownWrong(candidate) {
			req.Exclude = append(req.Exclude, candidate.ID)
		}
	}
	res, err := r.fakeResolver.Resolve(ctx, req)
	if err == nil {
		core.ReportCandidateSearchResult(ctx, core.CandidateSearchFound)
		if len(req.ExcludeReleases) == 0 {
			if revision, ok := r.CandidateRevision(req.Title); ok {
				core.ReportRankedCandidatePool(ctx, core.RankedCandidatePool{Revision: revision, Reusable: true})
			}
		}
	}
	if err != nil && errors.Is(err, core.ErrNotAvailable) {
		core.ReportCandidateSearchResult(ctx, core.CandidateSearchExhausted)
		r.mu.Lock()
		r.bumped = r.bumped || r.bumpOnExhaust
		if r.partial || r.partialOnce {
			core.NoteSearchIncomplete(ctx)
			r.partialOnce = false
		}
		r.mu.Unlock()
	}
	return res, err
}

// CandidateRevision digests the ranked pool: the indexer candidates plus the
// feed releases, as the real resolver does.
func (r *revisionResolver) CandidateRevision(*core.Title) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.disabled {
		return "", false
	}
	r.fakeResolver.mu.Lock()
	defer r.fakeResolver.mu.Unlock()
	var ids []string
	for _, c := range r.fakeResolver.candidates {
		ids = append(ids, c.ID)
	}
	for _, f := range r.feed {
		ids = append(ids, f.ID)
	}
	if r.bumped {
		ids = append(ids, "refresh")
	}
	return core.DigestCandidateIDs(ids), true
}

// fallbackFixture builds a title whose every candidate lacks the viewer's
// language, so playback exhausts them and falls back to the first.
func fallbackFixture(t *testing.T, withLate bool, opts ...harnessOpt) (*harness, *revisionResolver) {
	t.Helper()
	names := []string{"a", "b"}
	if withLate {
		names = append(names, "late")
	}
	var fakes []*fakeRelease
	for _, id := range names {
		fr := mkv(id, 10_000, time.Minute)
		fr.AudioLanguages = []string{"eng"}
		fakes = append(fakes, fr)
	}
	h := newHarness(t, fakes, names, opts...)
	h.catalog.titles[movieKey].Language = "en"
	var cands []core.Release
	for _, id := range names[:2] {
		name := fmt.Sprintf("[%s] The Signal 1999 [English].mkv", id)
		cands = append(cands, core.Release{ID: id, Name: name, Info: releaseparse.Parse(name)})
	}
	h.resolver.candidates = cands
	rr := &revisionResolver{fakeResolver: h.resolver}
	h.m.deps.Resolver = rr
	return h, rr
}

// countSearches counts releases rejected for audio. A cache hit accepts the
// fallback without rejecting it, so it adds none.
func countSearches(h *harness) *atomic.Int32 {
	var n atomic.Int32
	h.m.deps.Timeline = func(ev TimelineEvent) {
		if ev.Kind == "candidate" && strings.HasPrefix(ev.Message, "Skipped candidate") {
			n.Add(1)
		}
	}
	return &n
}

func playFallback(t *testing.T, h *harness, langs ...string) string {
	t.Helper()
	viewer := &core.User{ID: 2, AudioLanguages: langs}
	ps, err := h.m.PrepareSurface(core.WithExplicitPlay(t.Context()), viewer, movieKey, defaultCaps("language-search"), "", false)
	if err != nil {
		t.Fatal(err)
	}
	if ps.AudioFallback == nil {
		t.Fatalf("played %s without the audio fallback", ps.Resolution.Release.ID)
	}
	id := ps.Resolution.Release.ID
	h.m.Stop(ps.ID)
	return id
}

func cachedFallbacks(m *Manager) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.audioFallbacks)
}

func TestAudioFallbackRepeatedPlayHitsCache(t *testing.T) {
	h, _ := fallbackFixture(t, false)
	searches := countSearches(h)
	if got := playFallback(t, h, "fr"); got != "a" {
		t.Fatalf("first play selected %s, want a", got)
	}
	if n := cachedFallbacks(h.m); n != 1 {
		t.Fatalf("first play cached %d verdicts, want 1", n)
	}
	first := searches.Load()
	if first == 0 {
		t.Fatal("first play rejected nothing; the fixture did not exercise the search")
	}
	if got := playFallback(t, h, "fr"); got != "a" {
		t.Fatalf("replay selected %s, want a", got)
	}
	if again := searches.Load() - first; again != 0 {
		t.Fatalf("replay searched %d releases, want 0 (cache hit)", again)
	}
	if n := cachedFallbacks(h.m); n != 1 {
		t.Fatalf("replay left %d verdicts, want the same 1", n)
	}
	// Simulate a cold verdict cache while keeping the prepared release and
	// durable verdict. Playback must still rank before it can use the row.
	h.m.mu.Lock()
	clear(h.m.audioFallbacks)
	h.m.mu.Unlock()
	if got := playFallback(t, h, "fr"); got != "a" {
		t.Fatalf("cold replay selected %s, want a", got)
	}
	if again := searches.Load() - first; again != 0 {
		t.Fatalf("cold replay searched %d releases, want 0 (persisted cache hit)", again)
	}

}

func TestAudioFallbackInvalidatedByNewMatchingRelease(t *testing.T) {
	h, rr := fallbackFixture(t, true)
	searches := countSearches(h)
	playFallback(t, h, "fr")
	if n := cachedFallbacks(h.m); n != 1 {
		t.Fatalf("cached %d verdicts, want 1", n)
	}
	// A new release appears in the title's candidate set after the first play.
	name := "[late] The Signal 1999 [French].mkv"
	rr.fakeResolver.mu.Lock()
	rr.fakeResolver.candidates = append(rr.fakeResolver.candidates, core.Release{ID: "late", Name: name, Info: releaseparse.Parse(name)})
	rr.fakeResolver.mu.Unlock()
	before := searches.Load()
	playFallback(t, h, "fr")
	if again := searches.Load() - before; again == 0 {
		t.Fatal("replay after a new candidate reused the cached verdict")
	}
	if n := cachedFallbacks(h.m); n != 2 {
		t.Fatalf("cached %d verdicts, want the old and the new candidate set", n)
	}
}

func TestAudioFallbackInvalidatedByAddedPreferredLanguage(t *testing.T) {
	h, _ := fallbackFixture(t, false)
	searches := countSearches(h)
	playFallback(t, h, "fr")
	before := searches.Load()
	// French stays first; adding a second preference must search again.
	playFallback(t, h, "fr", "de")
	if again := searches.Load() - before; again == 0 {
		t.Fatal("replay with a second language reused the cached verdict")
	}
	if n := cachedFallbacks(h.m); n != 2 {
		t.Fatalf("cached %d verdicts, want one per language list", n)
	}
}

func TestAudioFallbackNotCachedWithoutCandidateRevision(t *testing.T) {
	h, rr := fallbackFixture(t, false)
	rr.disabled = true
	playFallback(t, h, "fr")
	if n := cachedFallbacks(h.m); n != 0 {
		t.Fatalf("cached %d verdicts without a candidate revision", n)
	}
}

func TestAudioFallbackNotCachedWhenSearchIncomplete(t *testing.T) {
	t.Run("transient open error", func(t *testing.T) {
		h, _ := fallbackFixture(t, false)
		h.engine.releases["b"].OpenErr = errors.New("connection reset by peer")
		playFallback(t, h, "fr")
		if n := cachedFallbacks(h.m); n != 0 {
			t.Fatalf("cached %d verdicts after a transient open error", n)
		}
	})
	t.Run("attempt budget", func(t *testing.T) {
		h, _ := fallbackFixture(t, false)
		h.m.opts.MaxAttempts = 1
		playFallback(t, h, "fr")
		if n := cachedFallbacks(h.m); n != 0 {
			t.Fatalf("cached %d verdicts after the attempt budget ended the search", n)
		}
	})
	t.Run("permanent open error still settles", func(t *testing.T) {
		h, _ := fallbackFixture(t, false)
		h.engine.releases["b"].OpenErr = core.ErrArticleMissing
		playFallback(t, h, "fr")
		if n := cachedFallbacks(h.m); n != 1 {
			t.Fatalf("cached %d verdicts, want 1: a missing-article release is a final answer", n)
		}
	})
}

func TestAudioFallbackNotCachedWhenCandidatesRefreshDuringPlay(t *testing.T) {
	h, rr := fallbackFixture(t, false)
	rr.bumpOnExhaust = true
	playFallback(t, h, "fr")
	if n := cachedFallbacks(h.m); n != 0 {
		t.Fatalf("cached %d verdicts stamped with a candidate set the search never saw", n)
	}
}

func TestAudioFallbackNotCachedAfterTransientAlternateFetchFailure(t *testing.T) {
	h, _ := fallbackFixture(t, false)
	h.m.deps.FetchNZB = func(_ context.Context, r core.Release) ([]byte, error) {
		if r.ID == "b" {
			return nil, errors.New("read tcp: connection reset by peer")
		}
		return []byte("nzb-" + r.ID), nil
	}
	playFallback(t, h, "fr")
	if n := cachedFallbacks(h.m); n != 0 {
		t.Fatalf("cached %d verdicts for a search that lost an alternate to a transient fetch failure", n)
	}
}

func TestAudioFallbackNotReusedByMoreCapableClient(t *testing.T) {
	h, _ := fallbackFixture(t, false)
	// One profile for every client, so only the client limits differ.
	profile := config.DefaultQuality().Profiles[0]
	h.m.deps.SelectProfile = func(core.ClientCaps, *core.User, string) core.QualityProfile { return profile }
	searches := countSearches(h)
	play := func(maxHeight int) {
		t.Helper()
		caps := defaultCaps("language-search")
		caps.MaxHeight = maxHeight
		ps, err := h.m.PrepareSurface(core.WithExplicitPlay(t.Context()), &core.User{ID: 2, AudioLanguages: []string{"fr"}}, movieKey, caps, "", false)
		if err != nil {
			t.Fatal(err)
		}
		h.m.Stop(ps.ID)
	}
	play(720)
	if n := cachedFallbacks(h.m); n != 1 {
		t.Fatalf("cached %d verdicts, want 1", n)
	}
	before := searches.Load()
	play(720)
	if searches.Load() != before {
		t.Fatal("the same client did not reuse its verdict")
	}
	play(2160)
	if searches.Load() == before {
		t.Fatal("a more capable client reused a stricter client's fallback")
	}
	if n := cachedFallbacks(h.m); n != 2 {
		t.Fatalf("cached %d verdicts, want one per client limit", n)
	}
}

// A feed or vault release joins the ranked pool without changing the cached
// indexer results, so the revision must come from the pool the resolver
// ranked. Without that, the replay reuses a verdict reached before the new
// French release existed.
func TestAudioFallbackInvalidatedByNewFeedRelease(t *testing.T) {
	h, rr := fallbackFixture(t, false)
	searches := countSearches(h)
	playFallback(t, h, "fr")
	if n := cachedFallbacks(h.m); n != 1 {
		t.Fatalf("cached %d verdicts, want 1", n)
	}
	name := "[feed] The Signal 1999 [French].mkv"
	rr.mu.Lock()
	rr.feed = append(rr.feed, core.Release{ID: "feed", Name: name, Info: releaseparse.Parse(name)})
	rr.mu.Unlock()
	before := searches.Load()
	playFallback(t, h, "fr")
	if searches.Load() == before {
		t.Fatal("replay after a new feed release reused the cached verdict")
	}
	if n := cachedFallbacks(h.m); n != 2 {
		t.Fatalf("cached %d verdicts, want the old and the new pool", n)
	}
}

// A rescue that missed an indexer ends in ErrNotAvailable, but the search did
// not finish: the missed indexer may hold the language.
func TestAudioFallbackNotCachedAfterPartialSearch(t *testing.T) {
	t.Run("every resolve partial", func(t *testing.T) {
		h, rr := fallbackFixture(t, false)
		rr.partial = true
		playFallback(t, h, "fr")
		if n := cachedFallbacks(h.m); n != 0 {
			t.Fatalf("cached %d verdicts for a search that missed an indexer", n)
		}
	})
	t.Run("early resolve partial, final resolve clean", func(t *testing.T) {
		h, rr := fallbackFixture(t, false)
		rr.partialOnce = true
		playFallback(t, h, "fr")
		if n := cachedFallbacks(h.m); n != 0 {
			t.Fatalf("cached %d verdicts; the gap in an earlier retry was forgotten", n)
		}
	})
}

// The key holds the excluded releases, not how many there are.
func TestAudioFallbackKeyedOnBroadcastExclusionIDs(t *testing.T) {
	h, _ := fallbackFixture(t, false)
	searches := countSearches(h)
	play := func(exclude ...string) {
		t.Helper()
		caps := defaultCaps("language-search")
		caps.BroadcastExclude = exclude
		ps, err := h.m.PrepareSurface(core.WithExplicitPlay(t.Context()), &core.User{ID: 2, AudioLanguages: []string{"fr"}}, movieKey, caps, "", false)
		if err != nil {
			t.Fatal(err)
		}
		h.m.Stop(ps.ID)
	}
	play("x")
	if n := cachedFallbacks(h.m); n != 1 {
		t.Fatalf("cached %d verdicts, want 1", n)
	}
	before := searches.Load()
	play("x")
	if searches.Load() != before {
		t.Fatal("the same exclusion list did not reuse its verdict")
	}
	play("y")
	if searches.Load() == before {
		t.Fatal("a different one-item exclusion list reused the old verdict")
	}
	if n := cachedFallbacks(h.m); n != 2 {
		t.Fatalf("cached %d verdicts, want one per exclusion list", n)
	}
}

func TestAudioFallbackCachePersistsAcrossRestart(t *testing.T) {
	db := store.OpenTest(t)
	rs := &resumeStore{db: db}
	hub := clusterbus.NewHub()
	node := hub.Node("node-a")

	now := time.Unix(1_700_000_000, 0)
	scope := audioFallbackScope{langs: "en", revision: "rev-1", eligibility: "elig-1"}
	const (
		key       = core.RatingKey(1000000001595223)
		profile   = "4K|abc"
		releaseID = "3bf71c733706ef88413a18bcd9e33b2bdbcd3598"
	)

	m1 := &Manager{deps: Deps{Cluster: node}, resume: rs, now: func() time.Time { return now }}
	m1.rememberAudioFallback(key, profile, scope, releaseID)

	// Fresh Manager backed by the same DB simulates a pod restart.
	m2 := &Manager{deps: Deps{Cluster: node}, resume: rs, now: func() time.Time { return now.Add(time.Hour) }}
	if !m2.audioFallbackCached(t.Context(), key, profile, scope, releaseID) {
		t.Fatal("expected cache hit from storage after restart")
	}
	other := &Manager{deps: Deps{Cluster: hub.Node("node-b")}, resume: rs, now: m2.now}
	if other.audioFallbackCached(t.Context(), key, profile, scope, releaseID) {
		t.Fatal("a peer reused another node's verdict")
	}
	// A different candidate revision must miss after restart.
	if m2.audioFallbackCached(t.Context(), key, profile, audioFallbackScope{langs: "en", revision: "rev-2", eligibility: "elig-1"}, releaseID) {
		t.Fatal("expected cache miss on changed candidate revision")
	}
	// Expired entries on disk must not hit.
	m3 := &Manager{deps: Deps{Cluster: node}, resume: rs, now: func() time.Time { return now.Add(audioFallbackTTL + time.Second) }}
	if m3.audioFallbackCached(t.Context(), key, profile, scope, releaseID) {
		t.Fatal("expected cache miss after TTL expiry")
	}
}

func TestAudioFallbackCachePersistentBound(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Unix(1_700_000_000, 0)
	// Fill the table with live verdicts from a retired node, plus one expired
	// verdict. Run two cache writes against the same database.
	_, err := db.ExecContext(t.Context(), `
		WITH RECURSIVE keys(k) AS (
			SELECT 1 UNION ALL SELECT k + 1 FROM keys WHERE k < ?
		)
		INSERT INTO playback_audio_fallback (node_id, rating_key, profile, release_id, langs, revision, eligibility, expires_at)
		SELECT 'retired', k, 'p', 'rel', 'fr', 'rev', 'caps', CASE WHEN k = 1 THEN CAST(? AS BIGINT) ELSE CAST(? AS BIGINT) END FROM keys
	`, audioFallbackMaxLen, now.Unix(), now.Add(time.Hour).Unix())
	if err != nil {
		t.Fatal(err)
	}

	m := &Manager{resume: &resumeStore{db: db}}
	var wg sync.WaitGroup
	for _, key := range []core.RatingKey{1, 2} {
		wg.Go(func() {
			k := audioFallbackKey{key: key, releaseID: "r", scope: audioFallbackScope{langs: "fr", revision: "rev", eligibility: "caps"}}
			if err := m.persistAudioFallback(t.Context(), k, now, now.Add(audioFallbackTTL)); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	var total, live, newRows int
	if err := db.QueryRowContext(t.Context(), `
		SELECT COUNT(*), COUNT(CASE WHEN expires_at > ? THEN 1 END), COUNT(CASE WHEN node_id = '' THEN 1 END)
		FROM playback_audio_fallback`, now.Unix()).Scan(&total, &live, &newRows); err != nil {
		t.Fatal(err)
	}
	if total != audioFallbackMaxLen || live != total || newRows != 2 {
		t.Fatalf("rows: total=%d, live=%d, new=%d; want %d, %d, 2", total, live, newRows, audioFallbackMaxLen, audioFallbackMaxLen)
	}
}
