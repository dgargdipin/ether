package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
)

func TestLibraryPreviewMatchesVelaRowSnapshot(t *testing.T) {
	for _, media := range []core.MediaType{core.TypeMovie, core.TypeShow} {
		t.Run(string(media), func(t *testing.T) { checkLibraryPreviewMatchesVela(t, media, false) })
	}
}

func TestUnsavedTVLibraryPreviewMatchesVela(t *testing.T) {
	checkLibraryPreviewMatchesVela(t, core.TypeShow, true)
}

func checkLibraryPreviewMatchesVela(t *testing.T, media core.MediaType, useDefault bool) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, time.November, 20, 20, 0, 0, 0, time.Local)
	source := parityRowCandidates{library: []frontend.Row{
		{ID: "library.recent.1", Kind: "recently-added", Title: "Recently Added", Purpose: frontend.RowRecentlyAdded,
			Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &core.Title{Key: core.MovieKey(11), Type: core.TypeMovie, Title: "Newest movie"}}}},
		{ID: "movie.inprogress.1", Kind: "continue-watching", Title: "Continue Watching", Purpose: frontend.RowContinue,
			Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &core.Title{Key: core.MovieKey(12), Type: core.TypeMovie, Title: "Unfinished movie"}}}},
	},
	}
	id := 1
	if media == core.TypeShow {
		id = 2
		episodes := make([]frontend.RowEntry, 0, 5)
		for i := 1; i <= 5; i++ {
			title := core.Title{Key: core.EpisodeKey(30, 1, i), Type: core.TypeEpisode, Title: "In progress"}
			episodes = append(episodes, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &title})
		}
		if !useDefault {
			source.home = []frontend.Row{{ID: "home.continue", Kind: "continue-watching", Title: "Continue Watching", Purpose: frontend.RowContinue, Entries: episodes}}
		}
		upNext := []frontend.RowEntry{}
		for i := 1; i <= 3; i++ {
			title := core.Title{Key: core.EpisodeKey(31, 1, i), Type: core.TypeEpisode, Title: "Next up"}
			upNext = append(upNext, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &title})
		}
		source.library = []frontend.Row{
			{ID: "tv.trending@2", Kind: "trending", Title: "Trending", Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: &core.Title{Key: core.ShowKey(33), Type: core.TypeShow, Title: "Trending show"}}}},
			{ID: "tv.inprogress.2", Kind: "continue-watching", Title: "Continue Watching", Purpose: frontend.RowContinue, Entries: episodes},
			{ID: "tv.ondeck@2", Kind: "up-next", Title: "Up Next", Purpose: frontend.RowNextUp, Entries: upNext},
		}
	}
	libraries := []experience.Library{{ID: id, Type: media}}
	vis := experienceVisibility(a.safety, a.catalog.CachedGet, nil, nil, libraries)
	active := func(context.Context, *core.User) bool { return true }
	rowService, err := experience.NewRowsService(experience.RowServiceDeps{
		Source: source, Visibility: vis, Receipts: a.frontends.velaExperience.receipts, RankedSource: true,
		Active:     active,
		AllowRow:   func(context.Context, *core.User, frontend.Row) bool { return true },
		AllowEntry: func(context.Context, *core.User, frontend.RowEntry) bool { return true },
		Situation: func(ctx context.Context, _ frontend.RowRequest) (core.HomeSituation, error) {
			return ctx.Value(experienceSituationKey{}).(core.HomeSituation), nil
		},
		Layout: func(ctx context.Context, req frontend.RowRequest, rows []frontend.Row) ([]frontend.Row, error) {
			sit := ctx.Value(experienceSituationKey{}).(core.HomeSituation)
			return experience.LayoutRows(ctx, a.personalize, libraries, req, sit, rows)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	service, err := experience.NewService(experience.ServiceDeps{
		Protocol: "vela", Active: a.users.ActiveUser,
		Get: func(ctx context.Context, _ *core.User, key core.RatingKey) (*core.Title, error) {
			return a.catalog.CachedGet(ctx, key)
		},
		Children: func(ctx context.Context, _ *core.User, key core.RatingKey) ([]core.Title, error) {
			return a.catalog.Children(ctx, key)
		},
		State: a.state, Rows: rowService, Visibility: vis, Search: experience.Search{Catalog: a.catalog.Search},
	})
	if err != nil {
		t.Fatal(err)
	}
	a.frontends.velaExperience = &surfaceExperience{Service: service, active: a.users.ActiveUser, protocol: "vela"}
	key := core.LibraryPage(core.LibraryID(id), "recommended")
	page := core.RowPage{Key: key, Length: core.PageLength{Rows: 2}, Rows: []core.Row{
		{ID: "raaaaaaaa", Source: core.RowSource{Kind: "recently-added"},
			Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1}},
		{ID: "rbbbbbbbb", Source: core.RowSource{Kind: "continue-watching"},
			Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 2}},
	}}
	if media == core.TypeShow {
		page.Rows[0].Source.Kind = "continue-watching"
		page.Rows[1].Source.Kind = "up-next"
		page.Rows = append(page.Rows, core.Row{ID: "rcccccccc", Source: core.RowSource{Kind: "trending"}, Placement: core.RowPlacement{Mode: core.PlacementAuto}})
	}
	var defaultRows []core.Row
	if useDefault {
		doc, err := a.personalize.PageDocument(ctx, key)
		if err != nil || doc.Saved || len(doc.Page.Rows) != 20 {
			t.Fatalf("expected the unsaved 20-row TV template: %+v, %v", doc, err)
		}
		defaultRows = doc.Page.Rows
	} else if _, err := a.personalize.SavePage(ctx, page); err != nil {
		t.Fatal(err)
	}
	exp := a.frontends.velaExperience
	req := frontend.RowRequest{Viewer: viewer, Placement: frontend.PlacementLibrary, ViewID: strconv.Itoa(id),
		Device: frontend.Device{ID: "real-web-device", Product: "Vela", Platform: "Web"}, Limit: 50}
	sit := situationFor(req)
	sit.Now, sit.Daypart, sit.Weekend = at, core.DaypartAt(at), core.IsWeekend(at)
	rows, err := exp.Service.SnapshotRows(rowSnapshotContext(exp.NoProviderWait(ctx), sit), req)
	if err != nil {
		t.Fatal(err)
	}
	preview, err := a.personalize.PreviewPage(ctx, viewer, key, core.PagePreviewRequest{Device: core.DeviceWeb, At: at, Count: 50})
	if err != nil {
		t.Fatal(err)
	}
	if media == core.TypeShow && !useDefault {
		ghost := slices.IndexFunc(preview.Rows, func(r core.HomeRow) bool { return r.RowID == page.Rows[0].ID })
		if ghost == -1 || !preview.Rows[ghost].Ghost || preview.Rows[ghost].EmptyReason != "home-overlap" || preview.Rows[ghost].EmptyCount != 5 {
			t.Fatalf("expected Home overlap for all five Continue Watching titles: %+v", preview.Rows)
		}
		if len(rows) == 0 || rows[0].Layout.Present.RowID != page.Rows[1].ID || len(rows[0].Entries) != 3 {
			t.Fatalf("expected fixed Up Next with three episodes before Trending: %+v", rows)
		}
		drawer, err := a.personalize.PreviewPageRow(ctx, viewer, key, core.RowPreviewRequest{
			Page: &page, Row: page.Rows[0], Device: core.DeviceWeb, At: at,
		})
		if err != nil || len(drawer.Rows) != 1 || drawer.Rows[0].EmptyReason != "home-overlap" {
			t.Fatalf("Content preview = %+v, %v", drawer, err)
		}
	}
	shown := slices.DeleteFunc(preview.Rows, func(row core.HomeRow) bool { return row.Ghost || row.PageFull })
	if useDefault {
		if len(rows) < 2 || rows[0].Purpose != frontend.RowContinue || len(rows[0].Entries) != 5 {
			t.Fatalf("expected Continue Watching with five titles and additional rows on the default TV page: %+v", rows)
		}
		for _, row := range shown {
			if !slices.ContainsFunc(defaultRows, func(base core.Row) bool { return base.ID == row.RowID }) {
				t.Errorf("visible row %s (%s) is missing from the default TV editor", row.HubID, row.RowID)
			}
		}
	} else if len(rows) != 2 {
		t.Fatalf("Vela rows = %d, expected both fixture rows", len(rows))
	}
	if len(shown) != len(rows) {
		for _, row := range shown {
			t.Logf("Visible preview: %s (%s) with %d titles", row.HubID, row.RowID, len(row.Items))
		}
		for _, row := range rows {
			t.Logf("Vela: %s (%s) with %d titles", row.ID, row.Layout.Present.RowID, len(row.Entries))
		}
		t.Fatalf("visible preview rows = %d, Vela rows = %d", len(shown), len(rows))
	}
	for i, row := range rows {
		want := make([]core.RatingKey, 0, len(row.Entries))
		for _, entry := range row.Entries {
			if entry.Title != nil {
				want = append(want, entry.Title.Key)
			}
		}
		got := make([]core.RatingKey, 0, len(shown[i].Items))
		for _, item := range shown[i].Items {
			got = append(got, item.Key)
		}
		if shown[i].HubID != row.ID || shown[i].RowID != row.Layout.Present.RowID || shown[i].Title != row.Title || !slices.Equal(got, want) {
			t.Fatalf("row %d preview = %s/%s %q %v; Vela = %s/%s %q %v", i, shown[i].HubID, shown[i].RowID, shown[i].Title, got, row.ID, row.Layout.Present.RowID, row.Title, want)
		}
		t.Logf("row %d: %s (%d titles in the same order)", i+1, row.Title, len(want))
	}
}

type parityRowCandidates struct {
	home, library []frontend.Row
}

func (rows parityRowCandidates) Rows(_ context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
	if req.Placement == frontend.PlacementHome {
		return cloneHomeRows(rows.home), nil
	}
	return cloneHomeRows(rows.library), nil
}

func TestVelaFirstLibraryVisitMatchesPreviewAcrossModelPublication(t *testing.T) {
	ctx := t.Context()
	at := time.Date(2026, time.December, 5, 20, 0, 10, 0, time.Local)
	a := setupTestAppConfigured(t, true, Options{fixtureNow: func() time.Time { return at }}, func(cfg *config.Config) {
		cfg.Catalog.TMDBDisabled = true
	})
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a.catalog.FreezeCacheMinute()
	seed := func(start int64, votes int) {
		t.Helper()
		for n := start; n < start+24; n++ {
			runtime := 90 * time.Minute
			if (n-start)%2 == 1 {
				runtime = 120 * time.Minute
			}
			title := core.Title{Key: core.MovieKey(n), Type: core.TypeMovie, IDs: core.IDs{TMDB: n},
				Title: fmt.Sprintf("Test movie %d", n), Year: 2000, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
				Runtime: runtime, Genres: []string{"Comedy"}, Rating: 9.5, VoteCount: votes, Popularity: float64(votes), PosterPath: "/poster.jpg"}
			if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	seed(1, 5000)
	if err := a.personalize.Rebuild(ctx, viewer); err != nil {
		t.Fatal(err)
	}
	key := core.LibraryPage(core.LibraryMovies, "recommended")
	if _, err := a.personalize.SavePage(ctx, core.RowPage{Key: key, Length: core.PageLength{Rows: 2}, Rows: []core.Row{
		{ID: "raaaaaaaa", Name: "Top rated movies", Source: core.RowSource{Kind: "top-rated"}, Look: core.RowLook{KeepWhole: true}, Placement: core.RowPlacement{Mode: core.PlacementAuto}},
		{ID: "rbbbbbbbb", Name: "Quick movies", Source: core.RowSource{Kind: "short-on-time"}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1}},
	}}); err != nil {
		t.Fatal(err)
	}
	preview, err := a.personalize.PreviewPage(ctx, viewer, key, core.PagePreviewRequest{Device: core.DeviceWeb, At: at, Count: 12})
	if err != nil {
		t.Fatal(err)
	}
	shown := slices.DeleteFunc(preview.Rows, func(row core.HomeRow) bool { return row.Hidden || row.Ghost || row.PageFull })
	if len(shown) != 2 || len(shown[0].Items) == 0 || len(shown[1].Items) == 0 || preview.PersonalPicksPendingFor != "" {
		for _, row := range preview.Rows {
			t.Logf("%s (%s): %d items, %s", row.Title, row.RowID, len(row.Items), row.HiddenReason)
		}
		t.Fatalf("warm preview: %d populated rows, pending for %q", len(shown), preview.PersonalPicksPendingFor)
	}
	previewRevision := a.personalize.VelaListingRevision(viewer.ID, at)
	seed(101, 50000)
	if err := a.personalize.Rebuild(ctx, viewer); err != nil {
		t.Fatal(err)
	}

	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	device := core.Device{ID: "fresh-vela-web", Product: "Vela", Platform: "Web"}
	credential, err := grants.Issue(ctx, viewer.ID, nil, "vela", device)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := (vela.Frontend{DB: a.db, ReplayKey: make([]byte, 32)}).Mount(ctx, frontend.Host{
		Experience: a.frontends.velaExperience, Identity: surfaceIdentity{surface: "vela", grants: grants}, Sessions: frontendtest.Sessions{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/vela/v0/libraries/1/rows", nil).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer "+credential)
	req.Header.Set("X-Vela-Device-Id", device.ID)
	req.Header.Set("X-Vela-Platform", device.Platform)
	rec := httptest.NewRecorder()
	inst.Handler().ServeHTTP(rec, req)
	var body struct {
		Items []struct {
			Key, Name string
			Items     []struct{ Title struct{ Name string } }
		}
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
		t.Fatalf("first Vela visit: %d %s", rec.Code, rec.Body)
	}
	if len(body.Items) != len(shown) {
		t.Fatalf("first visit returned %d rows, preview showed %d", len(body.Items), len(shown))
	}
	for n, got := range body.Items {
		want := shown[n]
		var titles, wantTitles []string
		for _, item := range got.Items[:min(len(got.Items), len(want.Items))] {
			titles = append(titles, item.Title.Name)
		}
		for _, item := range want.Items {
			wantTitles = append(wantTitles, item.Title)
		}
		if got.Key != want.RowID || got.Name != want.Title || !slices.Equal(titles, wantTitles) {
			t.Errorf("row %d: first visit %s %q %v, preview %s %q %v", n, got.Key, got.Name, titles, want.RowID, want.Title, wantTitles)
		}
	}
	if got := a.personalize.VelaListingRevision(viewer.ID, at); got != previewRevision {
		t.Errorf("first visit model revision = %s, preview = %s", got, previewRevision)
	}
}
