package personalize

import (
	"context"
	"database/sql"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// Per-viewer lifecycle for this component's tables: how a viewer's rows
// are purged on removal and moved on merge. See store.RegisterViewerTable.
func init() {
	store.RegisterViewerTable("personalize", "personalize_home_impressions", "user_id", store.ViewerMergeMove, "window_id")
	// The parent moves or drops packed labels with its viewer/window key.
	store.RegisterViewerTable("personalize", "personalize_home_rank_labels", "user_id", store.ViewerMergeDrop)
	store.RegisterViewerMerge("personalize", []string{"personalize_pages"}, changePageViewer)
	store.RegisterViewerPurge("personalize", []string{"personalize_pages"}, func(ctx context.Context, tx *sql.Tx, id int64) error {
		return changePageViewer(ctx, tx, id, 0)
	})
	store.RegisterViewerTable("personalize", "personalize_discovery_hidden", "user_id", store.ViewerMergeMove, "item_key")
	store.RegisterViewerTable("personalize", "personalize_item_impressions", "user_id", store.ViewerMergeMove, "day", "item_key", "hub_id")
	store.RegisterViewerTable("personalize", "personalize_overrides", "user_id", store.ViewerMergeMove, "kind", "value")
	store.RegisterViewerTable("personalize", "personalize_plays", "user_id", store.ViewerMergeUnion)
	store.RegisterViewerTable("personalize", "personalize_row_impressions", "user_id", store.ViewerMergeMove, "day", "hub_id")
	store.RegisterViewerTable("personalize", "personalize_serves", "user_id", store.ViewerMergeUnion)
	store.RegisterViewerTable("personalize", "personalize_serve_items", "user_id", store.ViewerMergeUnion)
	store.RegisterViewerTable("personalize", "personalize_recommendation_deliveries", "user_id", store.ViewerMergeUnion)
	store.RegisterViewerTable("personalize", "personalize_recommendation_days", "user_id", store.ViewerMergeMove, "day", "hub_id", "app")
	store.RegisterViewerTable("personalize", "personalize_recommendation_entries", "user_id", store.ViewerMergeMove, "day", "hub_id", "app", "item_key")
	store.RegisterViewerTable("personalize", "personalize_recommendation_observations", "user_id", store.ViewerMergeMove, "item_key", "observed_at", "hub_id", "app", "session_id")
	store.RegisterViewerTable("personalize", "personalize_recommendation_titles", "user_id", store.ViewerMergeMove, "kind", "day", "item_key")
	store.RegisterViewerTable("personalize", "personalize_recommendation_starts", "user_id", store.ViewerMergeMove, "day")
}

func changePageViewer(ctx context.Context, tx *sql.Tx, from, into int64) error {
	return migratePageDocuments(ctx, tx, func(_ context.Context, _ *sql.Tx, page *core.RowPage, _ string) (bool, error) {
		changed := false
		if src := page.VariantFor(from); src != nil {
			changed = true
			switch dst := page.VariantFor(into); {
			case into == 0:
			case dst == nil:
				src.Viewer = into
			default:
				if dst.OnlyFixed == nil {
					dst.OnlyFixed = src.OnlyFixed
				}
				for _, override := range src.Rows {
					i := slices.IndexFunc(dst.Rows, func(existing core.RowOverride) bool {
						return existing.Row == override.Row && existing.Hub == override.Hub
					})
					if i == -1 {
						dst.Rows = append(dst.Rows, override)
						continue
					}
					if dst.Rows[i].Look == nil {
						dst.Rows[i].Look = override.Look
					}
					if dst.Rows[i].Placement == nil {
						dst.Rows[i].Placement = override.Placement
					}
				}
			}
			page.Variants = slices.DeleteFunc(page.Variants, func(v core.PageVariant) bool { return v.Viewer == from })
		}

		remap := func(a *core.Audience) bool {
			if !slices.Contains(a.Viewers, from) {
				return false
			}
			changed = true
			if into != 0 && !slices.Contains(a.Viewers, into) {
				a.Viewers[slices.Index(a.Viewers, from)] = into
			} else {
				a.Viewers = slices.DeleteFunc(a.Viewers, func(id int64) bool { return id == from })
			}
			return a.Mode == core.AudienceOnly && len(a.Viewers) == 0
		}
		removedRows := make(map[string]bool)
		for i := range page.Rows {
			row := &page.Rows[i]
			if remap(&row.Placement.Audience) {
				removedRows[row.ID] = true
			}
		}
		page.Rows = slices.DeleteFunc(page.Rows, func(row core.Row) bool { return removedRows[row.ID] })
		for i := range page.Variants {
			v := &page.Variants[i]
			v.Rows = slices.DeleteFunc(v.Rows, func(o core.RowOverride) bool {
				return removedRows[o.Row] || o.Placement != nil && remap(&o.Placement.Audience)
			})
		}
		picks := page.ExcludedPicks[:0]
		for _, pick := range page.ExcludedPicks {
			if pick.Viewer == from {
				changed = true
				if into == 0 || slices.ContainsFunc(page.ExcludedPicks, func(other core.PagePickExclusion) bool {
					return other.Viewer == into && other.Hub == pick.Hub
				}) {
					continue
				}
				pick.Viewer = into
			}
			picks = append(picks, pick)
		}
		page.ExcludedPicks = picks
		if _, ok := page.ScopeRevisions[from]; ok {
			changed = true
			delete(page.ScopeRevisions, from)
		}
		if changed {
			// A draft predating the membership change could restore the old ID.
			page.ScopeBaseRevision = page.Revision + 1
		}
		return changed, nil
	})
}

// InvalidateViewerPages refreshes the documents and compiled plans after commit.
func (e *Engine) InvalidateViewerPages(ctx context.Context, from, into int64) {
	if from == 0 {
		e.clearOwnerRows()
	} else {
		e.clearViewerOwnerRows(from)
		e.clearViewerOwnerRows(into)
	}
	e.reloadPages(ctx)
}
