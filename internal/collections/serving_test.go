package collections_test

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/artwork"
	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
)

// fakeState knows which titles each user has watched or started.
type fakeState struct {
	core.State
	mu      sync.Mutex
	watched map[int64]map[core.RatingKey]bool
	started map[int64]map[core.RatingKey]bool
	err     error
}

func (f *fakeState) GetMany(ctx context.Context, userID int64, keys []core.RatingKey) (map[core.RatingKey]core.WatchStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	out := map[core.RatingKey]core.WatchStatus{}
	for _, k := range keys {
		if f.watched[userID][k] {
			out[k] = core.WatchStatus{Key: k, ViewCount: 1}
		} else if f.started[userID][k] {
			out[k] = core.WatchStatus{Key: k, ViewOffset: time.Minute}
		}
	}
	return out, nil
}

type fakeAuth struct{ core.Auth }

func (fakeAuth) Owner(context.Context) (*core.User, error) {
	return &core.User{ID: 1, Title: "Owner", IsOwner: true}, nil
}

// fakeScorer prefers lower TMDB ids.
type fakeScorer struct{ calls int }

func (f *fakeScorer) ScoreTitles(ctx context.Context, user *core.User, titles []core.Title) (map[core.RatingKey]float64, error) {
	f.calls++
	out := map[core.RatingKey]float64{}
	for _, t := range titles {
		out[t.Key] = -float64(t.Key.TMDB())
	}
	return out, nil
}

var (
	owner = &core.User{ID: 1, Username: "owner", IsOwner: true}
	kid   = &core.User{ID: 2, Username: "kid", MaxContentRating: "PG"}
	guest = &core.User{ID: 3, Username: "guest"}
)

func listed(t *testing.T, e *env, user *core.User, typ core.MediaType, name string) *core.Collection {
	t.Helper()
	cs, err := e.svc.List(e.ctx, user, typ)
	if err != nil {
		t.Fatal(err)
	}
	for i := range cs {
		if cs[i].Title == name {
			return &cs[i]
		}
	}
	return nil
}

func TestPublishingToPlexRespectsTargetsAndRatings(t *testing.T) {
	e := newEnv(t)
	sp := spec("Big Hits", "movie", catalogSource(), rl("votes", "gte", 9000))
	created, err := e.svc.CreateSpec(e.ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	c := listed(t, e, owner, core.TypeMovie, "Big Hits")
	if c == nil || c.Key.String() != created.RatingKey || c.ChildCount != created.ItemCount || c.ChildCount < 5 {
		t.Fatalf("owner list: %+v (spec %+v)", c, created)
	}
	if c.PosterPath == "" || c.BackdropPath == "" || c.UpdatedAt.IsZero() {
		t.Fatalf("collection art/stamp missing: %+v", c)
	}
	if listed(t, e, owner, core.TypeShow, "Big Hits") != nil {
		t.Fatal("movie collection in the TV section")
	}
	// Collections are content: every viewer may browse them (age limits
	// still apply). Who sees a row is the row's audience on a page.
	if listed(t, e, guest, core.TypeMovie, "Big Hits") == nil {
		t.Fatal("guest can't browse the collection")
	}
	// The kid only sees G/PG titles.
	kc := listed(t, e, kid, core.TypeMovie, "Big Hits")
	if kc == nil || kc.ChildCount >= c.ChildCount {
		t.Fatalf("kid list: %+v vs %+v", kc, c)
	}
	page, err := e.svc.Items(e.ctx, kid, c.Key, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, it := range page.Items {
		if it.ContentRating != "G" && it.ContentRating != "PG" {
			t.Fatalf("kid sees %s (%s)", it.Title, it.ContentRating)
		}
	}
	// Paging.
	p1, _ := e.svc.Items(e.ctx, owner, c.Key, 0, 2)
	p2, _ := e.svc.Items(e.ctx, owner, c.Key, 2, 2)
	if len(p1.Items) != 2 || len(p2.Items) != 2 || p1.Items[0].Key == p2.Items[0].Key || p1.Total != c.ChildCount {
		t.Fatalf("paging: %+v %+v", p1, p2)
	}
	// Hydrated titles for Plex.
	if len(p1.Items[0].Genres) == 0 || p1.Items[0].Summary == "" && p1.Items[0].Title == "" {
		t.Fatalf("items not hydrated: %+v", p1.Items[0])
	}
	// Disabled collections disappear from Plex.
	created.BrowseInApps = false
	if _, err := e.svc.UpdateSpec(e.ctx, created.ID, *created); err != nil {
		t.Fatal(err)
	}
	if listed(t, e, owner, core.TypeMovie, "Big Hits") != nil {
		t.Fatal("disabled collection still listed")
	}
	// Discovery feeds remain addressable but are not browseable collections by default.
	if listed(t, e, owner, core.TypeMovie, "Top Rated Movies") != nil {
		t.Fatal("discovery feed leaked into Collections")
	}
}

func TestPersonalRulesPersonalSortAndRotation(t *testing.T) {
	st := &fakeState{watched: map[int64]map[core.RatingKey]bool{1: {core.MovieKey(102): true}},
		started: map[int64]map[core.RatingKey]bool{1: {core.MovieKey(105): true}}}
	scorer := &fakeScorer{}
	e := newEnv(t, withOpts(collections.WithState(st), collections.WithAuth(fakeAuth{}), collections.WithScorer(scorer)))
	sp := spec("Unwatched classics", "movie", catalogSource(), rl("rating", "gte", 8.4), rl("watched", "is", false))
	sp.Exclude = []core.CollectionRule{rl("inProgress", "is", true)}
	sp.Sort = "personal"
	created, err := e.svc.CreateSpec(e.ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	key := core.SmartKey(mustInt(t, created.ID))
	ownerItems, err := e.svc.Items(e.ctx, owner, key, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	guestItems, _ := e.svc.Items(e.ctx, guest, key, 0, 50)
	has := func(p core.Page, id int64) bool {
		for _, it := range p.Items {
			if it.Key == core.MovieKey(id) {
				return true
			}
		}
		return false
	}
	if has(ownerItems, 102) || has(ownerItems, 105) {
		t.Fatalf("owner sees watched/in-progress titles: %+v", ownerItems.Items)
	}
	if !has(guestItems, 102) || !has(guestItems, 105) {
		t.Fatalf("guest should see everything: %d items", len(guestItems.Items))
	}
	// Personal order: the fake scorer prefers low ids.
	for i := 1; i < len(guestItems.Items); i++ {
		if guestItems.Items[i-1].Key.TMDB() > guestItems.Items[i].Key.TMDB() {
			t.Fatalf("not in personal order: %v", guestItems.Items)
		}
	}
	if scorer.calls == 0 {
		t.Fatal("scorer never called")
	}
	// Previews apply personal rules as the owner and say so.
	p, err := e.svc.Preview(e.ctx, sp, 60)
	if err != nil {
		t.Fatal(err)
	}
	if contains(titlesOf(p), "The Family Business") || !strings.Contains(strings.Join(p.Warnings, " "), "Owner") {
		t.Fatalf("preview personal: %v %v", titlesOf(p), p.Warnings)
	}

	// Rotation shows a stable subset per day.
	rot := spec("Rotating", "movie", catalogSource(), rl("votes", "gte", 1000))
	rot.Rotate = &core.CollectionRotate{Size: 3, Every: "daily"}
	rc, err := e.svc.CreateSpec(e.ctx, rot)
	if err != nil {
		t.Fatal(err)
	}
	rkey := core.SmartKey(mustInt(t, rc.ID))
	a, _ := e.svc.Items(e.ctx, guest, rkey, 0, 50)
	b, _ := e.svc.Items(e.ctx, guest, rkey, 0, 50)
	if a.Total != 3 || len(a.Items) != 3 || a.Items[0].Key != b.Items[0].Key || a.Items[2].Key != b.Items[2].Key {
		t.Fatalf("rotation: %+v vs %+v", a.Items, b.Items)
	}
}

func TestSchedulerRebuildsWhenDue(t *testing.T) {
	now := time.Date(2026, 10, 19, 9, 0, 0, 0, time.UTC)
	var mu sync.Mutex
	clock := func() time.Time { mu.Lock(); defer mu.Unlock(); return now }
	advance := func(d time.Duration) { mu.Lock(); now = now.Add(d); mu.Unlock() }
	// Published reads leave live refreshes to the scheduler. Override the
	// fast fixture's zero cache interval so a saved build can still be fresh.
	e := newEnv(t, withOpts(collections.WithNow(clock), collections.WithLiveTTL(2*time.Minute)))
	hourly := spec("Hourly", "movie", catalogSource(), rl("votes", "gte", 1000))
	hourly.Refresh = "hourly"
	h, err := e.svc.CreateSpec(e.ctx, hourly)
	if err != nil {
		t.Fatal(err)
	}
	weekly := spec("Weekly", "movie", catalogSource())
	weekly.Refresh = "weekly"
	if _, err := e.svc.CreateSpec(e.ctx, weekly); err != nil {
		t.Fatal(err)
	}
	live := spec("Live", "movie", catalogSource())
	live.Refresh = "live"
	l, err := e.svc.CreateSpec(e.ctx, live)
	if err != nil {
		t.Fatal(err)
	}
	if !l.LastBuiltAt.Equal(now) {
		t.Fatalf("live build timestamp after saving = %v, want %v", l.LastBuiltAt, now)
	}
	// Everything was built on save.
	if n := e.svc.RunDue(e.ctx); n != 0 {
		t.Fatalf("nothing should be due right after saving, built %d", n)
	}
	hkey := core.SmartKey(mustInt(t, h.ID))
	advance(2 * time.Minute)
	if n := e.svc.RunDue(e.ctx); n != 1 {
		t.Fatalf("only the live collection should be due after its cache interval, built %d", n)
	}
	advance(59 * time.Minute)
	n := e.svc.RunDue(e.ctx) // hourly owner
	got, _ := e.svc.GetSpec(e.ctx, h.ID)
	if n == 0 || !got.LastBuiltAt.Equal(now.Truncate(time.Second)) {
		t.Fatalf("hourly not rebuilt: n=%d %+v", n, got.LastBuiltAt)
	}
	// An unchanged rebuild keeps the stamp, so Plex keeps its cached artwork.
	before, err := e.svc.Get(e.ctx, owner, hkey)
	if err != nil {
		t.Fatal(err)
	}
	advance(61 * time.Minute)
	if n := e.svc.RunDue(e.ctx); n == 0 {
		t.Fatal("hourly not rebuilt again")
	}
	after, _ := e.svc.Get(e.ctx, owner, hkey)
	if !after.UpdatedAt.Equal(before.UpdatedAt) {
		t.Fatalf("stamp moved on an unchanged rebuild: %v -> %v", before.UpdatedAt, after.UpdatedAt)
	}
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan struct{})
	go func() { e.svc.Run(ctx); close(done) }()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestGeneratedArtworkForStudioAndPlex(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 60, 90))
	for y := 0; y < 90; y++ {
		for x := 0; x < 60; x++ {
			img.Set(x, y, color.RGBA{uint8(x * 4), 80, uint8(y * 2), 255})
		}
	}
	var buf bytes.Buffer
	_ = jpeg.Encode(&buf, img, nil)
	var fetched int
	var mu sync.Mutex
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		fetched++
		mu.Unlock()
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(buf.Bytes())
	}))
	defer imgSrv.Close()
	images := artwork.NewImages(artwork.ImagesOptions{ImageURL: func(path, size string) string { return imgSrv.URL + "/" + size + path }})
	renderer := artwork.NewRenderer(images, t.TempDir(), nil)
	e := newEnv(t, withOpts(collections.WithArtwork(renderer, images)))
	created, err := e.svc.CreateSpec(e.ctx, spec("Arty", "movie", catalogSource(), rl("votes", "gte", 9000)))
	if err != nil {
		t.Fatal(err)
	}
	data, ct, mod, err := e.svc.Artwork(e.ctx, created.ID, 300)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil || ct != "image/jpeg" || cfg.Width != 300 || cfg.Height != 450 || mod.IsZero() {
		t.Fatalf("artwork: %s %+v %v %v", ct, cfg, err, mod)
	}
	key := core.SmartKey(mustInt(t, created.ID))
	pdata, pct, ok, err := e.svc.CollectionArtwork(e.ctx, owner, key, "thumb", 300)
	if err != nil || !ok || pct != "image/jpeg" || !bytes.Equal(pdata, data) {
		t.Fatalf("plex thumb: ok=%v err=%v", ok, err)
	}
	if _, _, ok, _ := e.svc.CollectionArtwork(e.ctx, owner, key, "art", 300); ok {
		t.Fatal("art falls back to the member backdrop")
	}
	if _, _, ok, _ := e.svc.CollectionArtwork(e.ctx, owner, core.CollectionKey(10), "thumb", 300); ok {
		t.Fatal("franchises keep TMDB art")
	}
	// Custom artwork is fetched and served as is.
	created.Artwork = core.CollectionArtwork{Mode: "custom", URL: "/custom.jpg"}
	if _, err := e.svc.UpdateSpec(e.ctx, created.ID, *created); err != nil {
		t.Fatal(err)
	}
	data2, _, _, err := e.svc.Artwork(e.ctx, created.ID, 300)
	if err != nil || !bytes.Equal(data2, buf.Bytes()) {
		t.Fatalf("custom art: %v", err)
	}
}

func TestLayoutRowAddsUnpromotedCollectionAndPreservesRestrictions(t *testing.T) {
	e := newEnv(t)
	sp := spec("Designer only", "movie", catalogSource())
	saved, err := e.svc.CreateSpec(e.ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	hc := core.HubContext{Device: core.DeviceTV, Now: time.Now()}
	limited := *guest
	limited.MaxContentRating = "G"
	row, err := e.svc.LayoutRow(e.ctx, &limited, hc, saved.ID)
	if err != nil {
		t.Fatal(err)
	}
	if row == nil || row.CollectionID != saved.ID {
		t.Fatalf("selected row = %+v", row)
	}
	for _, title := range row.Hub.Items {
		if title.ContentRating != "G" && title.ContentRating != "" {
			t.Fatalf("content restriction escaped: %+v", title)
		}
	}
	private, err := e.svc.CreateSmart(e.ctx, core.Collection{Title: "Private", OwnerUserID: owner.ID, Filter: &core.Filter{Type: core.TypeMovie}})
	if err != nil {
		t.Fatal(err)
	}
	privateID := ""
	specs, err := e.svc.ListSpecs(e.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range specs {
		if s.Name == private.Title {
			privateID = s.ID
		}
	}
	if privateID == "" {
		t.Fatal("private collection missing")
	}
	if _, err := e.svc.LayoutRow(e.ctx, guest, hc, privateID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("private collection leaked: %v", err)
	}

	disabled := *saved
	disabled.BrowseInApps = false
	if _, err := e.svc.UpdateSpec(e.ctx, saved.ID, disabled); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.LayoutRow(e.ctx, guest, hc, saved.ID); err != nil {
		t.Fatalf("row for a collection hidden from browse = %v", err)
	}
}

func TestPersonalSortRefreshesWhenWatchMembershipChanges(t *testing.T) {
	st := &fakeState{watched: map[int64]map[core.RatingKey]bool{1: {core.MovieKey(101): true}}}
	scorer := &fakeScorer{}
	e := newEnv(t, withOpts(collections.WithState(st), collections.WithScorer(scorer)))
	sp := spec("Changing watch state", "movie", catalogSource(), rl("watched", "is", false))
	sp.Sort = "personal"
	created, err := e.svc.CreateSpec(e.ctx, sp)
	if err != nil {
		t.Fatal(err)
	}
	key := core.SmartKey(mustInt(t, created.ID))
	before, err := e.svc.Items(e.ctx, owner, key, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	st.mu.Lock()
	st.watched[1] = map[core.RatingKey]bool{core.MovieKey(102): true}
	st.mu.Unlock()
	after, err := e.svc.Items(e.ctx, owner, key, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	contains := func(items []core.Title, key core.RatingKey) bool {
		for _, item := range items {
			if item.Key == key {
				return true
			}
		}
		return false
	}
	if len(before.Items) != len(after.Items) || !contains(after.Items, core.MovieKey(101)) || contains(after.Items, core.MovieKey(102)) {
		t.Fatalf("watch-state transition returned stale membership: before=%v after=%v", before.Items, after.Items)
	}
	st.mu.Lock()
	st.err = errors.New("watch state unavailable")
	st.mu.Unlock()
	page, err := e.svc.Items(e.ctx, owner, key, 0, 100)
	if err != nil || len(page.Items) != 0 || page.Total != 0 {
		t.Fatalf("unwatched items when watch state is down: %+v, %v", page, err)
	}
	listed, err := e.svc.List(e.ctx, owner, core.TypeMovie)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range listed {
		if c.Key == key && c.ChildCount != 0 {
			t.Fatalf("unwatched count when watch state is down: %d", c.ChildCount)
		}
	}
}
