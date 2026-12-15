package pluginitems

import (
	"bytes"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The default backend tests a SQLite restore. The PostgreSQL test shard
// restores the same SQLite fixture onto PostgreSQL.
func TestLogicalRestoreRebuildsNumericFacetsFromSQLite(t *testing.T) {
	ctx := t.Context()
	src, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	s, err := New(ctx, src, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	const pluginID, libraryID = "test.restore-numeric", 86
	decl := sampleBookDecl()
	if _, err := s.UpsertKind(ctx, pluginID, libraryID, decl, false); err != nil {
		t.Fatal(err)
	}
	item := core.KindItem{
		ID: "a", Level: "series", Title: "Book", Year: 2024, Rating: 8, Released: 1704067200,
		Fields: map[string]json.RawMessage{"pages": rawJSON(t, 120)},
	}
	if _, err := s.UpsertItems(ctx, pluginID, decl.Key, []core.KindItem{item}); err != nil {
		t.Fatal(err)
	}

	var dump bytes.Buffer
	if err := store.ExportLogical(ctx, src, &dump); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"plugin_facet_number_member", "plugin_facet_number_count", numericFacetBlockTable} {
		if bytes.Contains(dump.Bytes(), []byte(`{"table":"`+table+`"`)) {
			t.Fatalf("dump carries derived facet table %s", table)
		}
	}

	// Older dumps included counts and memberships. Use stale rows so the
	// restore must derive values from the item and field, independent of them.
	trailer := bytes.LastIndex(dump.Bytes(), []byte("\n{\"end\""))
	if trailer < 0 {
		t.Fatal("dump has no trailer")
	}
	var end struct {
		Tables int
		Rows   int64
	}
	if err := json.Unmarshal(dump.Bytes()[trailer+1:], &end); err != nil {
		t.Fatal(err)
	}
	dump.Truncate(trailer + 1)
	ref := core.NewItemRef(pluginID, decl.Key, item.ID)
	fmt.Fprintf(&dump, `{"table":"plugin_facet_number_member","columns":["library_id","level","kind","field","bucket","item_ref","released","added_at","year","search_label"]}
[86,"series","int","pages",999,%q,0,0,0,"999"]
{"table":"plugin_facet_number_count","columns":["library_id","level","kind","field","bucket","cnt","search_label"]}
[86,"series","int","pages",999,17,"999"]
{"end":true,"tables":%d,"rows":%d}
`, string(ref), end.Tables+2, end.Rows+2)

	dst := store.OpenTest(t)
	if err := store.ImportLogical(ctx, dst, &dump); err != nil {
		t.Fatal(err)
	}
	check := func(want int, query string, args ...any) {
		t.Helper()
		var got int
		if err := dst.QueryRowContext(ctx, query, args...).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Fatalf("%s = %d, want %d", query, got, want)
		}
	}
	check(6, "SELECT COUNT(*) FROM plugin_facet_number_member WHERE item_ref=?", ref)
	check(0, "SELECT COUNT(*) FROM plugin_facet_number_count WHERE field='pages' AND bucket=999")
	check(1, "SELECT cnt FROM plugin_facet_number_count WHERE field='pages' AND bucket=120")
	check(1, "SELECT weight FROM plugin_facet_number_block WHERE field='pages' AND frequency=0")

	if _, err := dst.ExecContext(ctx, "UPDATE plugin_item_fields SET v_int=121 WHERE item_ref=? AND field='pages'", ref); err != nil {
		t.Fatal(err)
	}
	check(0, "SELECT COUNT(*) FROM plugin_facet_number_count WHERE field='pages' AND bucket=120")
	check(1, "SELECT cnt FROM plugin_facet_number_count WHERE field='pages' AND bucket=121")
}
