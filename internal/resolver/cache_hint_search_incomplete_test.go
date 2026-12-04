package resolver

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

// gapIndexer is an aliasIndexer whose search misses part of the answer: an
// indexer that did not answer (missing), another search's complete shared
// indexer answer (follower, marked as the indexer flight marks it: only its
// gather) or a failed alias-only query (aliasErr).
type gapIndexer struct {
	*aliasIndexer
	missing, follower bool
	aliasErr          error
}

func (g *gapIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	if req.ReleaseAliasesOnly && g.aliasErr != nil {
		return nil, g.aliasErr
	}
	if g.missing {
		core.NoteSearchIncomplete(ctx)
	}
	if g.follower {
		core.SearchGatherFrom(ctx).MarkIncomplete()
	}
	return g.aliasIndexer.Search(ctx, req)
}

func (g *gapIndexer) SearchRescue(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return g.Search(ctx, req)
}

func episodeTorrents() []core.Release {
	return []core.Release{
		hintTorrent("public", "Show.S01E28.1080p.WEB-DL-GRP", hintHashPublic, false),
		hintTorrent("shared", "Show.S01E28.720p.WEB-DL-GRP", hintHashShared, false),
	}
}

func hintPlaybackCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(core.WithIndexerPurpose(t.Context(), core.IndexerPurposePlayback), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// A title search that ran to its end asks once about what it received even
// when an indexer did not answer, and is still not cached as the fleet's
// answer. A search that took another search's complete shared indexer
// answer asks nothing but is cached, with hints on or off.
func TestSearchCacheHintsIncompleteCoverage(t *testing.T) {
	for _, tc := range []struct {
		name            string
		follower, hints bool
	}{{"missing indexer", false, true}, {"follower", true, true}, {"follower, hints off", true, false}} {
		inner := &gapIndexer{aliasIndexer: &aliasIndexer{canonical: episodeTorrents()}, missing: !tc.follower, follower: tc.follower}
		hinter := &searchHinter{}
		var attached debrid.CacheHinter
		if tc.hints {
			attached = hinter
		}
		svc := newHintSearchServiceWith(t, inner, attached)
		ctx := hintPlaybackCtx(t)
		req := svc.searchRequest(ctx, hintSearchTitle())
		if _, _, err := svc.searchWithNumbering(ctx, &req, true); err != nil {
			t.Fatal(err)
		}
		calls := hinter.calls()
		switch {
		case !tc.follower && (len(calls) != 1 || !slices.Equal(calls[0], []string{hintHashPublic, hintHashShared})):
			t.Fatalf("a search missing an indexer asked %v, want one ask with both hashes", calls)
		case tc.follower && len(calls) != 0:
			t.Fatalf("%s: a search on a shared indexer answer asked %v", tc.name, calls)
		}
		svc.mu.RLock()
		n := len(svc.searchCache)
		svc.mu.RUnlock()
		if tc.follower && n == 0 {
			t.Fatalf("%s: the search on a complete shared answer was not cached", tc.name)
		}
		if !tc.follower && n != 0 {
			t.Fatalf("%s: the incomplete search was cached", tc.name)
		}
	}
}

// A failed alias-only query leaves the search's coverage incomplete, so
// nothing found proves the title unavailable, and leaves the canonical
// results, which are asked about once.
func TestSearchCacheHintsFailedAliasAsksCanonical(t *testing.T) {
	inner := &gapIndexer{aliasIndexer: &aliasIndexer{canonical: []core.Release{
		hintTorrent("shared", "Show.1080p.WEB-DL-GRP", hintHashShared, false),
		hintTorrent("public", "Show.720p.HDTV-GRP", hintHashPublic, false),
	}}, aliasErr: errors.New("indexer down")}
	svc, hinter := newHintSearchService(t, inner)
	ctx, coverage := core.WithSearchCoverage(hintPlaybackCtx(t))
	req := svc.searchRequest(ctx, hintSearchTitle())
	if _, _, err := svc.searchWithNumbering(ctx, &req, true); err != nil {
		t.Fatal(err)
	}
	if !coverage.Incomplete() {
		t.Fatal("a failed alias query left the search's coverage complete")
	}
	if calls := hinter.calls(); len(calls) != 1 || !slices.Equal(calls[0], []string{hintHashShared, hintHashPublic}) {
		t.Fatalf("asked %v, want one ask with the canonical hashes", calls)
	}
}

// A rescue that ran to its end with an indexer missing asks once and is
// not cached: the next rescue searches again.
func TestSearchCacheHintsRescueIncompleteCoverage(t *testing.T) {
	inner := &gapIndexer{aliasIndexer: &aliasIndexer{canonical: episodeTorrents()}, missing: true}
	svc, hinter := newHintSearchService(t, inner)
	ctx := core.WithIndexerPurpose(hintPlaybackCtx(t), core.IndexerPurposeRescue)
	req := svc.searchRequest(ctx, hintSearchTitle())
	if _, path := svc.searchRescue(ctx, req); path != "live-complete" || len(hinter.calls()) != 1 {
		t.Fatalf("the rescue answered from %q and asked %d times, want once", path, len(hinter.calls()))
	}
	if _, path := svc.searchRescue(ctx, req); path != "live-complete" {
		t.Fatalf("the incomplete rescue was answered from %q, want a live search", path)
	}
}

// earlyTailIndexer streams a playable usenet release and a torrent, then
// never finishes: Play starts on the usenet release before the search ends.
type earlyTailIndexer struct{ releases []core.Release }

func (e *earlyTailIndexer) Name() string { return "early" }
func (e *earlyTailIndexer) Search(ctx context.Context, req core.SearchRequest) ([]core.Release, error) {
	return e.SearchWith(ctx, req, nil)
}
func (e *earlyTailIndexer) SearchWith(ctx context.Context, _ core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	if arrived != nil {
		arrived(slices.Clone(e.releases))
	}
	<-ctx.Done()
	return nil, ctx.Err()
}
func (e *earlyTailIndexer) FetchNZB(_ context.Context, r core.Release) ([]byte, error) {
	return []byte(r.ID), nil
}

// readyHinter counts the asks that reached the plugin side's readiness
// check, the first step of an ask.
type readyHinter struct {
	searchHinter
	reached atomic.Int32
}

func (h *readyHinter) SearchReady(key string) bool {
	h.reached.Add(1)
	return h.searchHinter.SearchReady(key)
}

// When Play starts before the search ends, the search asks nothing:
// playback does not wait for the ask.
func TestSearchCacheHintsEarlyPlayAsksNothing(t *testing.T) {
	torrent := rel("torrent", "The.Signal.1999.720p.WEB-DL.x264-GRP", 3000)
	torrent.Protocol, torrent.InfoHash, torrent.NZBURL = core.ProtocolTorrent, hintHashPublic, ""
	inner := &earlyTailIndexer{releases: []core.Release{rel("fast", "The.Signal.1999.1080p.BluRay.x264-GROUP", 6000), torrent}}
	cfg := testCfg()
	cfg.Debrid = config.Debrid{Providers: []config.DebridProvider{{ID: "rd", Kind: config.DebridRealDebrid, APIKey: "k", Enabled: true}}}
	rd := &realDebridLike{inAcct: map[string]string{}}
	dsvc := debrid.NewService(cfg.Debrid, debrid.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		NewProvider: func(config.DebridProvider, debrid.ProviderOptions) (debrid.Provider, error) { return rd, nil }})
	hinter := &readyHinter{}
	dsvc.SetCacheHinter(hinter)
	svc := New(debrid.NewIndexer(inner, dsvc), fakeHealth{}, nil, cfg, Options{})
	t.Cleanup(func() { _ = svc.Close() })
	result, err := svc.Resolve(hintPlaybackCtx(t), core.ResolveRequest{Title: matrixTitle(), Client: webCaps()})
	if err != nil || result.Release.ID != "fast" {
		t.Fatalf("early Play: %v %v", result, err)
	}
	if err := svc.Close(); err != nil {
		t.Fatal(err)
	}
	if n := hinter.reached.Load(); n != 0 {
		t.Fatalf("an early Play started %d asks", n)
	}
}
