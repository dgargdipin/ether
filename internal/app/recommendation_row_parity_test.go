package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/frontends/silo"
	"github.com/braedonsaunders/ether/internal/frontends/stremio"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/personalize"
)

// TestRecommendationRowParityAcrossFrontends is the executable row contract.
// It saves one non-default Everyone page, changes it for one viewer, saves a
// library Recommended page, and compares every row-capable frontend with the
// same engine method used by POST /ether/api/pages/{key}/preview.
func TestRecommendationRowParityAcrossFrontends(t *testing.T) {
	ctx := t.Context()
	a := setupTestApp(t, true)
	viewer := &core.User{ID: 7701, Username: "shared-viewer"}
	fixed := time.Date(2026, 12, 1, 19, 0, 0, 0, time.UTC)

	entries := func(base int64, label string) []frontend.RowEntry {
		out := make([]frontend.RowEntry, 4)
		for n := range out {
			title := frontend.Title{Key: core.MovieKey(base + int64(n)), Type: core.TypeMovie, Title: fmt.Sprintf("%s item %d", label, n+1)}
			out[n] = frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &title}
		}
		return out
	}
	type candidate struct {
		id, title, kind string
		entries         []frontend.RowEntry
	}
	homeCandidates := []candidate{
		{"home.trending", "Producer trending", personalize.KindTrending, entries(8100, "Trending")},
		{"home.shortontime", "Producer short", personalize.KindShortOnTime, entries(8200, "Short")},
		{"home.newreleases", "Producer new", personalize.KindNewReleases, entries(8300, "New")},
		{"home.popular", "Producer popular", personalize.KindPopular, entries(8350, "Popular")},
	}
	libraryCandidates := []candidate{
		{"movie.trending", "Producer library trending", personalize.KindTrending, entries(8400, "Library trending")},
		{"movie.popular", "Producer library popular", personalize.KindPopular, entries(8500, "Library popular")},
	}

	toHubs := func(in []candidate) []core.Hub {
		out := make([]core.Hub, len(in))
		for n, candidate := range in {
			items := make([]core.Title, 0, len(candidate.entries))
			for _, entry := range candidate.entries {
				items = append(items, *entry.Title)
			}
			out[n] = core.Hub{ID: candidate.id, Title: candidate.title, Type: core.TypeMovie, Promoted: true, Items: items}
		}
		return out
	}
	a.personalize.SetExtraHomeRows(func(_ context.Context, _ *core.User, _ core.HubContext, section string, _ int) []core.Hub {
		if section == "movies" {
			return toHubs(libraryCandidates)
		}
		return toHubs(homeCandidates)
	})

	everyone := core.Audience{Mode: core.AudienceEveryone}
	home := core.RowPage{Key: core.PageHome, Length: core.PageLength{Rows: 2}, Rows: []core.Row{
		{ID: "raaaaaaaa", Name: "Parity trending", Source: core.RowSource{Kind: personalize.KindTrending}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 2, Audience: everyone}},
		{ID: "rbbbbbbbb", Name: "Parity short", Source: core.RowSource{Kind: personalize.KindShortOnTime}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1, Audience: everyone}},
		{ID: "rcccccccc", Name: "Parity new", Source: core.RowSource{Kind: personalize.KindNewReleases}, Placement: core.RowPlacement{Mode: core.PlacementAuto, Audience: everyone}},
	}, Variants: []core.PageVariant{{Viewer: viewer.ID, Rows: []core.RowOverride{
		{Row: "rbbbbbbbb", Placement: &core.RowPlacement{Mode: core.PlacementHide, Audience: everyone}},
		{Row: "rcccccccc", Placement: &core.RowPlacement{Mode: core.PlacementPinned, Position: 1, Audience: everyone}},
	}}}}
	if _, err := a.personalize.SavePage(ctx, home); err != nil {
		t.Fatal(err)
	}
	libraryKey := core.LibraryPage(core.LibraryMovies, "recommended")
	library := core.RowPage{Key: libraryKey, Rows: []core.Row{
		{ID: "rdddddddd", Name: "Parity library popular", Source: core.RowSource{Kind: personalize.KindPopular}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 1, Audience: everyone}},
		{ID: "reeeeeeee", Name: "Parity library trending", Source: core.RowSource{Kind: personalize.KindTrending}, Placement: core.RowPlacement{Mode: core.PlacementPinned, Position: 2, Audience: everyone}},
	}}
	if _, err := a.personalize.SavePage(ctx, library); err != nil {
		t.Fatal(err)
	}

	rowsFor := func(_ context.Context, req frontend.RowRequest) ([]frontend.Row, error) {
		candidates := homeCandidates
		if req.Placement == frontend.PlacementLibrary {
			candidates = libraryCandidates
		}
		rows := make([]frontend.Row, len(candidates))
		for n, candidate := range candidates {
			rows[n] = frontend.Row{ID: candidate.id, Title: candidate.title, Kind: candidate.kind, Purpose: frontend.RowRecommendation, Entries: candidate.entries}
		}
		return experience.LayoutRows(ctx, a.personalize, []experience.Library{{ID: 1, Name: "Movies", Type: core.TypeMovie}}, req,
			core.HomeSituation{Now: fixed, Device: core.DeviceWeb}, rows)
	}
	exp := frontendtest.Experience{
		RowsFunc: rowsFor,
		ViewsFunc: func(context.Context, *core.User) ([]frontend.View, error) {
			return []frontend.View{{ID: "1", LibraryID: 1, Name: "Movies", Type: core.TypeMovie, Native: "movie"}}, nil
		},
		UserDataFunc: func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
			return map[core.RatingKey]core.WatchStatus{}, nil
		},
	}
	identity := frontendtest.Identity{
		ResolveFunc: func(context.Context, string) (*core.User, error) { return viewer, nil },
		ResolveDeviceFunc: func(context.Context, string, core.Device) (*core.User, time.Time, error) {
			return viewer, fixed.Add(time.Hour), nil
		},
	}
	host := frontend.Host{Identity: identity, Experience: exp, Sessions: frontendtest.Sessions{}}
	mount := func(frontend frontend.Frontend) frontend.Instance {
		t.Helper()
		instance, err := frontend.Mount(ctx, host)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = instance.Close(context.Background()) })
		return instance
	}
	velaApp := mount(vela.Frontend{ReplayKey: make([]byte, 32)})
	siloApp := mount(silo.Frontend{MachineID: "parity"})
	jellyfinApp := mount(mediabrowser.Jellyfin{MachineID: "parity"})
	embyApp := mount(mediabrowser.Emby{MachineID: "parity"})
	stremioApp := mount(stremio.Frontend{})

	call := func(instance frontend.Instance, path string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer parity")
		req.Header.Set("X-Vela-Device-Id", "parity-device")
		req.Header.Set("X-Silo-Device-Id", "parity-device")
		req.Header.Set("X-Emby-Token", "parity")
		req.Header.Set("X-Emby-Device-Id", "parity-device")
		rec := httptest.NewRecorder()
		instance.Handler().ServeHTTP(rec, req)
		return rec
	}
	previewRows := func(key core.PageKey) (titles, identities []string) {
		t.Helper()
		preview, err := a.personalize.PreviewPage(ctx, viewer, key, core.PagePreviewRequest{Device: core.DeviceWeb, At: fixed, Count: 12})
		if err != nil {
			t.Fatal(err)
		}
		// The console renders list order. Slot still records the runtime order.
		slices.SortStableFunc(preview.Rows, func(a, b core.HomeRow) int { return a.Slot - b.Slot })
		for _, row := range preview.Rows {
			if !row.Hidden {
				titles = append(titles, row.Title)
				identities = append(identities, row.RowID)
			}
		}
		return titles, identities
	}
	waitNames := func(instance frontend.Instance, path string) []string {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			rec := call(instance, path)
			var body struct{ Items []struct{ Name string } }
			if rec.Code == http.StatusOK && json.Unmarshal(rec.Body.Bytes(), &body) == nil {
				var names []string
				for _, item := range body.Items {
					if strings.HasPrefix(item.Name, "Parity ") {
						names = append(names, item.Name)
					}
				}
				if len(names) > 0 || time.Now().After(deadline) {
					return names
				}
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s did not expose personalized rows: %d %s", path, rec.Code, rec.Body.String())
			}
			time.Sleep(time.Millisecond)
		}
	}
	velaRows := func(path string) (names, keys []string) {
		rec := call(velaApp, path)
		var body struct {
			Items []struct{ Name, Key string }
		}
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
			t.Fatalf("Vela %s: %d %s", path, rec.Code, rec.Body.String())
		}
		for _, row := range body.Items {
			names = append(names, row.Name)
			keys = append(keys, row.Key)
		}
		return names, keys
	}
	siloTitles := func(path string) []string {
		rec := call(siloApp, path)
		var body struct{ Sections []struct{ Title string } }
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
			t.Fatalf("Silo %s: %d %s", path, rec.Code, rec.Body.String())
		}
		out := make([]string, 0, len(body.Sections))
		for _, row := range body.Sections {
			out = append(out, row.Title)
		}
		return out
	}
	mediaLibraryItems := func(instance frontend.Instance) []string {
		viewID, _ := ids.GUID(ids.View, 1)
		rec := call(instance, "/Movies/Recommendations?ParentId="+viewID+"&CategoryLimit=20&ItemLimit=20")
		var categories []struct{ Items []struct{ Name string } }
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &categories) != nil {
			t.Fatalf("media library recommendations: %d %s", rec.Code, rec.Body.String())
		}
		out := make([]string, 0, len(categories))
		for _, category := range categories {
			if len(category.Items) > 0 {
				out = append(out, category.Items[0].Name)
			}
		}
		return out
	}
	plexTitles := func(placement frontend.Placement) []string {
		candidates := homeCandidates
		section := "home"
		if placement == frontend.PlacementLibrary {
			candidates = libraryCandidates
			section = "library:1"
		}
		hubs := toHubs(candidates)
		arranged, err := a.personalize.FinalizeHome(ctx, viewer, core.HubContext{Device: core.DeviceWeb, Now: fixed, SectionID: 1}, section, hubs)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]string, len(arranged))
		for n := range arranged {
			out[n] = arranged[n].Title
		}
		return out
	}

	type pageCase struct {
		name      string
		key       core.PageKey
		placement frontend.Placement
		velaPath  string
		siloPath  string
	}
	for _, page := range []pageCase{
		{"home", core.PageHome, frontend.PlacementHome, "/vela/v0/rows", "/api/v2/home/layout"},
		{"library", libraryKey, frontend.PlacementLibrary, "/vela/v0/rows?placement=library&libraryId=1", "/api/v2/library/1/layout"},
	} {
		t.Run(page.name, func(t *testing.T) {
			want, wantIDs := previewRows(page.key)
			req := frontend.RowRequest{Viewer: viewer, Device: core.Device{ID: "parity-device"}, Placement: page.placement}
			if page.placement == frontend.PlacementLibrary {
				req.ViewID = "1"
			}
			arranged, err := rowsFor(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			arrangedIDs := make([]string, len(arranged))
			for n := range arranged {
				arrangedIDs[n] = arranged[n].Layout.Present.RowID
			}
			if !slices.Equal(arrangedIDs, wantIDs) {
				t.Fatalf("shared row identities = %v, console preview = %v", arrangedIDs, wantIDs)
			}
			velaNames, velaKeys := velaRows(page.velaPath)
			if !slices.Equal(velaKeys, wantIDs) {
				t.Errorf("vela row identities = %v, console preview = %v", velaKeys, wantIDs)
			}
			renderers := []struct {
				name string
				read func() []string
			}{
				{"plex", func() []string { return plexTitles(page.placement) }},
				{"vela", func() []string { return velaNames }},
				{"silo", func() []string { return siloTitles(page.siloPath) }},
			}
			if page.placement == frontend.PlacementHome {
				renderers = append(renderers,
					struct {
						name string
						read func() []string
					}{"jellyfin", func() []string { return waitNames(jellyfinApp, "/UserViews") }},
					struct {
						name string
						read func() []string
					}{"emby", func() []string { return waitNames(embyApp, "/UserViews") }},
				)
			} else {
				itemWant := []string{"Library popular item 1", "Library trending item 1"}
				renderers = append(renderers,
					struct {
						name string
						read func() []string
					}{"jellyfin", func() []string { return mediaLibraryItems(jellyfinApp) }},
					struct {
						name string
						read func() []string
					}{"emby", func() []string { return mediaLibraryItems(embyApp) }},
				)
				for _, renderer := range renderers[len(renderers)-2:] {
					if got := renderer.read(); !slices.Equal(got, itemWant) {
						t.Errorf("%s row order = %v, want library preview order %v", renderer.name, got, itemWant)
					}
				}
				renderers = renderers[:len(renderers)-2]
			}
			for _, renderer := range renderers {
				if got := renderer.read(); !slices.Equal(got, want) {
					t.Errorf("%s rows = %v, console preview = %v", renderer.name, got, want)
				}
			}
		})
	}

	// Stremio has no row container in its protocol. Its one Recommendations
	// catalog deliberately flattens compatible Home rows in preview order;
	// a library Recommended page has no Stremio representation.
	rec := call(stremioApp, "/stremio/parity/catalog/movie/ether-recommendations.json")
	var catalog struct{ Metas []struct{ Name string } }
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &catalog) != nil {
		t.Fatalf("Stremio Recommendations: %d %s", rec.Code, rec.Body.String())
	}
	var flattened []string
	for _, meta := range catalog.Metas {
		flattened = append(flattened, meta.Name)
	}
	wantFlattened := []string{"New item 1", "New item 2", "New item 3", "New item 4", "Trending item 1", "Trending item 2", "Trending item 3", "Trending item 4"}
	if !slices.Equal(flattened, wantFlattened) {
		t.Fatalf("Stremio flattened Home = %v, want %v", flattened, wantFlattened)
	}
}

func TestLibraryRowSnapshotsFollowRecommendationRevision(t *testing.T) {
	for _, protocol := range []core.Protocol{"jellyfin", "emby", "vela"} {
		t.Run(string(protocol), func(t *testing.T) {
			viewer := &core.User{ID: 11, IsOwner: true}
			title := &core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Movie"}
			revision := uint64(1)
			calls := 0
			rows, err := experience.NewRowsService(experience.RowServiceDeps{
				Source: frontendtest.Experience{RowsFunc: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
					calls++
					id := "movie.hiddengems"
					if revision > 1 {
						id = "movie.top10"
					}
					return []frontend.Row{{ID: id, Entries: []frontend.RowEntry{{Kind: frontend.RowEntryTitle, Title: title}}}}, nil
				}},
				Visibility: experience.Visibility{
					GetTitle:   func(context.Context, core.RatingKey) (*core.Title, error) { return title, nil },
					SectionFor: func(core.MediaType) (int, bool) { return 1, true },
				},
				Active:     func(context.Context, *core.User) bool { return true },
				AllowRow:   func(context.Context, *core.User, frontend.Row) bool { return true },
				AllowEntry: func(context.Context, *core.User, frontend.RowEntry) bool { return true },
				Receipts:   &experience.Receipts{},
				Situation: func(context.Context, frontend.RowRequest) (core.HomeSituation, error) {
					return core.HomeSituation{}, nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			active := func(context.Context, int64) (*core.User, error) { return viewer, nil }
			svc := &surfaceExperience{
				Service:           experience.NewDirectService(experience.ServiceDeps{Rows: rows, Active: active, Protocol: protocol}),
				active:            active,
				protocol:          protocol,
				recommendationGen: func(int64) uint64 { return revision },
			}
			req := frontend.RowRequest{Viewer: viewer, Device: core.Device{ID: "client"}, Placement: frontend.PlacementLibrary, ViewID: "1", Limit: 12}
			read := func(want string, wantCalls int) {
				t.Helper()
				got, err := svc.SnapshotRows(t.Context(), req)
				if err != nil || len(got) != 1 || got[0].ID != want || calls != wantCalls {
					t.Fatalf("snapshot = %v, %v, builds = %d. Want %s after %d builds", got, err, calls, want, wantCalls)
				}
			}
			read("movie.hiddengems", 1)
			read("movie.hiddengems", 1)

			key, _ := svc.rowCacheKey(req)
			old := svc.rowCache[key].gen
			revision++
			svc.refreshRows(context.Background(), key, old, req, false)
			if calls != 1 {
				t.Fatalf("superseded refresh built rows %d times", calls)
			}
			read("movie.top10", 2)
			read("movie.top10", 2)
		})
	}
}
