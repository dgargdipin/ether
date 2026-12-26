package collections_test

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
)

func TestCollectionCardSeeksVisibleMixedMembers(t *testing.T) {
	e := newEnv(t, withOpts(collections.WithCollectionCardFilter(func(_ context.Context, u *core.User, typ core.MediaType) (core.Filter, bool, error) {
		return core.Filter{Type: typ, LocalOnly: true}, u.IsOwner || typ == core.TypeShow, nil
	})))
	sp := spec("Custom Mix", "mixed", catalogSource())
	sp.Artwork = core.CollectionArtwork{Mode: "custom", URL: "/custom-card.jpg"}
	saved, err := e.svc.CreateSpecDeferred(e.ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	k, err := core.ParseRatingKey(saved.RatingKey)
	if err != nil {
		t.Fatal(err)
	}
	db := e.db.(*sql.DB)
	var movie, show core.RatingKey
	for _, fixture := range []struct {
		typ core.MediaType
		key *core.RatingKey
	}{{core.TypeMovie, &movie}, {core.TypeShow, &show}} {
		if err = db.QueryRowContext(e.ctx, "SELECT key FROM catalog_titles WHERE type=? LIMIT 1", fixture.typ).Scan(fixture.key); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.ExecContext(e.ctx, "UPDATE collections_specs SET item_count=2,build_hash='test' WHERE id=?", k.TMDB()); err != nil {
		t.Fatal(err)
	}
	const firstPos, secondPos = int64(1) << 40, int64(1)<<40 + 1<<20
	if _, err = db.ExecContext(e.ctx, "INSERT INTO collections_members (spec_id,pos,key,shared) VALUES (?,?,?,1),(?,?,?,1)", k.TMDB(), firstPos, show, k.TMDB(), secondPos, movie); err != nil {
		t.Fatal(err)
	}
	owner := &core.User{ID: 1, IsOwner: true}
	first, rev, err := e.svc.CollectionCardPage(e.ctx, owner, k, -1, 0, 1)
	if err != nil || len(first) != 1 || first[0].Key != show || first[0].Position != firstPos || rev == "" {
		t.Fatalf("first page = %v, revision %q, err %v", first, rev, err)
	}
	second, _, err := e.svc.CollectionCardPage(e.ctx, owner, k, first[0].Position, 1, 2)
	if err != nil || len(second) != 1 || second[0].Key != movie || second[0].Position != secondPos {
		t.Fatalf("second page = %v, err %v", second, err)
	}
	restricted, _, err := e.svc.CollectionCardPage(e.ctx, &core.User{ID: 2}, k, -1, 0, 2)
	if err != nil || len(restricted) != 1 || restricted[0].Key != show {
		t.Fatalf("restricted page = %v, err %v", restricted, err)
	}
	added := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	if _, err = db.ExecContext(e.ctx, "UPDATE catalog_titles SET added_at=? WHERE key=?", added.Unix(), show); err != nil {
		t.Fatal(err)
	}
	card, layout, err := e.svc.CollectionLayoutMembers(e.ctx, &core.User{ID: 2}, k)
	if err != nil || card.Key != k || len(layout) != 1 || layout[0].Key != show || !layout[0].CatalogAddedAt.Equal(added) {
		t.Fatalf("layout card = %v, members = %v, err %v", card.Key, layout, err)
	}

}

func TestEtherRowCardsRespectBrowseVisibility(t *testing.T) {
	e := newEnv(t, withOpts(collections.WithCollectionCardFilter(func(_ context.Context, _ *core.User, typ core.MediaType) (core.Filter, bool, error) {
		return core.Filter{Type: typ}, true, nil
	})))
	kind := core.RowSourceInfo{Kind: "trending", Title: "Trending"}
	viewer := &core.User{ID: 7}
	keys := []core.RatingKey{core.MovieKey(10), core.ShowKey(20)}
	if err := e.svc.RegisterEtherRow(kind, func(_ context.Context, got *core.User, _ core.RowSource, _ string, _ core.CollectionSpec) ([][]core.Title, error) {
		if got.ID != viewer.ID {
			t.Fatalf("row evaluated for viewer %d, want %d", got.ID, viewer.ID)
		}
		return [][]core.Title{{
			{Key: keys[0], Type: core.TypeMovie, Title: "Movie"},
			{Key: keys[1], Type: core.TypeShow, Title: "Show"},
		}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	const id = "ether-row-trending"
	if err := e.svc.EnsureEtherRow(e.ctx, id, kind.Title, core.CollectionSource{Kind: collections.EtherRowSource(kind.Kind)}, "", ""); err != nil {
		t.Fatal(err)
	}
	sp, err := e.svc.GetSpec(e.ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	key, err := core.ParseRatingKey(sp.RatingKey)
	if err != nil {
		t.Fatal(err)
	}
	cards, err := e.svc.CollectionCardHeaders(e.ctx, viewer, []core.RatingKey{key})
	if err != nil || len(cards) != 0 {
		t.Fatalf("cards with browsing off: %v, %v", cards, err)
	}
	sp.BrowseInApps = true
	if _, err := e.svc.UpdateSpec(e.ctx, id, *sp); err != nil {
		t.Fatal(err)
	}
	cards, err = e.svc.CollectionCardHeaders(e.ctx, viewer, []core.RatingKey{key})
	if card := cards[key]; err != nil || card == nil || card.ChildCount != 2 {
		t.Fatalf("cards with browsing on: %v, %v", cards, err)
	}
	first, rev, err := e.svc.CollectionCardPage(e.ctx, viewer, key, -1, 0, 1)
	if err != nil || len(first) != 1 || first[0].Key != keys[0] || rev == "" {
		t.Fatalf("first card page: %v, %q, %v", first, rev, err)
	}
	next, nextRev, err := e.svc.CollectionCardPage(e.ctx, viewer, key, first[0].Position, 1, 1)
	if err != nil || len(next) != 1 || next[0].Key != keys[1] || nextRev != rev {
		t.Fatalf("next card page: %v, %q, %v", next, nextRev, err)
	}
}
