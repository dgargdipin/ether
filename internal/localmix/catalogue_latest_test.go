package localmix

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A Local folders library's latest page walks the membership projection in
// date order, and the projection follows every title and membership write.
func TestLocalLatestPageFollowsTitleWrites(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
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
	day := func(n int) time.Time { return time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, n) }
	upsert := func(key core.RatingKey, typ core.MediaType, released time.Time) {
		t.Helper()
		if err := c.UpsertTitle(ctx, core.Title{Key: key, Type: typ, Title: key.String(), Released: released}, false); err != nil {
			t.Fatal(err)
		}
	}
	m := func(n int64) core.RatingKey { return core.MovieKey(n) }
	s := func(n int64) core.RatingKey { return core.ShowKey(n) }
	upsert(m(1), core.TypeMovie, day(10))
	upsert(m(2), core.TypeMovie, day(30))
	upsert(m(3), core.TypeMovie, day(30)) // ties m(2): key order
	upsert(m(4), core.TypeMovie, day(5))
	upsert(m(5), core.TypeMovie, day(40)) // another library's member
	upsert(s(1), core.TypeShow, day(1))
	upsert(s(2), core.TypeShow, day(2))
	exec(`UPDATE catalog_titles SET show_added_ts=? WHERE key=?`, day(50).Unix(), int64(s(1)))
	exec(`UPDATE catalog_titles SET show_added_ts=? WHERE key=?`, day(20).Unix(), int64(s(2)))
	// m(9)'s membership arrives before its title.
	for _, key := range []core.RatingKey{m(1), m(2), m(3), m(4), m(9), s(1), s(2)} {
		exec(`INSERT INTO libraries_catalogue_members(source_id,key) VALUES ('local:10',?)`, int64(key))
	}
	exec(`INSERT INTO libraries_catalogue_members(source_id,key) VALUES ('local:11',?)`, int64(m(5)))
	exec(`INSERT INTO libraries_catalogue_members(source_id,key) VALUES ('iptv:1',?)`, int64(m(5)))

	known := false
	check := func(typ core.MediaType, offset, limit int, want ...core.RatingKey) {
		t.Helper()
		q := core.BrowseQuery{Filter: core.Filter{CatalogueSources: []string{"local:10"}, Type: typ, KnownAddedDate: known}, Sort: core.SortAdded, Desc: true, Offset: offset, Limit: limit}
		statsCtx, stats := store.WithQueryStats(ctx)
		stats.TrackAllStatements()
		page, err := c.Browse(statsCtx, q)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.ContainsFunc(stats.Statements(), func(s store.StatementStat) bool {
			return strings.Contains(s.SQL, "m.title_added_ts DESC") && (!known || strings.Contains(s.SQL, "m.title_added_ts<=?"))
		}) {
			t.Fatal("the latest page does not walk the membership projection")
		}
		var got []core.RatingKey
		for _, title := range page.Items {
			got = append(got, title.Key)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("%s offset=%d limit=%d: got %v, want %v", typ, offset, limit, got, want)
		}
	}
	check(core.TypeMovie, 0, 10, m(2), m(3), m(1), m(4))
	check(core.TypeMovie, 1, 2, m(3), m(1))
	check(core.TypeShow, 0, 10, s(1), s(2))

	// An upcoming movie leads the library; a page of released titles
	// starts its walk at now and leaves it out.
	upsert(m(6), core.TypeMovie, time.Now().AddDate(1, 0, 0))
	exec(`INSERT INTO libraries_catalogue_members(source_id,key) VALUES ('local:10',?)`, int64(m(6)))
	check(core.TypeMovie, 0, 7, m(6), m(2), m(3), m(1), m(4))
	known = true
	check(core.TypeMovie, 0, 7, m(2), m(3), m(1), m(4))
	check(core.TypeShow, 0, 7, s(1), s(2))
	known = false
	exec(`DELETE FROM libraries_catalogue_members WHERE key=?`, int64(m(6)))

	// A release date that moves reorders the page.
	upsert(m(4), core.TypeMovie, day(35))
	check(core.TypeMovie, 0, 10, m(4), m(2), m(3), m(1))
	// A title inserted after its membership joins the page.
	upsert(m(9), core.TypeMovie, day(31))
	check(core.TypeMovie, 0, 10, m(4), m(9), m(2), m(3), m(1))
	// A series' date added follows its latest aired episode.
	exec(`UPDATE catalog_titles SET show_added_ts=? WHERE key=?`, day(60).Unix(), int64(s(2)))
	check(core.TypeShow, 0, 9, s(2), s(1))
	// A membership that moves to another library leaves this one.
	exec(`UPDATE libraries_catalogue_members SET source_id='local:11' WHERE source_id='local:10' AND key=?`, int64(m(2)))
	// (A new limit: a direct SQL write does not expire cached pages.)
	check(core.TypeMovie, 0, 9, m(4), m(9), m(3), m(1))
	// A deleted title leaves its stale copy unread.
	exec(`DELETE FROM catalog_titles WHERE key=?`, int64(m(3)))
	check(core.TypeMovie, 0, 8, m(4), m(9), m(1))

	// Only local membership rows carry the copies.
	var copied int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM libraries_catalogue_members WHERE source_id NOT LIKE 'local:%' AND title_type IS NOT NULL`).Scan(&copied); err != nil || copied != 0 {
		t.Fatalf("non-local rows with copies: %d, %v", copied, err)
	}
}

// The backfill copies every local membership row a page at a time, and
// leaves other sources' rows alone.
func TestLocalLatestBackfillPages(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	for n := int64(1); n <= 7; n++ {
		key := core.MovieKey(n)
		if err := c.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeMovie, Title: key.String(), Released: time.Unix(n*1000, 0)}, false); err != nil {
			t.Fatal(err)
		}
		for _, source := range []string{"local:1", "local:2", "iptv:1"} {
			if _, err := db.ExecContext(ctx, `INSERT INTO libraries_catalogue_members(source_id,key) VALUES (?,?)`, source, int64(key)); err != nil {
				t.Fatal(err)
			}
		}
	}
	// As the rows stood before the projection.
	if _, err := db.ExecContext(ctx, `UPDATE libraries_catalogue_members SET title_type=NULL, title_added_ts=NULL`); err != nil {
		t.Fatal(err)
	}
	defer func(page int) { latestPage = page }(latestPage)
	latestPage = 3
	chunk := latestChunk(store.DialectOf(db))
	at, turns := latestFirstCursor, 0
	for done := false; !done; turns++ {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if at, done, err = chunk(ctx, tx, at); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
	}
	// Seven keys of two local rows each, in pages of three rows widened to
	// whole keys (two keys a page), then the turn that finds none.
	if turns != 5 {
		t.Fatalf("backfill took %d turns", turns)
	}
	var wrong, other int
	if err := db.QueryRowContext(ctx, `SELECT
		COUNT(CASE WHEN m.source_id LIKE 'local:%' AND (COALESCE(m.title_type,'')<>'movie' OR COALESCE(m.title_added_ts,-1)<>t.released_ts) THEN 1 END),
		COUNT(CASE WHEN m.source_id NOT LIKE 'local:%' AND m.title_type IS NOT NULL THEN 1 END)
		FROM libraries_catalogue_members m JOIN catalog_titles t ON t.key=m.key`).Scan(&wrong, &other); err != nil || wrong != 0 || other != 0 {
		t.Fatalf("%d local rows not copied, %d other rows copied: %v", wrong, other, err)
	}
}
