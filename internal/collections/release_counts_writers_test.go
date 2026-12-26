package collections

import (
	"database/sql"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// #1729: a catalog_titles row trigger took collections_release_lock for
// every write to a collection member and held it to commit, so a sync
// chunk queued behind a scan until its retry budget ran out. Two writers
// now change members of different collections at the same time, neither
// holding the lock, and the released-collection count stays exact before
// and after the fold.
func TestCatalogueWritersDoNotTakeCollectionReleaseLock(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		t.Skip("SQLite admits one writer at a time")
	}
	run := func(q string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	// Movies 1 and 2 are released, 3 and 4 are not yet.
	run(`INSERT INTO catalog_titles(key,type,title,released_ts,browsable) VALUES
		(?,'movie','One',100,1),(?,'movie','Two',100,1),(?,'movie','Three',900,1),(?,'movie','Four',900,1)`,
		int64(core.MovieKey(1)), int64(core.MovieKey(2)), int64(core.MovieKey(3)), int64(core.MovieKey(4)))
	run(`INSERT INTO collections_specs(id,owner_user_id,spec_json,browse_mode,browse_type,last_built_at,build_hash)
		VALUES(11,0,'{}',1,'movie',1,'built'),(12,0,'{}',1,'movie',1,'built'),(13,0,'{}',1,'movie',1,'built')`)
	run(`INSERT INTO collections_members(spec_id,pos,key) VALUES(11,0,?),(12,0,?),(13,0,?)`,
		int64(core.MovieKey(1)), int64(core.MovieKey(3)), int64(core.MovieKey(4)))
	c, err := catalog.New(db, nil, config.Catalog{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	now := func() time.Time { return time.Unix(500, 0) }
	released := func(stage string, want int) {
		t.Helper()
		_, total, err := catalog.NewMirror(db, now).OwnedCollectionSelection(0, core.TypeMovie).Page(ctx, nil, 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		if total != want {
			t.Fatalf("%s: %d released collections, want %d", stage, total, want)
		}
	}
	released("seeded", 1)

	begin := func() *sql.Tx {
		t.Helper()
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { tx.Rollback() })
		return tx
	}
	// The scan releases movies 3 and 4 early and leaves its transaction open.
	scan := begin()
	if _, err := scan.ExecContext(ctx, `UPDATE catalog_titles SET released_ts=200 WHERE key IN (?,?)`,
		int64(core.MovieKey(3)), int64(core.MovieKey(4))); err != nil {
		t.Fatal(err)
	}
	// The sync moves movie 1's release past the clock. It finds the lock
	// free while the scan is open, and commits first.
	sync := begin()
	var free int
	if err := sync.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT id FROM collections_release_lock WHERE id=1 FOR UPDATE SKIP LOCKED) l`).Scan(&free); err != nil {
		t.Fatal(err)
	}
	if free != 1 {
		t.Fatal("a catalogue write holds collections_release_lock")
	}
	if _, err := sync.ExecContext(ctx, `UPDATE catalog_titles SET released_ts=800 WHERE key=?`, int64(core.MovieKey(1))); err != nil {
		t.Fatal(err)
	}
	if err := sync.Commit(); err != nil {
		t.Fatal(err)
	}
	released("after the sync commits", 0) // 11 left
	if err := scan.Commit(); err != nil {
		t.Fatal(err)
	}
	released("after the scan commits", 2) // 12 and 13 joined
	if err := c.FoldCommittedCounters(ctx); err != nil {
		t.Fatal(err)
	}
	released("after the fold", 2)
	var queued, stale int
	if err := db.QueryRowContext(ctx, `SELECT (SELECT COUNT(*) FROM collections_release_pending),
		(SELECT COUNT(*) FROM collections_release_projection p JOIN collections_release_source s ON s.id=p.id
		 WHERE p.release_at IS DISTINCT FROM s.release_at)`).Scan(&queued, &stale); err != nil {
		t.Fatal(err)
	}
	if queued != 0 || stale != 0 {
		t.Fatalf("after the fold: %d keys still queued, %d collections with a stale release", queued, stale)
	}
}
