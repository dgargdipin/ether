package catalog_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	_ "github.com/braedonsaunders/ether/internal/state"
)

func TestGetMovieOnDemand(t *testing.T) {
	ctx := context.Background()
	c := newTestCatalog(t, fakeTMDB(t))
	m, err := c.Get(ctx, core.MovieKey(550))
	if err != nil {
		t.Fatal(err)
	}
	if m.Title != "Fjord Harbor" || m.IDs.IMDB != "tt0137523" || m.ContentRating != "R" || m.Runtime != 139*time.Minute {
		t.Fatalf("movie: %+v", m)
	}
	if m.CollectionID != 10 || m.CollectionName != "Saga Collection" || m.LogoPath != "/logo.png" {
		t.Fatalf("collection/logo: %+v", m)
	}
	if len(m.Cast) != 1 || m.Cast[0].Name != "Theo Varga" || len(m.Directors) != 1 || m.Directors[0].Name != "Mara Ellison" || len(m.Writers) != 1 {
		t.Fatalf("credits: cast=%v dir=%v wr=%v", m.Cast, m.Directors, m.Writers)
	}
	if len(m.Genres) != 1 || m.Genres[0] != "Drama" || len(m.Studios) != 1 || len(m.Countries) != 1 {
		t.Fatalf("facets: %+v", m)
	}
	if len(m.Keywords) != 2 || m.Keywords[0] != "dual identity" {
		t.Fatalf("keywords: %v", m.Keywords)
	}
	if m.SortTitle != "fjord harbor" {
		t.Fatalf("sort title %q", m.SortTitle)
	}
	// Cached in mirror: browsable because it meets thresholds.
	page, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}})
	if err != nil || page.Total != 1 {
		t.Fatalf("browse after get: %+v %v", page, err)
	}
}

func TestShowSeasonsEpisodes(t *testing.T) {
	ctx := context.Background()
	c := newTestCatalog(t, fakeTMDB(t))
	show, err := c.Get(ctx, core.ShowKey(100))
	if err != nil {
		t.Fatal(err)
	}
	if show.ContentRating != "TV-MA" || show.IDs.TVDB != 777 || show.ChildCount != 2 || show.LeafCount != 3 {
		t.Fatalf("show: %+v", show)
	}
	seasons, err := c.Children(ctx, core.ShowKey(100))
	if err != nil || len(seasons) != 3 {
		t.Fatalf("seasons: %v %v", seasons, err)
	}
	if seasons[0].Season != 0 || seasons[1].Key != core.SeasonKey(100, 1) {
		t.Fatalf("season keys: %+v", seasons)
	}
	eps, err := c.Children(ctx, core.SeasonKey(100, 1))
	if err != nil || len(eps) != 2 {
		t.Fatalf("episodes: %v %v", eps, err)
	}
	ep := eps[0]
	if ep.ShowOriginalTitle != "Spectacle Spatial" {
		t.Fatalf("episode lost original series title: %q", ep.ShowOriginalTitle)
	}
	if ep.Key != core.EpisodeKey(100, 1, 1) || ep.StillPath != "/pilot.jpg" || ep.Runtime != 45*time.Minute || ep.ShowIDs.TVDB != 777 || ep.ShowTitle != "Space Show" || ep.ShowYear != show.Year {
		t.Fatalf("episode: %+v", ep)
	}
	// Episode external ids enrich on Get.
	got, err := c.Get(ctx, core.EpisodeKey(100, 1, 2))
	if err != nil {
		t.Fatal(err)
	}
	if got.ShowYear != show.Year {
		t.Fatalf("cached episode lost series year: %d, want %d", got.ShowYear, show.Year)
	}
	if got.ShowOriginalTitle != "Spectacle Spatial" {
		t.Fatalf("cached episode lost original series title: %q", got.ShowOriginalTitle)
	}
	if got.IDs.IMDB != "tt5001001" {
		t.Fatalf("episode imdb: %+v", got.IDs)
	}
	all, err := c.Grandchildren(ctx, core.ShowKey(100))
	if err != nil || len(all) != 4 { // specials 1 + s1 2 + s2 1
		t.Fatalf("grandchildren: %d %v", len(all), err)
	}
}

func TestNextEpisode(t *testing.T) {
	ctx := context.Background()
	c := newTestCatalog(t, fakeTMDB(t))
	if _, err := c.Get(ctx, core.ShowKey(100)); err != nil {
		t.Fatal(err)
	}
	next, err := c.NextEpisode(ctx, core.EpisodeKey(100, 1, 1))
	if err != nil || next.Key != core.EpisodeKey(100, 1, 2) {
		t.Fatalf("next same season: %+v %v", next, err)
	}
	next, err = c.NextEpisode(ctx, core.EpisodeKey(100, 1, 2)) // crosses season boundary
	if err != nil || next.Key != core.EpisodeKey(100, 2, 1) {
		t.Fatalf("next cross season: %+v %v", next, err)
	}
	next, err = c.NextEpisode(ctx, core.EpisodeKey(100, 0, 1)) // special -> S1E1, never into specials
	if err != nil || next.Key != core.EpisodeKey(100, 1, 1) {
		t.Fatalf("next after special: %+v %v", next, err)
	}
	if _, err := c.NextEpisode(ctx, core.EpisodeKey(100, 2, 1)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("last episode: want ErrNotFound got %v", err)
	}
	if _, err := c.NextEpisode(ctx, core.MovieKey(550)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("movie key: want ErrNotFound got %v", err)
	}
}

func TestNextStoredEpisodeDoesNotLeaveTheCatalogue(t *testing.T) {
	ctx := context.Background()
	c := newTestCatalog(t, fakeTMDB(t))
	for _, key := range []core.RatingKey{core.ShowKey(100), core.EpisodeKey(100, 0, 1), core.EpisodeKey(100, 1, 1), core.EpisodeKey(100, 1, 2), core.EpisodeKey(100, 2, 1)} {
		if _, err := c.Get(ctx, key); err != nil {
			t.Fatal(key, err)
		}
	}
	next, err := c.NextStoredEpisode(ctx, core.EpisodeKey(100, 1, 1))
	if err != nil || next.Key != core.EpisodeKey(100, 1, 2) {
		t.Fatalf("stored next: %+v %v", next, err)
	}
	next, err = c.NextStoredEpisode(ctx, core.EpisodeKey(100, 1, 2))
	if err != nil || next.Key != core.EpisodeKey(100, 2, 1) {
		t.Fatalf("stored cross season: %+v %v", next, err)
	}
	next, err = c.NextStoredEpisode(ctx, core.EpisodeKey(100, 0, 1))
	if err != nil || next.Key != core.EpisodeKey(100, 1, 1) {
		t.Fatalf("stored after special: %+v %v", next, err)
	}
	if _, err := c.NextStoredEpisode(ctx, core.EpisodeKey(100, 2, 1)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("stored last: %v", err)
	}
}

func TestSyncBuildsBrowsableSet(t *testing.T) {
	ctx := context.Background()
	c := newTestCatalog(t, fakeTMDB(t))
	if err := c.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	stats, err := c.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Movies: Fjord Harbor (pop+votes), Family Fun (pop), Old Classic (votes). Not Obscure Nothing.
	if stats.BrowsableMovies != 3 || stats.BrowsableShows != 1 {
		t.Fatalf("stats: %+v", stats)
	}
	if stats.LastSync.IsZero() {
		t.Fatal("last sync not recorded")
	}
	page, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Query: "Obscure"}})
	if err != nil || page.Total != 0 {
		t.Fatalf("obscure should not be browsable: %+v", page)
	}
}

func TestBrowseFiltersSortPaging(t *testing.T) {
	ctx := context.Background()
	c := newTestCatalog(t, fakeTMDB(t))
	if err := c.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	// Enrich the two mains so runtime/rating-cert/studio facets exist.
	if _, err := c.Get(ctx, core.MovieKey(550)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, core.MovieKey(551)); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		q    core.BrowseQuery
		want []string
	}{
		{"genre", core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, Genres: []string{"Family"}}}, []string{"Family Fun"}},
		{"year", core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, YearFrom: 1990, YearTo: 1999}}, []string{"Fjord Harbor"}},
		{"minRating", core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, MinRating: 8.5}, Sort: core.SortRating, Desc: true}, []string{"Old Classic"}},
		{"maxRuntime", core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, MaxRuntime: 2 * time.Hour}}, []string{"Family Fun"}},
		{"person", core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, Person: 287}}, []string{"Fjord Harbor"}},
		{"studio", core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, Studio: "Northlight"}}, []string{"Fjord Harbor"}},
		{"country", core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, Countries: []string{"United States of America"}}}, []string{"Fjord Harbor"}},
		{"contentRatings", core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, ContentRatings: []string{"PG"}}}, []string{"Family Fun"}},
		{"maxContentRating PG excludes R", core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, MaxContentRating: "PG"}}, []string{"Family Fun"}}, // Old Classic unrated -> allowed
		{"collection", core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, Collection: 10}}, []string{"Fjord Harbor"}},
		{"query", core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, Query: "fjord"}}, []string{"Fjord Harbor"}},
		{"language", core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, Languages: []string{"fr"}}}, []string{}},
		{"includeKeys", core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, IncludeKeys: []core.RatingKey{core.MovieKey(551)}}}, []string{"Family Fun"}},
		{"includeKeys empty", core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, IncludeKeys: []core.RatingKey{}}}, []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			page, err := c.Browse(ctx, tc.q)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, it := range page.Items {
				got = append(got, it.Title)
			}
			if len(got) != len(tc.want) {
				t.Fatalf("got %v want %v", got, tc.want)
			}
			for _, w := range tc.want {
				found := false
				for _, g := range got {
					if g == w {
						found = true
					}
				}
				if !found {
					t.Fatalf("got %v want containing %q", got, w)
				}
			}
			if page.Total != len(tc.want) {
				t.Fatalf("total %d want %d", page.Total, len(tc.want))
			}
		})
	}
	// Sort by title ascending + paging.
	page, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: core.SortTitle, Limit: 2, Offset: 0})
	if err != nil || page.Total != 3 || len(page.Items) != 2 {
		t.Fatalf("page1: %+v %v", page, err)
	}
	if page.Items[0].Title != "Family Fun" || page.Items[1].Title != "Fjord Harbor" {
		t.Fatalf("title sort: %v", []string{page.Items[0].Title, page.Items[1].Title})
	}
	page2, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: core.SortTitle, Limit: 2, Offset: 2})
	if err != nil || len(page2.Items) != 1 || page2.Items[0].Title != "Old Classic" {
		t.Fatalf("page2: %+v %v", page2, err)
	}
	// Popularity desc.
	pop, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: core.SortPopularity, Desc: true})
	if err != nil || pop.Items[0].Title != "Fjord Harbor" {
		t.Fatalf("pop sort: %+v %v", pop, err)
	}
}

func TestFacets(t *testing.T) {
	ctx := context.Background()
	c := newTestCatalog(t, fakeTMDB(t))
	if err := c.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, core.MovieKey(550)); err != nil {
		t.Fatal(err)
	}
	genres, err := c.Facet(ctx, core.TypeMovie, "genre")
	if err != nil || len(genres) == 0 {
		t.Fatalf("genre facet: %v %v", genres, err)
	}
	foundDrama := false
	for _, g := range genres {
		if g.Key == "Drama" && g.Count >= 2 {
			foundDrama = true
		}
	}
	if !foundDrama {
		t.Fatalf("drama facet: %v", genres)
	}
	decades, err := c.Facet(ctx, core.TypeMovie, "decade")
	if err != nil || len(decades) == 0 || decades[0].Title == decades[0].Key {
		t.Fatalf("decade facet: %v %v", decades, err) // Title should be "2020s" style
	}
	years, err := c.Facet(ctx, core.TypeMovie, "year")
	if err != nil || len(years) != 3 {
		t.Fatalf("year facet: %v %v", years, err)
	}
	ratings, err := c.Facet(ctx, core.TypeMovie, "contentRating")
	if err != nil || len(ratings) != 1 || ratings[0].Key != "R" {
		t.Fatalf("rating facet: %v %v", ratings, err)
	}
	if _, err := c.Facet(ctx, core.TypeMovie, "bogus"); err == nil {
		t.Fatal("bogus facet should error")
	}
}

// A search hit is a summary: it is not stored, and does not join the
// library's listings, until someone opens it (owner decision, 0.3.6).
func TestSearchDoesNotStoreHits(t *testing.T) {
	ctx := context.Background()
	c := newTestCatalog(t, fakeTMDB(t))
	res, err := c.Search(ctx, "Hidden", nil, 10)
	if err != nil || len(res) != 1 || res[0].Title != "Hidden Gem" {
		t.Fatalf("search: %v %v", res, err)
	}
	c.WaitRefreshes()
	page, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Query: "Hidden"}})
	if err != nil || page.Total != 0 {
		t.Fatalf("searched title listed: %+v %v", page, err)
	}
	if got, err := c.StoredTitle(ctx, res[0].Key); err != nil || got.Title != "Hidden Gem" {
		t.Fatalf("search summary not readable: %v %v", got, err)
	}
}

func TestListSimilarCollectionByExternal(t *testing.T) {
	ctx := context.Background()
	c := newTestCatalog(t, fakeTMDB(t))
	items, err := c.List(ctx, "trending_day", core.TypeMovie, 10)
	if err != nil || len(items) != 1 || items[0].Title != "Fjord Harbor" {
		t.Fatalf("list: %v %v", items, err)
	}
	all, err := c.List(ctx, "trending_week", "", 10)
	if err != nil || len(all) != 2 {
		t.Fatalf("list all: %v %v", all, err)
	}
	sim, err := c.BuildSimilar(ctx, core.MovieKey(550), 10)
	if err != nil || len(sim) != 2 { // Family Fun (both, deduped) + Saga Two
		t.Fatalf("similar: %v %v", sim, err)
	}
	if sim[0].Title != "Family Fun" {
		t.Fatalf("recommendations first: %v", sim)
	}
	name, parts, err := c.Collection(ctx, 10)
	if err != nil || name != "Saga Collection" || len(parts) != 2 || parts[0].Title != "Fjord Harbor" {
		t.Fatalf("collection: %q %v %v", name, parts, err) // sorted by release
	}
	byIMDB, err := c.ByExternalID(ctx, "imdb", "tt0137523")
	if err != nil || byIMDB.Key != core.MovieKey(550) {
		t.Fatalf("by imdb: %+v %v", byIMDB, err)
	}
	byTVDB, err := c.ByExternalID(ctx, "tvdb", "777")
	if err != nil || byTVDB.Key != core.ShowKey(100) {
		t.Fatalf("by tvdb: %+v %v", byTVDB, err)
	}
	if _, err := c.ByExternalID(ctx, "imdb", "tt0000000"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing ext: %v", err)
	}
}

func TestUnreleasedVisibility(t *testing.T) {
	ctx := context.Background()
	{
		c := newTestCatalogCfg(t, nil, config.Catalog{})
		for _, typ := range []core.MediaType{core.TypeMovie, core.TypeShow} {
			for i, date := range []time.Time{time.Now().AddDate(1, 0, 0), {}} {
				key := core.MovieKey(int64(9000 + i))
				if typ == core.TypeShow {
					key = core.ShowKey(int64(9000 + i))
				}
				title := core.Title{Key: key, Type: typ, Title: "Unreleased", Released: date, Popularity: 50}
				if err := c.UpsertTitle(ctx, title, true); err != nil {
					t.Fatal(err)
				}
				if _, err := c.Get(ctx, key); !errors.Is(err, core.ErrNotFound) {
					t.Fatalf("Get returned unreleased title: %v", err)
				}
				if catalog.MeetsThreshold(config.Catalog{}, title, time.Now()) {
					t.Fatal("unreleased title met the catalogue threshold")
				}
			}
		}
		page, err := c.Browse(ctx, core.BrowseQuery{})
		if err != nil || page.Total != 0 || len(page.Items) != 0 {
			t.Fatalf("browse %+v: %v", page, err)
		}
		titles, err := c.Search(ctx, "Unreleased", nil, 20)
		if err != nil || len(titles) != 0 {
			t.Fatalf("search returned unreleased: %+v %v", titles, err)
		}
	}
}

func TestUpsertPreservesBrowsableAndDetails(t *testing.T) {
	ctx := context.Background()
	c := newTestCatalog(t, nil)
	detail := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, IDs: core.IDs{TMDB: 1, IMDB: "tt1"},
		Title: "Detailed", Tagline: "tag", Genres: []string{"Drama"}, ContentRating: "R", Popularity: 10,
		Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)}
	if err := c.UpsertTitle(ctx, detail, true); err != nil {
		t.Fatal(err)
	}
	summary := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, IDs: core.IDs{TMDB: 1}, Title: "Detailed", Popularity: 11}
	if err := c.UpsertTitle(ctx, summary, false); err != nil {
		t.Fatal(err)
	}
	got, err := c.Get(ctx, core.MovieKey(1))
	if err != nil {
		t.Fatal(err)
	}
	if got.Tagline != "tag" || got.IDs.IMDB != "tt1" || len(got.Genres) != 1 || got.ContentRating != "R" {
		t.Fatalf("summary upsert wiped details: %+v", got)
	}
	page, err := c.Browse(ctx, core.BrowseQuery{})
	if err != nil || page.Total != 1 {
		t.Fatalf("browsable lost: %+v %v", page, err)
	}
}

func TestGetOfflineAndNotFound(t *testing.T) {
	ctx := context.Background()
	c := newTestCatalog(t, nil)
	if _, err := c.Get(ctx, core.MovieKey(424242)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("offline missing: %v", err)
	}
	if _, err := c.Get(ctx, core.CollectionKey(10)); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("collection key via Get: %v", err)
	}
	items, err := c.List(ctx, "top_rated", core.TypeMovie, 5)
	if err != nil || len(items) != 0 {
		t.Fatalf("offline list: %v %v", items, err)
	}
}

func TestStatsCacheAndTimeoutFallback(t *testing.T) {
	ctx := context.Background()
	c := newTestCatalog(t, fakeTMDB(t))
	if err := c.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	s1, err := c.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s1.BrowsableMovies != 3 || s1.HomeReleasePending != 3 {
		t.Fatalf("initial stats: %+v", s1)
	}
	// Adding a browsable movie advances writeGen and invalidates cached counts;
	// if the status call times out while SQLite is busy, Stats returns the last
	// known snapshot instead of failing the health check.
	if err := c.UpsertTitle(ctx, core.Title{
		Key: core.MovieKey(9999), Type: core.TypeMovie, IDs: core.IDs{TMDB: 9999},
		Title: "Extra", Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC),
	}, true); err != nil {
		t.Fatal(err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	fallback, err := c.Stats(canceledCtx)
	if err != nil {
		t.Fatalf("Stats with canceled context failed instead of serving cached snapshot: %v", err)
	}
	if fallback.BrowsableMovies != 3 {
		t.Fatalf("fallback stats = %+v, want cached BrowsableMovies=3", fallback)
	}
	s2, err := c.Stats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if s2.BrowsableMovies != 4 || s2.HomeReleasePending != 4 {
		t.Fatalf("updated stats: %+v", s2)
	}
}

func TestRecentAirMatchesAddedOrder(t *testing.T) {
	ctx := context.Background()
	c := newTestCatalog(t, fakeTMDB(t))
	if err := c.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	for _, key := range []core.RatingKey{core.ShowKey(100), core.EpisodeKey(100, 1, 1), core.EpisodeKey(100, 1, 2), core.EpisodeKey(100, 2, 1)} {
		if _, err := c.Get(ctx, key); err != nil {
			t.Fatal(key, err)
		}
	}
	page, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, KnownAddedDate: true}, Sort: core.SortAdded, Desc: true, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	got, done, err := c.RecentAir(ctx, core.TypeMovie, 0, 5)
	if err != nil || !done {
		t.Fatalf("movies: %v done=%v", err, done)
	}
	if len(got) != len(page.Items) {
		t.Fatalf("movies %d vs browse %d", len(got), len(page.Items))
	}
	for i := range got {
		if got[i].Key != page.Items[i].Key || got[i].AddedAt.IsZero() {
			t.Fatalf("movie %d: got %v %v browse %v", i, got[i].Key, got[i].AddedAt, page.Items[i].Key)
		}
	}
	shows, _, err := c.RecentAir(ctx, core.TypeShow, 0, 5)
	if err != nil || len(shows) != 1 || shows[0].Key != core.ShowKey(100) || shows[0].AddedAt.IsZero() {
		t.Fatalf("show: %+v %v", shows, err)
	}
	counts, err := c.CountUnplayedAired(ctx, 1, []core.RatingKey{core.ShowKey(100), core.SeasonKey(100, 1)}, "")
	if err != nil || counts[core.ShowKey(100)] != 3 || counts[core.SeasonKey(100, 1)] != 2 {
		t.Fatalf("unplayed %+v %v", counts, err)
	}
	showPage, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeShow, KnownAddedDate: true}, Sort: core.SortAdded, Desc: true, Limit: 5})
	if err != nil || len(showPage.Items) == 0 || !shows[0].AddedAt.Equal(showPage.Items[0].AddedAt) {
		added := time.Time{}
		if len(showPage.Items) > 0 {
			added = showPage.Items[0].AddedAt
		}
		t.Fatalf("show added %v browse %v err %v", shows[0].AddedAt, added, err)
	}
}

func TestTitlesInFilterBatch(t *testing.T) {
	ctx := context.Background()
	c := newTestCatalog(t, fakeTMDB(t))
	if err := c.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, core.MovieKey(550)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Get(ctx, core.MovieKey(551)); err != nil {
		t.Fatal(err)
	}
	f := core.Filter{Type: core.TypeMovie, Genres: []string{"Family"}}
	keys := []core.RatingKey{core.MovieKey(550), core.MovieKey(551), core.MovieKey(999999)}
	members, err := c.TitlesInFilter(ctx, f, keys)
	if err != nil {
		t.Fatal(err)
	}
	if members[core.MovieKey(550)] || !members[core.MovieKey(551)] || members[core.MovieKey(999999)] {
		t.Fatalf("batch membership = %v", members)
	}
	one, err := c.TitleInFilter(ctx, f, core.MovieKey(551))
	if err != nil || !one {
		t.Fatalf("TitleInFilter = %v, %v", one, err)
	}
}
