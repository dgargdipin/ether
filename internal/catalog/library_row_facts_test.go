package catalog

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestLibraryRowFactBatchPreservesBrowseWindows(t *testing.T) {
	c := newChunkTestCatalog(t)
	now := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	ctx := t.Context()
	premiere, aired := now.AddDate(-1, 0, 0), now.AddDate(0, 0, -2)
	movie, show, other, adult := core.MovieKey(11), core.ShowKey(22), core.ShowKey(33), core.MovieKey(44)
	seed := []core.Title{
		{Key: movie, Type: core.TypeMovie, Title: "Film", Released: premiere, Genres: []string{"Drama"}, AlternativeTitles: []string{"Film title"}},
		{Key: show, Type: core.TypeShow, Title: "Series", Released: premiere, Keywords: []string{"mystery"}, Cast: []core.Person{{Name: "Actor", TMDB: 12}}},
		{Key: other, Type: core.TypeShow, Title: "Another series", Released: premiere, Studios: []string{"Studio"}},
		{Key: adult, Type: core.TypeMovie, Title: "Adult film", Released: premiere, Adult: true},
		{Key: core.SeasonKey(22, 1), Type: core.TypeSeason, Title: "Season", ShowKey: show, Season: 1, Released: aired},
		{Key: core.EpisodeKey(22, 1, 1), Type: core.TypeEpisode, Title: "Pilot", ShowKey: show, Season: 1, Episode: 1, Released: aired},
	}
	if err := c.upsertMany(ctx, seed, upsertOpts{browsable: true, detail: true}); err != nil {
		t.Fatal(err)
	}
	read := func(ctx context.Context, batch bool) [][]core.Title {
		t.Helper()
		browse, counts := c.DeferSearchShowCounts(ctx)
		var complete func([][]core.Title) error
		if batch {
			browse, complete = c.DeferLibraryRowFacts(browse)
		}
		var pages [][]core.Title
		for _, filter := range []core.Filter{
			{Type: core.TypeMovie, IncludeKeys: []core.RatingKey{adult, movie}},
			{Type: core.TypeShow, IncludeKeys: []core.RatingKey{other, show}},
			{Type: core.TypeShow, IncludeKeys: []core.RatingKey{show}},
		} {
			filter.LocalOnly, filter.KnownAddedDate = true, true
			page, err := c.Browse(browse, core.BrowseQuery{Filter: filter, Sort: core.SortAdded, Desc: true, Limit: 10, NoTotal: true})
			if err != nil {
				t.Fatal(err)
			}
			pages = append(pages, page.Items)
		}
		if complete != nil {
			if err := complete(pages); err != nil {
				t.Fatal(err)
			}
		}
		for _, page := range pages {
			if err := counts(page); err != nil {
				t.Fatal(err)
			}
		}
		return pages
	}
	want := read(WithFreshPageTitleSnapshots(reqmemo.With(ctx)), false)
	measured, stats := store.WithQueryStats(WithFreshPageTitleSnapshots(reqmemo.With(ctx)))
	stats.TrackAllStatements()
	got := read(measured, true)
	if len(got[0]) != 1 || got[0][0].Key != movie || len(got[1]) != 2 || got[1][0].Key != show ||
		!got[1][0].AddedAt.Equal(aired) || len(got[2]) != 1 || got[2][0].Key != show {
		t.Fatalf("wrong library windows: %+v", got)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("batched windows differ from independent browses\ngot:  %+v\nwant: %+v", got, want)
	}
	var reads int64
	for _, stmt := range stats.Statements() {
		if strings.Contains(stmt.SQL, "SELECT key, tag, a, b, c, d, e, f, g, extra, cinema") {
			reads += stmt.Count
		}
	}
	if reads != 1 {
		t.Fatalf("full title fact reads = %d, want one across three windows", reads)
	}
}

func TestLibraryRowFactBatchReusesFactsUntilCatalogueChanges(t *testing.T) {
	c := newChunkTestCatalog(t)
	now := time.Date(2025, 6, 1, 12, 0, 30, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	show := core.Title{Key: core.ShowKey(41), Type: core.TypeShow, Title: "Series", Released: now.AddDate(-1, 0, 0), Genres: []string{"Drama"}}
	episode := core.Title{Key: core.EpisodeKey(41, 1, 1), Type: core.TypeEpisode, Title: "Pilot", ShowKey: show.Key, Season: 1, Episode: 1, Released: now.Add(-time.Second)}
	write := func(titles ...core.Title) {
		t.Helper()
		if err := c.upsertMany(t.Context(), titles, upsertOpts{browsable: true, detail: true}); err != nil {
			t.Fatal(err)
		}
	}
	write(show, episode)
	ctx, stats := store.WithQueryStats(WithFreshPageTitleSnapshots(t.Context()))
	stats.TrackAllStatements()
	prepare := func(cutoffs ...time.Time) ([][]core.Title, func([][]core.Title) error) {
		t.Helper()
		browse, _ := c.DeferSearchShowCounts(ctx)
		browse, complete := c.DeferLibraryRowFacts(browse)
		var pages [][]core.Title
		for _, asOf := range cutoffs {
			// Cover the per-window cutoff independently of when the shared
			// metadata hydration runs.
			page := []core.Title{{Key: show.Key, Type: show.Type, Released: show.Released}}
			if !deferLibraryRowFacts(browse, page) {
				t.Fatal("series window was not deferred")
			}
			if err := c.applyBrowseAddedTimes(browse, page, asOf); err != nil {
				t.Fatal(err)
			}
			pages = append(pages, page)
		}
		return pages, complete
	}
	hydrate := func(wantGenre string) {
		t.Helper()
		pages, complete := prepare(now.Add(-2*time.Second), now)
		if err := complete(pages); err != nil {
			t.Fatal(err)
		}
		if !pages[0][0].AddedAt.Equal(show.Released) || !pages[1][0].AddedAt.Equal(episode.Released) {
			t.Fatalf("window cutoffs changed: %v and %v", pages[0][0].AddedAt, pages[1][0].AddedAt)
		}
		for _, page := range pages {
			if !reflect.DeepEqual(page[0].Genres, []string{wantGenre}) {
				t.Fatalf("series genres = %v, want %s", page[0].Genres, wantGenre)
			}
		}
	}
	hydrate("Drama")
	hydrate("Drama")
	stale, complete := prepare(now)
	show.Genres = []string{"Comedy"}
	write(show)
	if err := complete(stale); !errors.Is(err, core.ErrNotAvailable) || len(stale[0][0].Genres) != 0 {
		t.Fatalf("stale batch published after catalogue write: %+v, err = %v", stale, err)
	}
	hydrate("Comedy")
	var reads int64
	for _, stmt := range stats.Statements() {
		if strings.Contains(stmt.SQL, "SELECT key, tag, a, b, c, d, e, f, g, extra, cinema") {
			reads += stmt.Count
		}
	}
	if reads != 2 {
		t.Fatalf("full title fact reads = %d, want one per catalogue generation", reads)
	}
}

func TestBrowseVoteCountSamplePreservesPopularityWindow(t *testing.T) {
	c := newChunkTestCatalog(t)
	now := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	older := now.AddDate(-2, 0, 0)
	seed := []core.Title{
		{Key: core.ShowKey(11), Type: core.TypeShow, Title: "First", Released: older, VoteCount: 400, Popularity: 20, Genres: []string{"Drama"}},
		{Key: core.ShowKey(12), Type: core.TypeShow, Title: "Second", Released: older, VoteCount: 600, Popularity: 10, Genres: []string{"Comedy"}},
		{Key: core.ShowKey(13), Type: core.TypeShow, Title: "Adult", Released: older, VoteCount: 900, Popularity: 30, Adult: true},
	}
	if err := c.upsertMany(t.Context(), seed, upsertOpts{browsable: true, detail: true}); err != nil {
		t.Fatal(err)
	}
	ctx, stats := store.WithQueryStats(WithFreshPageTitleSnapshots(t.Context()))
	stats.TrackAllStatements()
	q := core.BrowseQuery{Filter: core.Filter{Type: core.TypeShow}, Sort: core.SortPopularity, Desc: true, Limit: 2, NoTotal: true, VoteCountSample: true}
	sample, err := c.Browse(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	for _, stmt := range stats.Statements() {
		if strings.Contains(stmt.SQL, "SELECT key, tag, a, b, c, d, e, f, g, extra, cinema") {
			t.Fatalf("vote sample hydrated title facts: %s", stmt.SQL)
		}
	}
	q.VoteCountSample = false
	full, err := c.Browse(ctx, q)
	if err != nil {
		t.Fatal(err)
	}
	if len(sample.Items) != 2 || len(full.Items) != 2 || sample.Items[0].Key != seed[0].Key || sample.Items[1].Key != seed[1].Key {
		t.Fatalf("wrong popularity window: sample=%+v, full=%+v", sample, full)
	}
	for i, title := range full.Items {
		if got := sample.Items[i]; got.Key != title.Key || got.VoteCount != title.VoteCount || len(title.Genres) == 0 {
			t.Fatalf("different votes, order or missing full genres: sample=%+v, full=%+v", got, title)
		}
	}
}
