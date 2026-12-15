package pluginitems

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
)

// SkipBrowse(n) then Browse from its cursor must return the rows Browse would
// return at offset n, for every plain sort, both directions, and the viewer
// predicates the SQL page path folds in.
func TestSkipBrowseMatchesBrowse(t *testing.T) {
	ctx := context.Background()
	s, db := openTestService(t, Options{DisableWriteChunkBudget: true})
	setupViewerStateTables(t, db)
	decl := plugins.MediaKindMeta{
		Key:     "doc",
		Label:   "Docs",
		Library: plugins.KindLibraryDecl{Name: "Docs"},
		Levels:  []plugins.KindLevel{{Key: "doc", Label: "Doc", Playable: true}},
		Fields: []plugins.KindField{
			{Key: "contentRating", Type: "string", Label: "Rating", Indexed: true},
			{Key: "genres", Type: "strings", Label: "Genres", Indexed: true},
		},
		Browse: plugins.KindBrowseDecl{Sorts: []string{"title", "year", "rating", "added"}, Facets: []string{"genres"}},
		Sync:   plugins.KindSyncDecl{Mode: plugins.KindSyncPull},
	}
	if _, err := s.UpsertKind(ctx, "community.docs", 40, decl, false); err != nil {
		t.Fatal(err)
	}
	ratings := []string{"G", "PG", "PG-13", "R"}
	genres := []string{"Rock", "Jazz", "Folk"}
	var items []core.KindItem
	for i := 0; i < 90; i++ {
		items = append(items, core.KindItem{
			ID: fmt.Sprintf("d%03d", i), Level: "doc", Title: fmt.Sprintf("Doc %02d", i%30), // title ties
			Year: 1990 + i%7, Rating: float64(i%5) * 1.5, Index: i % 4, Playable: true,
			Fields: map[string]json.RawMessage{
				"contentRating": rawJSON(t, ratings[i%4]),
				"genres":        rawJSON(t, []string{genres[i%3]}),
			},
		})
	}
	if _, err := s.UpsertItems(ctx, "community.docs", "doc", items); err != nil {
		t.Fatal(err)
	}
	first, err := s.Browse(ctx, BrowseQuery{LibraryID: 40, Level: "doc", Limit: 5})
	if err != nil || len(first.Items) < 3 {
		t.Fatalf("seed browse: %v %+v", err, first)
	}
	exclude := []core.RatingKey{first.Items[0].Key, first.Items[2].Key}

	type variant struct {
		name string
		mod  func(*BrowseQuery)
	}
	variants := []variant{
		{"plain", func(*BrowseQuery) {}},
		{"facet", func(q *BrowseQuery) { q.Facets = map[string][]string{"genres": {"Rock", "Folk"}} }},
		{"rating cap", func(q *BrowseQuery) { q.MaxContentRating = "PG" }},
		{"exclude keys", func(q *BrowseQuery) { q.ExcludeKeys = exclude }},
	}
	for _, sortName := range []string{"title", "added", "year", "idx", "rating"} {
		for _, dir := range []string{"asc", "desc"} {
			for _, v := range variants {
				t.Run(sortName+" "+dir+" "+v.name, func(t *testing.T) {
					q := BrowseQuery{LibraryID: 40, Level: "doc", Sort: sortName + ":" + dir}
					v.mod(&q)
					all := q
					all.Limit = MaxBrowseLimit
					want, err := s.Browse(ctx, all)
					if err != nil {
						t.Fatal(err)
					}
					wantIDs := browseSkipIDs(want.Items)
					for _, n := range []int{1, 7, 25} {
						if n+10 > len(wantIDs) {
							continue
						}
						next, skipped, ok, err := s.SkipBrowse(ctx, q, n)
						if err != nil || !ok || skipped != n || next == "" {
							t.Fatalf("SkipBrowse(%d) = %q, %d, %v, %v", n, next, skipped, ok, err)
						}
						pg := q
						pg.Cursor, pg.Limit = next, 10
						got, err := s.Browse(ctx, pg)
						if err != nil {
							t.Fatal(err)
						}
						if !slices.Equal(browseSkipIDs(got.Items), wantIDs[n:n+10]) {
							t.Fatalf("n=%d: got %v, want %v", n, browseSkipIDs(got.Items), wantIDs[n:n+10])
						}
						// Skipping again from that cursor composes.
						next2, skipped2, ok, err := s.SkipBrowse(ctx, pg, 3)
						if err != nil || !ok || skipped2 != 3 || next2 == "" {
							t.Fatalf("second SkipBrowse = %q, %d, %v, %v", next2, skipped2, ok, err)
						}
						pg.Cursor = next2
						got, err = s.Browse(ctx, pg)
						if err != nil {
							t.Fatal(err)
						}
						if !slices.Equal(browseSkipIDs(got.Items), wantIDs[n+3:n+13]) {
							t.Fatalf("composed n=%d: got %v, want %v", n, browseSkipIDs(got.Items), wantIDs[n+3:n+13])
						}
					}
					// Past the end: all rows found, no next cursor.
					next, skipped, ok, err := s.SkipBrowse(ctx, q, len(wantIDs)+5)
					if err != nil || !ok || next != "" || skipped != len(wantIDs) {
						t.Fatalf("past end = %q, %d, %v, %v (want %d rows)", next, skipped, ok, err, len(wantIDs))
					}
					// Exactly the whole set: no row follows, so no cursor.
					next, skipped, ok, err = s.SkipBrowse(ctx, q, len(wantIDs))
					if err != nil || !ok || next != "" || skipped != len(wantIDs) {
						t.Fatalf("whole set = %q, %d, %v, %v", next, skipped, ok, err)
					}
				})
			}
		}
	}

	t.Run("unsupported sorts and cursors fall back", func(t *testing.T) {
		for _, sortName := range []string{"lastviewed"} {
			_, _, ok, err := s.SkipBrowse(ctx, BrowseQuery{LibraryID: 40, Level: "doc", Sort: sortName}, 5)
			if err != nil || ok {
				t.Fatalf("sort %q: ok=%v err=%v, want ok=false", sortName, ok, err)
			}
		}
		_, _, ok, err := s.SkipBrowse(ctx, BrowseQuery{LibraryID: 40, Level: "doc", Cursor: "not-a-cursor"}, 5)
		if err != nil || ok {
			t.Fatalf("bad cursor: ok=%v err=%v, want ok=false", ok, err)
		}
	})
}

func browseSkipIDs(items []core.KindItem) []string {
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.ID
	}
	return out
}
