package pluginitems

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func (s *Service) searchPostgres(ctx context.Context, q SearchQuery, tokens []string, limit int) (BrowsePage, error) {
	unicodeQuery := !store.IsASCII(q.Query)
	queryExpr := postgresTSQueryExpr(unicodeQuery)
	tsQuery := postgresSearchTerms(tokens, "", unicodeQuery)

	selection, err := s.storedSearchSelection(ctx, q, tokens, true)
	if err != nil || selection.empty {
		return BrowsePage{TotalExact: !(q.NoTotal && !q.CheapTotal)}, err
	}

	order, err := s.resolveSearchOrder(ctx, q, selection.viewerID)
	if err != nil {
		return BrowsePage{}, err
	}
	if core.LocalResponse(ctx) && core.ExplicitSearch(ctx) && core.NoContainerExpand(ctx) &&
		q.NoTotal && q.Cursor == "" && q.Offset == 0 && order.sql == "" && len(tokens) == 1 && !unicodeQuery &&
		q.MemberRefs == nil && selection.where == "i.library_id = ? AND i.search_tsv @@ "+queryExpr {
		// For a plain title picker lookup, keep the full-text match separate
		// from library admission so PostgreSQL can use the GIN index without
		// first scanning a library to discover that the term has no hits.
		selection.from = "(SELECT * FROM plugin_items WHERE search_tsv @@ " + queryExpr + " OFFSET 0) i"
		selection.where = "i.library_id = ?"
		selection.args = []any{tsQuery, int64(q.LibraryID)}
		selection.matchArg = 0
	}
	exactTitle, exactSort, prefixTitle, prefixSort := searchTitleTierArgs(q.Query)
	titleFold := "LOWER(i.title)"
	if unicodeQuery {
		titleFold = `COALESCE(i.title_fold,ether_search_lower(normalize(i.title,NFC)))`
	}
	exact := `(` + titleFold + ` = ? OR i.sort_title = ?)`
	prefix := `(` + titleFold + ` LIKE ? ESCAPE '\' OR i.sort_title LIKE ? ESCAPE '\')`
	relevanceSQL := `	CASE
		WHEN ` + exact + ` THEN 0
		WHEN ` + prefix + ` THEN 1
		ELSE 2
	END ASC,
	CASE
		WHEN ` + exact + ` OR ` + prefix + ` THEN i.rating
		ELSE 0
	END DESC,
	ts_rank(i.search_tsv, ` + queryExpr + `) DESC,
	i.rating DESC,
	i.sort_title ASC,
	i.item_ref ASC`
	relevanceArgs := []any{exactTitle, exactSort, prefixTitle, prefixSort, exactTitle, exactSort, prefixTitle, prefixSort, tsQuery}
	var titleMatch, otherMatch string
	if len(tokens) > 1 {
		titleMatch = postgresSearchTerms(tokens, "A", unicodeQuery)
		otherMatch = "(" + tsQuery + ") & !(" + titleMatch + ")"
	}
	return s.pageSearch(ctx, q, limit, order, selection.from, selection.where, selection.args, selection.matchArg, titleMatch, otherMatch, relevanceSQL, relevanceArgs)
}
