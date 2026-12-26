package vault

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// Maintain the console totals on index mutations so polling the overview
// reads one row. The membership counts handle dead rows and title rebindings.
func init() {
	schema := `
CREATE TABLE vault_library_counts (
 title_key TEXT PRIMARY KEY, releases BIGINT NOT NULL,
 last_used BIGINT NOT NULL DEFAULT 0, latest_release TEXT NOT NULL DEFAULT ''
);
CREATE INDEX vault_library_latest ON vault_library_counts(last_used,title_key);
CREATE TABLE vault_library_stats (
 id INTEGER PRIMARY KEY, titles BIGINT NOT NULL, releases BIGINT NOT NULL,
 bytes BIGINT NOT NULL, grabs BIGINT NOT NULL, searches BIGINT NOT NULL
);
`
	insertCounts := `
INSERT INTO vault_library_counts(title_key,releases) SELECT ` + libraryTitleKey + `, count(*)
 FROM vault_releases WHERE dead=0 GROUP BY 1;
`
	rebuildStats := `
INSERT INTO vault_library_stats SELECT 1, (SELECT count(*) FROM vault_library_counts),
 count(CASE WHEN dead=0 THEN 1 END), COALESCE(sum(CASE WHEN dead=0 THEN len ELSE 0 END),0),
 COALESCE(sum(avoided),0), COALESCE(sum(searches_avoided),0) FROM vault_releases;
`
	refreshWhen := func(key, gate string) string {
		return `
 UPDATE vault_library_counts SET (last_used,latest_release)=(
  SELECT last_used,key FROM vault_releases WHERE dead=0
   AND ` + libraryTitleKey + `=$counts ORDER BY last_used DESC,key DESC LIMIT 1
 ) WHERE releases>0 AND title_key=` + key + gate + `
  AND EXISTS (SELECT 1 FROM vault_releases WHERE dead=0
   AND ` + libraryTitleKey + `=$counts);
`
	}
	refresh := func(key string) string { return refreshWhen(key, "") }
	// The lookup by title reads every release until vault_library_indexes
	// builds the title index after the server listens. The triggers skip
	// it until then; the counts backfill, which runs after that index, sets
	// every title's latest release. On a table swap's copy the index is not
	// there yet (store.SQLiteIndexExists).
	const sqliteIndexed = " AND EXISTS (SELECT 1 FROM sqlite_master WHERE type='index' AND name='vault_library_title' AND tbl_name='vault_releases')"
	const postgresIndexed = " AND to_regclass('vault_library_title') IS NOT NULL"
	oldKey := strings.ReplaceAll(titleKeyExpression, "@", "old.")
	newKey := strings.ReplaceAll(titleKeyExpression, "@", "new.")
	remove := `
 UPDATE vault_library_counts SET releases=releases-1 WHERE old.dead=0 AND title_key=` + oldKey + `;
 UPDATE vault_library_stats SET
 titles=titles-CASE WHEN old.dead=0 AND EXISTS (
  SELECT 1 FROM vault_library_counts WHERE title_key=` + oldKey + ` AND releases=0
 ) THEN 1 ELSE 0 END,
 releases=releases-CASE WHEN old.dead=0 THEN 1 ELSE 0 END,
 bytes=bytes-CASE WHEN old.dead=0 THEN old.len ELSE 0 END,
 grabs=grabs-old.avoided, searches=searches-old.searches_avoided WHERE id=1;
 DELETE FROM vault_library_counts WHERE title_key=` + oldKey + ` AND releases=0;
` + refreshWhen(oldKey, "$indexed")
	add := `
 INSERT INTO vault_library_counts(title_key,releases) SELECT ` + newKey + `, 1 WHERE new.dead=0
 ON CONFLICT(title_key) DO UPDATE SET releases=vault_library_counts.releases+1;
 UPDATE vault_library_stats SET
 titles=titles+CASE WHEN new.dead=0 AND EXISTS (
  SELECT 1 FROM vault_library_counts WHERE title_key=` + newKey + ` AND releases=1
 ) THEN 1 ELSE 0 END,
 releases=releases+CASE WHEN new.dead=0 THEN 1 ELSE 0 END,
 bytes=bytes+CASE WHEN new.dead=0 THEN new.len ELSE 0 END,
 grabs=grabs+new.avoided, searches=searches+new.searches_avoided WHERE id=1;
` + refreshWhen(newKey, "$indexed")
	unchanged := `old.dead=new.dead AND old.len=new.len AND old.avoided=new.avoided AND old.last_used=new.last_used
 AND old.searches_avoided=new.searches_avoided AND ` + oldKey + `=` + newKey

	// The counts and the totals are filled after the server listens
	// (library_backfill.go). Until then the totals row does not exist, so the
	// triggers below leave it alone, and the backfill keeps its own.
	sqliteAdd, sqliteRemove := strings.ReplaceAll(add, "$indexed", sqliteIndexed), strings.ReplaceAll(remove, "$indexed", sqliteIndexed)
	sqliteAdd, sqliteRemove = libraryCountsColumn(sqliteAdd, store.SQLite), libraryCountsColumn(sqliteRemove, store.SQLite)
	add, remove = strings.ReplaceAll(add, "$indexed", postgresIndexed), strings.ReplaceAll(remove, "$indexed", postgresIndexed)
	add, remove = libraryCountsColumn(add, store.Postgres), libraryCountsColumn(remove, store.Postgres)
	sqliteTriggers := `
CREATE TRIGGER vault_library_stats_insert AFTER INSERT ON vault_releases
BEGIN` + sqliteAdd + `END;
CREATE TRIGGER vault_library_stats_delete AFTER DELETE ON vault_releases
BEGIN` + sqliteRemove + `END;
CREATE TRIGGER vault_library_stats_update AFTER UPDATE ON vault_releases
WHEN NOT (` + unchanged + `) BEGIN` + sqliteRemove + sqliteAdd + `END;
`
	store.Register("vault", 12, schema+libraryStatsBackfillSchema(store.SQLite)+sqliteTriggers)
	// Beta 8 wrote the triggers of vault/12 with a lookup by title that
	// could not use the title index (libraryCountsColumn), so every write
	// to a release read every release. They are written again here.
	store.Register("vault", 25, `
DROP TRIGGER vault_library_stats_insert;
DROP TRIGGER vault_library_stats_delete;
DROP TRIGGER vault_library_stats_update;
`+sqliteTriggers)
	store.RegisterDialect("vault", 25, store.Postgres, "")
	postgresFunction := `
CREATE OR REPLACE FUNCTION vault_update_library_stats() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF ` + unchanged + ` THEN RETURN NULL; END IF;
 END IF;
 -- Serialize the counter updates before taking individual membership locks.
 PERFORM id FROM vault_library_stats WHERE id=1 FOR UPDATE;
 IF TG_OP<>'INSERT' THEN ` + remove + ` END IF;
 IF TG_OP<>'DELETE' THEN ` + add + ` END IF;
 RETURN NULL;
END;
$$;
`
	store.RegisterDialect("vault", 12, store.Postgres, schema+postgresFunction+`
CREATE TRIGGER vault_library_stats_change AFTER INSERT OR UPDATE OR DELETE ON vault_releases
 FOR EACH ROW EXECUTE FUNCTION vault_update_library_stats();
`+libraryStatsBackfillSchema(store.Postgres))
	// PostgreSQL runs row triggers after the whole statement, so a title whose
	// releases all leave it at once has none left while its count is still
	// falling. Replace the function on servers that already ran vault/12.
	store.Register("vault", 17, "SELECT 1;")
	store.RegisterDialect("vault", 17, store.Postgres, postgresFunction)
	store.Register("vault", 18, `CREATE INDEX vault_plugin_nzbs ON vault_releases(key) WHERE `+pluginNZBKeyFilter+`;`)
	store.Register("vault", 20, "SELECT 1;")
	// The stats and source triggers share a transaction-scoped row lock.
	// Take it before any release row lock, including for direct SQL writers
	// and writes that only affect derived state later in the transaction.
	store.RegisterDialect("vault", 20, store.Postgres, `
CREATE FUNCTION vault_lock_library_writes() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM id FROM vault_library_stats WHERE id=1 FOR UPDATE;
 RETURN NULL;
END;
$$;
CREATE TRIGGER vault_library_write_lock BEFORE INSERT OR UPDATE OR DELETE ON vault_releases
 FOR EACH STATEMENT EXECUTE FUNCTION vault_lock_library_writes();
`)
	store.RegisterLocalTable("vault_library_counts")
	store.RegisterLocalTable("vault_library_stats")
	store.RegisterRestore("vault_library_stats", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			for _, query := range []string{"DELETE FROM vault_library_counts", "DELETE FROM vault_library_stats", insertCounts,
				libraryCountsColumn(refresh("vault_library_counts.title_key"), store.RestoreDialect(ctx)), rebuildStats} {
				if _, err := tx.ExecContext(ctx, query); err != nil {
					return err
				}
			}
			return nil
		}, nil
	}, "vault_library_counts", "vault_library_stats")
}

// Bulk inserts fold their deltas once per title and update the shared stats
// row once. Row-level deletes and updates still use the existing deltas.
func postgresLibraryStatsInsertTrigger() string {
	return `
DROP TRIGGER vault_library_stats_change ON vault_releases;
CREATE TRIGGER vault_library_stats_change AFTER UPDATE OR DELETE ON vault_releases
 FOR EACH ROW EXECUTE FUNCTION vault_update_library_stats();
CREATE FUNCTION vault_insert_library_stats() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF NOT EXISTS (SELECT 1 FROM new_releases) THEN RETURN NULL; END IF;
 PERFORM id FROM vault_library_stats WHERE id=1 FOR UPDATE;
 WITH added AS MATERIALIZED (
  SELECT ` + libraryTitleKey + ` AS title_group,count(*) AS releases
  FROM new_releases WHERE dead=0 GROUP BY 1
 ), counts AS (
  INSERT INTO vault_library_counts(title_key,releases,last_used,latest_release)
  SELECT a.title_group,a.releases,latest.last_used,latest.key
  FROM added AS a CROSS JOIN LATERAL (
   SELECT last_used,key FROM vault_releases WHERE dead=0 AND ` + libraryTitleKey + `=a.title_group
   ORDER BY last_used DESC,key DESC LIMIT 1
  ) AS latest
  ON CONFLICT(title_key) DO UPDATE SET releases=vault_library_counts.releases+excluded.releases,
   last_used=excluded.last_used,latest_release=excluded.latest_release
  RETURNING title_key,releases
 ), totals AS (
  SELECT count(*) FILTER (WHERE dead=0) AS releases,
   COALESCE(sum(len) FILTER (WHERE dead=0),0) AS bytes,
   COALESCE(sum(avoided),0) AS grabs,COALESCE(sum(searches_avoided),0) AS searches
  FROM new_releases
 )
 UPDATE vault_library_stats AS stats SET
  titles=stats.titles+(SELECT count(*) FROM counts JOIN added ON counts.title_key=added.title_group
   WHERE counts.releases=added.releases),
  releases=stats.releases+totals.releases,bytes=stats.bytes+totals.bytes,
  grabs=stats.grabs+totals.grabs,searches=stats.searches+totals.searches
 FROM totals WHERE stats.id=1;
 RETURN NULL;
END;
$$;
CREATE TRIGGER vault_library_stats_insert AFTER INSERT ON vault_releases
 REFERENCING NEW TABLE AS new_releases FOR EACH STATEMENT EXECUTE FUNCTION vault_insert_library_stats();
`
}

// libraryCountsColumn writes the title of the vault_library_counts row being
// updated where query says $counts. On SQLite the column's TEXT affinity
// would be applied to the title expression it is compared with, and the
// title index, built on the expression, could not serve the lookup: every
// release would be read for each title. A unary plus removes the affinity.
func libraryCountsColumn(query string, d store.Dialect) string {
	column := "vault_library_counts.title_key"
	if d == store.SQLite {
		column = "+" + column
	}
	return strings.ReplaceAll(query, "$counts", column)
}
