package collections

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestCollectionFavoritesByAccount(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	service := &Service{db: db}
	if _, err := db.ExecContext(ctx, `INSERT INTO collections_specs(id,slug,builtin,spec_json) VALUES(4,'built-in',1,'{}')`); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{17, 25} {
		if err := service.SetCollectionFavorite(ctx, id, "built-in", true); err != nil {
			t.Fatal(err)
		}
	}
	if err := service.SetCollectionFavorite(ctx, 17, "4", false); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]bool{17: false, 25: true} {
		favorites, err := service.CollectionFavorites(ctx, id)
		if err != nil || favorites["built-in"] != want {
			t.Fatalf("account %d favorites = %v, err = %v", id, favorites, err)
		}
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM collections_specs WHERE id=4`); err != nil {
		t.Fatal(err)
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM collections_console_favorites`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("deleted collection has %d saved favorites, err = %v", count, err)
	}
}
