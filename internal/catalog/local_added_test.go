package catalog

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestLocalAddedBrowseMaintainsFirstMatchedFileDate(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	c, err := New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	multi, tiedFirst, tiedSecond, zero, missing := core.MovieKey(1), core.MovieKey(2), core.MovieKey(3), core.MovieKey(4), core.MovieKey(5)
	keys := []core.RatingKey{multi, tiedFirst, tiedSecond, zero, missing}
	for _, key := range keys {
		if err := c.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, Title: key.String()}, false); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO local_roots(id, library_id, path, created_at, updated_at)
		VALUES (1,10,'/local-first',0,0), (2,10,'/local-second',0,0), (3,11,'/local-other',0,0)`)
	exec(`INSERT INTO libraries_catalogue_members(source_id,key) VALUES ('local:10',?), ('local:10',?), ('local:10',?)`, multi, zero, missing)
	exec(`INSERT INTO local_files(id,root_id,relpath,match_state,title_key,created_at,updated_at) VALUES
		(1,1,'first','matched',?,20,0), (2,2,'later','matched',?,90,0), (3,3,'other','matched',?,5,0),
		(4,1,'tie-first','matched',?,30,0), (5,2,'tie-second','matched',?,30,0), (6,2,'zero-date','matched',?,0,0)`,
		multi, multi, multi, tiedFirst, tiedSecond, zero)
	// Membership can arrive either before or after the matching files.
	exec(`INSERT INTO libraries_catalogue_members(source_id,key) VALUES ('local:10',?), ('local:10',?), ('local:11',?)`, tiedFirst, tiedSecond, multi)
	check := func(desc bool, offset, limit int, want ...core.RatingKey) {
		t.Helper()
		page, err := c.Browse(ctx, core.BrowseQuery{
			Filter: core.Filter{CatalogueSources: []string{"local:10"}, Type: core.TypeMovie, LocalFileAdded: true},
			Sort:   core.SortAdded, Desc: desc, Offset: offset, Limit: limit,
		})
		var got []core.RatingKey
		for _, title := range page.Items {
			got = append(got, title.Key)
		}
		if err != nil || !page.TotalExact || page.Total != len(keys) || !slices.Equal(got, want) {
			t.Fatalf("desc=%v offset=%d: got %v (total %d, exact=%v), want %v (total %d): %v", desc, offset, got, page.Total, page.TotalExact, want, len(keys), err)
		}
	}
	check(false, 0, 5, multi, tiedFirst, tiedSecond, zero, missing)
	check(true, 1, 3, tiedSecond, multi, zero)

	exec(`UPDATE local_files SET match_state='unmatched' WHERE id=1`)
	check(true, 0, 5, multi, tiedFirst, tiedSecond, zero, missing)
	exec(`UPDATE local_files SET match_state='matched', title_key=? WHERE id=1`, tiedSecond)
	check(false, 0, 5, tiedSecond, tiedFirst, multi, zero, missing)
	// A bulk deletion must update every affected key, including the group
	// that loses its last date even while its membership row exists.
	exec(`DELETE FROM local_files WHERE root_id=2`)
	check(true, 0, 5, tiedFirst, tiedSecond, multi, zero, missing)
}
