package playback

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/resolver"
)

type reviewAudioIndexer struct {
	releases *[]core.Release
}

func (i reviewAudioIndexer) Name() string { return "review" }
func (i reviewAudioIndexer) Search(context.Context, core.SearchRequest) ([]core.Release, error) {
	return slices.Clone(*i.releases), nil
}
func (i reviewAudioIndexer) FetchNZB(_ context.Context, r core.Release) ([]byte, error) {
	return []byte("nzb-" + r.ID), nil
}

type reviewRescueIndexer struct {
	reviewAudioIndexer
	rescue *[]core.Release
}

func (i reviewRescueIndexer) SearchRescue(context.Context, core.SearchRequest) ([]core.Release, error) {
	return slices.Clone(*i.rescue), nil
}

type reviewAudioHealth struct{}

func (reviewAudioHealth) Check(context.Context, []byte) (bool, error) { return true, nil }

func TestAudioFallbackPreparedReplayRefreshesCandidatePool(t *testing.T) {
	t.Run("expired indexer pool", func(t *testing.T) { testPreparedReplayRefreshesCandidatePool(t, "indexer") })
	t.Run("new feed release", func(t *testing.T) { testPreparedReplayRefreshesCandidatePool(t, "feed") })
	t.Run("expired rescue pool", func(t *testing.T) { testPreparedReplayRefreshesCandidatePool(t, "rescue") })
}

func testPreparedReplayRefreshesCandidatePool(t *testing.T, source string) {
	t.Helper()
	h, _ := fallbackFixture(t, true)
	h.engine.releases["late"].AudioLanguages = []string{"fra"}
	var releases []core.Release
	for _, id := range []string{"a", "b"} {
		name := "The.Signal.1999.ENGLISH.1080p.BluRay.x264-" + id
		releases = append(releases, core.Release{ID: id, Name: name, Size: 400 << 20, Info: releaseparse.Parse(name)})
	}
	h.cfg.Resolver.SearchCacheTTL = config.Duration(time.Minute)
	var feed, rescue []core.Release
	var indexer core.Indexer = reviewAudioIndexer{releases: &releases}
	if source == "rescue" {
		indexer = reviewRescueIndexer{reviewAudioIndexer{releases: &releases}, &rescue}
	}
	r := resolver.New(indexer, reviewAudioHealth{}, nil, h.cfg, resolver.Options{
		Now: h.clock.Now,
		Discovered: func(context.Context, *core.Title) []core.Release {
			return slices.Clone(feed)
		},
	})
	t.Cleanup(func() { _ = r.Close() })
	h.m.deps.Resolver = r
	if _, err := r.Resolve(t.Context(), core.ResolveRequest{Title: h.catalog.titles[movieKey], Client: defaultCaps("language-search")}); err != nil {
		t.Fatal(err)
	}
	h.clock.Advance(30 * time.Second)
	playFallback(t, h, "fr")
	if cachedFallbacks(h.m) != 1 {
		t.Fatalf("expected real resolver to allow a verdict, got %d", cachedFallbacks(h.m))
	}
	var persisted int
	if err := h.m.resume.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM playback_audio_fallback`).Scan(&persisted); err != nil || persisted != 1 {
		t.Fatalf("persisted %d fallback verdicts, want 1 (%v)", persisted, err)
	}
	h.m.mu.Lock()
	clear(h.m.audioFallbacks)
	h.m.mu.Unlock()
	name := "The.Signal.1999.FRENCH.1080p.BluRay.x264-FEED"
	late := core.Release{ID: "late", Name: name, Size: 400 << 20, Info: releaseparse.Parse(name)}
	switch source {
	case "feed":
		feed = []core.Release{late}
	case "rescue":
		rescue = []core.Release{late}
		h.clock.Advance(61 * time.Second)
	case "indexer":
		releases = append(releases, late)
		h.clock.Advance(31 * time.Second)
	}
	play := func() string {
		t.Helper()
		ps, err := h.m.PrepareSurface(core.WithExplicitPlay(t.Context()), &core.User{ID: 2, AudioLanguages: []string{"fr"}}, movieKey, defaultCaps("language-search"), "", false)
		if err != nil {
			t.Fatal(err)
		}
		h.m.Stop(ps.ID)
		return ps.Resolution.Release.ID
	}
	if got := play(); got != "late" {
		t.Fatalf("prepared replay with cached verdict = %s, want late", got)
	}
}

type reviewUnavailableResolver struct{ *revisionResolver }

func (r reviewUnavailableResolver) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	res, err := r.revisionResolver.Resolve(ctx, req)
	if errors.Is(err, core.ErrNotAvailable) {
		// The real resolver wraps these two sentinels when a candidate was
		// checked and rejected by source health validation.
		return nil, errors.Join(core.ErrNotAvailable, core.ErrSourceUnavailable)
	}
	return res, err
}

func TestAudioFallbackDoesNotCacheSourceUnavailable(t *testing.T) {
	h, r := fallbackFixture(t, false)
	h.m.deps.Resolver = reviewUnavailableResolver{r}
	playFallback(t, h, "fr")
	if n := cachedFallbacks(h.m); n != 0 {
		t.Fatalf("saved %d verdicts after the resolver reported a source unavailable", n)
	}
}

type unconfirmedAudioResolver struct {
	*revisionResolver
	omitFinalReport bool
}

func (r unconfirmedAudioResolver) Resolve(ctx context.Context, req core.ResolveRequest) (*core.Resolution, error) {
	initial := len(req.ExcludeReleases) == 0
	if initial != r.omitFinalReport {
		ctx = core.WithCandidateSearchResult(ctx, func(core.CandidateSearchResult) {})
	}
	return r.revisionResolver.Resolve(ctx, req)
}

func TestAudioFallbackRequiresCompletionFromEveryResolve(t *testing.T) {
	for _, tc := range []struct {
		name            string
		omitFinalReport bool
	}{
		{name: "terminal error without exhaustion evidence", omitFinalReport: true},
		{name: "successful early resolve without completion evidence"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, r := fallbackFixture(t, false)
			h.m.deps.Resolver = unconfirmedAudioResolver{r, tc.omitFinalReport}
			playFallback(t, h, "fr")
			if n := cachedFallbacks(h.m); n != 0 {
				t.Fatalf("saved %d verdicts without completion from every resolve", n)
			}
		})
	}
}
