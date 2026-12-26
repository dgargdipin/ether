package catalog

import (
	"os"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The original version 1 installed direct row writers over the older
// statement counter queue. Keep that schema in the fixture so this test
// exercises version 2 even though today's fresh version 1 is ordered.
const legacyFranchiseKnownWriter = `
CREATE OR REPLACE FUNCTION catalog_franchises_fn() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP IN ('UPDATE','DELETE') AND OLD.type='movie' AND OLD.browsable=1 AND OLD.adult=0 AND OLD.collection_id>0 THEN
  UPDATE catalog_franchises SET member_count=member_count-1, known_count=known_count-OLD.release_known
  WHERE collection_id=OLD.collection_id;
  DELETE FROM catalog_franchises WHERE collection_id=OLD.collection_id AND member_count<=0;
 END IF;
 IF TG_OP IN ('INSERT','UPDATE') AND NEW.type='movie' AND NEW.browsable=1 AND NEW.adult=0 AND NEW.collection_id>0 THEN
  INSERT INTO catalog_franchises(collection_id,name,member_count,known_count)
  VALUES (NEW.collection_id,COALESCE(NULLIF(NEW.collection_name,''), (SELECT name FROM catalog_collections WHERE tmdb_id=NEW.collection_id), ''),1,NEW.release_known)
  ON CONFLICT(collection_id) DO UPDATE SET
   member_count=catalog_franchises.member_count+1,
   known_count=catalog_franchises.known_count+EXCLUDED.known_count,
   name=CASE WHEN EXCLUDED.name<>'' THEN EXCLUDED.name ELSE catalog_franchises.name END;
 END IF;
 RETURN NULL;
END $$;
DROP TRIGGER catalog_franchises_update ON catalog_titles;
CREATE TRIGGER catalog_franchises_update AFTER UPDATE OF type,browsable,adult,collection_id,collection_name,released_ts,release_known
 ON catalog_titles FOR EACH ROW WHEN (
 (OLD.type='movie' AND OLD.browsable=1 AND OLD.adult=0 AND OLD.collection_id>0) IS DISTINCT FROM
 (NEW.type='movie' AND NEW.browsable=1 AND NEW.adult=0 AND NEW.collection_id>0)
 OR OLD.collection_id IS DISTINCT FROM NEW.collection_id OR OLD.collection_name IS DISTINCT FROM NEW.collection_name
 OR OLD.release_known IS DISTINCT FROM NEW.release_known
 ) EXECUTE FUNCTION catalog_franchises_fn();
`

func TestPostgresFranchiseKnownOrderedUpgrade(t *testing.T) {
	url := os.Getenv(store.TestPostgresEnv)
	if url == "" {
		t.Skip("requires PostgreSQL statement counters")
	}
	ctx := t.Context()
	db, err := store.OpenTestPostgres(store.WithMigrationCeiling(ctx, map[string]int{franchiseKnownComponent: 0}), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(franchiseKnownSchema + legacyFranchiseKnownWriter)
	var horizon int64
	if err := db.QueryRowContext(ctx, `SELECT ts FROM catalog_tally_horizon WHERE id=1`).Scan(&horizon); err != nil {
		t.Fatal(err)
	}
	settled, pending, unknown := core.MovieKey(201), core.MovieKey(202), core.MovieKey(203)
	exec(`INSERT INTO catalog_titles(key,type,title,sort_title,browsable,released_ts,collection_id) VALUES
 (?,'movie','Settled','Settled',1,?,10), (?,'movie','Pending','Pending',1,?,10), (?,'movie','Unknown','Unknown',1,0,20)`,
		settled, horizon-86400, pending, horizon+86400, unknown)
	exec(`INSERT INTO schema_migrations(component,version) VALUES (?,?)`, franchiseKnownComponent, franchiseKnownVersion)

	checkSchema := func(wantVersion int, wantKnownDelta bool) {
		t.Helper()
		applied, err := store.AppliedMigrations(ctx, db)
		if err != nil || applied[franchiseKnownComponent] != wantVersion {
			t.Fatalf("franchise migration version=%d (%v), want %d", applied[franchiseKnownComponent], err, wantVersion)
		}
		var knownDelta bool
		err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_catalog.pg_attribute
 WHERE attrelid='catalog_title_counter_changes'::regclass AND attname='known_d' AND NOT attisdropped)`).Scan(&knownDelta)
		if err != nil || knownDelta != wantKnownDelta {
			t.Fatalf("counter queue has known_d=%v (%v), want %v", knownDelta, err, wantKnownDelta)
		}
	}
	type counts struct{ members, known, pendingDelta int }
	check := func(id int64, want counts) {
		t.Helper()
		var got counts
		err := db.QueryRowContext(ctx, `SELECT member_count,known_count,
 (SELECT COALESCE(SUM(d),0) FROM catalog_franchise_known_delta WHERE collection_id=f.collection_id)
 FROM catalog_franchises f WHERE f.collection_id=?`, id).Scan(&got.members, &got.known, &got.pendingDelta)
		if err != nil || got != want {
			t.Fatalf("franchise %d counts=%+v (%v), want %+v", id, got, err, want)
		}
	}
	checkSchema(franchiseKnownVersion, false)
	check(10, counts{2, 2, -1})
	check(20, counts{1, 0, 0})
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	checkSchema(franchiseKnownOrderedVersion, true)
	check(10, counts{2, 2, -1})
	check(20, counts{1, 0, 0})

	exec(`UPDATE catalog_titles SET collection_id=20 WHERE key=?`, pending)
	check(10, counts{1, 1, 0})
	check(20, counts{2, 1, -1})
	exec(`UPDATE catalog_titles SET released_ts=? WHERE key=?`, horizon-86400, unknown)
	check(20, counts{2, 2, -1})
}
