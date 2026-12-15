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
			{ID: "tv.trending@2", Kind: "trending", Title: "Trending", Entries: []frontend.RowEntry{
				{Kind: frontend.RowEntryTitle, Title: &core.Title{Key: core.ShowKey(33), Type: core.TypeShow, Title: "Trending first"}},
				{Kind: frontend.RowEntryTitle, Title: &core.Title{Key: core.ShowKey(35), Type: core.TypeShow, Title: "Trending second"}},
				{Kind: frontend.RowEntryTitle, Title: &core.Title{Key: core.ShowKey(34), Type: core.TypeShow, Title: "Trending third"}},
			}},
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
	a.frontends.designerExperience.rowCandidates = rowService
	a.frontends.velaExperience = &surfaceExperience{Service: service, active: a.users.ActiveUser, protocol: "vela", rowCandidates: rowService}
	key := core.LibraryPage(core.LibraryID(id), "recommended")
	page := core.RowPage{Key: key, Rows: []core.Row{
		{ID: "raaaaaaaa", Source: core.RowSource{Kind: "recently-added"},
			Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1}},
		{ID: "rbbbbbbbb", Source: core.RowSource{Kind: "continue-watching"},
			Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 2}},
	}}
	if media == core.TypeShow {
		page.ListOrder = true
		page.Rows[0].Source.Kind = "continue-watching"
		page.Rows[1].Source.Kind = "up-next"
		page.Rows = append(page.Rows, core.Row{ID: "rcccccccc", Source: core.RowSource{Kind: "picked-by-ether"}, Placement: core.RowPlacement{Mode: core.PlacementAuto}})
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
	preview, err := a.personalize.PreviewPage(ctx, viewer, key, core.PagePreviewRequest{At: at, Count: 50})
	if err != nil {
		t.Fatal(err)
	}
	if media == core.TypeShow && !useDefault {
		resume := slices.IndexFunc(preview.Rows, func(r core.HomeRow) bool { return r.RowID == page.Rows[0].ID })
		if resume == -1 || preview.Rows[resume].Ghost || len(preview.Rows[resume].Items) != 5 {
			t.Fatalf("expected all five Continue Watching titles in the library preview: %+v", preview.Rows)
		}
		if len(rows) < 2 || rows[0].Layout.Present.RowID != page.Rows[0].ID || len(rows[0].Entries) != 5 ||
			rows[1].Layout.Present.RowID != page.Rows[1].ID || len(rows[1].Entries) != 3 {
			t.Fatalf("expected Continue Watching and Up Next with all their titles: %+v", rows)
		}
		drawer, err := a.personalize.PreviewPageRow(ctx, viewer, key, core.RowPreviewRequest{
			Page: &page, Row: page.Rows[0], At: at,
		})
		if err != nil || len(drawer.Rows) != 1 || len(drawer.Rows[0].Items) != 5 {
			t.Fatalf("Content preview = %+v, %v", drawer, err)
		}
	}
	shown := slices.DeleteFunc(preview.Rows, func(row core.HomeRow) bool { return row.Ghost })
	if useDefault {
		if len(rows) < 2 || rows[0].Purpose != frontend.RowContinue || len(rows[0].Entries) != 5 {
			t.Fatalf("expected Continue Watching with five titles and additional rows on the default TV page: %+v", rows)
		}
		for _, row := range shown {
			if !slices.ContainsFunc(defaultRows, func(base core.Row) bool { return base.ID == row.RowID }) {
				t.Errorf("visible row %s (%s) is missing from the default TV editor", row.HubID, row.RowID)
			}
		}
	} else if len(rows) != len(page.Rows) {
		t.Fatalf("Vela rows = %d, expected every fixture row (%d)", len(rows), len(page.Rows))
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

func TestFirstLibraryVisitMatchesPreviewAcrossModelPublication(t *testing.T) {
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
		genres := []string{"Comedy", "Animation", "Action", "Drama", "Horror", "Fantasy"}
		for n := start; n < start+96; n++ {
			runtime := 90 * time.Minute
			if (n-start)%2 == 1 {
				runtime = 120 * time.Minute
			}
			title := core.Title{Key: core.MovieKey(n), Type: core.TypeMovie, IDs: core.IDs{TMDB: n},
				Title: fmt.Sprintf("Test movie %d", n), Year: 2000, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC),
				Runtime: runtime, Genres: []string{genres[(n-start)%int64(len(genres))]}, Rating: 9.5, VoteCount: votes, Popularity: float64(votes), PosterPath: "/poster.jpg"}
			if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
				t.Fatal(err)
			}
		}
		// Publish the seeded rank windows before building the preview model.
		// Startup may have built its first rank from a partially seeded catalogue.
		if _, err := a.catalog.RebuildRank(ctx); err != nil {
			t.Fatal(err)
		}
	}
	seed(1, 5000)
	if err := a.personalize.Rebuild(ctx, viewer); err != nil {
		t.Fatal(err)
	}
	key := core.LibraryPage(core.LibraryMovies, "recommended")
	skipHome := false
	library := core.RowPage{Key: key, ListOrder: true, SkipHome: &skipHome, Rows: []core.Row{
		{ID: "rbbbbbbbb", Name: "Quick movies", Source: core.RowSource{Kind: "short-on-time"}, Placement: core.RowPlacement{Mode: core.PlacementAuto}},
		{ID: "raaaaaaaa", Name: "Top rated movies", Source: core.RowSource{Kind: "top-rated"}, Placement: core.RowPlacement{Mode: core.PlacementAuto}},
	}}
	for range 15 {
		library.Rows = append(library.Rows, core.Row{Source: core.RowSource{Kind: "picked-by-ether"}, Placement: core.RowPlacement{Mode: core.PlacementAuto}})
	}
	if _, err := a.personalize.SavePage(ctx, library); err != nil {
		t.Fatal(err)
	}
	// Home and the library have independent Designer pages. Put the same
	// automatic slots on both and verify their own order across clients.
	home := core.RowPage{Key: core.PageHome, ListOrder: true}
	for range 17 {
		home.Rows = append(home.Rows, core.Row{Source: core.RowSource{Kind: "picked-by-ether"}, Placement: core.RowPlacement{Mode: core.PlacementAuto}})
	}
	if _, err := a.personalize.SavePage(ctx, home); err != nil {
		t.Fatal(err)
	}
	homePreview, err := a.personalize.PreviewPage(ctx, viewer, core.PageHome, core.PagePreviewRequest{At: at, Count: 12})
	if err != nil {
		t.Fatal(err)
	}
	preview, err := a.personalize.PreviewPage(ctx, viewer, key, core.PagePreviewRequest{At: at, Count: 12})
	if err != nil {
		t.Fatal(err)
	}
	shown := slices.DeleteFunc(preview.Rows, func(row core.HomeRow) bool { return row.Hidden || row.Ghost })
	if len(shown) < 3 || len(shown[0].Items) == 0 || len(shown[1].Items) == 0 || preview.PersonalPicksPendingFor != "" {
		for _, row := range preview.Rows {
			t.Logf("%s (%s): %d items, %s", row.Title, row.RowID, len(row.Items), row.HiddenReason)
		}
		t.Fatalf("warm preview: %d populated rows, pending for %q", len(shown), preview.PersonalPicksPendingFor)
	}
	previewRevision := a.personalize.PageListingRevision(viewer.ID, at)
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
	for _, page := range []struct {
		path, view string
		placement  frontend.Placement
		preview    []core.HomeRow
	}{
		{"/hubs/sections/1?count=20", "1", frontend.PlacementLibrary, shown},
		{"/hubs?count=20", "", frontend.PlacementHome, homePreview.Rows},
	} {
		var want []string
		for _, row := range page.preview {
			if !row.Hidden && !row.Ghost {
				want = append(want, row.HubID)
			}
		}
		if len(want) == 0 {
			t.Fatalf("%s: fixture produced no preview rows", page.path)
		}
		plexReq := httptest.NewRequest(http.MethodGet, page.path, nil).WithContext(ctx)
		plexReq.Header.Set("X-Plex-Token", "test-owner")
		plexReq.Header.Set("X-Plex-Product", "Plex Web")
		plexReq.Header.Set("Accept", "application/json")
		plexRec := httptest.NewRecorder()
		a.Handler().ServeHTTP(plexRec, plexReq)
		var plexBody struct {
			MediaContainer struct {
				Hub []struct{ HubIdentifier string }
			}
		}
		if plexRec.Code != http.StatusOK || json.Unmarshal(plexRec.Body.Bytes(), &plexBody) != nil {
			t.Fatalf("%s: %d %s", page.path, plexRec.Code, plexRec.Body)
		}
		var plexIDs []string
		for _, row := range plexBody.MediaContainer.Hub {
			plexIDs = append(plexIDs, row.HubIdentifier)
		}
		if !slices.Equal(plexIDs, want) {
			t.Errorf("%s IDs = %v, preview = %v", page.path, plexIDs, want)
		}
		for _, protocol := range []core.Protocol{"jellyfin", "emby", "vela"} {
			exp, err := a.newSurfaceExperience(protocol)
			if err != nil {
				t.Fatal(err)
			}
			rows, err := exp.Rows(ctx, frontend.RowRequest{Viewer: viewer, Device: core.Device{ID: "parity", Platform: "Web"}, Placement: page.placement, ViewID: page.view, Limit: 50})
			if err != nil {
				t.Fatal(err)
			}
			var ids []string
			for _, row := range rows {
				ids = append(ids, row.ID)
			}
			if !slices.Equal(ids, want) {
				t.Errorf("%s %s IDs = %v, preview = %v", protocol, page.path, ids, want)
			}
		}
	}
	if got := a.personalize.PageListingRevision(viewer.ID, at); got != previewRevision {
		t.Errorf("first visit model revision = %s, preview = %s", got, previewRevision)
	}
}

func TestHomePreviewUsesVelaActivityAndLiveRows(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	episode := func(show int64, number int) frontend.RowEntry {
		title := core.Title{Key: core.EpisodeKey(show, 1, number), Type: core.TypeEpisode}
		return frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &title}
	}
	cw := []frontend.RowEntry{episode(1, 1), episode(2, 1), episode(3, 1), episode(4, 1), episode(5, 1)}
	next := []frontend.RowEntry{cw[0], episode(2, 2), cw[4], episode(6, 1), episode(7, 1)}
	live := &frontend.RowLiveChannel{ID: "news", Name: "News"}
	source := parityRowCandidates{home: []frontend.Row{
		{ID: "home.continue", Kind: "continue-watching", Title: "Continue Watching", Purpose: frontend.RowContinue, Entries: cw},
		{ID: "home.ondeck", Kind: "up-next", Title: "Up Next", Purpose: frontend.RowNextUp, Entries: next},
		{ID: "live", Kind: "live", Title: "On Now", Purpose: frontend.RowLive,
			Entries: []frontend.RowEntry{{Kind: frontend.RowEntryLiveChannel, LiveChannel: live}}},
	}}
	exp := a.frontends.velaExperience
	rowService, err := experience.NewRowsService(experience.RowServiceDeps{
		Source: source, Receipts: exp.receipts, RankedSource: true,
		Visibility: experienceVisibility(a.safety, a.catalog.CachedGet, nil, nil, a.configuredLibraries()),
		Active:     func(context.Context, *core.User) bool { return true },
		AllowRow:   func(context.Context, *core.User, frontend.Row) bool { return true },
		AllowEntry: func(context.Context, *core.User, frontend.RowEntry) bool { return true },
		Situation: func(ctx context.Context, _ frontend.RowRequest) (core.HomeSituation, error) {
			return ctx.Value(experienceSituationKey{}).(core.HomeSituation), nil
		},
		Layout: func(ctx context.Context, req frontend.RowRequest, rows []frontend.Row) ([]frontend.Row, error) {
			sit := ctx.Value(experienceSituationKey{}).(core.HomeSituation)
			sit.Protocol = "vela"
			return experience.LayoutRows(ctx, a.personalize, nil, req, sit, rows)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	a.frontends.designerExperience.rowCandidates = rowService
	page := core.RowPage{Key: core.PageHome, ListOrder: true, Rows: []core.Row{
		{ID: "raaaaaaaa", Source: core.RowSource{Kind: "continue-watching"}, Placement: core.RowPlacement{Mode: core.PlacementAuto}},
		{ID: "rbbbbbbbb", Source: core.RowSource{Kind: "up-next"}, Placement: core.RowPlacement{Mode: core.PlacementAuto}},
		{ID: "rcccccccc", Source: core.RowSource{Kind: "live"}, Placement: core.RowPlacement{Mode: core.PlacementAuto}},
	}}
	if _, err := a.personalize.SavePage(ctx, page); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, time.November, 21, 20, 0, 0, 0, time.Local)
	req := frontend.RowRequest{Viewer: viewer, Placement: frontend.PlacementHome, Device: frontend.Device{ID: "client", Product: "Vela", Platform: "tvOS"}, Limit: 50}
	client, err := snapshotRowCandidates(ctx, rowService, req, situationAt(req, at), "vela")
	if err != nil || len(client) != 3 || len(client[1].Entries) != len(next) {
		t.Fatalf("Vela snapshot = %+v, %v", client, err)
	}
	preview, err := a.personalize.PreviewPage(ctx, viewer, core.PageHome, core.PagePreviewRequest{At: at, Count: 4})
	if err != nil {
		t.Fatal(err)
	}
	shown := slices.DeleteFunc(preview.Rows, func(r core.HomeRow) bool { return r.Hidden })
	if len(shown) != 3 || len(shown[0].Items) != 4 || len(shown[1].Items) != 4 || len(shown[2].Items) != 1 {
		t.Fatalf("expected three populated preview rows: %+v", shown)
	}
	for i, title := range shown[1].Items {
		if want := client[1].Entries[i].Title.Key; title.Key != want {
			t.Errorf("Up Next item %d = %s, want %s", i, title.Key, want)
		}
	}
	if got := shown[2].Items[0].Title; got != client[2].Entries[0].LiveChannel.Name {
		t.Errorf("live preview title = %q", got)
	}
}
