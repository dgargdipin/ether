package catalog

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

const videoTestPerson = 777

// videoTMDB lists a film (1) and three titles TMDB files as videos.
type videoTMDB struct{ TMDB }

func videoMovie(id int64) tmdb.Movie {
	return tmdb.Movie{ID: id, Title: "Title", ReleaseDate: "2020-01-01", Popularity: 50, VoteCount: 500, Video: id != 1}
}

func (videoTMDB) MovieList(context.Context, string, int) (*tmdb.Paged[tmdb.Movie], error) {
	return &tmdb.Paged[tmdb.Movie]{TotalPages: 1, Results: []tmdb.Movie{videoMovie(1), videoMovie(2), videoMovie(3), videoMovie(4)}}, nil
}

func (f videoTMDB) TrendingMovies(ctx context.Context, _ string, page int) (*tmdb.Paged[tmdb.Movie], error) {
	return f.MovieList(ctx, "", page)
}

func (videoTMDB) MovieDetails(_ context.Context, id int64) (*tmdb.MovieDetails, error) {
	return &tmdb.MovieDetails{Movie: videoMovie(id), Credits: &tmdb.Credits{Cast: []tmdb.CastMember{{ID: videoTestPerson, Name: "Person"}}}}, nil
}

func (videoTMDB) PersonCombinedCredits(context.Context, int64) (*tmdb.PersonCombinedCredits, error) {
	out := &tmdb.PersonCombinedCredits{ID: videoTestPerson}
	for id := int64(1); id <= 4; id++ {
		m := videoMovie(id)
		out.Cast = append(out.Cast, tmdb.PersonCredit{MultiResult: tmdb.MultiResult{ID: id, MediaType: "movie", Title: m.Title,
			ReleaseDate: m.ReleaseDate, Popularity: m.Popularity, VoteCount: m.VoteCount, Video: m.Video}})
	}
	return out, nil
}

// TMDB's videos (2) are no films in Trending, Popular or a filmography, also
// once somebody has opened one. A title the library already holds (3) stays
// in it when TMDB calls it a video, and the owner can add one (4).
func TestVideoReleasesAreNotListedAsFilms(t *testing.T) {
	ctx := context.Background()
	client := videoTMDB{}
	c, err := New(store.OpenTest(t), client, config.Catalog{MinPopularity: 10}, nil)
	if err != nil {
		t.Fatal(err)
	}
	held := core.Title{Key: core.MovieKey(3), Type: core.TypeMovie, IDs: core.IDs{TMDB: 3}, Title: "Title", Popularity: 50, Released: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)}
	if err := c.UpsertTitle(ctx, held, true); err != nil {
		t.Fatal(err)
	}
	if _, err := c.IncludeTitle(ctx, core.MovieKey(4)); err != nil {
		t.Fatal(err)
	}
	expect := func(what string, got []core.Title, err error, want ...int64) {
		t.Helper()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		ids := map[int64]bool{}
		for _, title := range got {
			ids[title.Key.TMDB()] = true
		}
		same := len(ids) == len(want)
		for _, id := range want {
			same = same && ids[id]
		}
		if !same {
			t.Errorf("%s: titles %v, want %v", what, ids, want)
		}
	}
	for _, list := range []string{"trending_day", "popular"} {
		got, err := c.List(ctx, list, core.TypeMovie, 20)
		expect(list, got, err, 1, 4)
	}
	c.WaitRefreshes()

	for _, id := range []int64{2, 3} {
		if err := c.fetchMovieDetails(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	c.hydratePersonCredits(ctx, client, client, videoTestPerson)
	for what, filter := range map[string]core.Filter{
		"library":     {Type: core.TypeMovie},
		"filmography": {Type: core.TypeMovie, Person: videoTestPerson},
	} {
		page, err := c.Browse(ctx, core.BrowseQuery{Filter: filter, Limit: 20})
		expect(what, page.Items, err, 1, 3, 4)
	}
	works, _ := c.selectPersonWorks(ctx, func() *tmdb.PersonCombinedCredits {
		credits, _ := client.PersonCombinedCredits(ctx, videoTestPerson)
		return credits
	}())
	expect("person search", works, nil, 1, 4)
}

// A video the owner has a file for is listed in its library like any film,
// also beside the TMDB catalogue: folder membership passes the browse gate,
// and the Radarr sync stores what it lists as browsable.
func TestVideoReleasesWithFilesAreListed(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	c, err := New(db, videoTMDB{}, config.Catalog{MinPopularity: 10}, nil)
	if err != nil {
		t.Fatal(err)
	}
	local, radarr := core.MovieKey(5), core.MovieKey(6)
	if err := c.EnsureLocalMatchStored(ctx, local); err != nil {
		t.Fatal(err)
	}
	if err := c.UpsertCollectionTitles(ctx, []core.Title{c.movieToTitle(ctx, videoMovie(6))}); err != nil {
		t.Fatal(err)
	}
	folder := core.LocalCatalogueSource(37)
	for source, key := range map[string]core.RatingKey{folder: local, "arr:radarr": radarr} {
		if _, err := db.ExecContext(ctx, `INSERT INTO libraries_catalogue_members(source_id,key) VALUES(?,?)`, source, int64(key)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO arr_titles(source_id,arr_id,key,arr_url,data) VALUES('arr:radarr',1,?,'','{"hasFile":true}')`, int64(radarr)); err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		sources []string
		want    core.RatingKey
	}{
		"folder library":            {[]string{folder}, local},
		"catalogue and folder":      {[]string{"tmdb-movies", folder}, local},
		"Radarr library":            {[]string{"arr:radarr"}, radarr},
		"catalogue beside Radarr":   {nil, radarr}, // libraryBrowseFilter drops the sources here
		"Radarr and folder library": {[]string{"arr:radarr", folder}, local},
	} {
		page, err := c.Browse(ctx, core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie, CatalogueSources: tc.sources}, Limit: 20})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		listed := false
		for _, title := range page.Items {
			listed = listed || title.Key == tc.want
		}
		if !listed {
			t.Errorf("%s: %d is not listed in %+v", name, tc.want, page.Items)
		}
	}
}
