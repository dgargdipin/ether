package experience

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestManifestCollectionNamesUseMemberPresence(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cat.SetNow(func() time.Time { return now })
	src, err := collections.New(db, cat, nil, collections.WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	movie, other, series, future := core.MovieKey(1), core.MovieKey(2), core.ShowKey(1), core.MovieKey(3)
	for _, title := range []core.Title{
		{Key: movie, Type: core.TypeMovie, Released: now.Add(-time.Hour)},
		{Key: other, Type: core.TypeMovie, Released: now.Add(-time.Hour)},
		{Key: series, Type: core.TypeShow, Released: now.Add(-time.Hour)},
		{Key: future, Type: core.TypeMovie, Released: now.AddDate(20, 0, 0)},
	} {
		title.Title = "Fixture title"
		if err := cat.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	viewer := &core.User{ID: 7, IsOwner: true}
	seed := func(name string, typ core.MediaType, owner int64, members ...core.RatingKey) {
		t.Helper()
		spec, err := json.Marshal(core.CollectionSpec{
			Name: name, MediaType: string(typ), BrowseInApps: true, Refresh: "weekly",
			Sources: []core.CollectionSource{{Kind: "titles"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		var id int64
		if err := db.QueryRowContext(ctx, `INSERT INTO collections_specs(spec_json,owner_user_id,last_built_at,
			item_count,browse_type,browse_mode,build_hash,members_plain)
			VALUES(?,?,?,?,?,1,'built',1) RETURNING id`, string(spec), owner, now.Unix(), len(members), typ).Scan(&id); err != nil {
			t.Fatal(err)
		}
		for pos, key := range members {
			if _, err := db.ExecContext(ctx, `INSERT INTO collections_members(spec_id,pos,key) VALUES(?,?,?)`, id, pos, key); err != nil {
				t.Fatal(err)
			}
		}
	}
	seed("Small movies", core.TypeMovie, 0, movie)
	seed("Large movies", core.TypeMovie, 0, movie, other)
	seed("Shows", core.TypeShow, 0, series)
	seed("Unreleased", core.TypeMovie, 0, future)
	seed("Personal", core.TypeMovie, viewer.ID, movie)

	s := &Service{d: ServiceDeps{
		Active: func(context.Context, int64) (*core.User, error) { return viewer, nil },
		Libraries: []Library{
			{ID: int(core.LibraryMovies), Type: core.TypeMovie},
			{ID: int(core.LibraryShows), Type: core.TypeShow},
		},
		Collections: src, Franchises: cat, Browse: cat.Browse,
		CollectionMemberCounts: cat.CollectionMemberCounts, CollectionMemberPresence: cat.CollectionMemberPresence,
	}}
	q := frontend.CollectionQuery{AuthoredOnly: true, ServerOnly: true, All: true, NamesOnly: true}
	read := func(wantNames []string, wantCounts []int, presence bool) {
		t.Helper()
		request, stats := store.WithQueryStats(ctx)
		page, err := s.Collections(request, viewer, core.Device{}, q)
		var names []string
		var counts []int
		for _, c := range page.Items {
			names = append(names, c.Title)
			counts = append(counts, c.ChildCount)
		}
		if err != nil || page.Total != len(wantNames) || !slices.Equal(names, wantNames) || !slices.Equal(counts, wantCounts) {
			t.Fatalf("names %v, counts %v, total %d: %v", names, counts, page.Total, err)
		}
		var releasedReads, scopedReads int64
		for _, stmt := range stats.Statements() {
			if !strings.Contains(stmt.SQL, "WITH requested(spec_id)") || !strings.Contains(stmt.SQL, "FROM collections_members cm") {
				continue
			}
			if strings.Contains(stmt.SQL, "SELECT r.spec_id, CASE WHEN EXISTS (") != presence {
				t.Fatalf("unexpected count mode: %s", stmt.SQL)
			}
			if strings.Contains(stmt.SQL, "cm.shared=1") {
				scopedReads += stmt.Count
			} else {
				releasedReads += stmt.Count
			}
		}
		if releasedReads != 2 || scopedReads != 2 {
			t.Fatalf("got %d released reads and %d viewer-scoped reads", releasedReads, scopedReads)
		}
	}
	read([]string{"Small movies", "Large movies", "Shows"}, []int{1, 1, 1}, true)
	q.Order.Mode = core.CollectionOrderSize
	read([]string{"Large movies", "Small movies", "Shows"}, []int{2, 1, 1}, false)
	if err := src.SetCollectionTabOrder(ctx, core.CollectionOrderSize, nil); err != nil {
		t.Fatal(err)
	}
	q.Order = core.CollectionOrderRequest{}
	read([]string{"Large movies", "Small movies", "Shows"}, []int{1, 1, 1}, true)
}
