package experience

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRecentlyAddedBatchesRestrictedShareLabels(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	policy, err := safety.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	policy.SetOwnerTags(cat)
	viewer := &core.User{ID: 7, MaxContentRating: "PG"}
	policy.SetPlexShare(func(u *core.User) safety.PlexShare {
		if u.ID != viewer.ID {
			return safety.PlexShare{FilterMovies: "label!=Kids"}
		}
		return safety.PlexShare{
			FilterMovies:     "contentRating<=G|label=Kids|label!=Hidden",
			FilterTelevision: "label=Series",
		}
	})
	addTag := func(key core.RatingKey, tag string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, "INSERT INTO catalog_owner_tags(key,tag) VALUES(?,?)", key, tag); err != nil {
			t.Fatal(err)
		}
	}

	// The restricted scan must reach its existing limit to find the last
	// allowed movie and must never read the movie just beyond that limit.
	movies := make([]core.Title, 1001)
	for i := range movies {
		movies[i] = core.Title{
			Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie,
			ContentRating: "PG", CollectionName: "Other",
		}
	}
	movies[1].CollectionName = "Kids"
	movies[2].CollectionName, movies[2].ContentRating = "Kids", "R"
	movies[999].CollectionName = "Kids"
	movies[1000].CollectionName = "Kids"
	addTag(movies[0].Key, "kids")
	addTag(movies[1].Key, "hidden")
	allowedShow := core.ShowKey(1)
	blockedShow := core.ShowKey(2)
	addTag(allowedShow, "series")

	recent := Recent{Visibility: Visibility{
		Policy: policy,
		GetTitle: func(_ context.Context, key core.RatingKey) (*core.Title, error) {
			return &core.Title{Key: key, Type: core.TypeShow, ContentRating: "TV-PG"}, nil
		},
	}}
	read := func(t *testing.T, u *core.User, candidates []core.Title, want ...core.Title) {
		t.Helper()
		request, stats := store.WithQueryStats(reqmemo.With(ctx))
		stats.TrackAllStatements()
		var pages int64
		walked := 0
		got, more, err := recent.Added(request, u, candidates[0].Type, 2, func(_ context.Context, q core.BrowseQuery) (core.Page, error) {
			pages++
			if q.Offset != walked || q.Limit > 500 || q.Offset+q.Limit > 1000 {
				t.Fatalf("unbounded or non-contiguous page at offset %d: %+v", walked, q)
			}
			end := min(q.Offset+q.Limit, len(candidates))
			walked = end
			return core.Page{Items: candidates[q.Offset:end]}, nil
		})
		if err != nil || more || walked != min(len(candidates), 1000) || len(got) != len(want) {
			t.Fatalf("got %+v, want %+v, more %v, walked %d, err %v", got, want, more, walked, err)
		}
		if !slices.EqualFunc(got, want, func(a, b core.Title) bool {
			return a.Key == b.Key && a.ShowKey == b.ShowKey && a.CollectionName == b.CollectionName
		}) {
			t.Fatalf("got %+v, want %+v", got, want)
		}
		var batches int64
		for _, stmt := range stats.Statements() {
			if !strings.Contains(stmt.SQL, "catalog_owner_tags") {
				continue
			}
			if strings.Contains(stmt.SQL, "AS show_key) facts") {
				t.Errorf("scalar share-label read ran %d times: %s", stmt.Count, stmt.SQL)
			}
			if strings.HasPrefix(stmt.SQL, "WITH facts(name,title_key,show_key) AS (") {
				batches += stmt.Count
			}
		}
		if batches < 1 || batches > pages {
			t.Fatalf("share-label batches = %d for %d browse pages", batches, pages)
		}
	}

	t.Run("owner rating overrides the share rating and preserves label denials", func(t *testing.T) {
		read(t, viewer, movies, movies[0], movies[999])
		read(t, &core.User{ID: viewer.ID}, movies)
	})
	t.Run("viewer and title projections", func(t *testing.T) {
		alternate := movies[999]
		alternate.CollectionName = "Other"
		candidates := []core.Title{movies[999], alternate}
		read(t, viewer, candidates, movies[999])
		read(t, &core.User{ID: 8, MaxContentRating: "PG"}, candidates, alternate)
	})
	t.Run("parent is checked for the exact child projection", func(t *testing.T) {
		hidden := core.Title{
			Key: core.EpisodeKey(1, 1, 1), ShowKey: blockedShow, Type: core.TypeEpisode,
			ContentRating: "TV-PG", CollectionName: "Series",
		}
		visible := hidden
		visible.ShowKey = allowedShow
		read(t, viewer, []core.Title{hidden, visible}, visible)
	})
	t.Run("fresh request sees tag revocation", func(t *testing.T) {
		if _, err := db.ExecContext(ctx, "DELETE FROM catalog_owner_tags WHERE key=? AND tag='kids'", movies[0].Key); err != nil {
			t.Fatal(err)
		}
		read(t, viewer, movies, movies[999])
	})
}
