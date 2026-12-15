package personalize

import (
	"context"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

const seasonalTemplateRef = "seasonal-template:"

func (e *Engine) catalogRegion() string {
	if e.opts.CatalogRegion == nil {
		return ""
	}
	return strings.ToUpper(e.opts.CatalogRegion())
}

// seasonalCollection is selected before the collection fetch. Unselected
// holidays never reach the collection service.
func (r *rule) seasonalCollectionAt(viewer int64, hc core.HubContext) string {
	if r.Source != core.RowSourceSeasonal || !r.active(viewer, hc) {
		return ""
	}
	holiday := r.row.Source.Seasonal.Active(hc.Now)
	if holiday.CollectionID != "" {
		return holiday.CollectionID
	}
	if tpl := core.SeasonalTemplate(holiday.ID); tpl != "" {
		return seasonalTemplateRef + tpl
	}
	return ""
}

func (e *Engine) layoutCollectionRow(ctx context.Context, user *core.User, hc core.HubContext, id string) (*core.CollectionRow, error) {
	template, seasonal := strings.CutPrefix(id, seasonalTemplateRef)
	if !seasonal {
		return e.opts.Collections.LayoutRow(ctx, user, hc, id)
	}
	loader, ok := e.opts.Collections.(interface {
		LayoutSeasonalRow(context.Context, *core.User, core.HubContext, string) (*core.CollectionRow, error)
	})
	if !ok {
		return nil, core.ErrNotFound
	}
	row, err := loader.LayoutSeasonalRow(ctx, user, hc, template)
	if row != nil {
		row.CollectionID = id
	}
	return row, err
}
