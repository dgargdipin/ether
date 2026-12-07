package collections

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestCollectionBuildKeepsPriorHeaderSnapshot(t *testing.T) {
	ctx := context.Background()
	db := stampsDB(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	key := core.MovieKey(77)
	if err := cat.UpsertTitle(ctx, core.Title{Key: key, IDs: core.IDs{TMDB: 77}, Type: core.TypeMovie, Title: "Build member", Released: time.Unix(1000, 0)}, true); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	s, err := New(db, cat, slog.Default(), WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	sp := core.CollectionSpec{Name: "Live picks", MediaType: MediaMovie, Refresh: RefreshLive,
		Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{key.String()}}}}
	row, err := s.insertRow(ctx, sp, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE collections_specs SET updated_at=? WHERE id=?`, now.Add(-time.Hour).Unix(), row.id); err != nil {
		t.Fatal(err)
	}
	if _, err := s.saveBuild(ctx, row.id, row.rawSpec, row.rawSpec, nil, nil, 0, nil, "previous", now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	row, err = s.rowByKey(ctx, row.key())
	if err != nil {
		t.Fatal(err)
	}
	previous := row.buildHash
	previousStamp := row.stamp()
	built, err := s.build(ctx, row)
	if err != nil {
		t.Fatal(err)
	}
	if row.buildHash != previous || !row.stamp().Equal(previousStamp) || row.itemCount != 0 {
		t.Fatalf("prior header changed during build: %+v", row)
	}
	header := s.collectionFor(ctx, row.withMembership(built), nil, core.TypeMovie, built.keys)
	if header.MembershipRevision == previous || header.MembershipRevision != built.hash || !header.UpdatedAt.Equal(now) || header.ChildCount != 1 {
		t.Fatalf("new header disagrees with build: %+v", header)
	}
}

func TestLastChanceUsesPresentMembersWithinReleaseWindow(t *testing.T) {
	ctx := context.Background()
	db := stampsDB(t)
	cat, err := catalog.New(db, nil, config.Catalog{}, slog.Default())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	present, tooFar, missing := core.MovieKey(80), core.MovieKey(81), core.MovieKey(82)
	for i, key := range []core.RatingKey{present, tooFar} {
		if err := cat.UpsertTitle(ctx, core.Title{
			Key: key, IDs: core.IDs{TMDB: key.TMDB()}, Type: core.TypeMovie, Title: key.String(),
			Released: now.AddDate(0, 0, i*7+1),
		}, true); err != nil {
			t.Fatal(err)
		}
	}
	s, err := New(db, cat, slog.Default(), WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	sp := core.CollectionSpec{Name: "Upcoming picks", MediaType: MediaMovie, Refresh: RefreshDaily,
		ReleaseMode: "upcoming", LookaheadDays: 2, Rotate: &core.CollectionRotate{Size: 1, Every: "daily"},
		Sources: []core.CollectionSource{{Kind: "titles", Keys: []string{present.String(), tooFar.String(), missing.String()}}}}
	row, err := s.insertRow(ctx, sp, 0)
	if err != nil {
		t.Fatal(err)
	}
	keys := []core.RatingKey{present, tooFar, missing}
	if _, err := s.saveBuild(ctx, row.id, row.rawSpec, row.rawSpec, keys, nil, len(keys), nil, "saved", now); err != nil {
		t.Fatal(err)
	}
	viewer := &core.User{ID: 1, IsOwner: true}
	header, err := s.Get(ctx, viewer, row.key())
	if err != nil || header.ChildCount != 1 {
		t.Fatalf("served: %+v, %v", header, err)
	}
	if _, err := s.idx.get(ctx); err != nil {
		t.Fatal(err)
	}
	expiries, err := s.computeLastChanceMap(ctx, viewer, core.KindMovie, 0, now)
	if err != nil || len(expiries) != 0 {
		t.Fatalf("single visible rotation member cannot leave: %v, %v", expiries, err)
	}
}
