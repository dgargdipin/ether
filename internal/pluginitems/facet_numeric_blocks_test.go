package pluginitems

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestNumericFacetBlocksAfterSplitAndEdit(t *testing.T) {
	ctx := context.Background()
	s, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	const pluginID, libraryID = "test.numeric-blocks", 86
	decl := sampleBookDecl()
	decl.Fields = append(decl.Fields, plugins.KindField{Key: "plays", Type: "int", Indexed: true})
	decl.Browse.Facets = append(decl.Browse.Facets, "plays")
	if _, err := s.UpsertKind(ctx, pluginID, libraryID, decl, false); err != nil {
		t.Fatal(err)
	}

	const total = 2*numericFacetBlockSize + 44
	items := make([]core.KindItem, total)
	for i := range items {
		value := strconv.Itoa(i)
		items[i] = core.KindItem{ID: "s" + value, Level: "series", Title: "Series " + value,
			Fields: map[string]json.RawMessage{"plays": json.RawMessage(value)}}
	}
	if _, err := s.UpsertItems(ctx, pluginID, decl.Key, items); err != nil {
		t.Fatal(err)
	}

	check := func(order, search string, offset int, want string, count int, more bool) {
		t.Helper()
		page, err := s.FacetCollections(ctx, FacetCollectionsQuery{LibraryID: libraryID, Level: "series",
			FieldKey: "plays", Order: order, Query: search, Offset: offset, Limit: 1})
		if err != nil {
			t.Fatal(err)
		}
		if want == "" {
			if len(page.Items) != 0 || page.More {
				t.Fatalf("%s/%q offset %d = %+v, want an empty page", order, search, offset, page)
			}
			return
		}
		if len(page.Items) != 1 || page.Items[0].ID != want || page.Items[0].Count != count ||
			page.Items[0].NewestItem == nil || page.More != more {
			t.Fatalf("%s/%q offset %d = %+v, want value %s count %d more=%t", order, search, offset, page, want, count, more)
		}
	}

	check("name", "", 128, "128", 1, true)
	check("count", "", 299, "299", 1, false)
	check("name", "2", 110, "299", 1, false)

	// Remove a distinct value from the first block and move a value from
	// the second block into a different count tie.
	ref := core.NewItemRef(pluginID, decl.Key, items[0].ID)
	if _, err := db.ExecContext(ctx, "UPDATE plugin_item_fields SET v_int=128 WHERE item_ref=? AND field='plays'", string(ref)); err != nil {
		t.Fatal(err)
	}
	check("name", "", 127, "128", 2, true)
	check("count", "", 0, "128", 2, true)
	check("count", "", 128, "129", 1, true)
	check("count", "", 298, "299", 1, false)
	check("name", "", 299, "", 0, false)

	buckets, err := s.FacetBuckets(ctx, libraryID, "series", nil, "plays")
	if err != nil {
		t.Fatal(err)
	}
	var count int
	for _, bucket := range buckets {
		count += bucket.Count
	}
	if count != total {
		t.Fatalf("range counts total %d, want %d", count, total)
	}
}
