package watchlist

import (
	"bytes"
	"context"
	"errors"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type fakeCatalog struct {
	core.Catalog
	titles map[core.RatingKey]core.Title
}

func (c fakeCatalog) Get(_ context.Context, k core.RatingKey) (*core.Title, error) {
	t, ok := c.titles[k]
	if !ok {
		return nil, core.ErrNotFound
	}
	return &t, nil
}

type fakeResolver struct {
	core.Resolver
	calls int
	fail  bool
}

func (f *fakeResolver) Resolve(_ context.Context, r core.ResolveRequest) (*core.Resolution, error) {
	f.calls++
	if f.fail {
		return nil, core.ErrNotAvailable
	}
	return &core.Resolution{Title: r.Title.Key, Release: core.Release{ID: "release-1"}, NZB: []byte("nzb")}, nil
}

type fakeProvenance struct {
	mu   sync.Mutex
	seen []core.CacheProvenance
}

func (f *fakeProvenance) RecordProvenance(p core.CacheProvenance) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seen = append(f.seen, p)
}

func (f *fakeProvenance) has(releaseID, cause string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.seen {
		if p.ReleaseID == releaseID && p.Cause == cause {
			return true
		}
	}
	return false
}

type fakeEngine struct {
	core.Engine
	calls int
}

func (f *fakeEngine) Prefetch(context.Context, string, []byte, int64, int64) error {
	f.calls++
	return nil
}

type fakeNotifier struct{ calls int }

func (f *fakeNotifier) TitleAvailable(context.Context, string) error { f.calls++; return nil }

type fakeSource struct {
	titles []core.Title
	err    error
}

func (f *fakeSource) Watchlist(context.Context, int64, int) ([]core.Title, error) {
	return f.titles, f.err
}

// onFakeClock runs f in a synctest bubble, so the service's spacing between
// availability checks passes on the bubble's clock instead of in real time.
// PostgreSQL connections cannot live in a bubble; there f runs as before.
func onFakeClock(t *testing.T, f func(*testing.T)) {
	t.Helper()
	if os.Getenv(store.TestPostgresEnv) != "" {
		f(t)
		return
	}
	synctest.Test(t, f)
}

func setup(t *testing.T) (*Service, *fakeResolver, *fakeEngine, *fakeNotifier, *fakeSource, *time.Time) {
	t.Helper()
	ctx := context.Background()
	db, e := store.OpenMemory(ctx)
	if e != nil {
		t.Fatal(e)
	}
	t.Cleanup(func() { db.Close() })
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	released := core.Title{Key: core.MovieKey(1), Type: core.TypeMovie, Title: "Released", ContentRating: "PG", Released: now.Add(-24 * time.Hour)}
	future := core.Title{Key: core.MovieKey(2), Type: core.TypeMovie, Title: "Soon", ContentRating: "PG", Released: now.Add(24 * time.Hour)}
	adult := core.Title{Key: core.MovieKey(3), Type: core.TypeMovie, Title: "Adult", Adult: true, ContentRating: "R", Released: now.Add(-24 * time.Hour)}
	cat := fakeCatalog{titles: map[core.RatingKey]core.Title{released.Key: released, future.Key: future, adult.Key: adult}}
	res, eng, note, src := &fakeResolver{}, &fakeEngine{}, &fakeNotifier{}, &fakeSource{titles: []core.Title{released, future, adult}}
	s := New(db, Options{Catalog: cat, Resolver: res, Engine: eng, Notifier: note, Trakt: src, Now: func() time.Time { return now }})
	if e = s.SaveSettings(ctx, Settings{Enabled: true, Trakt: true, Notify: true, Prewarm: true, CheckHours: 6}); e != nil {
		t.Fatal(e)
	}
	return s, res, eng, note, src, &now
}

func TestPrewarmRecordsWatchlistCause(t *testing.T) {
	s, _, eng, _, _, _ := setup(t)
	rec := &fakeProvenance{}
	s.o.Cache = rec
	res := &core.Resolution{Release: core.Release{ID: "rel"}, NZB: []byte("nzb")}
	if err := s.prewarm(context.Background(), res); err != nil {
		t.Fatal(err)
	}
	if eng.calls != 1 || !rec.has("rel", core.CacheCauseWatchlist) {
		t.Fatalf("calls=%d causes=%+v", eng.calls, rec.seen)
	}
}

func TestAvailableEventFiresOnceWhenATitleBecomesPlayable(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		s, _, eng, _, _, now := setup(t)
		var got []core.RatingKey
		s.o.OnAvailable = func(_ context.Context, userID int64, key core.RatingKey) {
			if userID != 1 {
				t.Fatalf("user %d", userID)
			}
			got = append(got, key)
		}
		ctx := t.Context()
		u := &core.User{ID: 1, MaxContentRating: "PG"}
		s.o.User = func(context.Context, int64) (*core.User, error) { return u, nil }
		if err := s.SaveSettings(ctx, Settings{Enabled: true, CheckHours: 6}); err != nil {
			t.Fatal(err)
		}
		key := core.MovieKey(1)
		for range 2 {
			if err := s.Remind(ctx, u, key); err != nil {
				t.Fatal(err)
			}
		}
		if len(s.addQueue) != 1 || s.addQueue[0] != (addedTitle{u.ID, key}) {
			t.Fatalf("duplicate membership queued extra work: %v", s.addQueue)
		}
		s.checkAdded(ctx, s.addQueue[0])
		if len(got) != 1 || got[0] != key || eng.calls != 0 {
			t.Fatalf("available events %v, prewarms %d", got, eng.calls)
		}
		*now = now.Add(7 * time.Hour)
		if err := s.Check(ctx, u); err != nil {
			t.Fatal(err)
		}
		if len(got) != 1 {
			t.Fatalf("repeat %v", got)
		}
	})
}
func TestAvailabilityIsHealthyReleasedViewerScopedAndOnce(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		s, res, eng, note, _, now := setup(t)
		ctx := context.Background()
		u := &core.User{ID: 1, MaxContentRating: "PG"}
		if e := s.Sync(ctx, u); e != nil {
			t.Fatal(e)
		}
		if e := s.Check(ctx, u); e != nil {
			t.Fatal(e)
		}
		if res.calls != 1 || eng.calls != 1 || note.calls != 1 {
			t.Fatalf("resolve/warm/notify %d/%d/%d", res.calls, eng.calls, note.calls)
		}
		h, e := s.Hubs(ctx, u, 12, "en")
		if e != nil || len(h) != 1 || h[0].Title != "Watchlist" || len(h[0].Items) != 2 {
			t.Fatalf("hubs %#v %v", h, e)
		}
		future := core.Title{Key: core.MovieKey(20), Title: "Future film", Type: core.TypeMovie, ContentRating: "PG", Released: now.Add(24 * time.Hour)}
		*now = now.Add(time.Second)
		if err := s.upsert(ctx, u.ID, "manual", future); err != nil {
			t.Fatal(err)
		}
		row := core.Row{ID: "rwatchlist", Name: "Family picks"}
		s.o.Rows = func(context.Context, *core.User) []core.Row { return []core.Row{row} }
		h, e = s.Hubs(ctx, u, 12, "en")
		if e != nil || len(h) != 1 || h[0].Title != row.Name || len(h[0].Items) != 3 || h[0].Items[0].Key != future.Key || h[0].ItemBadges[future.Key] != "Not yet available" {
			t.Fatalf("combined watchlist %#v %v", h, e)
		}
		row.Source.Params = map[string]string{core.WatchlistSplitParam: "true"}
		h, e = s.Hubs(ctx, u, 12, "en")
		if e != nil || len(h) != 2 || h[0].Title != "Family picks: Now available" || h[1].Title != "Family picks: Waiting for a stream" || len(h[1].Items) != 2 || h[1].Items[0].Key != future.Key {
			t.Fatalf("split watchlist %#v %v", h, e)
		}

		row.Name = "Saved {library}"
		row.Scope.PerLibrary = true
		s.o.HomeScopes = func(context.Context, *core.User, core.Row) []RowScope {
			return []RowScope{{Library: 7, Name: "Classics", Filter: func(items []core.Title) []core.Title {
				var out []core.Title
				for _, item := range items {
					if item.Key != future.Key {
						out = append(out, item)
					}
				}
				return out
			}}}
		}
		h, e = s.Hubs(ctx, u, 1, "en")
		if e != nil || len(h) != 2 || h[0].ID != "watchlist.rwatchlist@7.available" ||
			h[1].Title != "Saved Classics: Waiting for a stream" || h[1].Items[0].Key == future.Key {
			t.Fatalf("scoped split watchlist %#v %v", h, e)
		}

		other, e := s.Items(ctx, &core.User{ID: 2})
		if e != nil || len(other) != 0 {
			t.Fatalf("viewer leak %v %v", other, e)
		}
		*now = now.Add(7 * time.Hour)
		if e = s.Check(ctx, u); e != nil {
			t.Fatal(e)
		}
		if note.calls != 1 || eng.calls != 1 {
			t.Fatal("duplicate side effects")
		}
	})
}
func TestUnavailableDoesNotNotifyAndUpstreamFailurePreservesSnapshot(t *testing.T) {
	s, res, eng, note, src, _ := setup(t)
	ctx := context.Background()
	u := &core.User{ID: 1}
	if e := s.Sync(ctx, u); e != nil {
		t.Fatal(e)
	}
	res.fail = true
	if e := s.Check(ctx, u); e != nil {
		t.Fatal(e)
	}
	if eng.calls != 0 || note.calls != 0 {
		t.Fatal("availability inferred without healthy release")
	}
	before, _ := s.Items(ctx, u)
	src.err = errors.New("upstream unavailable")
	if e := s.Sync(ctx, u); e == nil {
		t.Fatal("missing upstream failure")
	}
	after, _ := s.Items(ctx, u)
	if len(before) != len(after) {
		t.Fatal("failed sync removed items")
	}
	src.err = nil
	src.titles = []core.Title{}
	if e := s.Sync(ctx, u); e != nil {
		t.Fatal(e)
	}
	after, _ = s.Items(ctx, u)
	if len(after) != 0 {
		t.Fatal("successful empty sync did not remove items")
	}
}
func TestPlexUsesOwnAccountTokenAndResolvesGUID(t *testing.T) {
	s, _, _, _, _, _ := setup(t)
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.Header.Get("X-Plex-Token") != "account-token" || r.URL.Query().Get("X-Plex-Token") != "" {
			t.Error("credential handling")
		}
		if r.URL.Path != "/library/sections/watchlist/all" {
			t.Error("wrong endpoint")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"MediaContainer":{"size":1,"totalSize":1,"Metadata":[{"guid":"plex://movie/example","type":"movie","Guid":[{"id":"tmdb://1"}]}]}}`))
	}))
	defer srv.Close()
	s.o.PlexBaseURL = srv.URL
	s.o.Tokens = func(_ context.Context, uid int64) (string, error) {
		if uid != 7 {
			t.Error("wrong viewer")
		}
		return "account-token", nil
	}
	ctx := context.Background()
	cfg, _ := s.Settings(ctx)
	cfg.Plex = true
	cfg.Trakt = false
	if e := s.SaveSettings(ctx, cfg); e != nil {
		t.Fatal(e)
	}
	if e := s.Sync(ctx, &core.User{ID: 7}); e != nil {
		t.Fatal(e)
	}
	items, e := s.Items(ctx, &core.User{ID: 7})
	if e != nil || len(items) != 1 || calls != 1 {
		t.Fatalf("sync %v %v calls %d", items, e, calls)
	}
}
func TestOwnerRouterUsesRealSettingsAndViewer(t *testing.T) {
	s, _, _, _, _, _ := setup(t)
	s.o.Users = func(context.Context) ([]core.User, error) { return []core.User{{ID: 1}}, nil }
	r := httptest.NewRequest("PUT", "/settings", strings.NewReader(`{"enabled":true,"checkHours":0}`))
	w := httptest.NewRecorder()
	s.Router().ServeHTTP(w, r)
	if w.Code != 400 {
		t.Fatalf("bad interval accepted %d", w.Code)
	}
	r = httptest.NewRequest("PUT", "/users/1/items/"+core.MovieKey(1).String(), nil)
	w = httptest.NewRecorder()
	s.Router().ServeHTTP(w, r)
	if w.Code != 200 {
		t.Fatalf("reminder failed %d %s", w.Code, w.Body.String())
	}
	r = httptest.NewRequest("GET", "/users/1/", nil)
	w = httptest.NewRecorder()
	s.Router().ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Released") {
		t.Fatalf("no persisted reminder %d %s", w.Code, w.Body.String())
	}
}

func TestRouterItemsFailureIs500(t *testing.T) {
	s, _, _, _, _, _ := setup(t)
	s.o.Users = func(context.Context) ([]core.User, error) { return []core.User{{ID: 1}}, nil }
	// Make Sync succeed trivially so only the Items read can fail.
	// Check is now a background job and rejects monitoring without a resolver.
	s.o.Trakt, s.o.Resolver = nil, nil
	if _, e := s.db.ExecContext(context.Background(), `DROP TABLE watchlist_items`); e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct{ method, path string }{
		{"GET", "/users/1/"},
		{"POST", "/users/1/sync"},
	} {
		w := httptest.NewRecorder()
		s.Router().ServeHTTP(w, httptest.NewRequest(tc.method, tc.path, nil))
		if w.Code != 500 {
			t.Fatalf("%s %s: got %d (%s), want 500", tc.method, tc.path, w.Code, w.Body.String())
		}
	}
	w := httptest.NewRecorder()
	s.Router().ServeHTTP(w, httptest.NewRequest("POST", "/users/1/check", nil))
	if w.Code != http.StatusConflict {
		t.Fatalf("disabled check: got %d (%s), want 409", w.Code, w.Body.String())
	}
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestRunLogsSyncCheckAndRecordPassFailures(t *testing.T) {
	s, _, _, _, src, _ := setup(t)
	src.err = errors.New("upstream unavailable")
	s.o.Users = func(context.Context) ([]core.User, error) { return []core.User{{ID: 1}}, nil }
	// Items (used by Check) and recordPass now fail; Sync fails upstream.
	for _, q := range []string{`DROP TABLE watchlist_items`, `DROP TABLE watchlist_meta`} {
		if _, e := s.db.ExecContext(context.Background(), q); e != nil {
			t.Fatal(e)
		}
	}
	out := &lockedBuffer{}
	s.o.Logger = slog.New(slog.NewTextHandler(out, nil))

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); s.Run(ctx) }()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		got := out.String()
		if strings.Contains(got, "watchlist sync failed") && strings.Contains(got, "watchlist check failed") && strings.Contains(got, "watchlist: record pass failed") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Run did not stop")
	}
	got := out.String()
	for _, want := range []string{"watchlist sync failed", "watchlist check failed", "watchlist: record pass failed"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in log output:\n%s", want, got)
		}
	}
}

func TestAvailabilityRetractsAfterConfirmedMissingRelease(t *testing.T) {
	onFakeClock(t, func(t *testing.T) {
		s, res, _, note, _, now := setup(t)
		ctx := context.Background()
		u := &core.User{ID: 1}
		if e := s.Sync(ctx, u); e != nil {
			t.Fatal(e)
		}
		if e := s.Check(ctx, u); e != nil {
			t.Fatal(e)
		}
		res.fail = true
		*now = now.Add(7 * time.Hour)
		if e := s.Check(ctx, u); e != nil {
			t.Fatal(e)
		}
		items, e := s.Items(ctx, u)
		if e != nil {
			t.Fatal(e)
		}
		for _, it := range items {
			if it.Title.Key == core.MovieKey(1) && !it.AvailableAt.IsZero() {
				t.Fatal("missing release still advertised available")
			}
		}
		res.fail = false
		*now = now.Add(7 * time.Hour)
		if e := s.Check(ctx, u); e != nil {
			t.Fatal(e)
		}
		if note.calls != 2 {
			t.Fatal("new availability transition not notified")
		}
	})
}

func TestContainsViewerAndMutation(t *testing.T) {
	s, _, _, _, _, _ := setup(t)
	ctx := context.Background()
	u := &core.User{ID: 1}
	key := core.MovieKey(1)
	if err := s.Remind(ctx, u, key); err != nil {
		t.Fatal(err)
	}
	yes, err := s.Contains(ctx, 1, key)
	if err != nil || !yes {
		t.Fatalf("membership %v %v", yes, err)
	}
	yes, err = s.Contains(ctx, 2, key)
	if err != nil || yes {
		t.Fatalf("viewer isolation %v %v", yes, err)
	}
	if err = s.Remove(ctx, 1, key); err != nil {
		t.Fatal(err)
	}
	yes, err = s.Contains(ctx, 1, key)
	if err != nil || yes {
		t.Fatalf("removal %v %v", yes, err)
	}
}

func TestAvailabilityStatusUsesPersistedSchedule(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
	s := New(db, Options{SyncInterval: time.Hour, Now: func() time.Time { return now }})
	s.recordPass(ctx)
	j, err := s.availabilityStatus(ctx, 1)
	if want := now.Add(time.Hour); err != nil || !j.NextCheck.Equal(want) {
		t.Fatalf("next check=%v, want %v, err=%v", j.NextCheck, want, err)
	}
}
