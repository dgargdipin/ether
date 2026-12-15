package screens

import (
	"database/sql"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestPublishStoreLoadsPersistedSettings(t *testing.T) {
	db := store.OpenTest(t)
	open := func(db *sql.DB) *PublishStore {
		t.Helper()
		p, err := NewPublishStore(t.Context(), db)
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	ctx := t.Context()
	p := open(db)
	if err := p.Set(ctx, "plugin", "screen", "home", "app", false); err != nil {
		t.Fatal(err)
	}
	want := []string{"first", "second"}
	if err := p.SetOverlayOrder(ctx, "app", want); err != nil {
		t.Fatal(err)
	}
	p = open(db)
	if p.Published(ctx, "plugin", "screen", "home", "app", true) {
		t.Fatal("saved off switch missing")
	}
	if err := p.SetOverlayOrder(ctx, "other", []string{"third"}); err != nil {
		t.Fatal(err)
	}
	got := p.OverlayOrder(ctx, "app")
	if !slices.Equal(got, want) {
		t.Fatalf("saved order: %v", got)
	}
	got[0] = "changed"
	if !slices.Equal(p.OverlayOrder(ctx, "app"), want) {
		t.Fatal("caller changed the published order")
	}
}
