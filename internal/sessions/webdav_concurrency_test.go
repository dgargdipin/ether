package sessions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontends/webdav"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestWebDAVConcurrentRanges(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	db := store.OpenTest(t)
	users, err := auth.New(ctx, db, auth.Options{})
	if err != nil {
		t.Fatal(err)
	}
	local, err := identity.NewLocal(db)
	if err != nil {
		t.Fatal(err)
	}
	viewerID, err := local.CreateViewer(ctx, "offline-viewer", "password-1234")
	if err != nil {
		t.Fatal(err)
	}
	if err := users.RefreshViewers(ctx); err != nil {
		t.Fatal(err)
	}
	active := users.ActiveUser
	grants, err := identity.NewGrants(db, users, time.Hour, nil)
	if err != nil {
		t.Fatal(err)
	}
	password, err := grants.Issue(ctx, viewerID, nil, "webdav", core.Device{ID: "mount"})
	if err != nil {
		t.Fatal(err)
	}
	events := NewEventBus(nil, active)
	defer events.Close()
	pb := &heartbeatLazyPlayback{
		fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 2},
		started:      make(chan struct{}), release: make(chan struct{}), cancelled: make(chan struct{}),
	}
	lookup := func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
		return &core.Title{Key: key, Type: core.TypeMovie}, nil
	}
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	now := func() time.Time { return time.Unix(0, clock.Load()) }
	b, err := NewBroker(BrokerDeps{SurfacePolicy: testSessionPolicy, Events: events, Playback: pb, Transcoder: fakeBrokerTranscoder{}, Progress: &fakeProgress{}, ActiveViewer: active, CanPlay: func(*core.Viewer, bool, time.Time) bool { return true }, BitrateLimit: func(*core.Viewer) int { return 0 }, OnTimeline: func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {}, Lookup: lookup, MediaLookup: lookup, Now: now})
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close(context.Background())
	lazy, err := NewLazyStreams(db, b, "webdav", grants, time.Hour, func(*http.Request) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	inst, err := (webdav.Frontend{}).Mount(ctx, frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(ctx context.Context, token string) (*core.Viewer, error) {
			return grants.Resolve(ctx, "webdav", token)
		}},
		Experience: frontendtest.Experience{
			ViewsFunc: func(context.Context, *core.Viewer) ([]frontend.View, error) {
				return []frontend.View{{ID: "movies", Type: "movie"}}, nil
			},
			LibraryItemsFunc: func(context.Context, *core.Viewer, core.Device, string, frontend.ItemQuery) (frontend.Page, error) {
				return frontend.Page{Total: 2, Items: []frontend.Title{
					{Key: core.MovieKey(1), Type: "movie", Title: "Alpha"},
					{Key: core.MovieKey(2), Type: "movie", Title: "Beta"},
				}}, nil
			},
		},
		Sessions: BindSurface(b, "webdav"), LazyStreams: lazy, Capabilities: frontendtest.Capabilities{},
		ClientIP: func(*http.Request) (netip.Addr, bool) { return netip.MustParseAddr("192.168.1.5"), true },
	})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close(ctx)
	get := func(name string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "/webdav/Movies/"+name+"/"+name+".mkv", nil).WithContext(ctx)
		r.SetBasicAuth(strconv.FormatInt(viewerID, 10), password)
		r.Header.Set("Range", "bytes=0-4")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	check := func(w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusOK || w.Body.String() != "range" {
			t.Fatalf("read returned %d %q", w.Code, w.Body.String())
		}
	}
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- get("Alpha") }()
	defer func() { cancel(); <-first }()
	select {
	case <-pb.started:
	case w := <-first:
		first <- w
		t.Fatalf("first read failed before it reached the source: %d %q", w.Code, w.Body.String())
	}
	check(get("Beta"))
	check(get("Alpha"))
	b.mu.Lock()
	deviceIDs := map[string]bool{}
	for _, session := range b.sessions {
		deviceIDs[session.public.Device.ID] = true
	}
	b.mu.Unlock()
	if len(deviceIDs) != 1 {
		t.Fatalf("the mount appeared as multiple devices: %v", deviceIDs)
	}
	clock.Add(int64(rangeIdleTimeout))
	b.expireRangeSessions()
	sources := pb.Sessions()
	if len(sources) != 1 || sources[0].Key != core.MovieKey(1) {
		t.Fatalf("expiry should retire the finished file and preserve the active read: %+v", sources)
	}

	close(pb.release)
	w := <-first
	first <- w
	check(w)
	check(get("Alpha"))
	if pb.prepares != 2 {
		t.Fatalf("same-file ranges should reuse their source, got %d prepares", pb.prepares)
	}
	clock.Add(int64(rangeIdleTimeout))
	b.expireRangeSessions()
	if len(pb.Sessions()) != 0 {
		t.Fatal("finished read still held a playback slot")
	}
	check(get("Beta"))
}
