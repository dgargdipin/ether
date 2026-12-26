package plex

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type playlistScopedExperience struct{ frontend.Experience }

func (playlistScopedExperience) PublishedViews(context.Context) ([]frontend.View, error) {
	return []frontend.View{
		{ID: "1", LibraryID: core.LibraryMovies, Name: "Movies", Type: core.TypeMovie, Native: plexBaseMovie},
		{ID: "1001", LibraryID: 1001, Name: "Family", Type: core.TypeMovie, Native: plexBaseMovie},
	}, nil
}

func (playlistScopedExperience) LibraryBrowseFilter(_ context.Context, _ *core.User, id string, f core.Filter) (core.Filter, bool, error) {
	if id == "1001" {
		f.Genres = append(f.Genres, "Family")
		return f, true, nil
	}
	return f, false, nil
}

func (playlistScopedExperience) LibraryMembers(_ context.Context, id core.LibraryID, keys []core.RatingKey) (map[core.RatingKey]bool, bool, error) {
	m := map[core.RatingKey]bool{}
	for _, k := range keys {
		if k == core.MovieKey(77001) {
			m[k] = true
		}
	}
	return m, id == 1001, nil
}

type unavailableMembershipExperience struct{ playlistScopedExperience }

func (unavailableMembershipExperience) LibraryMembers(context.Context, core.LibraryID, []core.RatingKey) (map[core.RatingKey]bool, bool, error) {
	return nil, true, errors.New("membership unavailable")
}

func TestSectionMembershipFiltering(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	items := []core.Title{
		{Key: core.MovieKey(77001), Type: core.TypeMovie},
		{Key: core.MovieKey(77002), Type: core.TypeMovie},
	}
	reader := playlistScopedExperience{f.srv.exp()}
	for _, tc := range []struct {
		name string
		id   core.LibraryID
		exp  frontend.Experience
		want int
	}{
		{"scoped", 1001, reader, 1},
		{"unscoped", core.LibraryMovies, reader, 2},
		{"error", 1001, unavailableMembershipExperience{reader}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f.srv.bindHost(frontend.Host{Experience: tc.exp})
			got := f.srv.filterSectionMembers(context.Background(), Section{LibraryID: tc.id}, items)
			if len(got) != tc.want || (tc.want == 1 && got[0].Key != items[0].Key) {
				t.Fatalf("got %v, want %d titles", titleKeys(got), tc.want)
			}
		})
	}
}

func TestSectionPlayQueueAndSmartPlaylistRespectLibraryScope(t *testing.T) {
	f := newFixture()
	defer f.srv.Close()
	for i, g := range []string{"Family", "Horror", "Drama"} {
		k := core.MovieKey(int64(77001 + i))
		f.catalog.titles[k] = core.Title{Key: k, Type: core.TypeMovie, Title: "Hunt " + g, Genres: []string{g}, IDs: core.IDs{TMDB: int64(77001 + i)}, Released: fixedNow.Add(-time.Hour * 24 * 365)}
	}
	f.srv.bindHost(frontend.Host{Experience: playlistScopedExperience{f.srv.exp()}})
	u := ownerUser
	pr := &Request{User: &u}
	ctx := withRequest(context.Background(), pr)
	uri := "/library/sections/1001/all?type=1"
	want := core.MovieKey(77001)
	keys, err := f.srv.expandURI(ctx, pr, uri)
	if err != nil || len(keys) != 1 || keys[0] != want {
		t.Fatalf("queue keys = %v, err = %v, want [%s]", keys, err, want)
	}
	items, total, _, err := f.srv.smartPlaylistBrowse(ctx, pr, uri)
	if err != nil || total != 1 || len(items) != 1 || items[0].Key != want {
		t.Fatalf("smart playlist returned %v, total %d, err %v, want [%s]", titleKeys(items), total, err, want)
	}
}
