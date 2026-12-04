package personalize

import (
	"context"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// ViewerRowPage resolves the same page used by the frontend row pipeline.
func (e *Engine) ViewerRowPage(ctx context.Context, library string) core.RowPage {
	section := "home"
	if library != "" {
		section = "library:" + library
	}
	p, _ := e.Page(ctx, e.pageKeyFor(ctx, section))
	return p
}

// ViewerHomeLayoutStamp identifies the saved Home layout across restarts.
func (e *Engine) ViewerHomeLayoutStamp() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	if page, ok := e.pages[core.PageHome]; ok {
		return strconv.FormatInt(page.Revision, 10) + ":" + page.UpdatedAt.UTC().Format(time.RFC3339Nano)
	}
	return ""
}

// ViewerRowBindings maps served hub IDs to the configured row they use or to
// the automatic shelf's shared identity.
func (e *Engine) ViewerRowBindings(ctx context.Context, page core.RowPage, viewer int64, rows []frontend.Row) map[string]core.RowOverride {
	plan := e.compilePlan(ctx, page, page.Revision != 0, viewer)
	out := make(map[string]core.RowOverride, len(rows))
	for _, row := range rows {
		if row.ID == "" {
			continue
		}
		if rule := plan.matchBase(core.HomeRow{HubID: row.ID, Kind: row.Kind}); rule != nil && rule.RowID != "" {
			out[row.ID] = core.RowOverride{Row: rule.RowID}
		} else {
			out[row.ID] = core.RowOverride{Hub: core.RowPlacementHub(row.ID)}
		}
	}
	return out
}

// SaveViewerRowPage uses the same revision check and invalidation as the
// Recommendations console.
func (e *Engine) SaveViewerRowPage(ctx context.Context, page core.RowPage) error {
	_, err := e.SavePage(ctx, page)
	if err == ErrPageConflict {
		return frontend.ErrRowPageConflict
	}
	return err
}

// carryAutomaticRowHides rebinds a viewer's hide when a newly configured row
// takes over the same shelf. The saved row ID lets either editor undo the hide.
func (e *Engine) carryAutomaticRowHides(ctx context.Context, previous core.RowPage, page *core.RowPage) {
	for n := range page.Variants {
		variant := &page.Variants[n]
		var plan *pagePlan
		for i := range variant.Rows {
			override := &variant.Rows[i]
			if override.Hub == "" || override.Placement == nil || override.Placement.Mode != core.PlacementHide {
				continue
			}
			if plan == nil {
				plan = e.compilePlan(ctx, *page, true, variant.Viewer)
			}
			rule := plan.matchBase(core.HomeRow{HubID: override.Hub, Kind: hubKind(override.Hub)})
			if rule == nil || page.RowByID(rule.RowID) == nil || previous.RowByID(rule.RowID) != nil {
				continue
			}
			claimed := false
			for _, other := range variant.Rows {
				if other.Row == rule.RowID {
					claimed = true
					break
				}
			}
			if !claimed {
				override.Row, override.Hub = rule.RowID, ""
			}
		}
	}
}

// ViewerRowTitle supplies labels for rows absent from the authorized snapshot.
// A hidden configured row represents the whole fan-out.
func (e *Engine) ViewerRowTitle(ctx context.Context, viewer *core.User, id string, row *core.Row) (kind, title string) {
	kind, _ = sourceOf(id, strings.TrimPrefix(id, "home."))
	if row != nil {
		kind = row.Source.Kind
		title = fillLibraryName(row.Name, "")
		if title == "" && kind == SourceCollection && viewer != nil {
			spec := e.collectionSpec(ctx, row.Source.Param("collection", ""))
			if spec != nil && (spec.OwnerUserID == 0 || spec.OwnerUserID == viewer.ID) {
				title = spec.Name
			}
		}
	}
	if title != "" {
		return kind, title
	}
	if source, ok := e.sourceInfo(kind); ok {
		return kind, source.Title
	}
	return "", "Section"
}
