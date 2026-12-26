package vault

import (
	"context"
	"database/sql"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

const librarySearchLimit = 2048
const librarySearchProbeGrams = 8
const librarySearchTable = "vault_library_search_grams"

// An ordered posting list lets both dialects stop after LIMIT even for common
// trigrams. PostgreSQL's bitmap GIN path can build the entire bitmap before
// applying LIMIT. Include one- and two-character postings for short searches.
func librarySearchInsert(fields string) string {
	return `INSERT INTO vault_library_search_grams(gram,release_key)
 SELECT * FROM (WITH RECURSIVE fields(release_key,body) AS MATERIALIZED (` + fields + `),
 positions(n) AS (
  SELECT 1 UNION ALL SELECT n+1 FROM positions WHERE n<(SELECT max(length(body)) FROM fields)
 ), widths(w) AS (SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 3)
 SELECT DISTINCT substr(body,n,w),release_key FROM fields
 JOIN positions ON n<=length(body) CROSS JOIN widths WHERE n+w-1<=length(body)) library_search_rows`
}

func librarySearchFields(prefix, lower string) string {
	return prefix + "key," + librarySearchBody(prefix, lower)
}

func librarySearchBody(prefix, lower string) string {
	return prefix + "name_sort || ' ' || " +
		prefix + "title_key || ' ' || " + lower + "(" + prefix + "library_name)"
}

func init() {
	schema := `
CREATE TABLE vault_library_search_grams(gram TEXT NOT NULL,release_key TEXT NOT NULL,PRIMARY KEY(gram,release_key));
CREATE INDEX vault_library_search_release ON vault_library_search_grams(release_key);
`
	rebuild := func(lower string) string {
		return librarySearchInsert("SELECT " + librarySearchFields("", lower) + " FROM vault_releases WHERE dead=0")
	}
	add := func(lower string) string {
		return librarySearchInsert("SELECT "+librarySearchFields("new.", lower)+" WHERE new.dead=0") + ";"
	}
	remove := "DELETE FROM " + librarySearchTable + " WHERE release_key=old.key;"
	change := `old.dead<>new.dead OR old.name_sort<>new.name_sort OR old.title_key<>new.title_key OR old.library_name<>new.library_name`
	// The postings are filled after the server listens (library_backfill.go).
	store.Register("vault", 14, schema+store.BackfillPending(librarySearchBackfill)+`
CREATE TRIGGER vault_library_search_insert AFTER INSERT ON vault_releases WHEN new.dead=0
BEGIN `+add("lower")+` END;
CREATE TRIGGER vault_library_search_delete AFTER DELETE ON vault_releases WHEN old.dead=0
BEGIN `+remove+` END;
CREATE TRIGGER vault_library_search_update AFTER UPDATE OF dead,name_sort,title_key,library_name ON vault_releases
WHEN `+change+`
BEGIN `+remove+add("lower")+` END;
`)
	store.RegisterDialect("vault", 14, store.Postgres, schema+store.BackfillPending(librarySearchBackfill)+`
CREATE FUNCTION vault_refresh_library_search() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF NOT (`+change+`) THEN RETURN NULL; END IF;
 END IF;
 IF TG_OP<>'INSERT' THEN `+remove+` END IF;
 IF TG_OP<>'DELETE' THEN `+add("ether_search_lower")+` END IF;
 RETURN NULL;
END;
$$;
CREATE TRIGGER vault_library_search_change AFTER INSERT OR DELETE OR UPDATE OF dead,name_sort,title_key,library_name ON vault_releases
 FOR EACH ROW EXECUTE FUNCTION vault_refresh_library_search();
`)
	// Existing vaults already have their postings. Replace the maintenance
	// triggers in place without rebuilding the derived tables.
	store.Register("vault", 15, "SELECT 1;")
	store.RegisterDialect("vault", 15, store.Postgres,
		postgresLibrarySearchTriggers()+postgresLibrarySourceTriggers()+postgresLibraryStatsInsertTrigger())
	store.Register("vault", 16, sqliteLibrarySourceInsertTrigger()+sqliteLibrarySearchTriggers())
	store.RegisterDialect("vault", 16, store.Postgres, "SELECT 1;")
	store.RegisterLocalTable(librarySearchTable)
	store.RegisterRestore("vault_library_search", func(ctx context.Context, _ *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		rebuildSQL := rebuild("lower")
		if store.RestoreDialect(ctx) == store.Postgres {
			rebuildSQL = postgresLibrarySearchInsert("SELECT " +
				librarySearchFields("", "ether_search_lower") + " FROM vault_releases WHERE dead=0")
		}
		return func(ctx context.Context, tx *sql.Tx) error {
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+librarySearchTable); err != nil {
				return err
			}
			_, err := tx.ExecContext(ctx, rebuildSQL)
			return err
		}, nil
	}, librarySearchTable)
}

// For SQLite's row triggers, generate positions from the new row alone and
// let the posting key deduplicate repeated grams as they are inserted.
func sqliteLibrarySearchTriggers() string {
	add := `INSERT INTO vault_library_search_grams(gram,release_key)
 SELECT gram,new.key FROM (
  WITH RECURSIVE field(body) AS (SELECT ` + librarySearchBody("new.", "lower") + `),
  positions(n,last) AS (
   SELECT 1,length(body) FROM field WHERE new.dead=0
   UNION ALL SELECT n+1,last FROM positions WHERE n<last
  ), widths(w) AS (VALUES (1),(2),(3))
  SELECT substr(body,n,w) AS gram FROM field CROSS JOIN positions CROSS JOIN widths
  WHERE n+w-1<=last
 ) WHERE true ON CONFLICT(gram,release_key) DO NOTHING;`
	return `
DROP TRIGGER vault_library_search_insert;
DROP TRIGGER vault_library_search_update;
CREATE TRIGGER vault_library_search_insert AFTER INSERT ON vault_releases WHEN new.dead=0
BEGIN ` + add + ` END;
CREATE TRIGGER vault_library_search_update AFTER UPDATE OF key,dead,name_sort,title_key,library_name ON vault_releases
WHEN old.key<>new.key OR old.dead<>new.dead OR old.name_sort<>new.name_sort
 OR old.title_key<>new.title_key OR old.library_name<>new.library_name
BEGIN
 DELETE FROM vault_library_search_grams WHERE release_key=old.key;
 ` + add + `
END;`
}

// Generate and deduplicate grams per release before inserting the statement's
// postings. The series is bounded by that release's own character length.
func postgresLibrarySearchInsert(fields string) string {
	return `INSERT INTO vault_library_search_grams(gram,release_key)
 SELECT grams.gram,fields.release_key
 FROM (` + fields + `) AS fields(release_key,body)
 CROSS JOIN LATERAL (
  SELECT DISTINCT substr(fields.body,n,w) AS gram
  FROM (VALUES (1),(2),(3)) AS widths(w)
  CROSS JOIN LATERAL generate_series(1,length(fields.body)-w+1) AS positions(n)
 ) AS grams;
`
}

func postgresLibrarySearchTriggers() string {
	remove := `DELETE FROM vault_library_search_grams AS g USING old_releases AS o WHERE g.release_key=o.key AND o.dead=0`
	newFields := "SELECT " + librarySearchFields("n.", "ether_search_lower") + " FROM new_releases AS n"
	// Compare by key so edits that leave every indexed field unchanged do
	// not rewrite postings. A changed key is treated as a delete and insert.
	match := `o.key=n.key AND (o.dead,o.name_sort,o.title_key,o.library_name)
  IS NOT DISTINCT FROM (n.dead,n.name_sort,n.title_key,n.library_name)`
	return `
DROP TRIGGER vault_library_search_change ON vault_releases;
DROP FUNCTION vault_refresh_library_search();
CREATE FUNCTION vault_refresh_library_search() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='INSERT' THEN
  ` + postgresLibrarySearchInsert(newFields+" WHERE n.dead=0") + `
 ELSIF TG_OP='DELETE' THEN
  ` + remove + `;
 ELSE
  ` + remove + ` AND NOT EXISTS (SELECT 1 FROM new_releases AS n WHERE ` + match + `);
  ` + postgresLibrarySearchInsert(newFields+" WHERE n.dead=0 AND NOT EXISTS (SELECT 1 FROM old_releases AS o WHERE "+match+")") + `
 END IF;
 RETURN NULL;
END;
$$;
CREATE TRIGGER vault_library_search_insert AFTER INSERT ON vault_releases
 REFERENCING NEW TABLE AS new_releases FOR EACH STATEMENT EXECUTE FUNCTION vault_refresh_library_search();
CREATE TRIGGER vault_library_search_delete AFTER DELETE ON vault_releases
 REFERENCING OLD TABLE AS old_releases FOR EACH STATEMENT EXECUTE FUNCTION vault_refresh_library_search();
CREATE TRIGGER vault_library_search_update AFTER UPDATE ON vault_releases
 REFERENCING OLD TABLE AS old_releases NEW TABLE AS new_releases
 FOR EACH STATEMENT EXECUTE FUNCTION vault_refresh_library_search();
`
}

func librarySearchGrams(term string) []string {
	rs := []rune(term)
	if len(rs) <= 3 {
		return []string{term}
	}
	length := len(rs) - 2
	count := min(length, librarySearchProbeGrams)
	grams := make([]string, 0, count)
	seen := make(map[string]bool, count)
	for i := range count {
		offset := i * (length - 1) / (count - 1)
		gram := string(rs[offset : offset+3])
		if !seen[gram] {
			seen[gram] = true
			grams = append(grams, gram)
		}
	}
	return grams
}

// Probe up to eight postings with a capped count. Walking the rarest posting
// avoids sorting the entire library, even when a query has no exact matches.
func (v *library) librarySearchCandidates(ctx context.Context, term string) ([]Key, bool, error) {
	if !v.libraryReady(ctx, librarySearchBackfill) || !v.libraryReady(ctx, nameSortBackfill) {
		return v.librarySearchScan(ctx, term)
	}
	grams := librarySearchGrams(term)
	var values []string
	var args []any
	for _, gram := range grams {
		values = append(values, "(CAST(? AS TEXT))")
		args = append(args, gram)
	}
	args = append(args, librarySearchLimit+1, librarySearchLimit+1)
	query := "WITH probes(gram) AS (VALUES " + strings.Join(values, ",") + `) SELECT release_key
 FROM vault_library_search_grams WHERE gram=(
  SELECT probes.gram FROM probes ORDER BY (SELECT count(*) FROM (
   SELECT 1 FROM vault_library_search_grams WHERE gram=probes.gram LIMIT ?
  ) sample), probes.gram LIMIT 1
 ) ORDER BY release_key LIMIT ?`
	rows, err := v.DB.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var keys []Key
	for rows.Next() {
		var key Key
		if err := rows.Scan(&key); err != nil {
			return nil, false, err
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(keys) > librarySearchLimit {
		return keys[:librarySearchLimit], true, nil
	}
	return keys, false, nil
}

// librarySearchScan finds the candidates in the releases themselves while an
// upgrade's backfill is still writing the postings.
func (v *library) librarySearchScan(ctx context.Context, term string) ([]Key, bool, error) {
	d := store.DialectOf(v.DB)
	lower := "lower"
	if d == store.Postgres {
		lower = "ether_search_lower"
	}
	rows, err := v.DB.QueryContext(ctx, `SELECT key FROM vault_releases WHERE dead=0 AND `+
		store.Contains(d, strings.Replace(librarySearchBody("", lower), "name_sort", v.nameSortSQL(ctx, "name_sort"), 1), "?")+` ORDER BY key LIMIT ?`, term, librarySearchLimit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var keys []Key
	for rows.Next() {
		var key Key
		if err := rows.Scan(&key); err != nil {
			return nil, false, err
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	if len(keys) > librarySearchLimit {
		return keys[:librarySearchLimit], true, nil
	}
	return keys, false, nil
}

func (v *library) listLibrarySearch(ctx context.Context, q ListQuery, sortBy ListSort, cur *listCursor, limit int) (ListPageResult, error) {
	term := foldNameSort(strings.TrimSpace(q.Q))
	if term == "" {
		return ListPageResult{}, nil
	}
	keys, truncated, err := v.librarySearchCandidates(ctx, term)
	if err != nil || len(keys) == 0 {
		return ListPageResult{}, err
	}
	order := strings.ReplaceAll(libraryOrder(sortBy), "name_sort", v.nameSortSQL(ctx, "name_sort"))
	if sortBy == SortSource {
		order = librarySourceSort("vault_releases.source")
	}
	dir, cmp := "ASC", ">"
	if q.Desc {
		dir, cmp = "DESC", "<"
	}
	lower := "lower"
	if store.DialectOf(v.DB) == store.Postgres {
		lower = "ether_search_lower"
	}
	var values []string
	var args []any
	for _, key := range keys {
		values = append(values, "(CAST(? AS TEXT))")
		args = append(args, key)
	}
	where, filterArgs := libraryFilters(q)
	args = append(args, filterArgs...)
	where += " AND (" + store.Contains(store.DialectOf(v.DB), v.nameSortSQL(ctx, "name_sort"), "?") +
		" OR " + store.Contains(store.DialectOf(v.DB), "title_key", "?") +
		" OR " + store.Contains(store.DialectOf(v.DB), lower+"(library_name)", "?") + ")"
	args = append(args, term, term, term)
	cursor, cursorArgs := libraryTitleCursor(cur, sortBy, cmp)
	args = append(args, cursorArgs...)
	args = append(args, limit+1)
	from := "candidates CROSS JOIN vault_releases ON key=candidate_key"
	if store.DialectOf(v.DB) == store.Postgres {
		// OFFSET prevents flattening the primary-key lookup into a join
		// that could choose to scan the entire release table.
		from = "candidates CROSS JOIN LATERAL (SELECT * FROM vault_releases WHERE key=candidate_key OFFSET 0) vault_releases"
	}
	query := "WITH candidates(candidate_key) AS (VALUES " + strings.Join(values, ",") +
		"), matching AS MATERIALIZED (SELECT " + columns + ",library_name," +
		libraryTitleKey + " AS title_group," + order + " AS sort_value FROM " + from + " WHERE " + where +
		"), ranked AS (SELECT *,row_number() OVER (PARTITION BY title_group ORDER BY sort_value " + dir + ",key " + dir + ") AS representative FROM matching)" +
		" SELECT " + columns + ",title_group,sort_value,library_name FROM ranked WHERE representative=1" + cursor +
		" ORDER BY sort_value " + dir + ",title_group " + dir + " LIMIT ?"
	result, err := v.queryLibraryTitles(ctx, q, sortBy, limit, query, args...)
	result.SearchTruncated = truncated
	return result, err
}
