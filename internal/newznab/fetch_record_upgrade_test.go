package newznab

import (
	"fmt"
	"testing"

	"github.com/braedonsaunders/ether/internal/store"
)

// The download record's table comes with the indexes its reads use: one
// indexer's records newest first, and no index by release.
func TestFetchRecordSchema(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	indexQuery := `SELECT count(*) FROM sqlite_master WHERE type='index' AND name=?`
	if store.DialectOf(db) == store.Postgres {
		indexQuery = `SELECT count(*) FROM pg_indexes WHERE indexname=?`
	}
	for name, want := range map[string]int{"newznab_fetches_indexer": 1, "newznab_fetches_release": 0} {
		var n int
		if err := db.QueryRowContext(ctx, indexQuery, name).Scan(&n); err != nil || n != want {
			t.Fatalf("index %s: %d (%v), want %d", name, n, err, want)
		}
	}
}

// A database written by the first version of the download record gains the
// after-eviction column on upgrade and keeps its rows.
func TestFetchRecordUpgradesFromItsFirstVersion(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	// Back to version 1: the later step undone and forgotten.
	for _, stmt := range []string{
		`ALTER TABLE newznab_fetches DROP COLUMN after_eviction`,
		`DELETE FROM schema_migrations WHERE component='newznab_fetches' AND version>1`,
	} {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 3 {
		if _, err := db.ExecContext(ctx, `INSERT INTO newznab_fetches(id,fetched_at,duration_ms,indexer_id,release_id,link_alias,name,size,title_key,show_key,purpose,requests,outcome,status,vault_key)
			VALUES(?,?,0,'idx1',?,'','',0,0,0,'play',1,'downloaded',200,'')`, fmt.Sprint("old", i), 1000+i, fmt.Sprint("r", i)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	if got := countFetchRows(t, db); got != 3 {
		t.Fatalf("%d rows after upgrade, want 3", got)
	}
	var later int
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM newznab_fetches WHERE after_eviction=0`).Scan(&later); err != nil || later != 3 {
		t.Fatalf("after_eviction after upgrade: %d rows at 0 (%v), want 3", later, err)
	}
	var version int
	if err := db.QueryRowContext(ctx, `SELECT max(version) FROM schema_migrations WHERE component='newznab_fetches'`).Scan(&version); err != nil || version != 2 {
		t.Fatalf("recorded version %d (%v), want 2", version, err)
	}
}
