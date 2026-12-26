package networkindex

import (
	"context"
	"database/sql"
	"slices"
)

func updateSQLiteTitleProjections(ctx context.Context, tx *sql.Tx, order, genres, keywords, facts []int64) error {
	if err := execSQLiteKeys(ctx, tx, order, "UPDATE network_index_members AS m SET (score,popularity,released_ts)="+
		"(SELECT t.rating,t.popularity,t.released_ts FROM catalog_titles t WHERE t.key=m.key)"+
		" WHERE m.key IN (SELECT q.key FROM keys q) AND EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=m.key"+
		" AND (m.score IS NOT t.rating OR m.popularity IS NOT t.popularity OR m.released_ts IS NOT t.released_ts))"); err != nil {
		return err
	}
	if err := execSQLiteKeys(ctx, tx, order, "UPDATE network_index_keyword_members AS m SET (score,released_ts)="+
		"(SELECT t.rating,t.released_ts FROM catalog_titles t WHERE t.key=m.key)"+
		" WHERE m.key IN (SELECT q.key FROM keys q) AND EXISTS (SELECT 1 FROM catalog_titles t WHERE t.key=m.key"+
		" AND (m.score IS NOT t.rating OR m.released_ts IS NOT t.released_ts))"); err != nil {
		return err
	}

	// Stage desired watched keywords for the union of keyword and genre
	// changes so the two dimensions can be diffed against one old snapshot.
	terms := slices.Concat(genres, keywords)
	slices.Sort(terms)
	terms = slices.Compact(terms)
	if err := stageSQLiteSavedKeywords(ctx, tx, "", terms); err != nil {
		return err
	}
	if err := diffSQLiteSavedKeywords(ctx, tx, terms); err != nil {
		return err
	}

	const facetColumns = "key,scope,studio,genre,year,rating_rank"
	const facetKey = "key,scope,studio,genre"
	const facetConflict = " ON CONFLICT(" + facetKey + ") DO UPDATE SET year=excluded.year,rating_rank=excluded.rating_rank" +
		" WHERE network_index_facets.year IS NOT excluded.year OR network_index_facets.rating_rank IS NOT excluded.rating_rank"
	if err := reconcileSQLiteProjection(ctx, tx, genres, "network_index_facets", facetColumns, facetKey,
		facetMemberRows(rowsByKeys, "LOWER"), facetConflict); err != nil {
		return err
	}
	return reconcileSQLiteProjection(ctx, tx, facts, "network_index_rule_facts", ruleFactColumns, ruleFactColumns,
		ruleFactRows(ruleFacts, rowsByKeys, "1=1"), " ON CONFLICT DO NOTHING")
}

func reconcileSQLiteProjection(ctx context.Context, tx *sql.Tx, keys []int64, table, columns, identity, desired, conflict string) error {
	withDesired := ", desired(" + columns + ") AS MATERIALIZED (" + desired + ") "
	if err := execSQLiteKeys(ctx, tx, keys, withDesired+"DELETE FROM "+table+
		" WHERE ("+identity+") IN (SELECT "+identity+" FROM "+table+" WHERE key IN (SELECT q.key FROM keys q)"+
		" EXCEPT SELECT "+identity+" FROM desired)"); err != nil {
		return err
	}
	return execSQLiteKeys(ctx, tx, keys, withDesired+"INSERT INTO "+table+"("+columns+")"+
		" SELECT "+columns+" FROM desired EXCEPT SELECT "+columns+" FROM "+table+
		" WHERE key IN (SELECT q.key FROM keys q)"+conflict)
}

func diffSQLiteSavedKeywords(ctx context.Context, tx *sql.Tx, keys []int64) error {
	if len(keys) == 0 {
		return nil
	}
	const table = "network_index_keyword_members"
	const sameMember = "p.keyword=m.keyword AND p.scope=m.scope AND p.studio=m.studio AND p.key=m.key"
	const dims = "m.keyword,m.scope,m.studio,m.eligible,m.rating_rank"

	// Compare the old projected genres and the final raw genres before
	// changing either the saved membership or genre facets.
	const oldGenres = "SELECT " + dims + ",f.genre,m.key FROM keys q CROSS JOIN " + sqliteKeyedSavedMembers +
		" CROSS JOIN network_index_facets f INDEXED BY sqlite_autoindex_network_index_facets_1" +
		" WHERE m.key=q.key AND f.key=m.key AND f.scope=m.scope AND f.studio=m.studio AND f.genre<>''"
	const newGenres = "SELECT DISTINCT " + dims + ",LOWER(g.genre) AS genre,m.key FROM " + savedPending +
		" m CROSS JOIN catalog_genres g WHERE g.key=m.key AND g.genre<>''"
	const genres = ", old_genres AS MATERIALIZED (" + oldGenres + "), new_genres AS MATERIALIZED (" + newGenres + ")" +
		", changes AS (SELECT " + keywordGenreDims + ",1 AS delta FROM new_genres UNION ALL" +
		" SELECT " + keywordGenreDims + ",-1 AS delta FROM old_genres) "
	if err := execSQLiteKeys(ctx, tx, keys, genres+keywordGenreInsert+
		"SELECT "+keywordGenreDims+",SUM(delta) FROM changes GROUP BY "+keywordGenreDims+" HAVING SUM(delta)<>0"+keywordGenreUpsert); err != nil {
		return err
	}

	// Keep only symmetric differences. Unchanged saved rows have already
	// received any score or release-date update in place.
	if err := execSQLiteKeys(ctx, tx, keys, "INSERT INTO "+savedPending+" SELECT "+("m.keyword,"+memberKeywordFields)+
		",-1 FROM keys q CROSS JOIN "+sqliteKeyedSavedMembers+" WHERE m.key=q.key AND NOT EXISTS"+
		" (SELECT 1 FROM "+savedPending+" p WHERE p.delta=1 AND "+sameMember+")"); err != nil {
		return err
	}
	const saved = savedPending
	statements := "DELETE FROM " + saved + " AS p WHERE p.delta=1 AND EXISTS (SELECT 1 FROM " + table +
		" m WHERE m.key=p.key AND " + sameMember + ");" +
		"INSERT INTO network_index_keyword_counts(" + keywordDims + ",titles) SELECT " + keywordDims +
		",SUM(delta) FROM " + saved + " GROUP BY " + keywordDims + " HAVING SUM(delta)<>0" + countKeywordUpsert +
		"DELETE FROM " + table + " WHERE (keyword,scope,studio,eligible,rating_rank,released_ts,key) IN" +
		" (SELECT keyword,scope,studio,eligible,rating_rank,released_ts,key FROM " + saved + " WHERE delta=-1);" +
		insertKeywordMembers + "SELECT " + savedMemberColumns + " FROM " + saved + " WHERE delta=1;" +
		countKeywordDelete + " AND (" + keywordDims + ") IN (SELECT " + keywordDims + " FROM " + saved + " WHERE delta=-1);" +
		"DELETE FROM " + saved + ";"
	if _, err := tx.ExecContext(ctx, statements); err != nil {
		return err
	}
	return execSQLiteKeys(ctx, tx, keys, "DELETE FROM "+keywordGenreTable+
		" WHERE titles=0 AND (scope,studio) IN (SELECT m.scope,m.studio FROM keys q CROSS JOIN "+
		sqliteKeyedMembers+" WHERE m.key=q.key)")
}
