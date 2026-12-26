package catalog

import "unicode"

func titleLexemeRows(where string) string {
	return `SELECT t.key,n.field,CASE n.field WHEN 0 THEN t.title WHEN 1 THEN t.original_title
		WHEN 2 THEN t.english_title ELSE t.collection_name END AS name
		FROM catalog_titles t CROSS JOIN (
			SELECT 0 AS field UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 4
		) n WHERE t.adult=0 AND t.type IN ('movie','show','season','episode') AND (` + where + `)`
}

func alternateLexemeRows(where string) string {
	return `SELECT a.key,3 AS field,a.title AS name FROM catalog_alt_titles a
		JOIN catalog_titles t ON t.key=a.key WHERE t.adult=0
		AND t.type IN ('movie','show','season','episode') AND (` + where + `)`
}

func insertLexemeRows(rows, collation string) string {
	return `INSERT INTO catalog_search_lexemes(key,field,name,words)
		SELECT key,field,name,ether_lexeme_words(name) FROM (` + rows + `) AS names
		WHERE name` + collation + `<>'' ON CONFLICT(key,field,name) DO NOTHING;`
}

// insertMissingLexemeRows is insertLexemeRows for a table that already
// holds most of the names (a restore of a dump that carries them). It
// splits only the names the table lacks: splitting every name just for
// ON CONFLICT to discard it was most of a large restore.
func insertMissingLexemeRows(rows, collation string) string {
	return `INSERT INTO catalog_search_lexemes(key,field,name,words)
		SELECT key,field,name,ether_lexeme_words(name) FROM (` + rows + `) AS names
		WHERE name` + collation + `<>'' AND NOT EXISTS (SELECT 1 FROM catalog_search_lexemes l
			WHERE l.key=names.key AND l.field=names.field AND l.name=names.name)
		ON CONFLICT(key,field,name) DO NOTHING;`
}

func franchiseLexemeRows(where string) string {
	return "SELECT f.collection_id AS key,5 AS field,f.name FROM catalog_franchises f WHERE f.member_count>=2 AND (" + where + ")"
}

func lexemeInsertSQL(titles, alternatives, collation string) string {
	return insertLexemeRows(lexemeRows(titles, alternatives), collation)
}

func lexemeRows(titles, alternatives string) string {
	franchises := franchiseLexemeRows("EXISTS (SELECT 1 FROM catalog_titles t WHERE t.collection_id=f.collection_id AND (" + titles + ") LIMIT 1 OFFSET 0)")
	return titleLexemeRows(titles) + " UNION ALL " + alternateLexemeRows(alternatives) + " UNION ALL " + franchises
}

// Drive all three arms from the batch: catalogue/type statistics must not
// turn an alternate-title join or a franchise existence check into an outer
// scan of the whole table. SQLite preserves CROSS JOIN loop order.
func (c *Catalog) sqliteBatchLexemeInsert() string {
	return `WITH wanted AS MATERIALIZED (
	SELECT t.key,t.type,t.adult,t.title,t.original_title,t.english_title,t.collection_name,t.collection_id
	FROM catalog_titles t NOT INDEXED WHERE t.key>? AND t.key<=?
), collections AS MATERIALIZED (
	SELECT DISTINCT collection_id FROM wanted ORDER BY collection_id
) ` + insertLexemeRows(`
	SELECT t.key,n.field,CASE n.field WHEN 0 THEN t.title WHEN 1 THEN t.original_title
		WHEN 2 THEN t.english_title ELSE t.collection_name END AS name
	FROM wanted t CROSS JOIN (SELECT 0 AS field UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 4) n
	WHERE t.adult=0 AND t.type IN ('movie','show','season','episode')
	UNION ALL
	SELECT a.key,3,a.title FROM wanted t
	CROSS JOIN catalog_alt_titles a`+c.indexedBy("sqlite_autoindex_catalog_alt_titles_1")+` ON a.key=t.key
	WHERE t.adult=0 AND t.type IN ('movie','show','season','episode')
	UNION ALL
	SELECT f.collection_id,5,f.name FROM collections c
	CROSS JOIN catalog_franchises f NOT INDEXED ON f.collection_id=c.collection_id WHERE f.member_count>=2`, "")
}

// sqliteReplayLexemeInsert numbers names as live SQLite writes do when rows
// are written in seq order. Only the order of one title's alternate titles
// is read back (it decides which of them make the search name limit), and
// a live write numbers those in the order it wrote them
// (sqliteSearchQueue). Loaders write a title before its alternate titles,
// as the catalogue does.
var sqliteReplayLexemeInsert = `WITH writes AS MATERIALIZED (
	SELECT seq,key,alternate FROM temp.catalog_lexeme_replay
), seconds AS MATERIALIZED (
	SELECT seq,collection_id FROM (
		SELECT w.seq,t.collection_id,ROW_NUMBER() OVER (PARTITION BY t.collection_id ORDER BY w.seq) AS member
		FROM writes w CROSS JOIN catalog_titles t ON t.key=w.key
		WHERE w.alternate IS NULL AND ` + franchiseMember("t") + `
	) WHERE member=2
) INSERT INTO catalog_search_lexemes(key,field,name,words)
SELECT key,field,name,ether_lexeme_words(name) FROM (
	SELECT w.seq,t.key,n.field,CASE n.field WHEN 0 THEN t.title WHEN 1 THEN t.original_title
		WHEN 2 THEN t.english_title ELSE t.collection_name END AS name
	FROM writes w CROSS JOIN catalog_titles t ON t.key=w.key
	CROSS JOIN (SELECT 0 AS field UNION ALL SELECT 1 UNION ALL SELECT 2 UNION ALL SELECT 4) n
	WHERE w.alternate IS NULL AND t.adult=0 AND t.type IN ('movie','show','season','episode')
	UNION ALL
	SELECT w.seq,a.key,3,a.title FROM writes w
	CROSS JOIN catalog_alt_titles a ON a.key=w.key AND a.title=w.alternate
	CROSS JOIN catalog_titles t ON t.key=a.key
	WHERE t.adult=0 AND t.type IN ('movie','show','season','episode')
	UNION ALL
	SELECT s.seq,f.collection_id,5,f.name FROM seconds s
	CROSS JOIN catalog_franchises f ON f.collection_id=s.collection_id WHERE f.member_count>=2
) AS names WHERE name<>'' ORDER BY seq,field
ON CONFLICT(key,field,name) DO NOTHING`

func postingSortFactsChanged() string {
	return "OLD.year<>NEW.year OR " + searchPostingUndated("OLD") + "<>" + searchPostingUndated("NEW") +
		" OR " + searchImpactRank("OLD") + "<>" + searchImpactRank("NEW")
}

func sqliteLexiconTriggers() string {
	queue := func(kind, key, where string) string {
		return "INSERT INTO catalog_search_pending(kind,key) SELECT '" + kind + "'," + key + " WHERE " + where +
			" ON CONFLICT(kind,key) DO UPDATE SET key=excluded.key;\n"
	}
	return `
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_title_insert AFTER INSERT ON catalog_titles BEGIN
 ` + queue("title", "NEW.key", "1") + `
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_title_update
 AFTER UPDATE OF key,type,adult,title,original_title,english_title,collection_name ON catalog_titles
 WHEN OLD.key IS NOT NEW.key OR OLD.type IS NOT NEW.type OR OLD.adult IS NOT NEW.adult OR
      OLD.title IS NOT NEW.title OR OLD.original_title IS NOT NEW.original_title OR
      OLD.english_title IS NOT NEW.english_title OR OLD.collection_name IS NOT NEW.collection_name
 BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field<>5;
 ` + queue("title", "OLD.key", "OLD.key<>NEW.key") + queue("title", "NEW.key", "1") + `
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_title_delete AFTER DELETE ON catalog_titles BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field<>5;
 DELETE FROM catalog_search_postings WHERE key=OLD.key AND substr(gram,1,2)<>'f:';
 DELETE FROM catalog_search_pending WHERE key=OLD.key AND kind IN ('title','impact');
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_alt_insert AFTER INSERT ON catalog_alt_titles BEGIN
 ` + queue("title", "NEW.key", "1") + `
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_alt_delete AFTER DELETE ON catalog_alt_titles BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field=3 AND name=OLD.title;
 ` + queue("title", "OLD.key", "1") + `
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_alt_update AFTER UPDATE OF key,title ON catalog_alt_titles
 WHEN OLD.key IS NOT NEW.key OR OLD.title IS NOT NEW.title BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field=3 AND name=OLD.title;
 ` + queue("title", "OLD.key", "OLD.key<>NEW.key") + queue("title", "NEW.key", "1") + `
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_franchise_insert AFTER INSERT ON catalog_franchises BEGIN
 ` + queue("franchise", "NEW.collection_id", "NEW.member_count>=2") + `
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_franchise_delete AFTER DELETE ON catalog_franchises BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.collection_id AND field=5;
 DELETE FROM catalog_search_postings WHERE key=OLD.collection_id AND substr(gram,1,2)='f:';
 DELETE FROM catalog_search_pending WHERE key=OLD.collection_id AND kind='franchise';
END;
CREATE TRIGGER IF NOT EXISTS catalog_stored_lexicon_franchise_update AFTER UPDATE OF collection_id,name,member_count ON catalog_franchises
 WHEN OLD.collection_id IS NOT NEW.collection_id OR OLD.name IS NOT NEW.name OR (OLD.member_count>=2)<>(NEW.member_count>=2)
 BEGIN
 DELETE FROM catalog_search_lexemes WHERE key=OLD.collection_id AND field=5;
 ` + queue("franchise", "OLD.collection_id", "OLD.collection_id<>NEW.collection_id") + queue("franchise", "NEW.collection_id", "1") + `
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_franchise_member_insert AFTER INSERT ON catalog_titles
 WHEN NEW.type='movie' AND NEW.adult=0 AND NEW.collection_id>0 BEGIN
 INSERT INTO catalog_search_franchise_members(key,collection_id) VALUES(NEW.key,NEW.collection_id)
 ON CONFLICT(key) DO UPDATE SET collection_id=excluded.collection_id;
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_franchise_member_update AFTER UPDATE OF key,type,adult,collection_id ON catalog_titles
 WHEN (OLD.collection_id>0 OR NEW.collection_id>0) AND
  (OLD.key IS NOT NEW.key OR OLD.type IS NOT NEW.type OR OLD.adult IS NOT NEW.adult OR OLD.collection_id IS NOT NEW.collection_id)
 BEGIN
 DELETE FROM catalog_search_franchise_members WHERE key=OLD.key;
 INSERT INTO catalog_search_franchise_members(key,collection_id) SELECT NEW.key,NEW.collection_id
 WHERE NEW.type='movie' AND NEW.adult=0 AND NEW.collection_id>0
 ON CONFLICT(key) DO UPDATE SET collection_id=excluded.collection_id;
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_franchise_member_delete AFTER DELETE ON catalog_titles
 WHEN OLD.collection_id>0 BEGIN
 DELETE FROM catalog_search_franchise_members WHERE key=OLD.key;
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_posting_title_impact
 AFTER UPDATE OF popularity,vote_count,year,released_ts,release_epoch,manual_type ON catalog_titles
 WHEN OLD.popularity IS NOT NEW.popularity OR OLD.vote_count IS NOT NEW.vote_count OR OLD.year<>NEW.year OR
      ` + searchPostingUndated("OLD") + "<>" + searchPostingUndated("NEW") + `
 BEGIN
 ` + queue("impact", "NEW.key", "1") + `
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_alias_insert AFTER INSERT ON catalog_identity_alias BEGIN
 DELETE FROM catalog_search_postings WHERE key=NEW.old_key AND substr(gram,1,2)<>'f:';
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_alias_delete AFTER DELETE ON catalog_identity_alias BEGIN
 ` + queue("title", "OLD.old_key", "1") + `
END;
CREATE TRIGGER IF NOT EXISTS catalog_search_alias_update AFTER UPDATE OF old_key ON catalog_identity_alias
 WHEN OLD.old_key<>NEW.old_key BEGIN
 DELETE FROM catalog_search_postings WHERE key=NEW.old_key AND substr(gram,1,2)<>'f:';
 ` + queue("title", "OLD.old_key", "1") + `
END;
`
}

// Drop the r10 triggers before installing the portable versions. The
// franchise membership and posting delete/update triggers already use
// native SQL and don't need replacing.
const sqliteLexiconLegacyTriggerDrops = `
DROP TRIGGER IF EXISTS catalog_stored_lexicon_title_insert;
DROP TRIGGER IF EXISTS catalog_stored_lexicon_title_update;
DROP TRIGGER IF EXISTS catalog_stored_lexicon_title_delete;
DROP TRIGGER IF EXISTS catalog_stored_lexicon_alt_insert;
DROP TRIGGER IF EXISTS catalog_stored_lexicon_alt_delete;
DROP TRIGGER IF EXISTS catalog_stored_lexicon_alt_update;
DROP TRIGGER IF EXISTS catalog_stored_lexicon_franchise_insert;
DROP TRIGGER IF EXISTS catalog_stored_lexicon_franchise_delete;
DROP TRIGGER IF EXISTS catalog_stored_lexicon_franchise_update;
DROP TRIGGER IF EXISTS catalog_search_posting_title_impact;
DROP TRIGGER IF EXISTS catalog_search_alias_insert;
DROP TRIGGER IF EXISTS catalog_search_alias_delete;
DROP TRIGGER IF EXISTS catalog_search_alias_update;
DROP TRIGGER IF EXISTS catalog_search_postings_insert;
`

func postgresLexiconFunctions() string {
	letters := postgresLexemeAlphabet(unicode.L) + postgresLexemeAlphabet(unicode.Nd)
	marks := postgresLexemeAlphabet(unicode.Mn)
	return `
CREATE OR REPLACE FUNCTION ether_lexeme_words(name TEXT) RETURNS TEXT LANGUAGE SQL IMMUTABLE STRICT AS $$
 SELECT btrim(regexp_replace(
   ether_search_lower(translate(normalize(name,NFD), '` + marks + `-''’‘.‐‑','')) COLLATE "C",
   '[^` + letters + `]+',' ','g'))
$$;

`
}

const postgresLexemeCollation = ` COLLATE "C"`

func postgresLexiconTriggers() string {
	return `
CREATE OR REPLACE FUNCTION ether_sync_stored_title_lexemes() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF (OLD.key,OLD.type COLLATE "C",OLD.adult,OLD.title COLLATE "C",OLD.original_title COLLATE "C",
      OLD.english_title COLLATE "C",OLD.collection_name COLLATE "C") IS NOT DISTINCT FROM
     (NEW.key,NEW.type COLLATE "C",NEW.adult,NEW.title COLLATE "C",NEW.original_title COLLATE "C",
      NEW.english_title COLLATE "C",NEW.collection_name COLLATE "C") THEN
   RETURN NULL;
  END IF;
 END IF;
 IF TG_OP<>'INSERT' THEN
  DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field<>5;
  IF TG_OP='DELETE' OR OLD.key<>NEW.key THEN
   DELETE FROM catalog_search_postings WHERE key=OLD.key AND substr(gram,1,2)<>'f:';
  END IF;
 END IF;
 IF TG_OP<>'DELETE' THEN
  ` + lexemeInsertSQL("t.key=NEW.key", "a.key=NEW.key", postgresLexemeCollation) + rebuildStoredPostings("=NEW.key", false, true) + `
 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER catalog_stored_lexicon_title
 AFTER INSERT OR DELETE OR UPDATE OF key,type,adult,title,original_title,english_title,collection_name ON catalog_titles
 FOR EACH ROW EXECUTE FUNCTION ether_sync_stored_title_lexemes();

CREATE OR REPLACE FUNCTION ether_sync_stored_alternate_lexeme() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF (OLD.key,OLD.title COLLATE "C") IS NOT DISTINCT FROM (NEW.key,NEW.title COLLATE "C") THEN
   RETURN NULL;
  END IF;
  PERFORM key FROM catalog_titles WHERE key IN (OLD.key,NEW.key) ORDER BY key FOR NO KEY UPDATE;
 ELSIF TG_OP='INSERT' THEN
  PERFORM key FROM catalog_titles WHERE key=NEW.key FOR NO KEY UPDATE;
 ELSE
  PERFORM key FROM catalog_titles WHERE key=OLD.key FOR NO KEY UPDATE;
 END IF;
 IF TG_OP<>'INSERT' THEN
  DELETE FROM catalog_search_lexemes WHERE key=OLD.key AND field=3 AND name=OLD.title COLLATE "C";
  IF TG_OP='DELETE' OR OLD.key<>NEW.key THEN
   ` + rebuildStoredPostings("=OLD.key", false, true) + `
  END IF;
 END IF;
 IF TG_OP<>'DELETE' THEN
  ` + insertLexemeRows(alternateLexemeRows(`a.key=NEW.key AND a.title=NEW.title COLLATE "C"`), postgresLexemeCollation) + rebuildStoredPostings("=NEW.key", false, true) + `
 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER catalog_stored_lexicon_alternate AFTER INSERT OR DELETE OR UPDATE OF key,title ON catalog_alt_titles
 FOR EACH ROW EXECUTE FUNCTION ether_sync_stored_alternate_lexeme();

CREATE OR REPLACE FUNCTION ether_sync_stored_franchise_lexeme() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF (OLD.collection_id,OLD.name COLLATE "C",OLD.member_count>=2) IS NOT DISTINCT FROM
     (NEW.collection_id,NEW.name COLLATE "C",NEW.member_count>=2) THEN RETURN NULL; END IF;
 END IF;
 IF TG_OP<>'INSERT' THEN
  DELETE FROM catalog_search_lexemes WHERE key=OLD.collection_id AND field=5;
  IF TG_OP='DELETE' OR OLD.collection_id<>NEW.collection_id THEN
   DELETE FROM catalog_search_postings WHERE key=OLD.collection_id AND substr(gram,1,2)='f:';
  END IF;
 END IF;
 IF TG_OP<>'DELETE' THEN
  ` + insertLexemeRows(franchiseLexemeRows("f.collection_id=NEW.collection_id"), postgresLexemeCollation) + rebuildStoredPostings("=NEW.collection_id", true, true) + `
 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER catalog_stored_lexicon_franchise AFTER INSERT OR DELETE OR UPDATE OF collection_id,name,member_count ON catalog_franchises
 FOR EACH ROW EXECUTE FUNCTION ether_sync_stored_franchise_lexeme();

CREATE OR REPLACE FUNCTION ether_refresh_search_impact() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 UPDATE catalog_search_postings SET band=` + searchImpactBand("NEW") + `,impact=` + searchImpactRank("NEW") + `,
 year=NEW.year,undated=` + searchPostingUndated("NEW") + ` WHERE key=NEW.key AND substr(gram,1,2)<>'f:';
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER catalog_search_posting_title_impact AFTER UPDATE OF popularity,vote_count,year,released_ts,release_epoch,manual_type ON catalog_titles
 FOR EACH ROW WHEN (` + postingSortFactsChanged() + `)
 EXECUTE FUNCTION ether_refresh_search_impact();

CREATE OR REPLACE FUNCTION ether_sync_search_franchise_member() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' THEN
  IF (OLD.key,OLD.type COLLATE "C",OLD.adult,OLD.collection_id) IS NOT DISTINCT FROM
     (NEW.key,NEW.type COLLATE "C",NEW.adult,NEW.collection_id) THEN RETURN NULL; END IF;
 END IF;
 IF TG_OP<>'INSERT' THEN
  IF OLD.collection_id>0 THEN DELETE FROM catalog_search_franchise_members WHERE key=OLD.key; END IF;
 END IF;
 IF TG_OP<>'DELETE' THEN
  IF NEW.type COLLATE "C"='movie' AND NEW.adult=0 AND NEW.collection_id>0 THEN
   INSERT INTO catalog_search_franchise_members(key,collection_id) VALUES(NEW.key,NEW.collection_id)
   ON CONFLICT(key) DO UPDATE SET collection_id=excluded.collection_id;
  END IF;
 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER catalog_search_franchise_member AFTER INSERT OR DELETE OR UPDATE OF key,type,adult,collection_id ON catalog_titles
 FOR EACH ROW EXECUTE FUNCTION ether_sync_search_franchise_member();

CREATE OR REPLACE FUNCTION ether_sync_search_alias() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='UPDATE' AND OLD.old_key=NEW.old_key THEN RETURN NULL; END IF;
 IF TG_OP<>'DELETE' THEN
  DELETE FROM catalog_search_postings WHERE key=NEW.old_key AND substr(gram,1,2)<>'f:';
 END IF;
 IF TG_OP<>'INSERT' THEN
  ` + rebuildStoredPostings("=OLD.old_key", false, true) + `
 END IF;
 RETURN NULL;
END $$;
CREATE OR REPLACE TRIGGER catalog_search_alias AFTER INSERT OR DELETE OR UPDATE OF old_key ON catalog_identity_alias
 FOR EACH ROW EXECUTE FUNCTION ether_sync_search_alias();
`
}
