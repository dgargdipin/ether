package personalize

import (
	"context"
	"maps"
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
)

// templateRow is one row of a page's default rows: a source, its
// parameters and an optional name.
type templateRow struct {
	kind   string
	params map[string]string
	name   string
}

// Legacy templates identify starter rows during upgrades and seed unsaved pages.
var (
	trendingWeek = templateRow{kind: KindTrending, params: map[string]string{"window": "week"}, name: "Trending This Week"}

	homeTemplate = []templateRow{
		{kind: KindContinue}, {kind: KindUpNext}, {kind: KindTop10Today}, {kind: KindNewReleases}, trendingWeek, {kind: SourceNetworks},
		{kind: KindTop10}, {kind: KindBecause}, {kind: KindNewThisWeek},
		{kind: KindNewSeasons}, {kind: KindWatchlist}, {kind: KindPopular}, {kind: KindPopularServer}, {kind: KindRecentlyAdded},
		{kind: KindCrowd}, {kind: KindShowcase}, {kind: KindComfort}, {kind: KindShortOnTime}, {kind: core.LiveHomeFavourites}, {kind: core.LiveHomeForYou},
	}
	moviesTemplate = []templateRow{
		{kind: KindContinue}, {kind: KindTop10Today}, {kind: KindNewReleases}, trendingWeek, {kind: KindTrendingTaste}, {kind: KindTop10},
		{kind: KindPopular}, {kind: KindBecause}, {kind: KindPerson}, {kind: KindShowcase},
		{kind: KindTopRated}, {kind: KindTopGenre}, {kind: KindEra}, {kind: KindHiddenGems}, {kind: KindCrowd},
		{kind: KindOccasion}, {kind: KindRecentlyAdded}, {kind: KindPopularServer},
	}
	showsTemplate = []templateRow{
		{kind: KindContinue}, {kind: KindUpNext}, {kind: KindTop10Today}, {kind: KindNewReleases}, {kind: KindPopular}, {kind: KindNewSeasons}, {kind: KindAiringTaste},
		trendingWeek, {kind: KindTrendingTaste}, {kind: KindTop10}, {kind: KindBecause}, {kind: KindTopRated},
		{kind: KindBinge}, {kind: KindFinishShow}, {kind: KindStartNew}, {kind: KindLimited},
		{kind: KindHiddenGems}, {kind: KindRecentlyAdded}, {kind: KindAiringToday}, {kind: KindStandalone},
	}
)

// TemplatePage returns the same rows that an unsaved page starts with.
func (e *Engine) TemplatePage(ctx context.Context, key core.PageKey) (core.RowPage, error) {
	return e.NormalizePage(ctx, e.editableDefaultPage(ctx, e.defaultPage(ctx, key)))
}

// SaveInitialHome replaces overlapping discovery suggestions on a never-saved
// Home with the curated first-run shelves. The ordinary unsaved template still
// serves existing installations.
func (e *Engine) SaveInitialHome(ctx context.Context, collections []string) error {
	page := e.defaultPage(ctx, core.PageHome)
	rows := slices.DeleteFunc(starterRows(core.PageHome, homeTemplate), func(row core.Row) bool {
		switch row.Source.Kind {
		case KindTop10Today, KindNewReleases, KindTrending, KindTop10, KindNewThisWeek, KindPopular:
			return true
		}
		return false
	})
	starter := make([]core.Row, 0, len(collections))
	for _, id := range collections {
		starter = append(starter, core.Row{
			ID:        stableRowID(core.PageHome, "setup-collection:"+id),
			Source:    core.RowSource{Kind: SourceCollection, Params: map[string]string{"collection": id}},
			Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: core.Audience{Mode: core.AudienceEveryone}},
			Look:      core.RowLook{HideWatched: true},
		})
	}
	rows = slices.Insert(rows, 2, starter...)
	insertAt := 1
	for _, row := range page.Rows {
		if row.Source.Kind == SourceSurface {
			rows = slices.Insert(rows, insertAt, row)
			insertAt++
		}
	}
	for i := range rows {
		clearPosition(&rows[i].Placement)
	}
	page.Rows = rows
	_, err := e.SavePage(ctx, page)
	return err
}

func starterRows(key core.PageKey, rows []templateRow) []core.Row {
	out := make([]core.Row, 0, len(rows))
	everyone := core.Audience{Mode: core.AudienceEveryone}
	for _, tr := range rows {
		place := core.RowPlacement{Mode: core.PlacementAuto, Audience: everyone}
		if tr.kind == KindContinue {
			place = core.RowPlacement{Mode: core.PlacementPinned, Position: 1, Audience: everyone}
		}
		out = append(out, core.Row{
			ID:        starterRowID(key, tr.kind),
			Source:    core.RowSource{Kind: tr.kind, Params: maps.Clone(tr.params)},
			Name:      tr.name,
			Placement: place,
		})
	}
	return out
}

func starterRowID(key core.PageKey, kind string) string {
	return stableRowID(key, "template:"+kind)
}

func libraryTemplate(media core.MediaType) []templateRow {
	switch media {
	case core.TypeMovie:
		return moviesTemplate
	case core.TypeShow:
		return showsTemplate
	default:
		return []templateRow{{kind: KindContinue}, {kind: KindRecentlyAdded}}
	}
}

// editableDefaultPage resolves a plugin tab's declared shelves for the owner
// editor. App requests use the same plan with their existing candidates.
func (e *Engine) editableDefaultPage(ctx context.Context, page core.RowPage) core.RowPage {
	id, tab, ok := page.Key.Library()
	if !ok || len(page.Rows) != 0 || e.opts.PageCandidates == nil {
		return page
	}
	if lib, found := e.pageLibraryFor(ctx, id); found && lib.Plugin != "" {
		candidates := e.opts.PageCandidates(ctx, nil, id, tab)
		return e.pluginDefaultPlan(e.compilePlan(ctx, page, false, 0), candidates).page
	}
	return page
}

// defaultListRows gives the built-in progress and library feed rows a place
// alongside the recommendation slots. Upgrades use the saved order instead.
func defaultListRows(key core.PageKey, template []templateRow) []core.Row {
	page := core.RowPage{Key: key, Rows: starterRows(key, template)}
	convertPageSlots(&page)
	for i := range template {
		if template[i].kind == KindRecentlyAdded {
			page.Rows[i].Source = core.RowSource{Kind: KindRecentlyAdded}
		}
	}
	return page.Rows
}
