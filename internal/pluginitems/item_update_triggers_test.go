package pluginitems

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestPostgresReleaseSecondMemberTracksItemMetadata(t *testing.T) {
	ctx := t.Context()
	s, db := openTestService(t, Options{})
	if store.DialectOf(db) != store.Postgres {
		t.Skip("PostgreSQL trigger test")
	}
	const pluginID, libraryID = "test.release-metadata", 86
	decl := sampleBookDecl()
	if _, err := s.UpsertKind(ctx, pluginID, libraryID, decl, false); err != nil {
		t.Fatal(err)
	}
	item := core.KindItem{ID: "a", Level: "series", Title: "Book", Year: 2024, Released: 1704067200}
	if _, err := s.UpsertItems(ctx, pluginID, decl.Key, []core.KindItem{item}); err != nil {
		t.Fatal(err)
	}
	ref := core.NewItemRef(pluginID, decl.Key, item.ID)
	const year, addedAt = 2025, 1735689600
	if _, err := db.ExecContext(ctx, "UPDATE plugin_items SET year=?,added_at=? WHERE item_ref=?", year, addedAt, ref); err != nil {
		t.Fatal(err)
	}
	var gotYear int
	var gotAddedAt int64
	if err := db.QueryRowContext(ctx, `SELECT year,added_at FROM plugin_facet_number_member
WHERE item_ref=? AND kind='release-second' AND bucket=?`, ref, item.Released).Scan(&gotYear, &gotAddedAt); err != nil {
		t.Fatal(err)
	}
	if gotYear != year || gotAddedAt != addedAt {
		t.Fatalf("release-second metadata = (%d, %d), want (%d, %d)", gotYear, gotAddedAt, year, addedAt)
	}
}

func TestPostgresNumericFacetsFromItemTransitionsMatchRebuild(t *testing.T) {
	ctx := t.Context()
	s, db := openTestService(t, Options{})
	if store.DialectOf(db) != store.Postgres {
		t.Skip("PostgreSQL transition table test")
	}
	const pluginID, libraryID = "test.facet-transitions", 86
	decl := sampleBookDecl()
	if _, err := s.UpsertKind(ctx, pluginID, libraryID, decl, false); err != nil {
		t.Fatal(err)
	}
	write, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer write.Rollback()
	for _, stmt := range []string{
		// Include fields that predate the attached items, including a field
		// that becomes eligible to project after a reference change.
		`INSERT INTO plugin_item_fields(item_ref,field,v_int) VALUES
			('edit','pages',100),('move','pages',120),('renamed','pages',140),('stay','pages',160)`,
		`INSERT INTO plugin_items(item_ref,seq,plugin_id,kind_key,library_id,external_id,level,title,sort_title,
			year,released,rating,added_at,updated_at,seen_at) VALUES
			('edit',1,'test.facet-transitions','book',86,'edit','series','Edit','edit',2024,1704067200,8,1,1,1),
			('move',2,'test.facet-transitions','book',86,'move','series','Move','move',2024,1704067200,8,1,1,1),
			('rename',3,'test.facet-transitions','book',86,'rename','series','Rename','rename',2024,1704067200,8,1,1,1),
			('stay',4,'test.facet-transitions','book',86,'stay','series','Stay','stay',2024,1704067200,8,1,1,1)`,
		`UPDATE plugin_items SET
			item_ref=CASE WHEN item_ref='rename' THEN 'renamed' ELSE item_ref END,
			level=CASE WHEN item_ref='move' THEN 'book' ELSE level END,
			year=CASE WHEN item_ref='edit' THEN 2025 ELSE year END,
			added_at=CASE WHEN item_ref='edit' THEN 2 ELSE added_at END,
			rating=CASE WHEN item_ref='edit' THEN 0 ELSE rating END`,
	} {
		if _, err := write.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	if err := write.Commit(); err != nil {
		t.Fatal(err)
	}

	rebuild, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rebuild.Rollback()
	if err := store.LockKey(ctx, store.Postgres, rebuild, postgresFacetRebuildLock); err != nil {
		t.Fatal(err)
	}
	if _, err := rebuild.ExecContext(ctx, `
CREATE TEMP TABLE incremental_members AS TABLE plugin_facet_number_member;
CREATE TEMP TABLE incremental_counts AS TABLE plugin_facet_number_count;
TRUNCATE plugin_facet_number_member,plugin_facet_number_count,plugin_facet_number_block;
`); err != nil {
		t.Fatal(err)
	}
	if err := backfillNumericFacets(ctx, rebuild, store.Postgres, "TRUE"); err != nil {
		t.Fatal(err)
	}
	for _, tables := range [][2]string{
		{"incremental_members", "plugin_facet_number_member"},
		{"incremental_counts", "plugin_facet_number_count"},
	} {
		incremental, rebuilt := tables[0], tables[1]
		var different bool
		if err := rebuild.QueryRowContext(ctx, `SELECT EXISTS (TABLE `+incremental+` EXCEPT TABLE `+rebuilt+`)
			OR EXISTS (TABLE `+rebuilt+` EXCEPT TABLE `+incremental+`)`).Scan(&different); err != nil {
			t.Fatal(err)
		}
		if different {
			t.Errorf("%s differs from a fresh rebuild", incremental)
		}
	}
}

func TestSQLiteReleaseSecondMembersMatchRebuildAfterUpgrade(t *testing.T) {
	ctx := t.Context()
	previous := store.WithMigrationCeiling(ctx, map[string]int{"pluginitems": numericFacetSQLiteReleaseRepairVersion - 1})
	db, err := store.Open(previous, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s, err := New(ctx, db, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	const pluginID, libraryID = "test.sqlite-release-metadata", 86
	decl := sampleBookDecl()
	if _, err := s.UpsertKind(ctx, pluginID, libraryID, decl, false); err != nil {
		t.Fatal(err)
	}
	ref := func(id string) core.ItemRef { return core.NewItemRef(pluginID, decl.Key, id) }
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Seed the old schema with the columns available before the browse projection.
	var items []core.KindItem
	for n, id := range []string{"stale", "direct", "release", "batch-a", "batch-b"} {
		item := core.KindItem{ID: id, Level: "series", Title: id, Year: 2024, Released: 1704067200}
		exec(`INSERT INTO plugin_items(item_ref,seq,plugin_id,kind_key,library_id,external_id,level,title,sort_title,
			year,released,added_at,updated_at,seen_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,1,1,1)`,
			ref(id), n+1, pluginID, decl.Key, libraryID, item.ID, item.Level, item.Title, item.Title, item.Year, item.Released)
		items = append(items, item)
	}
	exec(`UPDATE plugin_items_seq SET next=? WHERE id=1`, len(items)+1)
	// Recreate the stale metadata a pre-upgrade year and added-time edit left.
	exec(`UPDATE plugin_items SET year=2025,added_at=2 WHERE item_ref=?`, ref("stale"))
	exec(`UPDATE plugin_facet_number_member SET year=2024,added_at=1 WHERE item_ref=? AND kind='release-second'`, ref("stale"))
	// Require the upgrade to install the fixed triggers on an existing schema.
	exec(`DROP TRIGGER plugin_facet_number_item_year; DROP TRIGGER plugin_facet_number_item_added_at;`)
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}

	exec(`UPDATE plugin_items SET year=2025 WHERE item_ref=?`, ref("direct"))
	exec(`UPDATE plugin_items SET added_at=3 WHERE item_ref=?`, ref("direct"))
	// Move the exact timestamp within its existing calendar-year bucket.
	exec(`UPDATE plugin_items SET released=released+1 WHERE item_ref=?`, ref("release"))
	items[3].Year = 2026
	items[4].Released = 0
	if _, err := s.UpsertItems(ctx, pluginID, decl.Key, items[3:]); err != nil {
		t.Fatal(err)
	}

	rebuild, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer rebuild.Rollback()
	if _, err := rebuild.ExecContext(ctx, `
CREATE TEMP TABLE incremental_members AS SELECT * FROM plugin_facet_number_member;
CREATE TEMP TABLE incremental_counts AS SELECT * FROM plugin_facet_number_count;
DELETE FROM plugin_facet_number_member;
DELETE FROM plugin_facet_number_count;
DELETE FROM plugin_facet_number_block;
`); err != nil {
		t.Fatal(err)
	}
	if err := backfillNumericFacets(ctx, rebuild, store.SQLite, "TRUE"); err != nil {
		t.Fatal(err)
	}
	for _, tables := range [][2]string{
		{"incremental_members", "plugin_facet_number_member"},
		{"incremental_counts", "plugin_facet_number_count"},
	} {
		incremental, rebuilt := tables[0], tables[1]
		var different bool
		if err := rebuild.QueryRowContext(ctx, `SELECT EXISTS (SELECT * FROM `+incremental+` EXCEPT SELECT * FROM `+rebuilt+`)
			OR EXISTS (SELECT * FROM `+rebuilt+` EXCEPT SELECT * FROM `+incremental+`)`).Scan(&different); err != nil {
			t.Fatal(err)
		}
		if different {
			t.Errorf("%s differs from a fresh rebuild", incremental)
		}
	}
}

func TestSQLiteUnchangedItemSkipsFacetAndCollectionWrites(t *testing.T) {
	ctx := t.Context()
	s, db := openTestService(t, Options{})
	if store.DialectOf(db) != store.SQLite {
		t.Skip("SQLite trigger test")
	}
	const pluginID, libraryID, collectionID = "test.unchanged-facets", 86, 7
	decl := sampleBookDecl()
	if _, err := s.UpsertKind(ctx, pluginID, libraryID, decl, false); err != nil {
		t.Fatal(err)
	}
	item := core.KindItem{ID: "a", Level: "series", Title: "Book", Year: 2024, Rating: 5.25, Released: 1704067200}
	if _, err := s.UpsertItems(ctx, pluginID, decl.Key, []core.KindItem{item}); err != nil {
		t.Fatal(err)
	}
	ref := core.NewItemRef(pluginID, decl.Key, item.ID)
	playlist := core.NewItemRef(pluginID, decl.Key, "playlist")
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()

	if err := s.ReplaceCollectionItemsTx(ctx, tx, collectionID, []core.ItemRef{ref}); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO plugin_item_members(item_ref,position,member_ref) VALUES(?,0,?)", playlist, ref); err != nil {
		t.Fatal(err)
	}
	if err := syncPlaylistOrderTx(ctx, tx, playlist, 1); err != nil {
		t.Fatal(err)
	}

	var before, after int64
	if err := tx.QueryRowContext(ctx, "SELECT total_changes()").Scan(&before); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE plugin_items SET year=year,rating=rating,released=released,sort_title=sort_title
WHERE item_ref=?`, ref); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRowContext(ctx, "SELECT total_changes()").Scan(&after); err != nil {
		t.Fatal(err)
	}
	if delta := after - before; delta != 1 {
		t.Fatalf("unchanged update affected %d rows, want only the source item", delta)
	}

	if _, err := tx.ExecContext(ctx, "UPDATE plugin_items SET year=2025,rating=7,released=1735689600 WHERE item_ref=?", ref); err != nil {
		t.Fatal(err)
	}
	var collectionYear, playlistYear, yearCount, dateCount, ratingCount int
	if err := tx.QueryRowContext(ctx, `
SELECT (SELECT year FROM plugin_collection_items WHERE collection_id=? AND item_ref=?),
       (SELECT year FROM plugin_playlist_order WHERE playlist_ref=? AND position=0),
       (SELECT cnt FROM plugin_facet_number_count
        WHERE library_id=? AND level='series' AND kind='year' AND field='' AND bucket=2025),
       (SELECT cnt FROM plugin_facet_number_count
        WHERE library_id=? AND level='series' AND kind='released' AND field='' AND bucket=2025),
       (SELECT cnt FROM plugin_facet_number_count
        WHERE library_id=? AND level='series' AND kind='rating' AND field='' AND bucket=?)`,
		collectionID, ref, playlist, libraryID, libraryID, libraryID, facetFloatKey(7)).
		Scan(&collectionYear, &playlistYear, &yearCount, &dateCount, &ratingCount); err != nil {
		t.Fatal(err)
	}
	if collectionYear != 2025 || playlistYear != 2025 || yearCount != 1 || dateCount != 1 || ratingCount != 1 {
		t.Fatalf("combined change did not propagate: collection year=%d playlist year=%d counts year=%d date=%d rating=%d",
			collectionYear, playlistYear, yearCount, dateCount, ratingCount)
	}
}
