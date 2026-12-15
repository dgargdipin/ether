package pluginitems

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
	"modernc.org/sqlite"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func init() {
	sqlite.MustRegisterDeterministicScalarFunction("plugin_search_text", 2, func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
		text, _ := args[0].(string)
		query, _ := args[1].(string)
		words := strings.FieldsFunc(foldSearchText(text), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
		tokens := tokenizeSearchQuery(query)
		for idx, token := range tokens {
			found := false
			prefix := searchTokenPrefix(token, idx, len(tokens))
			token = foldSearchText(token)
			for _, word := range words {
				if word == token || prefix && strings.HasPrefix(word, token) {
					found = true
					break
				}
			}
			if !found {
				return int64(0), nil
			}
		}
		return int64(1), nil
	})
}

func foldSearchText(text string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return unicode.ToLower(r)
	}, norm.NFD.String(text))
}

func sqliteIndexFTS(ctx context.Context, tx *sql.Tx, seq int64, ref core.ItemRef, libraryID core.LibraryID, title, fieldsText, peopleText string) error {
	return sqliteIndexDocuments(ctx, tx, []reindexFTSWrite{{
		seq: seq, itemRef: string(ref), libraryID: libraryID, title: title, fields: fieldsText, people: peopleText,
	}})
}

// Collection inserts using json_each open a statement savepoint, making
// FTS5 flush pending terms. Finish the chunk's search documents first so
// those inserts flush once per chunk instead of once per item. Both passes
// stay in the same transaction and each item occurs once in the chunk.
func sqliteIndexDocuments(ctx context.Context, tx *sql.Tx, docs []reindexFTSWrite) error {
	for i := range docs {
		d := &docs[i]
		if _, err := tx.ExecContext(ctx, `DELETE FROM plugin_item_fts WHERE rowid = ?`, d.seq); err != nil {
			return err
		}
		d.title = strings.TrimSpace(d.title)
		d.fields = strings.TrimSpace(d.fields)
		d.people = strings.TrimSpace(d.people)
		if d.title != "" || d.fields != "" || d.people != "" {
			if err := sqliteInsertFTS(ctx, tx, d.seq, core.ItemRef(d.itemRef), d.libraryID, d.title, d.fields, d.people); err != nil {
				return err
			}
		}
	}
	for _, d := range docs {
		ref := core.ItemRef(d.itemRef)
		if d.title != "" || d.fields != "" || d.people != "" {
			if err := refreshSQLiteCollectionPostings(ctx, tx, ref, d.title+" "+d.fields+" "+d.people, true); err != nil {
				return err
			}
		} else if err := refreshSQLiteCollectionTerms(ctx, tx, ref); err != nil {
			return err
		}
	}
	return nil
}

func sqliteInsertFTS(ctx context.Context, tx *sql.Tx, seq int64, ref core.ItemRef, libraryID core.LibraryID, title, fieldsText, peopleText string) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO plugin_item_fts(rowid, item_ref, library_id, title, fields, people) VALUES(?, ?, ?, ?, ?, ?)`,
		seq, string(ref), int64(libraryID), title, fieldsText, peopleText)
	if err != nil {
		return fmt.Errorf("write search document: %w", err)
	}
	return nil
}

func sqliteDeleteFTS(ctx context.Context, tx *sql.Tx, seq int64) error {
	if err := deleteSQLiteCollectionTerms(ctx, tx, seq); err != nil {
		return fmt.Errorf("remove collection postings: %w", err)
	}
	return sqliteDeleteFTSDocument(ctx, tx, seq)
}

func sqliteDeleteFTSDocument(ctx context.Context, tx *sql.Tx, seq int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM plugin_item_fts WHERE rowid=?`, seq)
	if err != nil {
		return fmt.Errorf("remove search document: %w", err)
	}
	return nil
}

func (s *Service) searchSQLite(ctx context.Context, q SearchQuery, tokens []string, limit int) (BrowsePage, error) {
	matchExpr := buildSQLiteFTSMatch(tokens)

	var where strings.Builder
	rankSQL := "bm25(f.plugin_item_fts, 10.0, 2.0, 1.0)"
	small := q.MemberRefs != nil && len(q.MemberRefs) <= 128
	args := []any{matchExpr, int64(q.LibraryID)}
	// The unary + keeps the planner from leading with the library's title
	// index and running the FTS match once per item, which stale planner
	// statistics (a library added after the last ANALYZE) make look cheap
	// (#621). The plan always starts from the FTS matches.
	if small {
		// Read the indexed documents by rowid and match just these texts.
		// SQLite can consult the global posting list even with rowid=seq
		// alongside MATCH. This path never consults that posting list.
		where.WriteString(`plugin_search_text(i.title || ' ' || COALESCE(f.fields,'') || ' ' || COALESCE(f.people,''), ?) = 1 AND +i.library_id = ?`)
		args[0] = q.Query
		rankSQL = "0.0"
	} else {
		where.WriteString(`f.plugin_item_fts MATCH ? AND +i.library_id = ?`)
	}
	if len(q.Levels) > 0 {
		placeholders := make([]string, len(q.Levels))
		for idx, lv := range q.Levels {
			placeholders[idx] = "?"
			args = append(args, strings.TrimSpace(lv))
		}
		where.WriteString(` AND i.level IN (` + strings.Join(placeholders, ",") + `)`)
	} else if q.Level != "" {
		where.WriteString(` AND i.level = ?`)
		args = append(args, q.Level)
	}
	if q.PersonID > 0 {
		ok, err := s.appendPersonFilter(ctx, q.LibraryID, &where, &args, q.PersonID)
		if err != nil {
			return BrowsePage{}, err
		}
		if !ok {
			return BrowsePage{Total: 0, TotalExact: !(q.NoTotal && !q.CheapTotal)}, nil
		}
	}
	if err := s.appendFacets(ctx, q.LibraryID, &where, &args, q.Facets, q.AllFacets, q.ExcludeFacets, q.AnyGroups); err != nil {
		return BrowsePage{}, err
	}
	if err := s.appendBrowseEmptyFields(ctx, q.LibraryID, &where, &args, q.Empty); err != nil {
		return BrowsePage{}, err
	}
	appendBrowseExcludeQuery(&where, &args, q.ExcludeQuery, false)
	appendExcludedMemberKeys(&where, &args, q.ExcludeKeys, false)
	viewerID := q.ViewerID
	if viewerID <= 0 {
		viewerID = core.CatalogViewerID(ctx)
	}
	appendWatchedFilter(&where, &args, q.Watched, viewerID, false)
	if err := s.appendVisibilityForViewer(ctx, &where, &args, q.LibraryID, q.Policy, q.Hidden, viewerID); err != nil {
		return BrowsePage{}, err
	}
	if err := s.appendVisibilityForViewer(ctx, &where, &args, q.LibraryID, q.ScopePolicy, false, viewerID); err != nil {
		return BrowsePage{}, err
	}
	if err := s.appendVisibilityForViewer(ctx, &where, &args, q.LibraryID, q.TabPolicy, false, viewerID); err != nil {
		return BrowsePage{}, err
	}

	from := "plugin_item_fts f JOIN plugin_items i ON i.seq=f.rowid"
	matchArg := 0
	if q.MemberRefs != nil {
		refs, raw := memberRefSource(false, q.MemberRefs)
		from = "(" + refs + ") r CROSS JOIN plugin_items i INDEXED BY sqlite_autoindex_plugin_items_1 ON i.item_ref=r.item_ref CROSS JOIN plugin_item_fts f ON f.rowid=i.seq"
		args = append([]any{raw}, args...)
		matchArg++
	}

	if small {
		rankSQL = "CASE WHEN plugin_search_text(i.title, ?) = 1 THEN 0 ELSE 1 END"
	}

	order, err := s.resolveSearchOrder(ctx, q, viewerID)
	if err != nil {
		return BrowsePage{}, err
	}
	exactTitle, exactSort, prefixTitle, prefixSort := searchTitleTierArgs(q.Query)
	titleEq := store.FoldEqSQL(store.SQLite, "i.title", exactTitle)
	titleLike := store.FoldLikeSQL(store.SQLite, "i.title", prefixTitle)
	relevanceSQL := `	CASE
		WHEN ` + titleEq + ` OR i.sort_title = ? THEN 0
		WHEN ` + titleLike + ` OR i.sort_title LIKE ? ESCAPE '\' THEN 1
		ELSE 2
	END ASC,
	CASE
		WHEN ` + titleEq + ` OR i.sort_title = ? OR ` + titleLike + ` OR i.sort_title LIKE ? ESCAPE '\' THEN i.rating
		ELSE 0
	END DESC,
	` + rankSQL + ` ASC,
	i.rating DESC,
	i.sort_title ASC,
	i.item_ref ASC`
	relevanceArgs := []any{exactTitle, exactSort, prefixTitle, prefixSort, exactTitle, exactSort, prefixTitle, prefixSort}
	if small {
		relevanceArgs = append(relevanceArgs, q.Query)
	}
	var titleMatch, otherMatch string
	if !small && len(tokens) > 1 {
		titleMatch = "title : (" + matchExpr + ")"
		otherMatch = "(" + matchExpr + ") NOT (" + titleMatch + ")"
	}
	return s.pageSearch(ctx, q, limit, order, from, where.String(), args, matchArg, titleMatch, otherMatch, relevanceSQL, relevanceArgs)
}
