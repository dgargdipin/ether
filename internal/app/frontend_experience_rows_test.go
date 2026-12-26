package app

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestExperienceHubRowsKeepsSemanticData(t *testing.T) {
	rows := experience.HubRows([]core.Hub{{ID: "home.continue", Context: "hub.home.continue", Items: []core.Title{{Key: core.MovieKey(1)}}}, {ID: "home.watchlist", Context: "hub.private", Title: "Saved"}})
	if len(rows) != 2 || rows[0].Purpose != frontend.RowContinue || len(rows[0].Entries) != 1 || rows[0].Entries[0].Title.Key != core.MovieKey(1) || rows[1].Purpose != frontend.RowWatchlist {
		t.Fatalf("unexpected rows: %+v", rows)
	}
}

func TestVelaColdHomeWithHomeVideos(t *testing.T) {
	dsn, _ := store.NewTestPostgresTarget(t)
	t.Setenv(config.DatabaseURLEnv, dsn)
	a := setupTestAppConfigured(t, true, Options{}, func(cfg *config.Config) {
		cfg.Catalog.TMDBDisabled = true
	})
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 42, Username: "owner"}, "test-owner"); err != nil {
		t.Fatal(err)
	}
	owner, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := a.users.SyncFriends(ctx, []plextv.Friend{{PlexID: 43, Username: "restricted", AllLibs: true}}); err != nil {
		t.Fatal(err)
	}
	users, err := a.users.Users(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var restricted *core.User
	for _, user := range users {
		if user.PlexID == 43 {
			restricted = &user
			break
		}
	}
	if restricted == nil {
		t.Fatal("restricted viewer missing")
	}
	restricted.AllowedLibraries = []core.LibraryID{core.LibraryMovies}
	if err := a.users.UpdateUser(ctx, *restricted); err != nil {
		t.Fatal(err)
	}
	lib, err := a.libraries.Create(ctx, "Family videos", core.TypeHomeVideo, nil, "show", core.Presentations{
		Vela: &core.VelaPresentation{Type: "mixed"},
	})
	if err != nil {
		t.Fatal(err)
	}
	svc := a.localMediaService()
	root, err := svc.CreateRoot(ctx, lib.ID, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	personalID := "library.recent." + strconv.FormatInt(int64(lib.ID), 10)
	exp, err := a.newSurfaceExperience("vela")
	if err != nil {
		t.Fatal(err)
	}
	read := func(viewer *core.User) []core.RatingKey {
		t.Helper()
		rows, err := exp.Rows(ctx, frontend.RowRequest{
			Viewer: viewer, Device: core.Device{ID: "home-videos", Product: "Vela", Platform: "Web"},
			Placement: frontend.PlacementHome, Limit: 1,
		})
		if err != nil {
			t.Fatal(err)
		}
		var keys []core.RatingKey
		for _, row := range rows {
			for _, entry := range row.Entries {
				if entry.Title != nil {
					keys = append(keys, entry.Title.Key)
				}
			}
		}
		return keys
	}
	if got := read(owner); slices.ContainsFunc(got, core.RatingKey.IsLocalFileKey) {
		t.Fatalf("empty personal library produced a title: %v", got)
	}
	at := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	if err := svc.ApplyChanges(ctx, root.ID, []localmedia.Change{
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "latest.mp4", Size: 2, ModTime: at.Add(time.Hour), Kind: localmedia.KindVideo, Key: localmedia.FileKey{Volume: 1, Index: 2}}},
		{Op: localmedia.OpAdded, Entry: localmedia.Entry{RelPath: "older.mp4", Size: 1, ModTime: at, Kind: localmedia.KindVideo, Key: localmedia.FileKey{Volume: 1, Index: 1}}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := svc.ApplyProposals(ctx, root.ID, []localmedia.Proposal{{RelPath: "latest.mp4", Kind: "personal"}, {RelPath: "older.mp4", Kind: "personal"}}); err != nil {
		t.Fatal(err)
	}
	items, err := svc.ListRecentPersonal(ctx, lib.ID, 2)
	if err != nil || len(items) != 2 || items[0].Title != "latest" {
		t.Fatalf("seeded personal videos = %v, error %v", items, err)
	}
	latest, older := core.LocalKey(items[0].FileID), core.LocalKey(items[1].FileID)
	if got := read(owner); !slices.Contains(got, latest) {
		t.Fatalf("owner Home = %v, want personal shelf with %v", got, latest)
	}
	libs := []experience.Library{{ID: int(lib.ID), Name: lib.Name, Type: lib.MediaType}}
	fallback, err := a.experienceHomeFallback(core.WithLiveApp(ctx, "vela"), frontend.RowRequest{Viewer: owner, Limit: 1}, libs, experience.Visibility{}, false)
	if err != nil || len(fallback) != 1 || fallback[0].ID != personalID || !fallback[0].More ||
		len(fallback[0].Entries) != 1 || fallback[0].Entries[0].Title.Key != latest {
		t.Fatalf("cold fallback = %+v, error %v", fallback, err)
	}
	if filtered, err := a.personalRecentTitlesExcluding(core.WithLiveApp(ctx, "vela"), owner, lib.ID, 1, []core.RatingKey{latest}); err != nil || len(filtered) != 1 || filtered[0].Key != older {
		t.Fatalf("personal exclusions lost the next item: %+v, %v", filtered, err)
	}
	movie := core.Title{Key: core.MovieKey(78), Type: core.TypeMovie, Title: "Catalogue movie", Released: at}
	if err := a.catalog.UpsertTitle(ctx, movie, true); err != nil {
		t.Fatal(err)
	}
	if got := read(restricted); slices.ContainsFunc(got, core.RatingKey.IsLocalFileKey) || !slices.Contains(got, movie.Key) {
		t.Fatalf("restricted Home = %v, want only the permitted movie shelf", got)
	}
}

func TestExperienceHomeFallbackUsesVisibleLibrariesAndReleaseOrder(t *testing.T) {
	ctx := context.Background()
	a := setupTestApp(t, true)
	if err := a.users.SyncFriends(ctx, []plextv.Friend{{PlexID: 831, Username: "restricted", AllLibs: true}}); err != nil {
		t.Fatal(err)
	}
	users, err := a.users.Users(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var viewer *core.User
	for i := range users {
		if users[i].PlexID == 831 {
			viewer = &users[i]
			break
		}
	}
	if viewer == nil {
		t.Fatal("viewer missing")
	}
	viewer.AllowedLibraries = []core.LibraryID{1}
	viewer.MaxContentRating = "PG"
	if err = a.users.UpdateUser(ctx, *viewer); err != nil {
		t.Fatal(err)
	}
	newerReleased := time.Date(2024, 6, 1, 0, 0, 0, 0, time.UTC)
	olderReleased := time.Date(1990, 1, 1, 0, 0, 0, 0, time.UTC)
	same := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	newer := core.Title{Key: core.MovieKey(301), Type: core.TypeMovie, Title: "Newer", BackdropPath: "/newer.jpg", ContentRating: "G", Released: newerReleased}
	older := core.Title{Key: core.MovieKey(304), Type: core.TypeMovie, Title: "Older", BackdropPath: "/older.jpg", ContentRating: "G", Released: olderReleased}
	for _, title := range []core.Title{
		newer,
		{Key: core.MovieKey(302), Type: core.TypeMovie, Title: "Excluded", ContentRating: "G", Released: same},
		{Key: core.MovieKey(303), Type: core.TypeMovie, Title: "Restricted", ContentRating: "R", Released: same},
		older,
		{Key: core.ShowKey(301), Type: core.TypeShow, Title: "Hidden section", ContentRating: "TV-G", Released: same, LastAirDate: same.AddDate(0, 0, 63), LeafCount: 10},
	} {
		if err = a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	// Catalogue first-observed time is the reverse of release order. The shelf
	// must follow the release date anyway.
	if _, err = a.db.ExecContext(ctx, `UPDATE catalog_titles SET added_at=? WHERE key=?`, int64(10), int64(newer.Key)); err != nil {
		t.Fatal(err)
	}
	if _, err = a.db.ExecContext(ctx, `UPDATE catalog_titles SET added_at=? WHERE key=?`, int64(9000), int64(older.Key)); err != nil {
		t.Fatal(err)
	}
	if _, err = a.notInterested.Set(ctx, viewer, core.MovieKey(302), true); err != nil {
		t.Fatal(err)
	}
	libs := []experience.Library{{ID: 1, Name: "Movies", Type: core.TypeMovie}, {ID: 2, Name: "TV Shows", Type: core.TypeShow}}
	vis := experienceVisibility(a.safety, a.catalog.Get, nil, nil, libs)
	rows, err := a.experienceHomeFallback(ctx, frontend.RowRequest{Viewer: viewer, Limit: 20}, libs, vis, true)
	if err != nil || len(rows) != 1 || rows[0].Purpose != frontend.RowRecentlyAdded || len(rows[0].Entries) != 2 {
		t.Fatalf("fallback %+v %v", rows, err)
	}
	if rows[0].Entries[0].Title.Key != newer.Key || rows[0].Entries[1].Title.Key != older.Key {
		t.Fatalf("release order = %v then %v", rows[0].Entries[0].Title.Key, rows[0].Entries[1].Title.Key)
	}
	if !rows[0].Entries[0].Title.AddedAt.Equal(newerReleased) || rows[0].Entries[0].Title.AddedAt.Equal(time.Unix(10, 0)) {
		t.Fatalf("added time = %v, want release %v", rows[0].Entries[0].Title.AddedAt, newerReleased)
	}
	rows, err = a.experienceHomeFallback(ctx, frontend.RowRequest{Viewer: viewer, Placement: frontend.PlacementHome, HomeFallbackOnly: true, ExcludeItems: []core.RatingKey{newer.Key}, Limit: 1}, libs, vis, true)
	if err != nil || len(rows) != 1 || len(rows[0].Entries) != 1 || rows[0].Entries[0].Title.Key != older.Key {
		t.Fatal("indexed hero fill lost policy/exclusions", rows, err)
	}
}

func TestExperienceRowSourceAppendsAdditionalRows(t *testing.T) {
	source := experience.CandidateRowSource{
		Load: func(context.Context, frontend.RowRequest) ([]experience.RankedCandidate, error) {
			return []experience.RankedCandidate{{ID: "home.continue", Style: "hero", Purpose: frontend.RowContinue}}, nil
		},
		Additional: func(context.Context, frontend.RowRequest) ([]frontend.Row, error) {
			return []frontend.Row{{ID: "playlists", Purpose: core.RowPurpose("playlist")}}, nil
		},
	}
	rows, err := source.Rows(context.Background(), frontend.RowRequest{})
	if err != nil || len(rows) != 2 || rows[0].ID != "home.continue" || rows[0].Layout.Style != "hero" || rows[1].ID != "playlists" {
		t.Fatalf("rows = %+v, error = %v", rows, err)
	}
}
