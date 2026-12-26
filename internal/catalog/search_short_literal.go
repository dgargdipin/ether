package catalog

import (
	"context"
	"database/sql"
	"encoding/hex"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/store"
)

// Encode whole bytes so even one ASCII letter has a trigram. A match starts
// on a byte boundary because x cannot occur in the hex digits.
func literalSearchKey(value string) string {
	const hex = "0123456789abcdef"
	var key strings.Builder
	key.Grow(len(value) * 3)
	for i := 0; i < len(value); i++ {
		b := value[i]
		if b >= 'A' && b <= 'Z' {
			b += 'a' - 'A'
		}
		key.WriteByte('x')
		key.WriteByte(hex[b>>4])
		key.WriteByte(hex[b&15])
	}
	return key.String()
}

func init() {
	// SQLite-only catch-up state: a restore's replayed triggers queue the
	// restored rows again, and PostgreSQL has no such tables.
	for _, table := range []string{"catalog_title_short_pending", "catalog_alt_short_pending", "catalog_short_bootstrap"} {
		store.RegisterLocalTable(table)
	}
	store.RegisterAfter("catalog_short_literal", "catalog", "search_unicode")
	store.Register("catalog_short_literal", 1, "SELECT 1;")
	store.RegisterDialect("catalog_short_literal", 1, store.SQLite, `
CREATE VIRTUAL TABLE catalog_title_short_fts USING fts5(title, original_title, tokenize='trigram');
CREATE VIRTUAL TABLE catalog_alt_short_fts USING fts5(title, tokenize='trigram');
CREATE TABLE catalog_short_bootstrap (kind INTEGER PRIMARY KEY, next_id INTEGER NOT NULL);
INSERT INTO catalog_short_bootstrap SELECT 0, -9223372036854775808 WHERE EXISTS (SELECT 1 FROM catalog_titles);
INSERT INTO catalog_short_bootstrap SELECT 1, -9223372036854775808 WHERE EXISTS (SELECT 1 FROM catalog_alt_titles);`)
	store.Register("catalog_short_literal", 2, "SELECT 1;")
	store.RegisterDialect("catalog_short_literal", 2, store.SQLite, sqliteShortLiteralTriggers)
	// Databases created before the helpers were schema-qualified.
	store.Register("catalog_short_literal", 3, "SELECT 1;")
	store.RegisterDialect("catalog_short_literal", 3, store.Postgres, literalPrefixGramsFunction("CREATE OR REPLACE"))
	store.RegisterDialect("catalog_short_literal", 1, store.Postgres, literalPrefixGramsFunction("CREATE")+`
CREATE INDEX catalog_title_short_search ON catalog_titles USING gin(ether_literal_prefix_grams(title), ether_literal_prefix_grams(original_title));
CREATE INDEX catalog_alt_short_search ON catalog_alt_titles USING gin(ether_literal_prefix_grams(title));`)
	store.Register("catalog_short_literal", 5, "SELECT 1;")
	store.RegisterDialect("catalog_short_literal", 5, store.Postgres,
		literalPrefixGramsByChar("CREATE OR REPLACE", "ether_literal_prefix_grams_chars", " OFFSET 0")+literalPrefixGramsASCII)
	store.Register("catalog_short_literal", 4, "")
	store.RegisterSQLiteChunks("catalog_short_literal", 4, func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		if cursor != "" {
			return migrateShortLiteralPage(ctx, tx)
		}
		// A deletion removes the FTS row in the writing transaction. The
		// pending table only needs to track live rows awaiting replacement.
		if _, err := tx.ExecContext(ctx, `
DROP TRIGGER catalog_title_short_delete;
CREATE TRIGGER catalog_title_short_delete AFTER DELETE ON catalog_titles BEGIN
 DELETE FROM catalog_title_short_fts WHERE rowid=old.key;
 DELETE FROM catalog_title_short_pending WHERE id=old.key;
END;
DROP TRIGGER catalog_alt_short_delete;
CREATE TRIGGER catalog_alt_short_delete AFTER DELETE ON catalog_alt_titles BEGIN
 DELETE FROM catalog_alt_short_fts WHERE rowid=old.rowid;
 DELETE FROM catalog_alt_short_pending WHERE id=old.rowid;
END;`); err != nil {
			return cursor, false, err
		}
		return "initialized", false, nil
	})
	store.RegisterRestore("catalog_short_literal", func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
		return func(ctx context.Context, tx *sql.Tx) error {
			if store.RestoreDialect(ctx) == store.Postgres {
				return nil
			}
			// Rebuild the omitted FTS data for immediate search, using
			// destination rowids. Leave the local queues as populated by
			// replayed insert triggers, just as on ordinary SQL inserts.
			return restoreShortLiteralIndex(ctx, tx)
		}, nil
	})
}

// PostgreSQL 17 runs index builds, REINDEX, VACUUM and ANALYZE with
// search_path = pg_catalog, pg_temp, so an index function names its helpers
// in the schema it is created in. Qualified names keep the function inlinable,
// which SET search_path would not.
func literalPrefixGramsFunction(create string) string {
	return literalPrefixGramsByChar(create, "ether_literal_prefix_grams", "")
}

// literalPrefixGramsByChar is the original definition, one character at a
// time. Version 5 keeps it, under its own name, for text with multibyte
// characters only, and fences the folded text with OFFSET 0. Without the
// fence the planner pulls the subquery up and folds the title again for
// every reference in every character's row, which made a 56-character
// title with an accent take 82 ms and a 1,000-character one 70 s. The fence
// changes when the text is folded, not what any row holds, so the lexemes
// and positions are the ones the indexes were built with.
func literalPrefixGramsByChar(create, name, fence string) string {
	return `DO $qualify$ BEGIN EXECUTE format($fn$` + create + ` FUNCTION ` + name + `(text) RETURNS tsvector
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
 SELECT to_tsvector('simple', COALESCE(string_agg(
  'a' || %1$I.ether_search_key(substr(folded, i, 1)) || ' b' || %1$I.ether_search_key(substr(folded, i, 2)), ' '), ''))
 FROM (SELECT %1$I.ether_search_lower($1) AS folded` + fence + `) name
 CROSS JOIN LATERAL generate_series(1, char_length(folded)) AS n(i)
$$$fn$, current_schema()); END $qualify$;`
}

// literalPrefixGramsASCII computes the same lexemes for ASCII text without a
// per-character subquery. That subquery (a set of rows per character,
// aggregated again) evaluated for every title made the two short-search
// indexes most of a large restore's index build; three string functions over
// the whole title cost far less. Neither version is inlined into the index
// expression (a STRICT SQL function whose body is not strict, as this CASE
// is not, never is), and each call pays for every ether_search_lower in its
// body, which inlines that function's 3 KB of case pairs: 0.19 ms a
// reference on PostgreSQL 16, whatever the title. For ASCII text
// ether_search_lower is exactly its first branch, the translate of A-Z
// below, so the fast path writes that instead (0.55 ms a call with three
// references, 0.01 ms without). In the hex of an ASCII
// string every character is two digits, so "a" tokens are each pair, and
// "b" tokens are the four-digit windows from the first and second
// character on, the last character standing alone. Lexeme order and
// positions differ, which a GIN index and the single-lexeme query ignore.
// Text with any multibyte character keeps the character-by-character path.
const literalPrefixGramsASCII = `DO $qualify$ BEGIN EXECUTE format($fn$CREATE OR REPLACE FUNCTION ether_literal_prefix_grams(text) RETURNS tsvector
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
 SELECT CASE WHEN octet_length($1)=char_length($1) THEN to_tsvector('simple',
  regexp_replace(encode(convert_to(translate($1,'ABCDEFGHIJKLMNOPQRSTUVWXYZ','abcdefghijklmnopqrstuvwxyz'),'UTF8'),'hex'),'(..)',E'a\\1 ','g') ||
  regexp_replace(encode(convert_to(translate($1,'ABCDEFGHIJKLMNOPQRSTUVWXYZ','abcdefghijklmnopqrstuvwxyz'),'UTF8'),'hex'),'(..)(..)?',E'b\\1\\2 ','g') ||
  regexp_replace(substr(encode(convert_to(translate($1,'ABCDEFGHIJKLMNOPQRSTUVWXYZ','abcdefghijklmnopqrstuvwxyz'),'UTF8'),'hex'),3),'(..)(..)?',E'b\\1\\2 ','g'))
 ELSE %1$I.ether_literal_prefix_grams_chars($1) END
$$$fn$, current_schema()); END $qualify$;`

// SQLite schema objects only use built-ins so stock sqlite3 can write both tables.
const sqliteShortLiteralTriggers = `
CREATE TABLE IF NOT EXISTS catalog_short_bootstrap (kind INTEGER PRIMARY KEY, next_id INTEGER NOT NULL);
CREATE TABLE catalog_title_short_pending (id INTEGER PRIMARY KEY);
CREATE TABLE catalog_alt_short_pending (id INTEGER PRIMARY KEY, key INTEGER NOT NULL);
CREATE INDEX catalog_alt_short_pending_key ON catalog_alt_short_pending(key);

DROP TRIGGER IF EXISTS catalog_title_short_insert;
DROP TRIGGER IF EXISTS catalog_title_short_delete;
DROP TRIGGER IF EXISTS catalog_title_short_update;
DROP TRIGGER IF EXISTS catalog_alt_short_insert;
DROP TRIGGER IF EXISTS catalog_alt_short_delete;
DROP TRIGGER IF EXISTS catalog_alt_short_update;

CREATE TRIGGER catalog_title_short_insert AFTER INSERT ON catalog_titles BEGIN
 DELETE FROM catalog_title_short_fts WHERE rowid=new.key;
 INSERT INTO catalog_title_short_pending(id) VALUES(new.key) ON CONFLICT(id) DO NOTHING;
END;
CREATE TRIGGER catalog_title_short_delete AFTER DELETE ON catalog_titles BEGIN
 DELETE FROM catalog_title_short_fts WHERE rowid=old.key;
 INSERT INTO catalog_title_short_pending(id) VALUES(old.key) ON CONFLICT(id) DO NOTHING;
END;
CREATE TRIGGER catalog_title_short_update AFTER UPDATE OF key,rowid,_rowid_,oid,title,original_title ON catalog_titles
WHEN new.key IS NOT old.key OR new.title IS NOT old.title OR new.original_title IS NOT old.original_title BEGIN
 DELETE FROM catalog_title_short_fts WHERE rowid IN (old.key, new.key);
 INSERT INTO catalog_title_short_pending(id) VALUES(new.key) ON CONFLICT(id) DO NOTHING;
 DELETE FROM catalog_title_short_pending WHERE id=old.key AND old.key<>new.key;
END;
CREATE TRIGGER catalog_alt_short_insert AFTER INSERT ON catalog_alt_titles BEGIN
 DELETE FROM catalog_alt_short_fts WHERE rowid=new.rowid;
 INSERT INTO catalog_alt_short_pending(id,key) VALUES(new.rowid,new.key) ON CONFLICT(id) DO UPDATE SET key=excluded.key;
END;
CREATE TRIGGER catalog_alt_short_delete AFTER DELETE ON catalog_alt_titles BEGIN
 DELETE FROM catalog_alt_short_fts WHERE rowid=old.rowid;
 INSERT INTO catalog_alt_short_pending(id,key) VALUES(old.rowid,old.key) ON CONFLICT(id) DO UPDATE SET key=excluded.key;
END;
CREATE TRIGGER catalog_alt_short_update AFTER UPDATE OF key,rowid,_rowid_,oid,title ON catalog_alt_titles
WHEN new.rowid IS NOT old.rowid OR new.key IS NOT old.key OR new.title IS NOT old.title BEGIN
 DELETE FROM catalog_alt_short_fts WHERE rowid IN (old.rowid, new.rowid);
 INSERT INTO catalog_alt_short_pending(id,key) VALUES(new.rowid,new.key) ON CONFLICT(id) DO UPDATE SET key=excluded.key;
 DELETE FROM catalog_alt_short_pending WHERE id=old.rowid AND old.rowid<>new.rowid;
END;`

func sqliteShortLiteralMatch(alias, term string) (string, []any) {
	key := literalSearchKey(term)
	return alias + `key IN (
		SELECT rowid FROM catalog_title_short_fts WHERE catalog_title_short_fts MATCH ?
		UNION SELECT a.key FROM catalog_alt_short_fts f JOIN catalog_alt_titles a ON a.rowid=f.rowid
			WHERE catalog_alt_short_fts MATCH ?)`, []any{key, key}
}

// An unanchored pg_trgm LIKE pattern needs three consecutive word
// characters. A folded hex pattern can use any three encoded digits.
func postgresLiteralTrigram(term string, folded bool) bool {
	if folded && !store.IsASCII(term) {
		return postgresTitleHasTrigrams(term, true)
	}
	run := 0
	for _, r := range term {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			run = 0
			continue
		}
		run++
		if run >= 3 {
			return true
		}
	}
	return false
}

// PostgreSQL's native GIN index supplies a one- or two-character anchor even
// without pg_trgm. Recheck the original needle with the route's usual case
// and substring rules, since an anchor alone can match a longer title term.
func postgresShortLiteralMatch(alias, term string, folded bool) (string, []any) {
	runes := []rune(strings.ToLower(term))
	anchor, prefix := string(runes[:min(2, len(runes))]), "b"
	if len(runes) == 1 {
		prefix = "a"
	}
	key := prefix + hex.EncodeToString([]byte(anchor))
	primary, alt, primaryArgs, altArgs := postgresTitlePredicates("", term, folded)
	primarySQL := `SELECT key FROM catalog_titles WHERE
		(ether_literal_prefix_grams(title) @@ to_tsquery('simple', ?) OR ether_literal_prefix_grams(original_title) @@ to_tsquery('simple', ?)) AND ` + primary
	alternateSQL := `SELECT a.key FROM catalog_alt_titles a WHERE ether_literal_prefix_grams(a.title) @@ to_tsquery('simple', ?) AND ` + alt
	args := append([]any{key, key}, primaryArgs...)
	args = append(args, key)
	args = append(args, altArgs...)
	return alias + `key IN (` + primarySQL + ` UNION ` + alternateSQL + `)`, args
}
