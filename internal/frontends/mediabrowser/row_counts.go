package mediabrowser

import (
	"context"
	"net/http"

	"github.com/braedonsaunders/ether/internal/frontend"
)

type rowCountsKey struct{}

func withRowCounts(r *http.Request, row frontend.Row) *http.Request {
	if !row.Layout.Present.HideEpisodeCount {
		return r
	}
	return r.WithContext(context.WithValue(r.Context(), rowCountsKey{}, row.Layout.Present))
}

func applyRowCounts(r *http.Request, item map[string]any, title frontend.Title) {
	presentation, _ := r.Context().Value(rowCountsKey{}).(frontend.RowPresentation)
	projectRowCounts(presentation, item, title)
}

func projectRowCounts(presentation frontend.RowPresentation, item map[string]any, title frontend.Title) {
	if !presentation.HidesEpisodeCount(title.Type) || mbDeclaredNonVideo(title) {
		return
	}
	delete(item, "ChildCount")
	delete(item, "RecursiveItemCount")
	delete(item, "UnplayedItemCount")
	if data, ok := item["UserData"].(map[string]any); ok {
		delete(data, "UnplayedItemCount")
	}
}
