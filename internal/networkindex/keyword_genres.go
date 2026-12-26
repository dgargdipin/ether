package networkindex

import "strings"

const keywordGenreTable = "network_index_keyword_genre_counts"
const keywordGenreDims = keywordDims + ",genre"
const keywordGenreSchema = `
CREATE TABLE network_index_keyword_genre_counts (
 keyword TEXT NOT NULL, scope TEXT NOT NULL, studio TEXT NOT NULL, eligible BIGINT NOT NULL,
 rating_rank BIGINT NOT NULL, genre TEXT NOT NULL, titles BIGINT NOT NULL,
 PRIMARY KEY(keyword,scope,studio,eligible,rating_rank,genre)
)`

const keywordGenreInsert = "INSERT INTO " + keywordGenreTable + "(" + keywordGenreDims + ",titles) "
const keywordGenreUpsert = " ON CONFLICT(" + keywordGenreDims + ") DO UPDATE SET titles=" + keywordGenreTable + ".titles+excluded.titles;"
const keywordGenresFromMembers = "SELECT DISTINCT " + keywordDims + ",LOWER(g.genre) AS genre,m.key FROM "
const keywordGenresJoin = " m JOIN catalog_genres g ON g.key=m.key WHERE g.genre<>''"
const backfillKeywordGenres = keywordGenreInsert + "SELECT " + keywordGenreDims + ",COUNT(*) FROM (" +
	keywordGenresFromMembers + "network_index_keyword_members" + keywordGenresJoin + ") x GROUP BY " + keywordGenreDims

// Genre counts follow only watched members. A title with two spellings of
// the same folded genre contributes once to each of its membership buckets.
func sqliteKeywordMemberGenres(row, delta string) string {
	dims := row + "." + strings.ReplaceAll(keywordDims, ",", ","+row+".")
	return keywordGenreInsert + "SELECT DISTINCT " + dims + ",LOWER(genre)," + delta +
		" FROM catalog_genres WHERE key=" + row + ".key AND genre<>''" + keywordGenreUpsert
}

func sqliteKeywordGenreTriggers() string {
	update := func(row, delta, other string) string {
		genre := "LOWER(" + row + ".genre)"
		return keywordGenreInsert + "SELECT " + keywordDims + "," + genre + "," + delta +
			" FROM network_index_keyword_members WHERE key=" + row + ".key AND " + row + ".genre<>''" +
			" AND NOT EXISTS (SELECT 1 FROM catalog_genres g WHERE g.key=" + row + ".key AND LOWER(g.genre)=" + genre + other + ")" +
			keywordGenreUpsert
	}
	watched := func(row string) string {
		return "EXISTS (SELECT 1 FROM network_index_keyword_members WHERE key=" + row + ".key)"
	}
	add := update("NEW", "1", " AND g.genre<>NEW.genre")
	remove := update("OLD", "-1", "") + "DELETE FROM " + keywordGenreTable +
		" WHERE genre=LOWER(OLD.genre) AND titles=0 AND (keyword,scope,studio,eligible,rating_rank) IN" +
		" (SELECT " + keywordDims + " FROM network_index_keyword_members WHERE key=OLD.key);"
	return "CREATE TRIGGER IF NOT EXISTS network_keyword_genre_insert AFTER INSERT ON catalog_genres WHEN " +
		"NOT " + titleBatchSQLite + " AND " + hasSavedKeywords + " AND " + watched("NEW") + " BEGIN " + add + " END;" +
		"CREATE TRIGGER IF NOT EXISTS network_keyword_genre_delete AFTER DELETE ON catalog_genres WHEN " +
		"NOT " + titleBatchSQLite + " AND " + hasSavedKeywords + " AND " + watched("OLD") + " BEGIN " + remove + " END;" +
		"CREATE TRIGGER IF NOT EXISTS network_keyword_genre_update AFTER UPDATE OF key,genre ON catalog_genres" +
		" WHEN NOT " + titleBatchSQLite + " AND (OLD.key<>NEW.key OR LOWER(OLD.genre)<>LOWER(NEW.genre)) AND " + hasSavedKeywords +
		" AND (" + watched("OLD") + " OR " + watched("NEW") + ") BEGIN " + remove + add + " END;"
}

func postgresKeywordMemberGenres(delta string) string {
	return keywordGenreInsert + "SELECT " + keywordGenreDims + "," + delta + " FROM (" +
		keywordGenresFromMembers + "changed" + keywordGenresJoin + ") x GROUP BY " + keywordGenreDims +
		" ORDER BY " + keywordGenreDims + keywordGenreUpsert
}

// keywordMemberGenreQueue appends the genre changes of a statement's
// keyword member changes to the PostgreSQL queue (version 4).
func keywordMemberGenreQueue(delta string) string {
	return pgQueueCount(keywordGenrePendingTable, keywordGenreDims, delta,
		"("+keywordGenresFromMembers+"changed"+keywordGenresJoin+") x") + pgQueueCommitted
}

// postgresKeywordGenreStatements upserts the genre buckets of catalog_genres
// changes, or with queue appends them to the queue the fold moves.
func postgresKeywordGenreStatements(queue bool) string {
	var sql string
	for _, event := range []struct{ name, tables, changes string }{
		{"INSERT", "NEW TABLE AS added", "SELECT key,genre,1 AS n FROM added"},
		{"DELETE", "OLD TABLE AS removed", "SELECT key,genre,-1 AS n FROM removed"},
		{"UPDATE", "OLD TABLE AS removed NEW TABLE AS added", "SELECT key,genre,1 AS n FROM added UNION ALL SELECT key,genre,-1 AS n FROM removed"},
	} {
		// Count changed spellings against the final per-title genre set. The
		// row-level network facet trigger already locks these show keys.
		changes := "SELECT key,LOWER(genre) AS genre,SUM(n) AS change FROM (" + event.changes +
			") edits WHERE genre<>'' GROUP BY key,LOWER(genre) HAVING SUM(n)<>0"
		deltas := "WITH edits AS (" + changes + "), pairs AS MATERIALIZED (" +
			"SELECT e.*, (SELECT COUNT(*) FROM catalog_genres g WHERE g.key=e.key AND LOWER(g.genre)=e.genre) AS remaining" +
			" FROM edits e WHERE EXISTS (SELECT 1 FROM network_index_keyword_members m WHERE m.key=e.key))," +
			" deltas AS (SELECT " + keywordGenreDims + ",SUM(CASE WHEN p.remaining=0 THEN -1 ELSE 1 END) AS titles" +
			" FROM pairs p JOIN network_index_keyword_members m ON m.key=p.key" +
			" WHERE p.remaining=0 OR p.remaining=p.change GROUP BY " + keywordGenreDims + ") "
		upsert := deltas + keywordGenreInsert + "SELECT " + keywordGenreDims + ",titles FROM deltas WHERE titles<>0 ORDER BY " +
			keywordGenreDims + keywordGenreUpsert
		cleanup := "DELETE FROM " + keywordGenreTable + " v USING (" + changes +
			") e JOIN network_index_keyword_members m ON m.key=e.key WHERE v.titles=0 AND v.genre=e.genre" +
			" AND v.keyword=m.keyword AND v.scope=m.scope AND v.studio=m.studio AND v.eligible=m.eligible AND v.rating_rank=m.rating_rank;"
		body := "IF " + hasSavedKeywords + " THEN " + upsert + cleanup + " END IF;"
		if queue {
			body = "IF " + hasSavedKeywords + " THEN " + deltas + "INSERT INTO " + keywordGenrePendingTable + "(" + keywordGenreDims +
				",titles) SELECT " + keywordGenreDims + ",titles FROM deltas WHERE titles<>0;" + pgQueueCommitted + " END IF;"
		}
		name := "network_keyword_genre_" + strings.ToLower(event.name)
		sql += "CREATE FUNCTION " + name + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN " +
			body + " RETURN NULL; END $$;" +
			"CREATE OR REPLACE TRIGGER " + name + " AFTER " + event.name + " ON catalog_genres REFERENCING " + event.tables +
			" FOR EACH STATEMENT EXECUTE FUNCTION " + name + "();"
	}
	return sql
}
