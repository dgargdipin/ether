package personalize

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// templateRow is one row of a page's default rows: a source, its
// parameters and an optional name.
type templateRow struct {
	kind   string
	params map[string]string
	name   string
}

// Default rows per surface, in the order they're offered. Continue Watching
// is pinned first; every other row is Auto, so Ether chooses per viewer which
// of them show and where, and the rest wait In rotation.
var (
	trendingNow  = templateRow{kind: KindTrending, params: map[string]string{"window": "day"}, name: "Trending Now"}
	trendingWeek = templateRow{kind: KindTrending, params: map[string]string{"window": "week"}, name: "Trending This Week"}

	homeTemplate = []templateRow{
		{kind: KindContinue}, {kind: KindUpNext}, {kind: KindTop10Today}, trendingNow, trendingWeek,
		{kind: KindTrendingTaste}, {kind: KindTop10}, {kind: KindBecause}, {kind: KindNewThisWeek},
		{kind: KindNewSeasons}, {kind: KindWatchlist}, {kind: KindPopularServer}, {kind: KindHiddenGems},
		{kind: KindCrowd}, {kind: KindComfort}, {kind: KindShortOnTime}, {kind: KindLive},
	}
	moviesTemplate = []templateRow{
		{kind: KindContinue}, trendingNow, trendingWeek, {kind: KindTrendingTaste}, {kind: KindTop10},
		{kind: KindTop10Today}, {kind: KindBecause}, {kind: KindPerson}, {kind: KindShowcase},
		{kind: KindTopRated}, {kind: KindTopGenre}, {kind: KindEra}, {kind: KindHiddenGems}, {kind: KindCrowd},
		{kind: KindOccasion}, {kind: KindRecentlyAdded}, {kind: KindWatchlist}, {kind: KindPopularServer},
	}
	showsTemplate = []templateRow{
		{kind: KindContinue}, {kind: KindUpNext}, {kind: KindNewSeasons}, {kind: KindAiringTaste}, trendingNow,
		trendingWeek, {kind: KindTrendingTaste}, {kind: KindTop10}, {kind: KindBecause}, {kind: KindTopRated},
		{kind: KindBinge}, {kind: KindFinishShow}, {kind: KindStartNew}, {kind: KindLimited},
		{kind: KindHiddenGems}, {kind: KindRecentlyAdded}, {kind: KindWatchlist}, {kind: KindAiringToday},
	}
)

// TemplatePage is a page's default rows: the rows Reset to default puts
// on it. Every row is on the page (Ether adds none of its own), so what
// shows is either in the page's rows or In rotation. A plugin library's
// page keeps its own default (its shelves); so does a page whose library
// has no media type.
func (e *Engine) TemplatePage(ctx context.Context, key core.PageKey) (core.RowPage, error) {
	p := e.defaultPage(ctx, key)
	var rows []templateRow
	switch {
	case key == core.PageHome:
		rows = homeTemplate
	default:
		id, _, ok := key.Library()
		if !ok {
			return p, nil
		}
		lib, found := e.pageLibraryFor(ctx, id)
		if !found || lib.Plugin != "" {
			return p, nil
		}
		switch lib.MediaType {
		case core.TypeMovie:
			rows = moviesTemplate
		case core.TypeShow:
			rows = showsTemplate
		default:
			return p, nil
		}
	}
	sources, err := e.PageSources(ctx, key)
	if err != nil {
		return p, err
	}
	available := map[string]bool{}
	for _, s := range sources.Sources {
		available[s.Kind] = s.Available
	}
	everyone := core.Audience{Mode: core.AudienceEveryone}
	p.Picks = false
	for _, tr := range rows {
		if !available[tr.kind] {
			continue
		}
		place := core.RowPlacement{Mode: core.PlacementAuto, Audience: everyone}
		if tr.kind == KindContinue {
			place = core.RowPlacement{Mode: core.PlacementPinned, Position: 1, Audience: everyone}
		}
		params := map[string]string{}
		for k, v := range tr.params {
			params[k] = v
		}
		p.Rows = append(p.Rows, core.Row{
			ID:        stableRowID(key, "template:"+tr.kind+":"+tr.name),
			Source:    core.RowSource{Kind: tr.kind, Params: params},
			Name:      tr.name,
			Placement: place,
		})
	}
	return e.NormalizePage(ctx, p)
}
