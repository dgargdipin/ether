package pluginitems

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

func TestPluginCompoundTitleFilterReleasePaging(t *testing.T) {
	ctx := core.WithFirstPageItemTotal(core.WithBoundedItemTotals(t.Context()))
	s, db := openTestService(t, Options{})
	const pluginID, libraryID, collectionID = "test.compound-title-filter", 46, 97
	const premiere int64 = 1700000000
	decl := plugins.MediaKindMeta{
		Key: "film", Label: "Films",
		Library: plugins.KindLibraryDecl{Name: "Films"},
		Levels:  []plugins.KindLevel{{Key: "film", Label: "Film", Playable: true}},
		Fields: []plugins.KindField{
			{Key: "contentRating", Type: "string", Label: "Content rating"},
			{Key: "certification", Type: "string", Label: "Certification"},
			{Key: "mpaa", Type: "string", Label: "MPAA rating"},
			{Key: "studio", Type: "string", Label: "Studio"},
			{Key: "studios", Type: "strings", Label: "Studios"},
			{Key: "publisher", Type: "string", Label: "Publisher"},
			{Key: "screenTime", Type: "duration", Label: "Running time"},
			{Key: "runtime", Type: "string", Label: "Runtime"},
			{Key: "length", Type: "int", Label: "Length"},
		},
		Sync: plugins.KindSyncDecl{Mode: plugins.KindSyncPull},
	}
	if _, err := s.UpsertKind(ctx, pluginID, libraryID, decl, false); err != nil {
		t.Fatal(err)
	}
	var items []core.KindItem
	byID := make(map[string]core.ItemRef)
	for _, row := range []struct {
		id       string
		released int64
		rating   float64
		fields   string
	}{
		{"b-tie", premiere, 8, `{"certification":"de/16","studios":["Elsewhere"," sWeEp StUdIo "],"runtime":"90"}`},
		{"a-tie", premiere, 7.5, `{"contentRating":"PG-13","studio":"Sweep Studio","screenTime":60}`},
		{"undated", 0, 8, `{"mpaa":"PG-13","publisher":"Sweep Studio","length":75}`},
		{"unpicked", premiere + 1, 8, `{"contentRating":"PG-13","studio":"Sweep Studio","length":75}`},
		{"other-certification", premiere + 2, 8, `{"contentRating":"TV-14","certification":"PG-13","studio":"Sweep Studio","length":75}`},
		{"other-studio", premiere + 2, 8, `{"contentRating":"PG-13","studios":["Sweep Studios"],"length":75}`},
		{"low-score", premiere + 2, 7.4, `{"contentRating":"PG-13","studio":"Sweep Studio","length":75}`},
		{"short-source", -86400, 8, `{"contentRating":"PG-13","studio":"Sweep Studio","screenTime":59,"length":75}`},
		{"unknown-runtime", 0, 8, `{"contentRating":"PG-13","studio":"Sweep Studio"}`},
	} {
		item := core.KindItem{ID: row.id, Level: decl.Key, Title: row.id, Rating: row.rating, Released: row.released, Playable: true}
		if err := json.Unmarshal([]byte(row.fields), &item.Fields); err != nil {
			t.Fatal(err)
		}
		items = append(items, item)
		byID[item.ID] = core.NewItemRef(pluginID, decl.Key, item.ID)
	}
	if n, err := s.UpsertItems(ctx, pluginID, decl.Key, items); err != nil || n != len(items) {
		t.Fatalf("upserted %d of %d items: %v", n, len(items), err)
	}

	savePart := func(id, name string, seconds float64) core.RatingKey {
		t.Helper()
		parts, err := s.SaveParts(ctx, byID[id], []core.KindItemPart{{Name: name, DurationSec: seconds}}, "fixture")
		if err != nil || len(parts) != 1 {
			t.Fatalf("save part for %s: %+v, %v", id, parts, err)
		}
		return parts[0].Key
	}
	shortCut := savePart("a-tie", "Short cut", 59)
	longCut := savePart("short-source", "Long cut", 60)
	var picks []core.CollectionItemPick
	for _, item := range items {
		if item.ID != "unpicked" {
			picks = append(picks, core.CollectionItemPick{Ref: byID[item.ID]})
		}
	}
	picks = append(picks,
		core.CollectionItemPick{Ref: byID["a-tie"], Part: shortCut, Title: "Short cut", Index: 1},
		core.CollectionItemPick{Ref: byID["short-source"], Part: longCut, Title: "Long cut", Index: 1})
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := s.ReplaceCollectionPicksTx(ctx, tx, collectionID, picks); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	filter := core.Filter{
		MinRating: 7.5, ContentRatings: []string{"PG-13", contentrating.FromPrefixed("DE-16")},
		Studios: []string{"Sweep Studio"}, MinRuntime: time.Minute,
	}
	for _, tc := range []struct {
		name       string
		collection int64
		want       []string
	}{
		{"source", 0, []string{"unpicked", "a-tie", "b-tie", "undated"}},
		{"collection picks", collectionID, []string{"a-tie", "b-tie", "Long cut", "undated"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := BrowseQuery{LibraryID: libraryID, CollectionID: tc.collection, Level: decl.Key,
				OrderedLibrary: tc.collection == 0, Sort: "released:desc", TitleFilter: &filter, Limit: 1}
			read := func(q BrowseQuery) (string, string) {
				t.Helper()
				page, err := s.Browse(ctx, q)
				if err != nil || !page.TotalExact || page.Total != len(tc.want) || len(page.Items) != 1 {
					t.Fatalf("offset %d cursor %q: got %+v, %v, want one item and exact total %d", q.Offset, q.Cursor, page, err, len(tc.want))
				}
				item := page.Items[0]
				if item.Title == "Long cut" && (item.Key != longCut || item.Ref != byID["short-source"]) {
					t.Fatalf("long cut lost its part key or source identity: %+v", item)
				}
				return item.Title, page.NextCursor
			}
			var walked, byOffset []string
			for offset := range tc.want {
				name, cursor := read(q)
				walked = append(walked, name)
				if (cursor != "") != (offset+1 < len(tc.want)) {
					t.Fatalf("page %d: unexpected continuation %q", offset, cursor)
				}
				q.Cursor = cursor
				seek := q
				seek.Cursor, seek.Offset = "", offset
				name, _ = read(seek)
				byOffset = append(byOffset, name)
			}
			if !slices.Equal(walked, tc.want) || !slices.Equal(byOffset, tc.want) {
				t.Fatalf("cursor order %v, offset order %v, want %v", walked, byOffset, tc.want)
			}
		})
	}
}
