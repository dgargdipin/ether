package personalize

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func libraryTagFixture(t *testing.T) (*harness, *userModel) {
	t.Helper()
	h := newHarness(t, func(o *Options) {
		o.PageLibraries = func(context.Context) []core.PageLibrary {
			return []core.PageLibrary{
				{ID: 1, Name: "Movies", MediaType: core.TypeMovie, Experience: "watch", Caps: []string{core.CapCharts, core.CapTaste, core.CapMovies}},
				{ID: 2, Name: "TV Shows", MediaType: core.TypeShow, Experience: "watch", Caps: []string{core.CapCharts, core.CapTaste, core.CapEpisodes}},
			}
		}
	})
	var items []candItem
	for i := 0; i < 6; i++ {
		if i%2 == 0 {
			items = append(items, candItem{t: core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie, Genres: []string{"Drama"}}})
		} else {
			items = append(items, candItem{t: core.Title{Key: core.ShowKey(int64(i + 1)), Type: core.TypeShow, Genres: []string{"Drama"}}})
		}
	}
	top10 := testRow(KindTop10, "top10", items)
	top10.title = "Top 10 for You"
	top10.typed = splitTyped(items, 10)
	return h, emptyModel(top10)
}

func TestPerLibraryHomeTop10ExpandsLibraryTag(t *testing.T) {
	h, model := libraryTagFixture(t)
	row := prow(KindTop10, core.PlacementPinned, 1)
	row.Name = "Top 10 {library}"
	row.Scope = core.RowScope{PerLibrary: true}

	pl := h.e.compilePlan(t.Context(), rpage(core.PageHome, row), true, 1)
	got := h.e.pageRows(t.Context(), pl, model, nil, &core.User{ID: 1}, "")
	if len(got) != 2 {
		t.Fatalf("pageRows returned %d rows, want 2: %+v", len(got), got)
	}
	if got[0].id != row.ID+"@1" || got[0].title != "Top 10 Movies" {
		t.Fatalf("first per-library row = (%q, %q), want (%q, %q)", got[0].id, got[0].title, row.ID+"@1", "Top 10 Movies")
	}
	if got[1].id != row.ID+"@2" || got[1].title != "Top 10 TV Shows" {
		t.Fatalf("second per-library row = (%q, %q), want (%q, %q)", got[1].id, got[1].title, row.ID+"@2", "Top 10 TV Shows")
	}

	served := []core.HomeRow{
		pageServedRow("home."+got[0].id, KindTop10, 3),
		pageServedRow("home."+got[1].id, KindTop10, 3),
	}
	arranged := arrangePage(served, pl, 1, hubContext(testNow, core.DeviceTV), 10)
	if len(arranged) != 2 {
		t.Fatalf("arrangePage returned %d rows, want 2", len(arranged))
	}
	if arranged[0].Title != "Top 10 Movies" || arranged[0].Hub.Title != "Top 10 Movies" {
		t.Fatalf("arranged[0] title = (%q, %q), want Top 10 Movies", arranged[0].Title, arranged[0].Hub.Title)
	}
	if arranged[1].Title != "Top 10 TV Shows" || arranged[1].Hub.Title != "Top 10 TV Shows" {
		t.Fatalf("arranged[1] title = (%q, %q), want Top 10 TV Shows", arranged[1].Title, arranged[1].Hub.Title)
	}
}

func TestSingleLibraryHomeTop10ExpandsLibraryTag(t *testing.T) {
	h, model := libraryTagFixture(t)

	named := prow(KindTop10, core.PlacementPinned, 1)
	named.Name = "Top 10 {library}"
	named.Scope = core.RowScope{Libraries: []core.LibraryID{1}, PerLibrary: false}

	pl := h.e.compilePlan(t.Context(), rpage(core.PageHome, named), true, 1)
	got := h.e.pageRows(t.Context(), pl, model, nil, &core.User{ID: 1}, "")
	if len(got) != 1 || got[0].title != "Top 10 Movies" {
		t.Fatalf("named single-library pageRows = %+v, want single row titled %q", got, "Top 10 Movies")
	}

	served := pageServedRow("home."+named.ID, KindTop10, 3)
	arranged := arrangePage([]core.HomeRow{served}, pl, 1, hubContext(testNow, core.DeviceTV), 10)
	if len(arranged) != 1 || arranged[0].Title != "Top 10 Movies" || arranged[0].Hub.Title != "Top 10 Movies" {
		t.Fatalf("arranged named single-library row = %+v, want title %q", arranged, "Top 10 Movies")
	}

	unnamed := prow(KindTop10, core.PlacementPinned, 1)
	unnamed.Scope = core.RowScope{Libraries: []core.LibraryID{1}, PerLibrary: false}

	plUnnamed := h.e.compilePlan(t.Context(), rpage(core.PageHome, unnamed), true, 1)
	gotUnnamed := h.e.pageRows(t.Context(), plUnnamed, model, nil, &core.User{ID: 1}, "")
	if len(gotUnnamed) != 1 || gotUnnamed[0].title != "Top 10 for You" {
		t.Fatalf("unnamed single-library pageRows = %+v, want default title %q", gotUnnamed, "Top 10 for You")
	}
	if gotUnnamed[0].titleMessage == nil || gotUnnamed[0].titleMessage.Source != "Top 10 for You" {
		t.Fatalf("unnamed single-library titleMessage = %+v, want Label(%q)", gotUnnamed[0].titleMessage, "Top 10 for You")
	}

	// Unnamed single-library prepared home title sources must not get a duplicate library suffix.
	redisc := prow(KindRediscover, core.PlacementPinned, 1)
	redisc.Scope = core.RowScope{Libraries: []core.LibraryID{1}, PerLibrary: false}
	plRedisc := h.e.compilePlan(t.Context(), rpage(core.PageHome, redisc), true, 1)
	hr := core.HomeRow{
		HubID: "home." + redisc.ID,
		Kind:  KindRediscover,
		Title: "Rediscover",
		Hub:   core.Hub{ID: "home." + redisc.ID, Title: "Rediscover"},
	}
	applyRule(&hr, plRedisc.byRow[redisc.ID])
	if hr.Title != "Rediscover" || hr.Hub.Title != "Rediscover" {
		t.Fatalf("unnamed single-library prepared row title = (%q, %q), want %q", hr.Title, hr.Hub.Title, "Rediscover")
	}
}

func TestLibraryPageRowExpandsLibraryTag(t *testing.T) {
	h, model := libraryTagFixture(t)

	// Plain library-page row with custom name expands {library} via applyRule.
	named := prow(KindTop10, core.PlacementPinned, 1)
	named.Name = "Top 10 {library}"
	pl := h.e.compilePlan(t.Context(), rpage(libPage(1), named), true, 1)
	served := pageServedRow("movie.top10", KindTop10, 3)
	served.Title, served.Hub.Title = "Top 10 for You", "Top 10 for You"
	arranged := arrangePage([]core.HomeRow{served}, pl, 1, hubContext(testNow, core.DeviceTV), 10)
	if len(arranged) != 1 || arranged[0].Title != "Top 10 Movies" || arranged[0].Hub.Title != "Top 10 Movies" {
		t.Fatalf("arranged named library-page row = %+v, want %q", arranged, "Top 10 Movies")
	}

	// Derived library-page row with custom name expands {library} in pageRows.
	derivedNamed := prow(KindTop10, core.PlacementPinned, 1)
	derivedNamed.Name = "Top 10 {library}"
	derivedNamed.Source.Params = map[string]string{"genre": "Drama"}
	plDerived := h.e.compilePlan(t.Context(), rpage(libPage(1), derivedNamed), true, 1)
	got := h.e.pageRows(t.Context(), plDerived, model, nil, &core.User{ID: 1}, core.TypeMovie)
	if len(got) != 1 || got[0].title != "Top 10 Movies" {
		t.Fatalf("derived named library-page row = %+v, want %q", got, "Top 10 Movies")
	}

	// Unnamed library-page rows keep their default titles without appending the library name.
	unnamed := prow(KindTop10, core.PlacementPinned, 1)
	plUnnamed := h.e.compilePlan(t.Context(), rpage(libPage(1), unnamed), true, 1)
	servedUnnamed := pageServedRow("movie.top10", KindTop10, 3)
	servedUnnamed.Title, servedUnnamed.Hub.Title = "Top 10 for You", "Top 10 for You"
	arrangedUnnamed := arrangePage([]core.HomeRow{servedUnnamed}, plUnnamed, 1, hubContext(testNow, core.DeviceTV), 10)
	if len(arrangedUnnamed) != 1 || arrangedUnnamed[0].Title != "Top 10 for You" {
		t.Fatalf("arranged unnamed library-page row = %+v, want default title %q", arrangedUnnamed, "Top 10 for You")
	}

	derivedUnnamed := prow(KindTop10, core.PlacementPinned, 1)
	derivedUnnamed.Source.Params = map[string]string{"genre": "Drama"}
	plDerivedUnnamed := h.e.compilePlan(t.Context(), rpage(libPage(1), derivedUnnamed), true, 1)
	gotUnnamed := h.e.pageRows(t.Context(), plDerivedUnnamed, model, nil, &core.User{ID: 1}, core.TypeMovie)
	if len(gotUnnamed) != 1 || gotUnnamed[0].title != "Top 10 for You" {
		t.Fatalf("derived unnamed library-page row = %+v, want default title %q", gotUnnamed, "Top 10 for You")
	}
	if gotUnnamed[0].titleMessage == nil || gotUnnamed[0].titleMessage.Source != "Top 10 for You" {
		t.Fatalf("derived unnamed library-page titleMessage = %+v, want Label(%q)", gotUnnamed[0].titleMessage, "Top 10 for You")
	}
}

func TestPageRowIdentityFillsLibraryTag(t *testing.T) {
	h, _ := libraryTagFixture(t)
	user := &core.User{ID: 1}
	hc := hubContext(testNow, core.DeviceTV)

	cases := []struct {
		name    string
		pageKey core.PageKey
		section core.MediaType
		rowName string
		scope   core.RowScope
		want    string
	}{
		{
			name:    "library page expands library tag",
			pageKey: libPage(1),
			section: core.TypeMovie,
			rowName: "Top 10 {library}",
			want:    "Top 10 Movies",
		},
		{
			name:    "unscoped home strips library tag cleanly",
			pageKey: core.PageHome,
			rowName: "Top 10 {library}",
			want:    "Top 10",
		},
		{
			name:    "unscoped home placeholder only falls back to source title",
			pageKey: core.PageHome,
			rowName: "{library}",
			want:    "Top 10 for You",
		},
		{
			name:    "multi-library home strips library tag cleanly",
			pageKey: core.PageHome,
			rowName: "Top 10 {library}",
			scope:   core.RowScope{Libraries: []core.LibraryID{1, 2}},
			want:    "Top 10",
		},
		{
			name:    "single-library home expands library tag",
			pageKey: core.PageHome,
			rowName: "Top 10 {library}",
			scope:   core.RowScope{Libraries: []core.LibraryID{1}},
			want:    "Top 10 Movies",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			row := prow(KindTop10, core.PlacementPinned, 1)
			row.Name = tc.rowName
			row.Scope = tc.scope
			pl := h.e.compilePlan(t.Context(), rpage(tc.pageKey, row), true, user.ID)
			_, _, got, _ := h.e.pageRowIdentity(pl.rules[0], user, hc, tc.section, pl, nil)
			if got != tc.want {
				t.Fatalf("pageRowIdentity title = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGenTop10TitleMessage(t *testing.T) {
	h := newHarness(t, nil)
	u := core.User{ID: 1}
	sciFiFan(h, u.ID)
	m := h.rebuild(u)

	rows := rowsOfKind(m, KindTop10)
	if len(rows) != 1 {
		t.Fatalf("got %d %s rows, want 1", len(rows), KindTop10)
	}
	r := rows[0]
	if r.title != "Top 10 for You" {
		t.Fatalf("genTop10 title = %q, want %q", r.title, "Top 10 for You")
	}
	if r.titleMessage == nil {
		t.Fatalf("genTop10 titleMessage is nil, want Label(%q)", "Top 10 for You")
	}
	if r.titleMessage.Source != "Top 10 for You" || len(r.titleMessage.Args) != 0 {
		t.Fatalf("genTop10 titleMessage = %+v, want Label(%q)", r.titleMessage, "Top 10 for You")
	}
	if got := r.titleMessage.Render("en", r.title); got != "Top 10 for You" {
		t.Fatalf("genTop10 titleMessage.Render = %q, want %q", got, "Top 10 for You")
	}
}
