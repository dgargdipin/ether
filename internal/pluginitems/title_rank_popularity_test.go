package pluginitems

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestTitleRankPopularityUpgradeAndEdits(t *testing.T) {
	ctx := context.Background()
	legacy := store.WithMigrationCeiling(ctx, map[string]int{titleRankPopularityMigration: 0})
	db, err := store.OpenMemory(legacy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s, err := New(ctx, db, Options{DisableWriteChunkBudget: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)

	const pluginID = "community.legacyranks"
	const libraryID core.LibraryID = 47
	decl := plugins.MediaKindMeta{
		Key: "film", Label: "Films",
		Library: plugins.KindLibraryDecl{Name: "Films"},
		Levels:  []plugins.KindLevel{{Key: "film", Label: "Film", Playable: true}},
		Fields:  []plugins.KindField{{Key: "popularity", Type: "float", Label: "Popularity"}},
		Sync:    plugins.KindSyncDecl{Mode: plugins.KindSyncPull},
	}
	if _, err := s.UpsertKind(ctx, pluginID, libraryID, decl, false); err != nil {
		t.Fatal(err)
	}
	fixtures := []struct {
		id, fields string
	}{
		{"number", `{"popularity":20,"fans":100}`},
		{"string", `{"popularity":" 20 "}`},
		{"fans", `{"popularity":0,"fans":"30","listeners":100}`},
		{"listeners", `{"popularity":"unknown","fans":-1,"listeners":"40"}`},
		{"missing", `{"popularity":null,"fans":"off","listeners":0}`},
	}
	keys := make(map[string]core.RatingKey, len(fixtures))
	for _, fixture := range fixtures {
		item := core.KindItem{ID: fixture.id, Level: decl.Key, Title: fixture.id}
		if n, err := s.UpsertItems(ctx, pluginID, decl.Key, []core.KindItem{item}); err != nil || n != 1 {
			t.Fatalf("seed %s: count %d, err %v", fixture.id, n, err)
		}
		ref := core.NewItemRef(pluginID, decl.Key, fixture.id)
		// Write the exact legacy representation the migration will see.
		if _, err := db.ExecContext(ctx, "UPDATE plugin_items SET fields=? WHERE item_ref=?", fixture.fields, ref); err != nil {
			t.Fatal(err)
		}
		items, err := s.GetByRefs(ctx, []core.ItemRef{ref})
		if err != nil || items[ref].Item.Key == 0 {
			t.Fatalf("load %s: %v", fixture.id, err)
		}
		keys[fixture.id] = items[ref].Item.Key
	}

	read := func(direction string, want ...string) core.TitleBrowseRank {
		t.Helper()
		rank, err := s.TitleBrowseRank(ctx, BrowseQuery{LibraryID: libraryID, Level: decl.Key, Sort: "rating:" + direction},
			core.SortPopularity, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := db.QueryContext(ctx, "SELECT rating_key FROM ("+rank.SQL+") ranked ORDER BY sort_value "+direction+" NULLS LAST, rating_key ASC", rank.Args...)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got, expected []core.RatingKey
		for rows.Next() {
			var key core.RatingKey
			if err := rows.Scan(&key); err != nil {
				t.Fatal(err)
			}
			got = append(got, key)
		}
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		for _, id := range want {
			expected = append(expected, keys[id])
		}
		if !slices.Equal(got, expected) {
			t.Fatalf("%s ranks = %v, want %v (%v)", direction, got, expected, want)
		}
		return rank
	}
	previous := read("desc", "listeners", "fans", "number", "string", "missing")

	// The preparation migration is present while the indexes are pending.
	if err := store.Migrate(store.WithMigrationCeiling(ctx, map[string]int{titleRankPopularityMigration: 1}), db); err != nil {
		t.Fatal(err)
	}
	pending := read("desc", "listeners", "fans", "number", "string", "missing")
	if pending.SQL != previous.SQL {
		t.Fatalf("pending migration changed rank SQL: %s", pending.SQL)
	}

	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	current := read("desc", "listeners", "fans", "number", "string", "missing")
	read("asc", "number", "string", "fans", "listeners", "missing")
	if current.SQL == previous.SQL {
		t.Fatal("completed migration did not publish the popularity rank")
	}
	if current.MembershipSQL != previous.MembershipSQL || current.LookupSQL != previous.LookupSQL ||
		current.LookupRankSQL != previous.LookupRankSQL || current.WholeItemScope != previous.WholeItemScope {
		t.Fatal("index changed membership or overlap SQL")
	}

	edit := core.KindItem{ID: "number", Level: decl.Key, Title: "number",
		Fields: map[string]json.RawMessage{"popularity": rawJSON(t, 50)}}
	if n, err := s.UpsertItems(ctx, pluginID, decl.Key, []core.KindItem{edit}); err != nil || n != 1 {
		t.Fatalf("edit popularity: count %d, err %v", n, err)
	}
	read("desc", "number", "listeners", "fans", "string", "missing")
	read("asc", "string", "fans", "listeners", "number", "missing")
}
