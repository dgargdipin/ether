package pluginitems

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"slices"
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

// Batch both the FTS documents and their collection postings. Keep the
// posting statements after the documents so their savepoints cannot flush
// FTS segments between inserts.
func sqliteIndexDocuments(ctx context.Context, tx *sql.Tx, docs []reindexFTSWrite) error {
	if len(docs) == 0 {
		return nil
	}
	docs = slices.Clone(docs)
	slices.SortFunc(docs, func(a, b reindexFTSWrite) int {
		switch {
		case a.seq < b.seq:
			return -1
		case a.seq > b.seq:
			return 1
		default:
			return 0
		}
	})
	seqs, refs := make([]any, 0, len(docs)), make([]any, 0, len(docs))
	var values []string
	var args []any
	for _, d := range docs {
		seqs = append(seqs, d.seq)
		refs = append(refs, d.itemRef)
		title, fields, people := strings.TrimSpace(d.title), strings.TrimSpace(d.fields), strings.TrimSpace(d.people)
		if title != "" || fields != "" || people != "" {
			values = append(values, "(?,?,?,?,?,?)")
			args = append(args, d.seq, d.itemRef, int64(d.libraryID), title, fields, people)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM plugin_item_fts WHERE rowid IN (`+store.Placeholders(len(seqs))+`)`, seqs...); err != nil {
		return err
	}
	if len(values) > 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO plugin_item_fts(rowid,item_ref,library_id,title,fields,people)
 VALUES `+strings.Join(values, ","), args...); err != nil {
			return err
		}
	}
	scope := "source_ref IN (" + store.Placeholders(len(refs)) + ")"
	if _, err := tx.ExecContext(ctx, `DELETE FROM plugin_collection_terms INDEXED BY plugin_collection_terms_source WHERE `+scope, refs...); err != nil {
		if strings.Contains(err.Error(), "no such table: plugin_collection_terms") {
			return nil
		}
		return fmt.Errorf("remove collection postings: %w", err)
	}
	postings := sqliteCollectionTermsInsert("r." + scope + " AND r.live=1")
	if _, err := tx.ExecContext(ctx, postings, refs...); err != nil {
		return fmt.Errorf("write collection postings: %w", err)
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
	selection, err := s.storedSearchSelection(ctx, q, tokens, false)
	if err != nil || selection.empty {
		return BrowsePage{TotalExact: !(q.NoTotal && !q.CheapTotal)}, err
	}
	rankSQL := "bm25(f.plugin_item_fts, 10.0, 2.0, 1.0)"
	small := selection.smallRefs
	if small {
		rankSQL = "CASE WHEN plugin_search_text(i.title, ?) = 1 THEN 0 ELSE 1 END"
	}
	order, err := s.resolveSearchOrder(ctx, q, selection.viewerID)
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
		matchExpr := buildSQLiteFTSMatch(tokens)
		titleMatch = "title : (" + matchExpr + ")"
		otherMatch = "(" + matchExpr + ") NOT (" + titleMatch + ")"
	}
	return s.pageSearch(ctx, q, limit, order, selection.from, selection.where, selection.args, selection.matchArg, titleMatch, otherMatch, relevanceSQL, relevanceArgs)
}
