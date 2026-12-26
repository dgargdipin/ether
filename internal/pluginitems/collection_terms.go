package pluginitems

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"modernc.org/sqlite"
)

// Each posting carries its title ordering key. A term match can seek directly
// into the collection and stop after a page without sorting all its matches.
const collectionTermDDL = `
CREATE TABLE IF NOT EXISTS plugin_collection_terms (
    collection_id BIGINT NOT NULL,
    library_id BIGINT NOT NULL,
    term TEXT NOT NULL,
    sort_title TEXT NOT NULL,
    item_ref TEXT NOT NULL,
    source_ref TEXT NOT NULL,
    PRIMARY KEY(collection_id,library_id,term,sort_title,item_ref)
);
CREATE INDEX IF NOT EXISTS plugin_collection_terms_entry ON plugin_collection_terms(collection_id,library_id,term,item_ref);
CREATE INDEX IF NOT EXISTS plugin_collection_terms_source ON plugin_collection_terms(source_ref);
`

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("plugin_collection_lexemes", 1, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		text, _ := args[0].(string)
		words := strings.FieldsFunc(foldSearchText(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
		keys := make(map[string]struct{})
		for _, word := range words {
			keys["="+word] = struct{}{}
			runes := []rune(word)
			for n := 3; n <= len(runes); n++ {
				keys["*"+string(runes[:n])] = struct{}{}
			}
		}
		out := make([]string, 0, len(keys))
		for key := range keys {
			out = append(out, key)
		}
		data, err := json.Marshal(out)
		return string(data), err
	})
	pgDDL := strings.NewReplacer("term TEXT", `term TEXT COLLATE "C"`, "sort_title TEXT", `sort_title TEXT COLLATE "C"`,
		"item_ref TEXT", `item_ref TEXT COLLATE "C"`).Replace(collectionTermDDL) + pgCollectionTermsFunctions
	store.Register("pluginitems", 40, `SELECT 1;`)
	const sqliteOrderTrigger = `
CREATE TRIGGER IF NOT EXISTS plugin_collection_term_order AFTER UPDATE OF sort_title ON plugin_collection_items
WHEN OLD.sort_title<>NEW.sort_title BEGIN
 UPDATE plugin_collection_terms SET sort_title=NEW.sort_title WHERE collection_id=NEW.collection_id AND source_ref=NEW.source_ref AND item_ref=NEW.item_ref;
END;
CREATE TRIGGER IF NOT EXISTS plugin_collection_terms_item_delete AFTER DELETE ON plugin_items BEGIN
 DELETE FROM plugin_collection_terms WHERE source_ref=OLD.item_ref;
END;
`
	store.RegisterSQLiteApply("pluginitems", 40, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, collectionTermDDL+sqliteOrderTrigger); err != nil {
			return err
		}
		return backfillCollectionTerms(ctx, tx, store.SQLite)
	})
	store.RegisterPostgresApply("pluginitems", 40, func(ctx context.Context, tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, pgDDL); err != nil {
			return err
		}
		return backfillCollectionTerms(ctx, tx, store.Postgres)
	})
	registerCollectionTermSorts()
}

func backfillCollectionTerms(ctx context.Context, tx *sql.Tx, dialect store.Dialect) error {
	stmt := sqliteCollectionTermsInsert("r.live=1")
	if dialect == store.Postgres {
		if err := analyzePostgresBackfill(ctx, tx, "plugin_collection_items", "plugin_items"); err != nil {
			return err
		}
		stmt = pgCollectionTermsInsert("r.live=1")
	}
	_, err := tx.ExecContext(ctx, stmt)
	return err
}

func registerCollectionTermSorts() {
	fields := []string{"added_at", "released", "year", "rating", "idx"}
	var alterPG, indexes strings.Builder
	var alterSQLite []string
	var assigns, incoming, guarded []string
	for _, field := range fields {
		typ := "BIGINT"
		if field == "rating" {
			typ = "DOUBLE PRECISION"
		}
		alterSQLite = append(alterSQLite, fmt.Sprintf("ALTER TABLE plugin_collection_terms ADD COLUMN %s %s NOT NULL DEFAULT 0;", field, typ))
		fmt.Fprintf(&alterPG, "ALTER TABLE plugin_collection_terms ADD COLUMN IF NOT EXISTS %s %s NOT NULL DEFAULT 0;\n", field, typ)
		fmt.Fprintf(&indexes, "CREATE INDEX IF NOT EXISTS plugin_collection_terms_%[1]s ON plugin_collection_terms(collection_id,library_id,term,%[1]s,item_ref);\n", field)
		assigns = append(assigns, field+"=r."+field)
		incoming = append(incoming, field+"=NEW."+field)
		guarded = append(guarded, "OLD."+field+"<>NEW."+field)
	}
	update := `UPDATE plugin_collection_terms SET ` + strings.Join(assigns, ",") + `
		FROM plugin_collection_items r WHERE r.collection_id=plugin_collection_terms.collection_id AND r.item_ref=plugin_collection_terms.item_ref`
	updateMember := `UPDATE plugin_collection_terms SET ` + strings.Join(incoming, ",") +
		` WHERE source_ref=NEW.source_ref AND collection_id=NEW.collection_id AND item_ref=NEW.item_ref;`
	updatePosting := update + `
		AND r.collection_id=NEW.collection_id AND r.item_ref=NEW.item_ref AND plugin_collection_terms.library_id=NEW.library_id
		AND plugin_collection_terms.term=NEW.term AND plugin_collection_terms.sort_title=NEW.sort_title;`
	columns := strings.Join(fields, ",")
	changed := strings.Join(guarded, " OR ")
	ddl := update + ";\n" + indexes.String()
	store.Register("pluginitems", 45, `SELECT 1;`)
	store.RegisterSQLiteApply("pluginitems", 45, func(ctx context.Context, tx *sql.Tx) error {
		for i, field := range fields {
			if !hasColumnTx(ctx, tx, store.SQLite, "plugin_collection_terms", field) {
				if _, err := tx.ExecContext(ctx, alterSQLite[i]); err != nil {
					return err
				}
			}
		}
		_, err := tx.ExecContext(ctx, ddl+`
DROP TRIGGER IF EXISTS plugin_collection_term_sort_on_insert;
CREATE TRIGGER plugin_collection_term_sort_on_insert AFTER INSERT ON plugin_collection_terms
WHEN NEW.added_at=0 AND NEW.released=0 AND NEW.year=0 AND NEW.rating=0 AND NEW.idx=0 BEGIN
 `+updatePosting+`
END;
CREATE TRIGGER IF NOT EXISTS plugin_collection_term_sort_on_update AFTER UPDATE OF `+columns+` ON plugin_collection_items
WHEN `+changed+` BEGIN
 `+updateMember+`
END;`)
		return err
	})
	store.RegisterDialect("pluginitems", 45, store.Postgres, alterPG.String()+"ANALYZE plugin_collection_items,plugin_collection_terms;\n"+ddl+`
CREATE OR REPLACE FUNCTION plugin_collection_term_set_sort() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 SELECT `+columns+` INTO NEW.added_at,NEW.released,NEW.year,NEW.rating,NEW.idx
 FROM plugin_collection_items WHERE collection_id=NEW.collection_id AND item_ref=NEW.item_ref;
 RETURN NEW;
END;
$$;
DROP TRIGGER IF EXISTS plugin_collection_term_sort_on_insert ON plugin_collection_terms;
CREATE TRIGGER plugin_collection_term_sort_on_insert BEFORE INSERT ON plugin_collection_terms
FOR EACH ROW EXECUTE FUNCTION plugin_collection_term_set_sort();
CREATE OR REPLACE FUNCTION plugin_collection_term_sync_sort() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 `+updateMember+`
 RETURN NULL;
END;
$$;
DROP TRIGGER IF EXISTS plugin_collection_term_sort_on_update ON plugin_collection_items;
CREATE TRIGGER plugin_collection_term_sort_on_update AFTER UPDATE OF `+columns+` ON plugin_collection_items
FOR EACH ROW WHEN (`+changed+`) EXECUTE FUNCTION plugin_collection_term_sync_sort();`)
}

const collectionTermsColumns = `INSERT INTO plugin_collection_terms(collection_id,library_id,term,sort_title,item_ref,source_ref)
	SELECT r.collection_id,r.library_id,t.term,r.sort_title,r.item_ref,r.source_ref `

const sqliteCollectionTermsWithSort = `INSERT INTO plugin_collection_terms(collection_id,library_id,term,sort_title,item_ref,source_ref,added_at,released,year,rating,idx)
	SELECT r.collection_id,r.library_id,tokens.value,r.sort_title,r.item_ref,r.source_ref,r.added_at,r.released,r.year,r.rating,r.idx `

func sqliteCollectionTermsInsert(where string) string {
	return strings.Replace(collectionTermsColumns, "t.term", "tokens.value", 1) + `FROM plugin_collection_items r
	CROSS JOIN plugin_items i INDEXED BY sqlite_autoindex_plugin_items_1 ON i.item_ref=r.source_ref
	LEFT JOIN plugin_item_fts f ON f.rowid=i.seq
	CROSS JOIN json_each(plugin_collection_lexemes(i.title||' '||r.part_title||' '||COALESCE(f.fields,'')||' '||COALESCE(f.people,''))) AS tokens
	WHERE ` + where + ` ON CONFLICT DO NOTHING`
}

func pgCollectionTermsInsert(where string) string {
	return collectionTermsColumns + `FROM plugin_collection_items r
	CROSS JOIN LATERAL (
		SELECT title,search_tsv FROM plugin_items WHERE item_ref=r.source_ref OFFSET 0
	) i
	CROSS JOIN LATERAL plugin_collection_lexemes(i.title||' '||r.part_title||' '||COALESCE(array_to_string(tsvector_to_array(i.search_tsv),' '),'')) AS t(term)
	WHERE ` + where + ` ON CONFLICT DO NOTHING`
}

var pgCollectionTermsFunctions = `
CREATE OR REPLACE FUNCTION plugin_collection_lexemes(doc text) RETURNS SETOF text
LANGUAGE sql IMMUTABLE AS $$
 SELECT DISTINCT '='||word FROM regexp_split_to_table(lower(doc),'[^[:alnum:]]+') word WHERE word<>''
 UNION
 SELECT DISTINCT '*'||left(word,n) FROM regexp_split_to_table(lower(doc),'[^[:alnum:]]+') word
 CROSS JOIN LATERAL generate_series(3,char_length(word)) n
$$;
CREATE OR REPLACE FUNCTION plugin_refresh_collection_terms() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 IF TG_OP='DELETE' THEN
  DELETE FROM plugin_collection_terms WHERE source_ref=OLD.item_ref;
 ELSE
  IF EXISTS(SELECT 1 FROM plugin_collection_items WHERE source_ref=NEW.item_ref AND live=1) THEN
   DELETE FROM plugin_collection_terms WHERE source_ref=NEW.item_ref;
   ` + pgCollectionTermsInsert(`r.source_ref=NEW.item_ref AND r.live=1`) + `;
  END IF;
 END IF;
 RETURN NULL;
END;
$$;
CREATE OR REPLACE FUNCTION plugin_collection_term_order() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
 UPDATE plugin_collection_terms SET sort_title=NEW.sort_title WHERE collection_id=NEW.collection_id AND source_ref=NEW.source_ref AND item_ref=NEW.item_ref;
 RETURN NULL;
END;
$$;
DROP TRIGGER IF EXISTS plugin_collection_term_order ON plugin_collection_items;
CREATE TRIGGER plugin_collection_term_order AFTER UPDATE OF sort_title ON plugin_collection_items
FOR EACH ROW WHEN (OLD.sort_title<>NEW.sort_title) EXECUTE FUNCTION plugin_collection_term_order();
DROP TRIGGER IF EXISTS plugin_refresh_collection_terms ON plugin_items;
DROP TRIGGER IF EXISTS plugin_terms_after_item_sync ON plugin_items;
CREATE TRIGGER plugin_terms_after_item_sync AFTER INSERT OR UPDATE OF search_tsv,sort_title OR DELETE ON plugin_items
 FOR EACH ROW EXECUTE FUNCTION plugin_refresh_collection_terms();
`

func rebuildCollectionTerms(ctx context.Context, tx *sql.Tx, dialect store.Dialect, id int64) error {
	stmt := sqliteCollectionTermsInsert(`r.collection_id=? AND r.live=1`)
	if dialect == store.Postgres {
		stmt = pgCollectionTermsInsert(`r.collection_id=? AND r.live=1`)
	}
	_, err := tx.ExecContext(ctx, stmt, id)
	return err
}

func refreshSQLiteCollectionTerms(ctx context.Context, tx *sql.Tx, ref core.ItemRef) error {
	return refreshSQLiteCollectionPostings(ctx, tx, ref, "", false)
}

func refreshSQLiteCollectionPostings(ctx context.Context, tx *sql.Tx, ref core.ItemRef, text string, hasText bool) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM plugin_collection_terms INDEXED BY plugin_collection_terms_source WHERE source_ref=?`, ref); err != nil {
		// Older search migrations and minimal search fixtures predate postings.
		if strings.Contains(err.Error(), "no such table: plugin_collection_terms") {
			return nil
		}
		return fmt.Errorf("remove collection postings: %w", err)
	}
	var err error
	if hasText {
		const from = `FROM plugin_collection_items r INDEXED BY plugin_collection_source_ref
		CROSS JOIN json_each(plugin_collection_lexemes(?||' '||r.part_title)) AS tokens
		WHERE r.source_ref=? AND r.live=1 ON CONFLICT DO NOTHING`
		_, err = tx.ExecContext(ctx, sqliteCollectionTermsWithSort+from, text, ref)
		if err != nil && strings.Contains(err.Error(), "no column named added_at") {
			_, err = tx.ExecContext(ctx, strings.Replace(collectionTermsColumns, "t.term", "tokens.value", 1)+from, text, ref)
		}
	} else {
		_, err = tx.ExecContext(ctx, sqliteCollectionTermsInsert(`r.source_ref=? AND r.live=1`), ref)
	}
	if err != nil {
		return fmt.Errorf("write collection postings: %w", err)
	}
	return nil
}

// Collection searches are ordered by posting title and stable member key.
// Remaining words and visibility predicates are tested before LIMIT.
func collectionSearchTokens(tokens []string, pg bool) {
	for i, token := range tokens {
		prefix := searchTokenPrefix(token, i, len(tokens))
		if !pg {
			token = foldSearchText(token)
		}
		if prefix {
			tokens[i] = "*" + token
		} else {
			tokens[i] = "=" + token
		}
	}
}

func (s *Service) searchCollection(ctx context.Context, q SearchQuery, tokens []string, limit int) (BrowsePage, error) {
	isPG := store.DialectOf(s.db) == store.Postgres
	collectionSearchTokens(tokens, isPG)
	view := BrowseQuery{LibraryID: q.LibraryID, CollectionID: q.CollectionID, AnyLevel: true, Level: q.Level, Levels: q.Levels, ViewerID: q.ViewerID,
		Policy: q.Policy, ScopePolicy: q.ScopePolicy, TabPolicy: q.TabPolicy, Hidden: q.Hidden, PersonID: q.PersonID,
		Facets: q.Facets, AllFacets: q.AllFacets, ExcludeFacets: q.ExcludeFacets, AnyGroups: q.AnyGroups, Empty: q.Empty, ExcludeQuery: q.ExcludeQuery,
		MaxContentRating: q.MaxContentRating, Watched: q.Watched, ExcludeKeys: q.ExcludeKeys, Sort: q.Sort, Desc: q.Desc, Cursor: q.Cursor, NoTotal: q.NoTotal,
		ProjectedVisibility: q.ProjectedVisibility, ProjectedVisibilityArgs: q.ProjectedVisibilityArgs, TitleFilter: q.TitleFilter}
	col, kind, desc, defaultDesc := parseBrowseSort(view)
	plan, err := s.buildBrowsePlan(ctx, view, "", q.Level, col, kind, desc, defaultDesc, limit, browseTallyInfo{})
	if err != nil || plan.empty {
		return BrowsePage{}, err
	}
	if kind == "field" || kind == "last_viewed" {
		for _, term := range tokens {
			plan.baseWhere += ` AND EXISTS(SELECT 1 FROM plugin_collection_terms t
				WHERE t.collection_id=r.collection_id AND t.library_id=r.library_id AND t.term=? AND t.item_ref=r.item_ref)`
			plan.baseArgs = append(plan.baseArgs, term)
		}
		// This limit only measures selectivity; the chosen driver or
		// ordered fallback always sees every matching posting.
		budget := 512
		if plan.collectionDriver != nil {
			budget = plan.collectionDriver.estCount
		}
		for _, term := range tokens {
			query := `SELECT item_ref FROM plugin_collection_terms WHERE collection_id=? AND library_id=? AND term=?`
			args := []any{q.CollectionID, int64(q.LibraryID), term}
			var total int
			if err := s.catalogueReader(ctx).QueryRowContext(ctx, "SELECT COUNT(*) FROM ("+query+" LIMIT ?) candidates", append(args, budget+1)...).Scan(&total); err != nil {
				return BrowsePage{}, err
			}
			if total <= budget {
				plan.collectionDriver = &browseDriver{cteSQL: query, cteArgs: args, estCount: total}
				budget = total
			}
		}
		if kind == "last_viewed" {
			return s.browseLastViewed(ctx, view, plan, true, "", q.Level, browseTallyInfo{}, desc, limit, q.Offset)
		}
		field, err := s.resolveIndexedBrowseSort(ctx, view.LibraryID, col)
		if err != nil {
			return BrowsePage{}, err
		}
		var cursor browseCursor
		if q.Cursor != "" {
			cursor, err = decodeBrowseCursor(q.Cursor)
			if err != nil {
				return BrowsePage{}, err
			}
		}
		if q.Offset > 0 {
			next, skipped, _, err := s.skipCollectionField(ctx, view, plan, field, cursor, desc, q.Offset)
			if err != nil || next == "" {
				return BrowsePage{Total: skipped, TotalExact: err == nil}, err
			}
			cursor, err = decodeBrowseCursor(next)
			if err != nil {
				return BrowsePage{}, err
			}
		}
		return s.browseIndexedField(ctx, view, plan, browseTallyInfo{}, field, cursor, true, "", q.Level, desc, limit)
	}
	var cond strings.Builder
	cond.WriteString("p.collection_id=? AND p.library_id=? AND p.term=? AND r.live=1 AND ")
	cond.WriteString(plan.baseWhere)
	args := append([]any{q.CollectionID, int64(q.LibraryID), tokens[0]}, plan.baseArgs...)
	for _, term := range tokens[1:] {
		cond.WriteString(` AND EXISTS(SELECT 1 FROM plugin_collection_terms t
			WHERE t.collection_id=p.collection_id AND t.library_id=p.library_id AND t.term=? AND t.item_ref=p.item_ref)`)
		args = append(args, term)
	}
	countWhere, countArgs := cond.String(), slices.Clone(args)
	direction, op := "ASC", ">"
	if desc {
		direction, op = "DESC", "<"
	}
	orderColumn := "p." + col
	if q.Cursor != "" {
		cursor, err := decodeBrowseCursor(q.Cursor)
		if err != nil {
			return BrowsePage{}, err
		}
		var value any = cursor.IntVal
		if kind == "str" {
			value = cursor.StrVal
		} else if kind == "float" {
			value = cursor.FloatVal
		}
		cond.WriteString(" AND (" + orderColumn + ",p.item_ref)" + op + "(?,?)")
		args = append(args, value, cursor.ItemRef)
	}

	postingTable := `plugin_collection_terms p`
	if !isPG && col != "sort_title" {
		postingTable += ` INDEXED BY plugin_collection_terms_` + col
	}
	from := postingTable + ` CROSS JOIN plugin_collection_items r ON r.collection_id=p.collection_id AND r.item_ref=p.item_ref`
	if isPG {
		from = `plugin_collection_terms p CROSS JOIN LATERAL (
			SELECT * FROM plugin_collection_items WHERE collection_id=p.collection_id AND item_ref=p.item_ref LIMIT 1) r`
	}
	from = collectionEntryJoin(isPG, from)
	rows, err := s.queryItems(ctx, `SELECT `+collectionProjectedCols(prefixedItemCols("i."))+` FROM `+from+
		` WHERE `+cond.String()+" ORDER BY "+orderColumn+" "+direction+",p.item_ref "+direction+" LIMIT ? OFFSET ?", append(args, limit+1, max(0, q.Offset)), true)
	if err != nil {
		return BrowsePage{}, err
	}
	page := BrowsePage{Items: rows, Total: len(rows)}
	if len(rows) > limit {
		page.Items = rows[:limit]
		last := page.Items[len(page.Items)-1]
		page.NextCursor = encodeBrowseCursor(newBrowseCursor(col, desc, memberCursorRef(last), browseSortValue{Str: last.SortTitle, Int: browseIntSortValue(col, last), Float: last.Rating}))
	}
	if !q.NoTotal {
		err := store.ScanRead(ctx, s.catalogueReader(ctx), "SELECT COUNT(*) FROM "+from+" WHERE "+countWhere, countArgs, &page.Total)
		if err != nil {
			return BrowsePage{}, err
		}
		page.TotalExact = true
	}
	return page, nil
}

// deleteSQLiteCollectionTerms runs before the item row disappears.
func deleteSQLiteCollectionTerms(ctx context.Context, tx *sql.Tx, seq int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM plugin_collection_terms INDEXED BY plugin_collection_terms_source WHERE source_ref=(SELECT item_ref FROM plugin_items WHERE seq=?)`, seq)
	if err != nil && strings.Contains(err.Error(), "no such table: plugin_collection_terms") {
		return nil
	}
	return err
}
