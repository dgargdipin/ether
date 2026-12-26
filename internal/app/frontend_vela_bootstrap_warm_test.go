package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	artworkservice "github.com/braedonsaunders/ether/internal/artwork/service"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/livetv"
	"github.com/braedonsaunders/ether/internal/plextv"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

// TestVelaBootstrapCachesHomeOnceLiveGuideWarms covers the end of a Live TV
// guide warming. While the guide warms, Home reports pending work and the
// Home live revision keeps its cold value; the pending Home is built once and
// served from the cache until the guide is published. Publication rebuilds
// it once, the revision moves exactly once, Home stops reporting pending
// work, and the next bootstrap is served from the cache again.
func TestVelaBootstrapCachesHomeOnceLiveGuideWarms(t *testing.T) {
	const channelID = "budget-virtual"
	film := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, IDs: core.IDs{TMDB: 1}, Title: "Film 001", Year: 2000, Released: time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC), Runtime: 90 * time.Minute, Genres: []string{"Drama", "Comedy"}, Rating: 8, VoteCount: 1000, Popularity: 50, PosterPath: "/poster1.jpg", BackdropPath: "/backdrop1.jpg"}
	release := make(chan struct{})
	releaseGuide := sync.OnceFunc(func() { close(release) })
	var opts Options
	// The guide is held in its warming state until the test releases it,
	// then published as a placed snapshot covering the next eight days.
	opts.liveTVGuide = func(ctx context.Context, id string) (livetv.PlacedGuideSnapshot, error) {
		select {
		case <-release:
		case <-ctx.Done():
			return livetv.PlacedGuideSnapshot{}, core.ErrNotAvailable
		}
		now := time.Now()
		wire := livetv.PlacedGuideSnapshot{From: now.Add(-time.Hour), Until: now.Add(8 * 24 * time.Hour), Built: now.Add(-time.Minute)}
		for start, n := wire.From, 0; start.Before(wire.Until); start, n = start.Add(film.Runtime), n+1 {
			programme := livetv.Programme{ID: fmt.Sprintf("%s-%d", id, n), ChannelID: id, Start: start, End: start.Add(film.Runtime), Item: livetv.Item{Key: film.Key, Title: film.Title, DurationMS: film.Runtime.Milliseconds()}}
			wire.Raw = append(wire.Raw, livetv.PlacedGuideProgramme{Programme: programme, Title: &film, HasCatalogue: true})
		}
		return wire, nil
	}
	a := setupTestAppWith(t, true, opts)
	// Release the held guide before the app closes and waits for it.
	t.Cleanup(releaseGuide)
	ctx := t.Context()
	if err := a.users.SetOwner(ctx, plextv.Account{ID: 99, Username: "owner"}, "owner-token"); err != nil {
		t.Fatal(err)
	}
	viewer, err := a.users.Owner(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if a.livetv == nil {
		t.Fatal("Live TV is not running")
	}
	if _, err := a.livetv.SaveChannel(ctx, livetv.Channel{ID: channelID, Number: "1", Name: "Budget", Kind: "virtual", Enabled: true, Items: []livetv.Item{{Key: film.Key, Title: film.Title, DurationMS: film.Runtime.Milliseconds()}}}); err != nil {
		t.Fatal(err)
	}
	for n := 1; n <= 40; n++ {
		title := film
		title.Key, title.IDs.TMDB, title.Title = core.MovieKey(int64(n)), int64(n), fmt.Sprintf("Film %03d", n)
		title.PosterPath, title.BackdropPath = fmt.Sprintf("/poster%d.jpg", n), fmt.Sprintf("/backdrop%d.jpg", n)
		if err := a.catalog.UpsertTitle(ctx, title, true); err != nil {
			t.Fatal(err)
		}
	}
	source := *a.artwork
	source.Metadata = nil
	source.Variants = func(*core.Title, string) (*tmdb.Images, bool) { return &tmdb.Images{}, true }
	source.Images = artworkservice.NewRemoteCache(1024, &http.Client{Transport: disabledArtworkTransport{}})
	a.catalog.FreezeCacheMinute()
	if err := a.personalize.Rebuild(ctx, &core.User{ID: -1}); err != nil {
		t.Fatal(err)
	}
	if err := a.personalize.Rebuild(ctx, viewer); err != nil {
		t.Fatal(err)
	}

	raw, err := a.newSurfaceExperience("vela", source)
	if err != nil {
		t.Fatal(err)
	}
	exp := raw.(*surfaceExperience)
	grants, err := identity.NewGrants(a.db, a.users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	device := core.Device{ID: "warm"}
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

	liveCtx := core.WithLiveApp(ctx, "vela")
	// Finish the Live TV availability check a read started, and any
	// recommendation build, so each measurement starts from the same state.
	settle := func() {
		t.Helper()
		if err := a.livetv.WaitForAppAvailability(liveCtx, viewer); err != nil {
			t.Fatal(err)
		}
		settleBootstrapFixture(t, a, false)
	}
	revision := func() string {
		t.Helper()
		settle()
		return a.livetv.HomeOnNowRevision(liveCtx, viewer) + "/" + a.livetv.LiveHomeRevision(liveCtx, viewer)
	}
	homePending := func() bool {
		t.Helper()
		pending := false
		now := time.Now()
		if _, _, err := a.livetv.HomeOnNow(core.WithHomeWorkPending(liveCtx, func() { pending = true }), viewer, now, now.Add(24*time.Hour), 51); err != nil {
			t.Fatal(err)
		}
		return pending
	}
	bootstrap := func(step string) int64 {
		t.Helper()
		settle()
		measuredCtx, stats := store.WithQueryStats(ctx)
		req := httptest.NewRequest("GET", "/vela/v0/bootstrap?limit=100", nil).WithContext(measuredCtx)
		req.Header.Set("Authorization", "Bearer "+credential)
		req.Header.Set("X-Vela-Device-Id", device.ID)
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, req)
		if w.Code != 200 {
			t.Fatalf("%s bootstrap: %d %s", step, w.Code, w.Body.String())
		}
		var body struct{ Rows []json.RawMessage }
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || len(body.Rows) == 0 {
			t.Fatalf("%s bootstrap returned no rows (%v): %s", step, err, w.Body.String())
		}
		t.Logf("%s bootstrap: queries=%d", step, stats.Queries())
		return stats.Queries()
	}

	// While the guide warms, Home reports pending work, is built once and
	// then served from the cache, and its live revision stays at the cold
	// value.
	cold := revision()
	if !homePending() {
		t.Fatal("Home did not report pending work while the guide was warming")
	}
	// The first read also fills the title cache; the next two are compared.
	warming := []int64{bootstrap("warming 1"), bootstrap("warming 2"), bootstrap("warming 3")}
	if got := revision(); got != cold {
		t.Fatalf("Home live revision moved while the guide was warming: %q, then %q", cold, got)
	}
	if warming[1] >= warming[0] || warming[2] != warming[1] {
		t.Fatalf("a pending Home was rebuilt before the guide was published: %d statements, then %d, then %d", warming[0], warming[1], warming[2])
	}

	// Publish the guide. Reading its snapshot joins the warm already in
	// flight, so the guide is published once this returns.
	releaseGuide()
	now := time.Now()
	if programmes, err := a.livetv.ProgrammesSnapshot(liveCtx, viewer, channelID, now, now.Add(time.Hour), livetv.SnapshotGuide); err != nil || len(programmes) == 0 {
		t.Fatalf("guide was not published: %d programmes, %v", len(programmes), err)
	}

	// The revision moves once, Home no longer reports pending work, the
	// publication rebuilds Home once, and then it is served from the cache.
	warm := revision()
	if warm == cold {
		t.Fatalf("Home live revision did not move once the guide was warm: %q", warm)
	}
	if homePending() {
		t.Fatal("Home still reports pending work once the guide is warm")
	}
	built := bootstrap("warm build")
	cached := []int64{bootstrap("warm cached 1"), bootstrap("warm cached 2")}
	if got := revision(); got != warm {
		t.Fatalf("Home live revision moved again after the guide was warm: %q, then %q", warm, got)
	}
	if built <= warming[2] {
		t.Fatalf("the guide publication did not rebuild Home: %d statements, %d from the cache while warming", built, warming[2])
	}
	if cached[0] >= built {
		t.Fatalf("warm bootstrap was not served from the cache: %d statements after a %d-statement build", cached[0], built)
	}
	if cached[1] != cached[0] {
		t.Fatalf("cached bootstrap is not steady: %d statements, then %d", cached[0], cached[1])
	}
}
