package pluginitems

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// storedSearchSelection is the match and admission shared by stored plugin
// search pages and the key-only rank source used by catalogue-wide search.
type storedSearchSelection struct {
	from, where string
	args        []any
	matchArg    int
	viewerID    int64
	smallRefs   bool
	empty       bool
}

func (s *Service) storedSearchSelection(ctx context.Context, q SearchQuery, tokens []string, pg bool) (storedSearchSelection, error) {
	var sel storedSearchSelection
	var where strings.Builder
	if pg {
		unicodeQuery := !store.IsASCII(q.Query)
		sel.from = "plugin_items i"
		sel.matchArg = 1
		sel.args = []any{int64(q.LibraryID), postgresSearchTerms(tokens, "", unicodeQuery)}
		where.WriteString("i.library_id = ? AND i.search_tsv @@ " + postgresTSQueryExpr(unicodeQuery))
	} else {
		sel.from = "plugin_item_fts f JOIN plugin_items i ON i.seq=f.rowid"
		sel.smallRefs = q.MemberRefs != nil && len(q.MemberRefs) <= 128
		if sel.smallRefs {
			// For a short reference list, evaluate the FTS documents addressed
			// by rowid instead of consulting a global posting list per item.
			sel.args = []any{q.Query, int64(q.LibraryID)}
			where.WriteString("plugin_search_text(i.title || ' ' || COALESCE(f.fields,'') || ' ' || COALESCE(f.people,''), ?) = 1 AND +i.library_id = ?")
		} else {
			sel.args = []any{buildSQLiteFTSMatch(tokens), int64(q.LibraryID)}
			where.WriteString("f.plugin_item_fts MATCH ? AND +i.library_id = ?")
		}
	}
	if len(q.Levels) > 0 {
		where.WriteString(" AND i.level IN (" + store.Placeholders(len(q.Levels)) + ")")
		for _, level := range q.Levels {
			sel.args = append(sel.args, strings.TrimSpace(level))
		}
	} else if q.Level != "" {
		where.WriteString(" AND i.level = ?")
		sel.args = append(sel.args, q.Level)
	}
	if q.PersonID > 0 {
		found, err := s.appendPersonFilter(ctx, q.LibraryID, &where, &sel.args, q.PersonID)
		if err != nil || !found {
			sel.empty = true
			return sel, err
		}
	}
	if err := s.appendFacets(ctx, q.LibraryID, &where, &sel.args, q.Facets, q.AllFacets, q.ExcludeFacets, q.AnyGroups); err != nil {
		return sel, err
	}
	if err := s.appendBrowseEmptyFields(ctx, q.LibraryID, &where, &sel.args, q.Empty); err != nil {
		return sel, err
	}
	appendBrowseExcludeQuery(&where, &sel.args, q.ExcludeQuery, pg)
	appendExcludedMemberKeys(&where, &sel.args, q.ExcludeKeys, false)
	sel.viewerID = q.ViewerID
	if sel.viewerID <= 0 {
		sel.viewerID = core.CatalogViewerID(ctx)
	}
	appendWatchedFilter(&where, &sel.args, q.Watched, sel.viewerID, false)
	if err := s.appendSearchProjection(ctx, q, &where, &sel.args); err != nil {
		return sel, err
	}
	if err := s.appendVisibilityForViewer(ctx, &where, &sel.args, q.LibraryID, q.Policy, q.Hidden, sel.viewerID); err != nil {
		return sel, err
	}
	if err := s.appendVisibilityForViewer(ctx, &where, &sel.args, q.LibraryID, q.ScopePolicy, false, sel.viewerID); err != nil {
		return sel, err
	}
	if err := s.appendVisibilityForViewer(ctx, &where, &sel.args, q.LibraryID, q.TabPolicy, false, sel.viewerID); err != nil {
		return sel, err
	}
	if q.MemberRefs != nil {
		refs, raw := memberRefSource(pg, q.MemberRefs)
		if pg {
			sel.from = "(" + refs + ") r CROSS JOIN LATERAL (SELECT * FROM plugin_items WHERE item_ref=r.item_ref LIMIT 1) i"
		} else {
			sel.from = "(" + refs + ") r CROSS JOIN plugin_items i INDEXED BY sqlite_autoindex_plugin_items_1 ON i.item_ref=r.item_ref CROSS JOIN plugin_item_fts f ON f.rowid=i.seq"
		}
		sel.args = append([]any{raw}, sel.args...)
		sel.matchArg++
	}
	sel.where = where.String()
	return sel, nil
}
