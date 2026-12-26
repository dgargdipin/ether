package networkindex

import (
	"context"
	"database/sql"
	"encoding/json"

	"github.com/braedonsaunders/ether/internal/store"
)

const membershipBatchSchema = `
CREATE TABLE network_index_membership_bulk (id INTEGER PRIMARY KEY CHECK(id=1), fresh INTEGER NOT NULL);
CREATE TABLE network_index_title_dirty (key INTEGER PRIMARY KEY, mask INTEGER NOT NULL);
CREATE TABLE network_index_saved_pending (
 keyword TEXT NOT NULL, scope TEXT NOT NULL, studio TEXT NOT NULL, eligible INTEGER NOT NULL,
 rating_rank INTEGER NOT NULL, score REAL NOT NULL, released_ts INTEGER NOT NULL, key INTEGER NOT NULL,
 delta INTEGER NOT NULL, PRIMARY KEY(delta,key,scope,studio,keyword)
) WITHOUT ROWID;`

const membershipBatchActive = "EXISTS (SELECT 1 FROM network_index_membership_bulk)"
const titleBatchSQLite = "EXISTS (SELECT 1 FROM network_index_membership_bulk WHERE fresh<>0)"
const savedPending = "network_index_saved_pending"
const savedMemberColumns = keywordDims + ",score,released_ts,key"

const sqliteKeys = "WITH keys AS MATERIALIZED (SELECT q.value AS key FROM json_each(?) q) "
const keyedStudios = " FROM keys q CROSS JOIN catalog_titles t ON t.key=q.key CROSS JOIN catalog_studios s ON s.key=t.key"
const sqliteKeyedMembers = "network_index_members m INDEXED BY sqlite_autoindex_network_index_members_1"
const sqliteKeyedSavedMembers = "network_index_keyword_members m INDEXED BY network_index_keyword_member_key"
const rowsByKeys = "(SELECT m.* FROM keys q CROSS JOIN " + sqliteKeyedMembers + " WHERE m.key=q.key) m"

// BatchCatalogueMembershipChanges handles an already-computed indexed diff.
func BatchCatalogueMembershipChanges(ctx context.Context, tx *sql.Tx, scope string, added, removed []int64, apply func() error) error {
	if err := BeginSQLitePresenceBatch(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO network_index_membership_bulk VALUES(1,0)"); err != nil {
		return err
	}
	if err := removeSQLiteProjection(ctx, tx, scope, removed); err != nil {
		return err
	}
	if err := execSQLiteKeys(ctx, tx, removed, "DELETE FROM network_index_links WHERE key IN (SELECT q.key FROM keys q) AND scope=?", scope); err != nil {
		return err
	}
	if err := apply(); err != nil {
		return err
	}
	if err := execSQLiteKeys(ctx, tx, added, "INSERT INTO network_index_links(key,scope) SELECT q.key,? FROM keys q", scope); err != nil {
		return err
	}
	if err := execSQLiteKeys(ctx, tx, added, projection+"SELECT DISTINCT ?,LOWER(s.studio),"+memberData+
		keyedStudios+" WHERE "+networkTitle+" AND s.studio<>''", scope); err != nil {
		return err
	}
	if err := addSQLiteProjection(ctx, tx, scope, added); err != nil {
		return err
	}
	if err := endSQLiteProjection(ctx, tx); err != nil {
		return err
	}
	return EndSQLitePresenceBatch(ctx, tx)
}

// BeginSQLiteTitleBatch suppresses the immediate projection triggers.
func BeginSQLiteTitleBatch(ctx context.Context, tx *sql.Tx, fresh bool) error {
	mode := 1
	if fresh {
		mode = 2
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO network_index_membership_bulk VALUES(1,?)", mode)
	return err
}

func FinishSQLiteTitleBatch(ctx context.Context, tx *sql.Tx, keys []int64, fresh bool) error {
	dirty := keys
	if !fresh {
		dirty = nil
		rows, err := tx.QueryContext(ctx, "SELECT key,mask FROM network_index_title_dirty")
		if err != nil {
			return err
		}
		var order, genres, keywords, facts []int64
		for rows.Next() {
			var key int64
			var mask int
			if err := rows.Scan(&key, &mask); err != nil {
				rows.Close()
				return err
			}
			if mask&dirtyMembership != 0 {
				dirty = append(dirty, key)
				continue
			}
			if mask&dirtyOrder != 0 {
				order = append(order, key)
			}
			if mask&dirtyGenres != 0 {
				genres = append(genres, key)
			}
			if mask&dirtyKeywords != 0 {
				keywords = append(keywords, key)
			}
			if mask&dirtyFacts != 0 {
				facts = append(facts, key)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if len(dirty)+len(order)+len(genres)+len(keywords)+len(facts) == 0 {
			_, err := tx.ExecContext(ctx, "DELETE FROM network_index_membership_bulk")
			return err
		}
		if err := updateSQLiteTitleProjections(ctx, tx, order, genres, keywords, facts); err != nil {
			return err
		}
		if err := removeSQLiteProjection(ctx, tx, "", dirty); err != nil {
			return err
		}
	}
	insert := projection + memberRowsFrom(keyedStudios, "", "") + ";"
	if err := execSQLiteKeys(ctx, tx, dirty, insert); err != nil {
		return err
	}
	if err := addSQLiteProjection(ctx, tx, "", dirty); err != nil {
		return err
	}
	return endSQLiteProjection(ctx, tx)
}

func execSQLiteKeys(ctx context.Context, tx *sql.Tx, keys []int64, query string, args ...any) error {
	if len(keys) == 0 {
		return nil
	}
	payload, err := json.Marshal(keys)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, sqliteKeys+query, append([]any{string(payload)}, args...)...)
	return err
}

func sqliteProjectionScope(scope string) (string, []any) {
	if scope != "" {
		return " AND m.scope=?", []any{scope}
	}
	return "", nil
}

func removeSQLiteProjection(ctx context.Context, tx *sql.Tx, scope string, keys []int64) error {
	if len(keys) == 0 {
		return nil
	}
	restrict, args := sqliteProjectionScope(scope)
	const oldColumns = "m.keyword,m.scope,m.studio,m.eligible,m.rating_rank,m.score,m.released_ts,m.key"
	if err := execSQLiteKeys(ctx, tx, keys, "INSERT INTO "+savedPending+" SELECT "+oldColumns+
		",-1 FROM keys q CROSS JOIN "+sqliteKeyedSavedMembers+" WHERE m.key=q.key"+restrict, args...); err != nil {
		return err
	}
	if err := flushSQLiteSavedKeywords(ctx, tx, true); err != nil {
		return err
	}
	if err := updateSQLiteCounts(ctx, tx, scope, keys, "-COUNT(*)"); err != nil {
		return err
	}
	for _, table := range []string{
		"network_index_facets AS m INDEXED BY sqlite_autoindex_network_index_facets_1",
		"network_index_rule_facts AS m INDEXED BY network_index_rule_facts_key",
		"network_index_members AS m INDEXED BY sqlite_autoindex_network_index_members_1",
	} {
		if err := execSQLiteKeys(ctx, tx, keys, "DELETE FROM "+table+" WHERE m.key IN (SELECT q.key FROM keys q)"+restrict, args...); err != nil {
			return err
		}
	}
	return nil
}

func updateSQLiteCounts(ctx context.Context, tx *sql.Tx, scope string, keys []int64, delta string) error {
	restrict, args := sqliteProjectionScope(scope)
	const dims = "scope,studio,eligible,rating_rank"
	const fields = "m.scope,m.studio,m.eligible,m.rating_rank"
	from := " FROM keys q CROSS JOIN " + sqliteKeyedMembers + " WHERE m.key=q.key" + restrict
	if err := execSQLiteKeys(ctx, tx, keys, "INSERT INTO network_index_counts("+dims+",titles) SELECT "+fields+","+delta+
		from+" GROUP BY "+fields+" ON CONFLICT("+dims+") DO UPDATE SET titles=network_index_counts.titles+excluded.titles", args...); err != nil {
		return err
	}
	if delta != "COUNT(*)" {
		return execSQLiteKeys(ctx, tx, keys, "DELETE FROM network_index_counts WHERE titles=0 AND ("+dims+
			") IN (SELECT "+fields+from+")", args...)
	}
	return nil
}

func addSQLiteProjection(ctx context.Context, tx *sql.Tx, scope string, keys []int64) error {
	if len(keys) == 0 {
		return nil
	}
	restrict, args := sqliteProjectionScope(scope)
	if err := updateSQLiteCounts(ctx, tx, scope, keys, "COUNT(*)"); err != nil {
		return err
	}
	// Scope membership has two facet arms and six fact arms. Bind the
	// scope once in a CTE shared by all of them.
	members := rowsByKeys
	if restrict != "" {
		members = "(SELECT m.* FROM keys q CROSS JOIN " + sqliteKeyedMembers + " WHERE m.key=q.key AND m.scope=(SELECT s.scope FROM batch_scope s)) m"
	}
	for _, query := range []string{facetMembers(members, "LOWER"), insertRuleFacts(ruleFacts, members, "1=1")} {
		if restrict != "" {
			// The keys CTE is already present in execSQLiteKeys.
			query = ", batch_scope(scope) AS (VALUES (?)) " + query
		}
		if err := execSQLiteKeys(ctx, tx, keys, query, args...); err != nil {
			return err
		}
	}
	if err := stageSQLiteSavedKeywords(ctx, tx, scope, keys); err != nil {
		return err
	}
	return flushSQLiteSavedKeywords(ctx, tx, false)
}

func endSQLiteProjection(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, "DELETE FROM network_index_title_dirty; DELETE FROM network_index_membership_bulk; "+sqliteMarkPresence+";")
	return err
}

func stageSQLiteSavedKeywords(ctx context.Context, tx *sql.Tx, scope string, keys []int64) error {
	restrict, args := sqliteProjectionScope(scope)
	return execSQLiteKeys(ctx, tx, keys, sqliteStageSavedKeywords+restrict, args...)
}

// Unary plus removes the term's TEXT affinity so SQLite can seek the LOWER index.
const sqliteSavedKeywordExists = "EXISTS (SELECT 1 FROM catalog_keywords k INDEXED BY catalog_keywords_console_lower WHERE LOWER(k.keyword)=+w.keyword"

// ASCII terms seek the migration-owned expression index. Fold only
// non-ASCII associations for the touched keys, including stock SQLite
// writes, without depending on the background shadow-column backfill.
var sqliteStageSavedKeywords = ", words AS MATERIALIZED (SELECT w.keyword FROM network_index_keywords w WHERE " + sqliteSavedKeywordExists + "))," +
	" unicode_matches AS MATERIALIZED (SELECT q.key," + keywordFold(store.SQLite, "k.keyword") + " AS keyword" +
	" FROM keys q CROSS JOIN catalog_keywords k WHERE k.key=q.key AND k.keyword GLOB '" + store.SQLiteNonASCIIGlob + "')," +
	" matched AS MATERIALIZED (SELECT w.keyword,q.key FROM words w CROSS JOIN keys q WHERE " +
	sqliteSavedKeywordExists + " AND k.key=q.key) UNION SELECT w.keyword,u.key FROM unicode_matches u" +
	" CROSS JOIN network_index_keywords w WHERE w.keyword=u.keyword)" +
	" INSERT INTO " + savedPending + " SELECT w.keyword," + memberKeywordFields + ",1" +
	" FROM matched w CROSS JOIN " + sqliteKeyedMembers + " WHERE m.key=w.key"

func flushSQLiteSavedKeywords(ctx context.Context, tx *sql.Tx, removing bool) error {
	const pending = savedPending
	const memberColumns = savedMemberColumns
	const removeMembers = "DELETE FROM network_index_keyword_members WHERE (keyword,scope,studio,eligible,rating_rank,released_ts,key) IN" +
		" (SELECT keyword,scope,studio,eligible,rating_rank,released_ts,key FROM " + pending + " WHERE delta=-1);"
	genres := pending + keywordGenresJoin
	genreValue := "LOWER(g.genre)"
	if removing {
		genres = pending + " m CROSS JOIN network_index_facets g INDEXED BY sqlite_autoindex_network_index_facets_1" +
			" WHERE g.key=m.key AND g.scope=m.scope AND g.studio=m.studio AND g.genre<>''"
		genreValue = "g.genre"
	}
	const dimsFromMember = "m.keyword,m.scope,m.studio,m.eligible,m.rating_rank"
	statements := "INSERT INTO network_index_keyword_counts(" + keywordDims + ",titles) SELECT " + keywordDims +
		",SUM(delta) FROM " + pending + " GROUP BY " + keywordDims + " HAVING SUM(delta)<>0" + countKeywordUpsert +
		keywordGenreInsert + "SELECT " + keywordGenreDims + ",SUM(delta) FROM (" +
		"SELECT DISTINCT " + dimsFromMember + "," + genreValue + " AS genre,m.key,m.delta FROM " + genres +
		") x GROUP BY " + keywordGenreDims + " HAVING SUM(delta)<>0" + keywordGenreUpsert
	if removing {
		statements += removeMembers +
			countKeywordDelete + " AND (" + keywordDims + ") IN (SELECT " + keywordDims + " FROM " + pending + " WHERE delta=-1);" +
			"DELETE FROM " + keywordGenreTable + " WHERE titles=0 AND (" + keywordDims + ") IN (SELECT " +
			keywordDims + " FROM " + pending + " WHERE delta=-1);"
	}
	statements += insertKeywordMembers + "SELECT " + memberColumns + " FROM " + pending + " WHERE delta=1;" +
		"DELETE FROM " + pending + ";"
	_, err := tx.ExecContext(ctx, statements)
	return err
}

func init() {
	store.RegisterLocalTable("network_index_membership_bulk")
	store.RegisterLocalTable("network_index_title_dirty")
	store.RegisterLocalTable("network_index_saved_pending")
}
