package vault

import (
	"context"
	"database/sql"
	"errors"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// The library structures of vault/12, /13 and /14 are filled after the
// server listens, in chunks (store.RegisterBackfill). Each migration installs
// its tables and the triggers that keep them current; its backfill then
// rebuilds a range of the library at a time from vault_releases, so what a
// trigger wrote before the backfill reached a title is replaced by what the
// library holds.
//
//   - vault_library_counts_backfill fills vault_library_counts by title, then
//     writes the totals row of vault_library_stats.
//   - vault_library_source_backfill fills vault_library_source_titles by title.
//   - vault_library_search_backfill fills vault_library_search_grams by release.
//
// The totals are sums over the whole vault, so a range cannot replace its
// part of them. Until the backfill finishes there is no totals row (the
// triggers of vault/12 update nothing), and vault_library_stats_backfill
// keeps the running totals instead: the backfill adds each range it covers,
// and triggers of its own add each later change to a release, or to a
// title's count, that the backfill has already covered. Its last chunk
// writes the totals row, and drops the table and its triggers in the same
// transaction.
//
// Readers ask libraryReady and, until it says yes, read vault_releases as
// v0.4.1 did.

const (
	libraryCountsBackfill = "vault_library_counts_backfill"
	librarySourceBackfill = "vault_library_source_backfill"
	librarySearchBackfill = "vault_library_search_backfill"
	libraryStatsScratch   = "vault_library_stats_backfill"
	// libraryBackfillRows is the most releases one chunk reads.
	libraryBackfillRows = 2000
)

func init() {
	// The ranges by title read the title index, which vault_library_indexes
	// builds after the server listens.
	for _, backfill := range []string{libraryCountsBackfill, librarySourceBackfill, librarySearchBackfill} {
		store.RegisterAfterVersion(backfill, 1, "vault_library_indexes", 1)
	}
	store.RegisterBackfill(libraryCountsBackfill, "vault", 12,
		func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
			return backfillLibraryCounts(ctx, tx, store.SQLite, cursor)
		},
		func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
			return backfillLibraryCounts(ctx, tx, store.Postgres, cursor)
		})
	store.RegisterBackfill(librarySourceBackfill, "vault", 13,
		func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
			return backfillLibrarySource(ctx, tx, store.SQLite, cursor)
		},
		func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
			return backfillLibrarySource(ctx, tx, store.Postgres, cursor)
		})
	store.RegisterBackfill(librarySearchBackfill, "vault", 14,
		func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
			return backfillLibrarySearch(ctx, tx, store.SQLite, cursor)
		},
		func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
			return backfillLibrarySearch(ctx, tx, store.Postgres, cursor)
		})
	store.RegisterLocalTable(libraryStatsScratch)
}

// libraryStatsBackfillSchema is the running totals of the counts backfill
// and the triggers that keep them, part of vault/12. release_frontier is the
// last release key, and group_frontier the last title, the backfill has
// covered; NULL once it has covered all of them.
func libraryStatsBackfillSchema(d store.Dialect) string {
	table := `
CREATE TABLE ` + libraryStatsScratch + ` (
 id INTEGER PRIMARY KEY, release_frontier TEXT, group_frontier TEXT,
 titles BIGINT NOT NULL, releases BIGINT NOT NULL, bytes BIGINT NOT NULL, grabs BIGINT NOT NULL, searches BIGINT NOT NULL
);
INSERT INTO ` + libraryStatsScratch + ` VALUES (1,'','',0,0,0,0,0);
`
	release := func(row, sign string) string {
		return `UPDATE ` + libraryStatsScratch + ` SET
  releases=releases` + sign + `CASE WHEN ` + row + `.dead=0 THEN 1 ELSE 0 END,
  bytes=bytes` + sign + `CASE WHEN ` + row + `.dead=0 THEN ` + row + `.len ELSE 0 END,
  grabs=grabs` + sign + row + `.avoided,searches=searches` + sign + row + `.searches_avoided
 WHERE id=1 AND (release_frontier IS NULL OR ` + row + `.key<=release_frontier);`
	}
	title := func(row, sign string) string {
		return `UPDATE ` + libraryStatsScratch + ` SET titles=titles` + sign + `1
 WHERE id=1 AND (group_frontier IS NULL OR ` + row + `.title_key<=group_frontier);`
	}
	const changed = `old.key<>new.key OR old.dead<>new.dead OR old.len<>new.len
 OR old.avoided<>new.avoided OR old.searches_avoided<>new.searches_avoided`
	if d == store.SQLite {
		return table + `
CREATE TRIGGER vault_library_backfill_insert AFTER INSERT ON vault_releases
BEGIN ` + release("new", "+") + ` END;
CREATE TRIGGER vault_library_backfill_delete AFTER DELETE ON vault_releases
BEGIN ` + release("old", "-") + ` END;
CREATE TRIGGER vault_library_backfill_update AFTER UPDATE ON vault_releases WHEN ` + changed + `
BEGIN ` + release("old", "-") + release("new", "+") + ` END;
CREATE TRIGGER vault_library_backfill_title_insert AFTER INSERT ON vault_library_counts
BEGIN ` + title("new", "+") + ` END;
CREATE TRIGGER vault_library_backfill_title_delete AFTER DELETE ON vault_library_counts
BEGIN ` + title("old", "-") + ` END;
` + store.BackfillPending(libraryCountsBackfill)
	}
	// Every write to the releases takes the totals' row lock first, as the
	// backfill's chunks do, so a chunk and a write never interleave.
	return table + `
CREATE FUNCTION vault_library_backfill_lock() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 PERFORM id FROM ` + libraryStatsScratch + ` WHERE id=1 FOR UPDATE;
 RETURN NULL;
END;
$$;
CREATE TRIGGER vault_library_backfill_lock BEFORE INSERT OR UPDATE OR DELETE ON vault_releases
 FOR EACH STATEMENT EXECUTE FUNCTION vault_library_backfill_lock();
CREATE FUNCTION vault_library_backfill_release() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF NOT (` + changed + `) THEN RETURN NULL; END IF;
 END IF;
 IF TG_OP<>'INSERT' THEN ` + release("old", "-") + ` END IF;
 IF TG_OP<>'DELETE' THEN ` + release("new", "+") + ` END IF;
 RETURN NULL;
END;
$$;
CREATE TRIGGER vault_library_backfill_release AFTER INSERT OR UPDATE OR DELETE ON vault_releases
 FOR EACH ROW EXECUTE FUNCTION vault_library_backfill_release();
CREATE FUNCTION vault_library_backfill_title() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='INSERT' THEN ` + title("new", "+") + ` ELSE ` + title("old", "-") + ` END IF;
 RETURN NULL;
END;
$$;
CREATE TRIGGER vault_library_backfill_title AFTER INSERT OR DELETE ON vault_library_counts
 FOR EACH ROW EXECUTE FUNCTION vault_library_backfill_title();
` + store.BackfillPending(libraryCountsBackfill)
}

// dropLibraryStatsBackfill is what the counts backfill's last chunk removes.
func dropLibraryStatsBackfill(d store.Dialect) string {
	if d == store.SQLite {
		return `
DROP TRIGGER vault_library_backfill_insert;
DROP TRIGGER vault_library_backfill_delete;
DROP TRIGGER vault_library_backfill_update;
DROP TRIGGER vault_library_backfill_title_insert;
DROP TRIGGER vault_library_backfill_title_delete;
DROP TABLE ` + libraryStatsScratch + `;`
	}
	return `
DROP TRIGGER vault_library_backfill_lock ON vault_releases;
DROP TRIGGER vault_library_backfill_release ON vault_releases;
DROP TRIGGER vault_library_backfill_title ON vault_library_counts;
DROP FUNCTION vault_library_backfill_lock();
DROP FUNCTION vault_library_backfill_release();
DROP FUNCTION vault_library_backfill_title();
DROP TABLE ` + libraryStatsScratch + `;`
}

// lockLibraryWrites serialises a PostgreSQL chunk with every write to the
// releases: each takes the totals' row lock (vault/20) or, while the counts
// backfill runs, its running totals' (libraryStatsBackfillSchema).
func lockLibraryWrites(ctx context.Context, tx *sql.Tx, d store.Dialect) error {
	if d != store.Postgres {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `SELECT id FROM vault_library_stats WHERE id=1 FOR UPDATE`); err != nil {
		return err
	}
	var scratch bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass('`+libraryStatsScratch+`') IS NOT NULL`).Scan(&scratch); err != nil || !scratch {
		return err
	}
	_, err := tx.ExecContext(ctx, `SELECT id FROM `+libraryStatsScratch+` WHERE id=1 FOR UPDATE`)
	return err
}

// libraryGroupRange is the next range of titles after the title from, of at
// least rows live releases: (from, to]. last reports that no title follows.
func libraryGroupRange(ctx context.Context, tx *sql.Tx, from string, rows int) (to string, last bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT `+libraryTitleKey+` FROM vault_releases
		WHERE dead=0 AND `+libraryTitleKey+`>? ORDER BY `+libraryTitleKey+` LIMIT 1 OFFSET ?`, from, rows-1).Scan(&to)
	if err == nil {
		return to, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	var high sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT MAX(`+libraryTitleKey+`) FROM vault_releases
		WHERE dead=0 AND `+libraryTitleKey+`>?`, from).Scan(&high); err != nil {
		return "", false, err
	}
	return high.String, true, nil
}

// libraryReleaseRange is the next range of releases, live or not, after the
// key from: (from, to].
func libraryReleaseRange(ctx context.Context, tx *sql.Tx, from string, rows int) (to string, last bool, err error) {
	err = tx.QueryRowContext(ctx, `SELECT key FROM vault_releases WHERE key>? ORDER BY key LIMIT 1 OFFSET ?`, from, rows-1).Scan(&to)
	if err == nil {
		return to, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, err
	}
	var high sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT MAX(key) FROM vault_releases WHERE key>?`, from).Scan(&high); err != nil {
		return "", false, err
	}
	return high.String, true, nil
}

// backfillLibraryCounts adds the totals of a range of releases ("r" cursors),
// then rebuilds the counts of a range of titles ("g" cursors), then writes
// the totals row.
func backfillLibraryCounts(ctx context.Context, tx *sql.Tx, d store.Dialect, cursor string) (string, bool, error) {
	if err := lockLibraryWrites(ctx, tx, d); err != nil {
		return cursor, false, err
	}
	if cursor == "" {
		cursor = "r:"
	}
	if from, ok := strings.CutPrefix(cursor, "r:"); ok {
		rows := store.ChunkPhaseRows(ctx, "totals", libraryBackfillRows)
		to, last, err := libraryReleaseRange(ctx, tx, from, rows)
		if err != nil {
			return cursor, false, err
		}
		if to != "" {
			if _, err := tx.ExecContext(ctx, `UPDATE `+libraryStatsScratch+` SET
				releases=releases+t.live,bytes=bytes+t.live_bytes,grabs=grabs+t.avoided_grabs,searches=searches+t.avoided_searches,release_frontier=?
				FROM (SELECT COUNT(CASE WHEN dead=0 THEN 1 END) AS live,COALESCE(SUM(CASE WHEN dead=0 THEN len ELSE 0 END),0) AS live_bytes,
				 COALESCE(SUM(avoided),0) AS avoided_grabs,COALESCE(SUM(searches_avoided),0) AS avoided_searches
				 FROM vault_releases WHERE key>? AND key<=?) t WHERE id=1`, to, from, to); err != nil {
				return cursor, false, err
			}
		}
		if !last {
			return "r:" + to, false, nil
		}
		// Every release is counted, and the triggers count every later change.
		if _, err := tx.ExecContext(ctx, `UPDATE `+libraryStatsScratch+` SET release_frontier=NULL WHERE id=1`); err != nil {
			return cursor, false, err
		}
		return "g:", false, nil
	}
	from := strings.TrimPrefix(cursor, "g:")
	to, last, err := libraryGroupRange(ctx, tx, from, store.ChunkPhaseRows(ctx, "titles", libraryBackfillRows))
	if err != nil {
		return cursor, false, err
	}
	if to != "" {
		for _, query := range []string{
			`DELETE FROM vault_library_counts WHERE title_key>? AND title_key<=?`,
			`INSERT INTO vault_library_counts(title_key,releases) SELECT ` + libraryTitleKey + `,COUNT(*)
				FROM vault_releases WHERE dead=0 AND ` + libraryTitleKey + `>? AND ` + libraryTitleKey + `<=? GROUP BY 1`,
			`UPDATE vault_library_counts SET (last_used,latest_release)=(
				SELECT last_used,key FROM vault_releases WHERE dead=0 AND ` + libraryTitleKey + `=$counts
				ORDER BY last_used DESC,key DESC LIMIT 1) WHERE title_key>? AND title_key<=?`,
		} {
			if _, err := tx.ExecContext(ctx, libraryCountsColumn(query, d), from, to); err != nil {
				return cursor, false, err
			}
		}
		// The counts just written were not counted by the triggers: the
		// frontier was still behind them.
		if _, err := tx.ExecContext(ctx, `UPDATE `+libraryStatsScratch+` SET
			titles=titles+(SELECT COUNT(*) FROM vault_library_counts WHERE title_key>? AND title_key<=?),group_frontier=?
			WHERE id=1`, from, to, to); err != nil {
			return cursor, false, err
		}
	}
	if !last {
		return "g:" + to, false, nil
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO vault_library_stats(id,titles,releases,bytes,grabs,searches)
		SELECT 1,titles,releases,bytes,grabs,searches FROM `+libraryStatsScratch+` WHERE id=1`); err != nil {
		return cursor, false, err
	}
	_, err = tx.ExecContext(ctx, dropLibraryStatsBackfill(d))
	return cursor, err == nil, err
}

// backfillLibrarySource rebuilds the source titles of a range of titles.
func backfillLibrarySource(ctx context.Context, tx *sql.Tx, d store.Dialect, cursor string) (string, bool, error) {
	if err := lockLibraryWrites(ctx, tx, d); err != nil {
		return cursor, false, err
	}
	to, last, err := libraryGroupRange(ctx, tx, cursor, store.ChunkRows(ctx, libraryBackfillRows))
	if err != nil || to == "" {
		return cursor, err == nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+librarySourceTable+` WHERE title_group>? AND title_group<=?`, cursor, to); err != nil {
		return cursor, false, err
	}
	if _, err := tx.ExecContext(ctx, librarySourceRebuild(" AND "+libraryTitleKey+">? AND "+libraryTitleKey+"<=?"), cursor, to); err != nil {
		return cursor, false, err
	}
	return to, last, nil
}

// backfillLibrarySearch rebuilds the search postings of a range of releases.
func backfillLibrarySearch(ctx context.Context, tx *sql.Tx, d store.Dialect, cursor string) (string, bool, error) {
	if err := lockLibraryWrites(ctx, tx, d); err != nil {
		return cursor, false, err
	}
	to, last, err := libraryReleaseRange(ctx, tx, cursor, store.ChunkRows(ctx, libraryBackfillRows))
	if err != nil || to == "" {
		return cursor, err == nil, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+librarySearchTable+` WHERE release_key>? AND release_key<=?`, cursor, to); err != nil {
		return cursor, false, err
	}
	insert := librarySearchInsert("SELECT " + librarySearchFields("", "lower") + " FROM vault_releases WHERE dead=0 AND key>? AND key<=?")
	if d == store.Postgres {
		insert = postgresLibrarySearchInsert("SELECT " + librarySearchFields("", "ether_search_lower") + " FROM vault_releases WHERE dead=0 AND key>? AND key<=?")
	}
	if _, err := tx.ExecContext(ctx, insert, cursor, to); err != nil {
		return cursor, false, err
	}
	return to, last, nil
}

// libraryReady reports whether the library structure a backfill fills is
// complete. Until it is, readers read vault_releases.
func (v *library) libraryReady(ctx context.Context, backfill string) bool {
	ready, err := store.Applied(ctx, v.DB, backfill, 1)
	return err == nil && ready
}
