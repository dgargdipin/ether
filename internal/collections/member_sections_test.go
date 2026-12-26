package collections

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestColdIndexedMoviesCollectionSkipsOtherSections(t *testing.T) {
	ctx := core.WithPublishedCollectionReads(t.Context())
	db := stampsDB(t)
	cat, err := catalog.New(db, nil, config.Catalog{Language: "en-US", Region: "US"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cat.Close)
	now := time.Now().UTC().Truncate(time.Second)
	svc, err := New(db, cat, nil, WithNow(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	first, second, future, show := core.MovieKey(2), core.MovieKey(1), core.MovieKey(3), core.ShowKey(4)
	for _, title := range []core.Title{
		{Key: first, Type: core.TypeMovie, IDs: core.IDs{TMDB: 2}, Title: "First pick", PosterPath: "/first.jpg", Released: now.Add(-24 * time.Hour)},
		{Key: second, Type: core.TypeMovie, IDs: core.IDs{TMDB: 1}, Title: "Second pick", PosterPath: "/second.jpg", BackdropPath: "/second-backdrop.jpg", Released: now.Add(-24 * time.Hour)},
		{Key: future, Type: core.TypeMovie, IDs: core.IDs{TMDB: 3}, Title: "Coming soon", PosterPath: "/future.jpg", Released: now.Add(24 * time.Hour)},
		{Key: show, Type: core.TypeShow, IDs: core.IDs{TMDB: 4}, Title: "A series", PosterPath: "/series.jpg", Released: now.Add(-24 * time.Hour)},
	} {
		if err := cat.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	const ownerID = 7
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	clips := make([]core.RatingKey, 1024)
	for i := range clips {
		clips[i] = core.PluginKey(int64(i + 1))
	}
	if _, err := ImportTitlesTx(ctx, tx, 0, ownerID, "Only clips", clips, now); err != nil {
		t.Fatal(err)
	}
	mixed := []core.RatingKey{show, future, clips[0], first, second}
	id, err := ImportTitlesTx(ctx, tx, 0, ownerID, "Mixed picks", mixed, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	owner := &core.User{ID: ownerID, IsOwner: true}
	filter := core.Filter{Type: core.TypeMovie, LocalOnly: true}
	measured, stats := store.WithQueryStats(ctx)
	page, total, handled, err := svc.IndexedOwnedCollections(measured, owner, core.TypeMovie, &filter, 0, 50, nil)
	if err != nil || !handled || total != 1 || len(page) != 1 {
		t.Fatalf("owner movie page = %+v, total=%d, handled=%v, err=%v", page, total, handled, err)
	}
	card := page[0]
	if wantKey := core.SectionCollectionKey(core.SmartKey(id), core.TypeMovie); card.Key != wantKey || card.Type != core.TypeMovie || card.ChildCount != 2 ||
		card.PosterPath != "/first.jpg" || card.BackdropPath != "/second-backdrop.jpg" || card.MembershipRevision == "" || !card.UpdatedAt.Equal(now) {
		t.Fatalf("movie card lost section, member order, count, art or revision: %+v", card)
	}
	if got := stats.Rows(); got > 64 {
		t.Fatalf("cold movie page read %d rows with only two released movies: %+v", got, stats.Statements())
	}
	page, total, handled, err = svc.IndexedOwnedCollections(ctx, &core.User{ID: 8}, core.TypeMovie, &filter, 0, 50, nil)
	if err != nil || !handled || total != 0 || len(page) != 0 {
		t.Fatalf("other viewer's movie page = %+v, total=%d, handled=%v, err=%v", page, total, handled, err)
	}
	row, err := svc.rowByKey(ctx, core.SmartKey(id))
	if err != nil {
		t.Fatal(err)
	}
	if !svc.Contains(ctx, row.publicID(), clips[0]) {
		t.Fatal("the movie read lost the clip from the complete collection")
	}
}
