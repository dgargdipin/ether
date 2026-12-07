package personalize

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

// KindFeaturedBanner controls Vela's banner above the Home shelves.
const KindFeaturedBanner = core.RowSourceFeaturedBanner

func addFeaturedBanner(p *core.RowPage) {
	for _, row := range p.Rows {
		if row.Source.Kind == KindFeaturedBanner {
			return
		}
	}
	p.Rows = append(starterRows(core.PageHome, []templateRow{{kind: KindFeaturedBanner}}), p.Rows...)
}

func migrateFeaturedBanner(ctx context.Context, tx *sql.Tx) error {
	var raw []byte
	err := tx.QueryRowContext(ctx, "SELECT document FROM personalize_pages WHERE page = 'home'").Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	var page core.RowPage
	if err := json.Unmarshal(raw, &page); err != nil {
		return err
	}
	addFeaturedBanner(&page)
	raw, err = json.Marshal(page)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, "UPDATE personalize_pages SET document = ?, revision = revision + 1 WHERE page = 'home'", raw)
	return err
}

// FeaturedBanner checks the effective Home page before Vela composes heroes.
// The banner sits above numbered shelves and uses none of their row budget.
func (e *Engine) FeaturedBanner(ctx context.Context, user *core.User, dev core.Device) (string, func([]core.RatingKey) []core.RatingKey, bool, bool) {
	hc := core.NewHubContext(e.now().In(e.loc), dev.Product, dev.Platform, dev.DeviceName)
	id, title, filter, firstRow := e.FeaturedBannerAt(ctx, user, hc)
	return title, filter, id != "", firstRow
}

// FeaturedBannerAt resolves the active banner for the same situation as the rows.
func (e *Engine) FeaturedBannerAt(ctx context.Context, user *core.User, hc core.HubContext) (id, title string, filter func([]core.RatingKey) []core.RatingKey, firstRow bool) {
	pl := e.planFor(ctx, user.ID, surfHome)
	for _, r := range pl.rules {
		if r.Source == KindFeaturedBanner && r.active(user.ID, hc) {
			return r.RowID, r.Name, e.featuredBannerFilter(ctx, user, hc, pl, r), r.Look.BannerSource == core.BannerFirstRow
		}
	}
	return "", "", nil, false
}

func (e *Engine) featuredBannerFilter(ctx context.Context, user *core.User, hc core.HubContext, pl *pagePlan, r *rule) func([]core.RatingKey) []core.RatingKey {
	cs, ok := e.opts.Collections.(etherCollections)
	if !ok {
		return nil
	}
	spec := e.editedEtherSpec(ctx, cs, pl, core.HomeRow{Kind: KindFeaturedBanner, HubID: "home." + r.RowID})
	if spec == nil {
		return nil
	}
	return func(keys []core.RatingKey) []core.RatingKey {
		found := mirroredTitles(ctx, e.catalog, keys)
		items := make([]candItem, 0, len(found))
		for _, key := range keys {
			if title, ok := found[key]; ok {
				items = append(items, candItem{t: title})
			}
		}
		kept := e.filterEtherCandidates(ctx, spec, user, hc, items)
		ids := make([]core.RatingKey, len(kept))
		for i := range kept {
			ids[i] = kept[i].t.Key
		}
		return ids
	}
}

func (e *Engine) featuredBannerRows(pl *pagePlan, viewer int64, hc core.HubContext) []core.HomeRow {
	var rows []core.HomeRow
	for _, r := range pl.rules {
		if r.Source != KindFeaturedBanner {
			continue
		}
		code, why := r.hiddenReason(viewer, hc)
		rows = append(rows, core.HomeRow{
			HubID: "home.featured-banner:" + r.RowID, RowID: r.RowID, Kind: KindFeaturedBanner,
			Title:  firstNonEmptyString(r.Name, e.sourceTitle(KindFeaturedBanner)),
			Source: core.RowSourceOwner, Personal: true, Mode: r.Mode, Look: r.Look,
			Hidden: code != "", HiddenCode: code, HiddenReason: why,
		})
	}
	return rows
}
