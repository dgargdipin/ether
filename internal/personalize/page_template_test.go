package personalize

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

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
	if !p.ListOrder || p.Rows[0].Source.Kind != KindContinue {
		t.Fatalf("want Continue Watching at the start of the list: %+v", p)
	}
	ids := map[string]bool{}
	slots := 0
	for _, row := range p.Rows {
		if row.Placement.Mode != core.PlacementAuto || row.Placement.Position != 0 || row.Source.Kind == KindFeaturedBanner || ids[row.ID] {
			t.Fatalf("unexpected row: %+v", row)
		}
		ids[row.ID] = true
		if row.Source.Kind == KindPickedByEther {
			slots++
		}
	}
	if slots < 4 {
		t.Fatalf("expected several suggestions, got %d", slots)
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
	if !movies[KindPickedByEther] || !movies[KindRecentlyAdded] || movies[KindUpNext] {
		t.Fatalf("movies template = %v", movies)
	}
	shows := kinds(core.LibraryPage(2, "recommended"))
	if !shows[KindPickedByEther] || !shows[KindUpNext] || !shows[KindRecentlyAdded] {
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
