package pluginitems

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/store"
	"golang.org/x/text/unicode/norm"
)

const postgresPeopleIndex = "plugin_item_fields_person_unicode_trgm"
const postgresUnicodeSearchMigrationVersion = 70
const postgresPeopleIndexDefinition = `USING gin (ether_search_key(v_fold) %1$s) WHERE v_int>0 AND v_text<>''`

func init() {
	store.RegisterAfter("pluginitems", "search_unicode")
	store.RegisterLocalColumn("plugin_items", "title_fold")
	store.Register("pluginitems", postgresUnicodeSearchMigrationVersion, `SELECT 1;`)
	// The search schema may already exist under version 69 on prerelease databases.
	store.RegisterDialect("pluginitems", postgresUnicodeSearchMigrationVersion, store.Postgres, `
ALTER TABLE plugin_items ADD COLUMN IF NOT EXISTS title_fold TEXT COLLATE "C";
CREATE OR REPLACE FUNCTION plugin_item_search_title() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 NEW.title_fold := ether_search_lower(normalize(NEW.title,NFC));
 RETURN NEW;
END $$;
DROP TRIGGER IF EXISTS plugin_item_search_title ON plugin_items;
CREATE TRIGGER plugin_item_search_title BEFORE INSERT OR UPDATE OF title ON plugin_items
 FOR EACH ROW EXECUTE FUNCTION plugin_item_search_title();
CREATE OR REPLACE FUNCTION plugin_search_vector(text,tsvector) RETURNS tsvector
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
 SELECT CASE WHEN $2=''::tsvector THEN native ELSE native || ts_delete($2,tsvector_to_array(native)) END
 FROM (SELECT to_tsvector('simple',normalize($1,NFC)) AS native) v
$$;`+numericFacetPostgresScopedItemUpdate()+
		store.PostgresEmptyTrigramIndexDDL("plugin_item_fields", postgresPeopleIndex, postgresPeopleIndexDefinition))
}

const postgresSearchDocument = `setweight(plugin_search_vector(?,CAST(? AS tsvector)),'A') ||
	setweight(plugin_search_vector(?,CAST(? AS tsvector)),'B') ||
	setweight(plugin_search_vector(?,CAST(? AS tsvector)),'C')`

// The native parser supplies its usual tokens and positions. Go supplies
// Unicode words the parser can omit or fail to fold under the C locale.
func postgresSearchDocumentArgs(title, fields, people string) []any {
	return []any{title, postgresUnicodeLexemes(title), fields, postgresUnicodeLexemes(fields), people, postgresUnicodeLexemes(people)}
}

func postgresUnicodeLexemes(value string) string {
	if store.IsASCII(value) {
		return ""
	}
	var out strings.Builder
	words := strings.FieldsFunc(norm.NFC.String(value), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	for i, word := range words {
		if store.IsASCII(word) {
			continue
		}
		word = strings.ToLower(word)
		if len(word) > 2046 {
			continue
		}
		if out.Len() > 0 {
			out.WriteByte(' ')
		}
		out.WriteByte('\'')
		out.WriteString(word)
		out.WriteString("':")
		out.WriteString(strconv.Itoa(min(i+1, 16383)))
	}
	return out.String()
}

func (s *Service) runPostgresSearchUpgrade() {
	defer close(s.searchUpgradeDone)
	ctx := s.bgCtx
	for ctx.Err() == nil {
		ready, err := s.upgradePostgresSearch(ctx)
		if ready {
			return
		}
		if err != nil && ctx.Err() == nil {
			s.log.Warn("plugin search upgrade", "err", err)
		}
		timer := time.NewTimer(30 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *Service) upgradePostgresSearch(ctx context.Context) (bool, error) {
	valid, err := store.PostgresIndexValid(ctx, s.db, postgresPeopleIndex)
	if err != nil {
		return false, err
	}
	if !valid {
		ready, err := store.TryPostgresIndexBuild(ctx, s.db, func(conn *sql.Conn) error {
			opclass, err := store.PostgresTrigramClass(ctx, conn)
			if err != nil || opclass == "" {
				return err
			}
			return store.BuildPostgresIndex(ctx, conn, postgresPeopleIndex,
				`plugin_item_fields `+strings.ReplaceAll(postgresPeopleIndexDefinition, "%1$s", opclass))
		})
		if err != nil || !ready {
			return false, err
		}
	}
	unlock, acquired, err := store.TrySessionLock(ctx, s.db, "plugin-unicode-search")
	if err != nil || !acquired {
		return false, err
	}
	defer unlock()
	var cursor int64
	for {
		next, err := s.backfillPostgresSearchBatch(ctx, cursor)
		if err != nil || next == cursor {
			return err == nil, err
		}
		cursor = next
		select {
		case <-ctx.Done():
			return false, ctx.Err()
		case <-time.After(reindexChunkYield):
		}
	}
}

// Lock only the rows in this batch while deriving their current document.
// A canceled batch rolls back with its title key, which also marks completion.
func (s *Service) backfillPostgresSearchBatch(ctx context.Context, cursor int64) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return cursor, err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.Postgres, tx, postgresFacetRebuildLock); err != nil {
		return cursor, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT i.seq,i.item_ref,i.title,i.fields,k.decl
		FROM plugin_items i LEFT JOIN plugin_kinds k ON k.plugin_id=i.plugin_id AND k.kind_key=i.kind_key
		WHERE i.seq>? AND i.title_fold IS NULL ORDER BY i.seq LIMIT ? FOR UPDATE OF i`, cursor, upsertChunkSize)
	if err != nil {
		return cursor, err
	}
	defer rows.Close()
	docs := make([]reindexFTSWrite, 0, upsertChunkSize)
	next := cursor
	for rows.Next() {
		var doc reindexFTSWrite
		var fields string
		var declJSON sql.NullString
		if err := rows.Scan(&doc.seq, &doc.itemRef, &doc.title, &fields, &declJSON); err != nil {
			return cursor, err
		}
		var decl plugins.MediaKindMeta
		if declJSON.Valid {
			if err := json.Unmarshal([]byte(declJSON.String), &decl); err != nil {
				return cursor, err
			}
			_, doc.fields, doc.people = extractIndexData(decl, fields)
		}
		docs = append(docs, doc)
		next = doc.seq
	}
	if err := rows.Err(); err != nil || next == cursor {
		return cursor, err
	}
	if err := writeReindexFTS(ctx, tx, true, docs); err != nil {
		return cursor, err
	}
	if err := s.commitCatalogueWrite(ctx, tx); err != nil {
		return cursor, err
	}
	s.noteWrite()
	return next, nil
}
