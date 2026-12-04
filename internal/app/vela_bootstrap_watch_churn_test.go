package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// A viewer playing on another device persists Vela observations about once a
// second. Those playhead-only writes must not make Home assembly fail, while a
// title entering Continue Watching must still invalidate it.
func TestVelaBootstrapSurvivesPlayheadWritesDuringAssembly(t *testing.T) {
	a := setupTestApp(t, true)
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 99, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	source := *a.artwork
	source.Metadata = nil
	source.Variants = func(*core.Title, string) (*tmdb.Images, bool) { return &tmdb.Images{}, true }
	source.Images = artworkservice.NewRemoteCache(1024, &http.Client{Transport: disabledArtworkTransport{}})
	a.catalog.FreezeCacheMinute()
	const count = 30 // more than one 20-card page, so the row has a cursor
	for n := 1; n <= count+1; n++ {
		title := core.Title{Key: core.MovieKey(int64(n)), Type: core.TypeMovie, IDs: core.IDs{TMDB: int64(n)}, Title: fmt.Sprintf("Film %03d", n), Year: 2000, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), Runtime: 90 * time.Minute, Genres: []string{"Drama"}, Rating: 8, VoteCount: 1000, Popularity: 50, PosterPath: fmt.Sprintf("/poster%d.jpg", n), BackdropPath: fmt.Sprintf("/backdrop%d.jpg", n)}
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	playing := core.MovieKey(1)
	position := 10 * time.Minute
	observe := func(key core.RatingKey) {
		t.Helper()
		position += time.Second
		notify, err := a.state.AcceptProgress(context.Background(), viewer.ID, key, position, 90*time.Minute, "playing")
		if err != nil {
			t.Fatal(err)
		}
		notify()
	}
	observe(playing)

	raw, err := a.newSurfaceExperience("vela", source)
	if err != nil {
		t.Fatal(err)
	}
	exp := raw.(*surfaceExperience)
	var during atomic.Pointer[func()]
	libs := a.configuredLibraries()
	vis := experienceVisibility(a.safety, a.catalog.CachedGet, nil, nil, libs)
	exp.rowViews, err = experience.NewRuntimeRowViews(experience.RuntimeRowViews{DB: a.db, Protocol: "vela", PendingWatch: a.state.PendingWatchRevision, Receipts: exp.receipts, Active: a.users.PolicyUser, CachedGet: a.catalog.CachedGet, CachedGetMany: a.catalog.CachedGetMany, Visibility: vis, Libraries: libs, Situation: situationFor, Snapshot: func(ctx context.Context, req frontend.RowRequest, _ core.HomeSituation) ([]frontend.Row, error) {
		if fn := during.Load(); fn != nil {
			(*fn)()
		}
		keys := make([]core.RatingKey, count)
		for n := range keys {
			keys[n] = core.MovieKey(int64(n + 1))
		}
		titles, e := a.catalog.CachedGetMany(ctx, keys)
		if e != nil {
			return nil, e
		}
		row := frontend.Row{ID: "fixture", Kind: "trending", Title: "Trending", Purpose: frontend.RowRecommendation}
		for _, key := range keys {
			title := titles[key]
			row.Entries = append(row.Entries, frontend.RowEntry{Kind: frontend.RowEntryTitle, Title: &title})
		}
		return []frontend.Row{row}, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	device := core.Device{ID: "watch-churn"}
	credential, err := grants.Issue(ctx, viewer.ID, nil, "vela", device)
	if err != nil {
		t.Fatal(err)
	}
	images, err := identity.NewArtworkImageGrantService(a.db, "vela", grants, func() frontend.Experience { return exp }, source, time.Minute, nil)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := (vela.Frontend{DB: a.db, ReplayKey: make([]byte, 32)}).Mount(ctx, frontend.Host{Experience: exp, Identity: bootstrapBudgetIdentity{grants: grants, token: credential, Identity: frontendtest.Identity{ResolveDeviceFunc: func(ctx context.Context, token string, _ core.Device) (*core.User, time.Time, error) {
		v, e := grants.Resolve(ctx, "vela", token)
		return v, time.Time{}, e
	}}}, ImageGrants: images, Sessions: frontendtest.Sessions{}})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close(context.Background())
	bootstrap := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest("GET", "/vela/v0/bootstrap?limit=100", nil)
		req.Header.Set("Authorization", "Bearer "+credential)
		req.Header.Set("X-Vela-Device-Id", device.ID)
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, req)
		return w
	}
	rowCursor := func(w *httptest.ResponseRecorder) (string, string) {
		t.Helper()
		var body struct {
			Rows []struct {
				ID, NextCursor string
				Items          []json.RawMessage
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		for _, row := range body.Rows {
			if row.NextCursor != "" {
				return row.ID, row.NextCursor
			}
		}
		t.Fatalf("fixture row has no continuation: %s", w.Body.String())
		return "", ""
	}

	// Every assembly attempt sees a fresh playhead write, as on the lab.
	tick := func() { observe(playing) }
	during.Store(&tick)
	var rowID, cursor string
	for attempt := 0; attempt < 5; attempt++ {
		w := bootstrap()
		if w.Code != 200 {
			t.Fatalf("bootstrap %d during playback: %d %s", attempt, w.Code, w.Body.String())
		}
		rowID, cursor = rowCursor(w)
	}
	during.Store(nil)

	// Playback keeps reporting while the viewer scrolls: the row cursor the
	// bootstrap issued must still open its next page.
	observe(playing)
	page := httptest.NewRequest("GET", "/vela/v0/rows/"+url.PathEscape(rowID)+"?cursor="+url.QueryEscape(cursor), nil)
	page.Header.Set("Authorization", "Bearer "+credential)
	page.Header.Set("X-Vela-Device-Id", device.ID)
	pw := httptest.NewRecorder()
	inst.Handler().ServeHTTP(pw, page)
	if pw.Code != 200 {
		t.Fatalf("row page during playback: %d %s", pw.Code, pw.Body.String())
	}

	// Row snapshots survive further playhead writes; a title entering
	// Continue Watching is still a Home change and rebuilds them.
	var builds atomic.Int32
	build := func() { builds.Add(1) }
	during.Store(&build)
	observe(playing)
	if w := bootstrap(); w.Code != 200 || builds.Load() != 0 {
		t.Fatalf("bootstrap after playhead write: %d builds=%d", w.Code, builds.Load())
	}
	notify, err := a.state.AcceptProgress(context.Background(), viewer.ID, core.MovieKey(count+1), 20*time.Minute, 90*time.Minute, "playing")
	if err != nil {
		t.Fatal(err)
	}
	notify()
	if w := bootstrap(); w.Code != 200 || builds.Load() == 0 {
		t.Fatalf("bootstrap after a title started: %d builds=%d", w.Code, builds.Load())
	}
}
