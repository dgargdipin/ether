package admin

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func (h *Handler) writeCatalogDescription(w http.ResponseWriter, r *http.Request, filter core.Filter, browser CatalogBrowser) {
	access, _ := RequestAccess(r.Context())
	source, ok := h.deps.CatalogHelper.(core.ScopedDescriptiveSearcher)
	result := core.DescriptiveResult{State: "unavailable"}
	query := strings.TrimSpace(filter.Query)
	if access.Owner && ok && query != "" && len(query) <= 1000 {
		var scope string
		if filter.LibraryScopeID != 0 {
			scope = fmt.Sprintf("library:%d", filter.LibraryScopeID)
		}
		var err error
		result, err = source.DescribeScopedSearch(r.Context(), &core.User{ID: access.OwnerID, IsOwner: true}, query, false, string(filter.Type), scope)
		if err != nil {
			result.State = "failed"
		}
	}
	if browser != nil && len(result.Items) > 0 {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		items, err := projectCatalogCandidates(ctx, browser, filter, result.Items)
		if err != nil {
			h.writeServiceError(w, err)
			return
		}
		result.Items = items
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, map[string]any{
		"state": result.State, "retryAfterSeconds": result.RetryAfterSeconds,
		"budgetMs": core.DescriptiveSearchBudget.Milliseconds(),
		"spec":     result.Spec, "items": h.cardsFor(r, result.Items),
	})
}

// projectCatalogCandidates reapplies current browse filters and visibility to
// ranked candidates, with no catalogue-wide count.
func projectCatalogCandidates(ctx context.Context, browser CatalogBrowser, filter core.Filter, titles []core.Title) ([]core.Title, error) {
	keys := make([]core.RatingKey, 0, len(titles))
	for _, title := range titles {
		if filter.IncludeKeys == nil || slices.Contains(filter.IncludeKeys, title.Key) {
			keys = append(keys, title.Key)
		}
	}
	if len(keys) == 0 {
		return nil, nil
	}
	filter.Query = ""
	filter.IncludeKeys = keys
	page, err := browser.BrowseTitles(ctx, core.BrowseQuery{
		Filter: filter, Limit: len(keys), Sort: core.SortKey, NoTotal: true,
	})
	if err != nil {
		return nil, err
	}
	visible := make(map[core.RatingKey]core.Title, len(page.Items))
	for _, title := range page.Items {
		visible[title.Key] = title
	}
	items := make([]core.Title, 0, len(visible))
	for _, title := range titles {
		if current, ok := visible[title.Key]; ok {
			items = append(items, current)
			delete(visible, title.Key)
		}
	}
	return items, nil
}
