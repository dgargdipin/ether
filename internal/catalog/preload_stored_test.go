package catalog

import (
	"context"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPreloadResumeTitlesBatchesParentFacts(t *testing.T) {
	c := newChunkTestCatalog(t)
	c.FreezeCacheMinute()
	c.hasEpisodeLayouts.Store(true)
	ctx := WithReadWaitBudget(t.Context(), 0)
	released := c.now().AddDate(-1, 0, 0)
	var episodes []core.RatingKey
	for id := int64(1); id <= 5; id++ {
		show := core.Title{Key: core.ShowKey(id), Type: core.TypeShow, Title: "Series", Released: released,
			Genres: []string{"Drama"}, ContentRating: "TV-14"}
		ep := core.Title{Key: core.EpisodeKey(id, 1, 1), Type: core.TypeEpisode, Title: "Pilot", Released: released,
			ShowKey: show.Key, Season: 1, Episode: 1}
		for _, item := range []core.Title{show, ep} {
			if err := c.upsert(ctx, item, upsertOpts{browsable: true, detail: true}); err != nil {
				t.Fatal(err)
			}
		}
		episodes = append(episodes, ep.Key)
	}

	c.ClearTitleSnapshots()
	ctx, stats := store.WithQueryStats(WithFreshPageTitleSnapshots(ctx))
	stats.TrackAllStatements()
	c.PreloadResumeTitles(ctx, episodes)
	for _, key := range episodes {
		got, err := c.Get(ctx, key)
		if err != nil || got == nil || got.Key != key || got.ContentRating != "TV-14" {
			t.Fatalf("Get(%v) = %+v, %v", key, got, err)
		}
		parent, err := c.loadByKey(ctx, got.ShowKey)
		if err != nil || !reflect.DeepEqual(parent.t.Genres, []string{"Drama"}) {
			t.Fatalf("stored parent of %v = %+v, %v", key, parent, err)
		}
	}
	var factReads int64
	for _, stmt := range stats.Statements() {
		if strings.Contains(stmt.SQL, "detail_at FROM catalog_titles WHERE key=") {
			t.Fatalf("single title read after resume preload: %s (%d calls)", stmt.SQL, stmt.Count)
		}
		if strings.Contains(stmt.SQL, "SELECT key, tag, a, b, c, d, e, f, g, extra, cinema") {
			factReads += stmt.Count
		}
	}
	if factReads != 2 {
		t.Fatalf("got %d fact reads, want one batch for the episodes and one for their shows", factReads)
	}
}

// PreloadStored caches what loadByKey would read, detail time included, so a
// list's series checks are cache hits that Get still judges fresh or stale
// exactly as before.
func TestPreloadStoredMatchesLoadByKey(t *testing.T) {
	ctx := context.Background()
	c := newChunkTestCatalog(t)
	// This test deletes the backing rows; keep its cache minute stable.
	c.FreezeCacheMinute()
	now := c.now()
	var keys []core.RatingKey
	for id := int64(1); id <= 3; id++ {
		show := core.Title{Key: core.ShowKey(id), Type: core.TypeShow, Title: "Show", Genres: []string{"Drama"}, Released: now.AddDate(-1, 0, 0)}
		if err := c.upsert(ctx, show, upsertOpts{browsable: true, detail: id != 2}); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, show.Key)
	}
	want := map[core.RatingKey]*storedTitle{}
	for _, k := range keys {
		st, err := c.loadByKey(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		want[k] = st
	}
	c.cacheMu.Lock()
	c.titleCache = nil
	c.cacheMu.Unlock()
	c.PreloadStored(ctx, append(keys, keys[0], core.ShowKey(99)))
	// Served from the cache: the rows are gone, the generation is not.
	if _, err := c.db.ExecContext(ctx, `DELETE FROM catalog_titles WHERE type='show'`); err != nil {
		t.Fatal(err)
	}
	for _, k := range keys {
		got, err := c.loadByKey(ctx, k)
		if err != nil {
			t.Fatalf("%v not preloaded: %v", k, err)
		}
		if !reflect.DeepEqual(got.t, want[k].t) || !got.detailAt.Equal(want[k].detailAt) || got.detail != want[k].detail {
			t.Fatalf("%v preloaded %+v, loaded %+v", k, got, want[k])
		}
	}
}

func TestFreshPageTitleSnapshotsIgnoreConcurrentCacheFills(t *testing.T) {
	c := newChunkTestCatalog(t)
	c.FreezeCacheMinute()
	ctx := t.Context()
	keys := []core.RatingKey{core.MovieKey(1), core.MovieKey(2)}
	for _, key := range keys {
		title := core.Title{Key: key, Type: core.TypeMovie, Title: "Film", Released: c.now().AddDate(-1, 0, 0)}
		if err := c.upsert(ctx, title, upsertOpts{browsable: true}); err != nil {
			t.Fatal(err)
		}
	}
	readPage := func() int64 {
		t.Helper()
		page, stats := store.WithQueryStats(WithFreshPageTitleSnapshots(ctx))
		if got, err := c.readStoredBatch(page, keys); err != nil || len(got) != len(keys) {
			t.Fatalf("fresh page titles = %v, %v", got, err)
		}
		count := stats.Queries()
		if got, err := c.readStoredBatch(page, keys[:1]); err != nil || len(got) != 1 || stats.Queries() != count {
			t.Fatalf("page subset = %v, %v, statements = %d after %d", got, err, stats.Queries(), count)
		}
		return count
	}

	c.ClearTitleSnapshots()
	cold := readPage()
	c.ClearTitleSnapshots()
	c.PreloadStored(ctx, keys)
	if warm := readPage(); cold == 0 || warm != cold {
		t.Fatalf("fresh page statements: cold %d, after another reader warmed the cache %d", cold, warm)
	}
}

func TestPageMembershipPointsReuseBatchDecisions(t *testing.T) {
	c := newChunkTestCatalog(t)
	movie, show := core.MovieKey(1), core.ShowKey(2)
	for _, title := range []core.Title{
		{Key: movie, Type: core.TypeMovie, Title: "Film"},
		{Key: show, Type: core.TypeShow, Title: "Series"},
	} {
		if err := c.upsert(t.Context(), title, upsertOpts{browsable: true}); err != nil {
			t.Fatal(err)
		}
	}
	ctx, stats := store.WithQueryStats(reqmemo.WithPageSnapshot(t.Context()))
	f := core.Filter{Type: core.TypeMovie}
	members, err := c.TitlesInFilter(ctx, f, []core.RatingKey{movie, show, movie})
	if err != nil || !members[movie] || members[show] || len(members) != 1 {
		t.Fatalf("movie membership = %v, %v", members, err)
	}
	before := stats.Queries()
	for _, key := range []core.RatingKey{show, movie} {
		if got, err := c.TitleInFilter(ctx, f, key); err != nil || got != members[key] {
			t.Fatalf("point membership for %s = %v, %v, want %v", key, got, err, members[key])
		}
	}
	if before == 0 || stats.Queries() != before {
		t.Fatalf("point membership statements = %d after %d", stats.Queries(), before)
	}
	if got, err := c.TitleInFilter(ctx, core.Filter{Type: core.TypeShow}, show); err != nil || !got || stats.Queries() <= before {
		t.Fatalf("different filter reused prior membership: %v, %v, statements=%d", got, err, stats.Queries())
	}
}

// Playlist membership is decided before page hydration. Partial rows must
// keep the same inherited rating and duration as the full title.
func TestPlaylistTitleRowsInheritShowPolicy(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := core.WithCatalogViewer(context.Background(), &core.User{ID: 10, MaxContentRating: "TV-14"})
	premiere := c.now().AddDate(-1, 0, 0)
	show := core.Title{Key: core.ShowKey(7), Type: core.TypeShow, Title: "Series",
		Released: premiere, ContentRating: "TV-MA", Keywords: []string{"drama"}}
	episode := core.Title{Key: core.EpisodeKey(7, 1, 1), Type: core.TypeEpisode, Title: "Pilot",
		ShowKey: show.Key, ShowIDs: core.IDs{TMDB: 7}, Season: 1, Episode: 1, Released: premiere, Runtime: 43 * time.Minute}
	for _, item := range []core.Title{show, episode} {
		if err := c.upsert(ctx, item, upsertOpts{browsable: true, detail: true}); err != nil {
			t.Fatal(err)
		}
	}
	keys := []core.RatingKey{episode.Key, episode.Key}
	rows, err := c.PlaylistTitleRows(ctx, keys, core.FactKeywords)
	if err != nil {
		t.Fatal(err)
	}
	full, err := c.CachedGetMany(ctx, keys)
	if err != nil {
		t.Fatal(err)
	}
	got, want := rows[episode.Key], full[episode.Key]
	if got.Key != episode.Key || got.ContentRating != "TV-MA" || got.ContentRating != want.ContentRating ||
		got.EnforcementRating != want.EnforcementRating || got.Runtime != want.Runtime ||
		!reflect.DeepEqual(got.Keywords, want.Keywords) {
		t.Fatalf("partial policy and runtime differ from display metadata: %+v versus %+v", got, want)
	}
}
