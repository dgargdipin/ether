package personalize

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// The Home template puts the banner above the shelves and pins Continue
// Watching in the first shelf position.
func templateHarness(t *testing.T) *harness {
	caps := []string{core.CapCharts, core.CapTaste, core.CapProgress, core.CapAdded, core.CapReleased, core.CapPopularity, core.CapCatalogue}
	return newHarness(t, func(o *Options) {
		o.PageLibraries = func(context.Context) []core.PageLibrary {
			return []core.PageLibrary{
				{ID: 1, Name: "Movies", MediaType: core.TypeMovie, Experience: "watch", Caps: append([]string{core.CapMovies}, caps...)},
				{ID: 2, Name: "TV Shows", MediaType: core.TypeShow, Experience: "watch", Caps: append([]string{core.CapEpisodes}, caps...)},
				{ID: 9, Name: "Music", Experience: "listen", Plugin: "Music", Caps: []string{core.CapShelves}},
			}
		}
	})
}

func TestTemplatePageHome(t *testing.T) {
	h := templateHarness(t)
	p, err := h.e.TemplatePage(context.Background(), core.PageHome)
	if err != nil {
		t.Fatal(err)
	}

	if len(p.Rows) < 8 {
		t.Fatalf("only %d default rows: %+v", len(p.Rows), p.Rows)
	}
	banner := p.Rows[0]
	if banner.Source.Kind != KindFeaturedBanner || banner.Placement.Mode != core.PlacementAuto || banner.Placement.Position != 0 {
		t.Fatalf("banner = %+v, want Featured banner above the shelves", banner)
	}
	first := p.Rows[1]
	if first.Source.Kind != KindContinue || first.Placement.Mode != core.PlacementPinned || first.Placement.Position != 1 {
		t.Fatalf("first shelf = %+v, want Continue Watching pinned #1", first)
	}
	names := map[string]bool{}
	ids := map[string]bool{banner.ID: true, first.ID: true}
	for _, r := range p.Rows[2:] {
		if r.Placement.Mode != core.PlacementAuto && r.Source.Kind != SourceSurface {
			t.Errorf("%s is %s, want auto", r.Source.Kind, r.Placement.Mode)
		}
		if ids[r.ID] {
			t.Errorf("duplicate row id %s", r.ID)
		}
		ids[r.ID] = true
		names[r.Name] = true
	}
	if !names["Trending This Week"] {
		t.Fatalf("Trending This Week missing: %v", names)
	}
	// The template is a valid page: it saves as is.
	if _, err := h.e.SavePage(context.Background(), p); err != nil {
		t.Fatalf("template doesn't save: %v", err)
	}
}

// Movies and TV Shows get their own lenses; series rows stay off Movies.
func TestTemplatePageLibraries(t *testing.T) {
	h := templateHarness(t)
	kinds := func(key core.PageKey) map[string]bool {
		p, err := h.e.TemplatePage(context.Background(), key)
		if err != nil {
			t.Fatal(err)
		}

		out := map[string]bool{}
		for _, r := range p.Rows {
			out[r.Source.Kind] = true
		}
		return out
	}
	movies := kinds(core.LibraryPage(1, "recommended"))
	if !movies[KindPerson] || !movies[KindTopRated] || movies[KindNewSeasons] {
		t.Fatalf("movies template = %v", movies)
	}
	shows := kinds(core.LibraryPage(2, "recommended"))
	if !shows[KindNewSeasons] || !shows[KindBinge] || shows[KindEra] {
		t.Fatalf("shows template = %v", shows)
	}
}

// A plugin library or an other library has sensible defaults.
func TestTemplatePageOtherLibraries(t *testing.T) {
	h := templateHarness(t)
	for _, key := range []core.PageKey{core.LibraryPage(9, "home"), core.LibraryPage(99, "recommended")} {
		p, err := h.e.TemplatePage(context.Background(), key)
		if err != nil {
			t.Fatal(err)
		}
		want := 0
		if key == core.LibraryPage(99, "recommended") {
			want = 2
		}
		if len(p.Rows) != want {
			t.Fatalf("%s = %d rows; want its default", key, len(p.Rows))
		}
	}
}

// Loading the new starters preserves existing saved rows.
func TestTemplatePageLeavesPagesAlone(t *testing.T) {
	h := templateHarness(t)
	ctx := context.Background()
	movies := core.LibraryPage(1, "recommended")
	if p, saved := h.e.Page(ctx, movies); saved || len(p.Rows) == 0 {
		t.Fatalf("unsaved page = saved %v, %d rows; want explicit starter rows", saved, len(p.Rows))
	}
	hidden := prow(KindTrending, core.PlacementAuto, 0)
	page := rpage(core.PageHome, hidden)

	mustSavePage(t, h.e, page)
	before, _ := h.e.Page(ctx, core.PageHome)
	for _, key := range []core.PageKey{core.PageHome, movies} {
		if _, err := h.e.TemplatePage(ctx, key); err != nil {
			t.Fatal(err)
		}
	}
	after, saved := h.e.Page(ctx, core.PageHome)
	if !saved || after.Revision != before.Revision || len(after.Rows) != 1 || after.Rows[0].Placement.Mode != core.PlacementAuto {
		t.Fatalf("saved page changed: %+v", after)
	}
	if _, saved := h.e.Page(ctx, movies); saved {
		t.Fatal("asking for the default rows saved the page")
	}
}
