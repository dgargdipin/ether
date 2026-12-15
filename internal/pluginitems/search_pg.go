package pluginitems

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func (s *Service) searchPostgres(ctx context.Context, q SearchQuery, tokens []string, limit int) (BrowsePage, error) {
	unicodeQuery := !store.IsASCII(q.Query)
	queryExpr := postgresTSQueryExpr(unicodeQuery)
	tsQuery := postgresSearchTerms(tokens, "", unicodeQuery)

	var where strings.Builder
	args := []any{int64(q.LibraryID), tsQuery}
	where.WriteString(`i.library_id = ? AND i.search_tsv @@ ` + queryExpr)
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
	appendBrowseExcludeQuery(&where, &args, q.ExcludeQuery, true)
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

	from := "plugin_items i"
	matchArg := 1
	if q.MemberRefs != nil {
		refs, raw := memberRefSource(true, q.MemberRefs)
		from = "(" + refs + ") r CROSS JOIN LATERAL (SELECT * FROM plugin_items WHERE item_ref=r.item_ref LIMIT 1) i"
		args = append([]any{raw}, args...)
		matchArg++
	}

	order, err := s.resolveSearchOrder(ctx, q, viewerID)
	if err != nil {
		return BrowsePage{}, err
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
	return s.pageSearch(ctx, q, limit, order, from, where.String(), args, matchArg, titleMatch, otherMatch, relevanceSQL, relevanceArgs)
}
