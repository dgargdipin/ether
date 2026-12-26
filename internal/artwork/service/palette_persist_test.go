package service

import (
	"context"
	"log/slog"
	"reflect"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// UltraBlur colours of a title with no row (a search hit) stay in memory;
// a stored title's are written.
func TestPaletteWritesOnlyStoredTitles(t *testing.T) {
	db := store.OpenTest(t)
	run := func(_ string, fn func(context.Context)) bool { fn(context.Background()); return true }
	c := NewPaletteCache(db, run, time.Now, slog.Default(), func(context.Context, core.RatingKey, string) (Palette, error) {
		return Palette{TopLeft: "111111", TopRight: "222222", BottomLeft: "333333", BottomRight: "444444"}, nil
	})
	stored := core.MovieKey(1)
	c.PersistFor(func(_ context.Context, key core.RatingKey) bool { return key == stored })
	for _, key := range []core.RatingKey{stored, core.MovieKey(2)} {
		c.Request(key, "/b.jpg")
		if c.Lookup(key, "/b.jpg") == nil {
			t.Fatalf("%v: colours not kept in memory", key)
		}
	}
	var keys []int64
	rows, err := db.Query(`SELECT key FROM plex_ultrablur`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k int64
		_ = rows.Scan(&k)
		keys = append(keys, k)
	}
	rows.Close()
	if len(keys) != 1 || keys[0] != int64(stored) {
		t.Fatalf("plex_ultrablur keys = %v, want only the stored title %d", keys, int64(stored))
	}
}

func TestStoredPalettePageReadsEachMissingTitleOnce(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	c := NewPaletteCache(db, nil, time.Now, slog.Default(), nil)
	saved, absent, cached := core.MovieKey(1), core.ShowKey(2), core.MovieKey(3)
	first := Palette{TopLeft: "111111", TopRight: "222222", BottomRight: "333333", BottomLeft: "444444"}
	second := Palette{TopLeft: "555555", TopRight: "666666", BottomRight: "777777", BottomLeft: "888888"}
	if err := c.saveSource(ctx, saved, "/first.jpg", first); err != nil {
		t.Fatal(err)
	}
	if err := c.saveSource(ctx, saved, "/second.jpg", second); err != nil {
		t.Fatal(err)
	}
	c.set(cached, "/memory.jpg", &second)

	request, stats := store.WithQueryStats(ctx)
	store.CaptureStatementArgs(true)
	defer store.CaptureStatementArgs(false)
	page := c.withStoredPalettePage(request, []core.Title{
		{Key: saved, Type: core.TypeMovie, BackdropPath: "/first.jpg"},
		{Key: absent, Type: core.TypeShow, BackdropPath: "/absent.jpg"},
		{Key: saved, Type: core.TypeMovie, BackdropPath: "/first.jpg"},
		{Key: saved, Type: core.TypeMovie, BackdropPath: "/second.jpg"},
		{Key: cached, Type: core.TypeMovie, BackdropPath: "/memory.jpg"},
		{Key: absent, Type: core.TypeShow, BackdropPath: "/absent.jpg"},
	})
	for source, want := range map[paletteSource]*Palette{
		{saved, "/first.jpg"}:   &first,
		{saved, "/second.jpg"}:  &second,
		{cached, "/memory.jpg"}: &second,
		{absent, "/absent.jpg"}: nil,
		{saved, "/unknown.jpg"}: nil,
	} {
		if got := c.listPalette(page, source.key, source.path); !reflect.DeepEqual(got, want) {
			t.Errorf("palette for %v = %+v, want %+v", source, got, want)
		}
	}
	statements := stats.Statements()
	if len(statements) != 1 || statements[0].Count != 1 || len(statements[0].Args) != 1 || stats.Writes() != 0 {
		t.Fatalf("expected one batch read and no writes, got %+v", statements)
	}
	_, arg := store.IntegerKeyRows(store.DialectOf(db), []core.RatingKey{saved, absent})
	if args := statements[0].Args[0]; !reflect.DeepEqual(args, []any{arg}) {
		t.Fatalf("batch arguments = %v, want [%s]", args, arg)
	}
}
