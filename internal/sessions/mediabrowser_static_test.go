package sessions

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestMediaBrowserConcurrentStaticRanges(t *testing.T) {
	for _, surface := range []frontend.Frontend{mediabrowser.Jellyfin{MachineID: "test"}, mediabrowser.Emby{MachineID: "test"}} {
		t.Run(string(surface.Describe().ID), func(t *testing.T) {
			testMediaBrowserConcurrentStaticRanges(t, surface)
		})
	}
}

func testMediaBrowserConcurrentStaticRanges(t *testing.T, surface frontend.Frontend) {
	protocol := surface.Describe().ID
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
	token, err := grants.Issue(ctx, viewerID, nil, string(protocol), core.Device{ID: "device"})
	if err != nil {
		t.Fatal(err)
	}
	events := NewEventBus(nil, active)
	defer events.Close()
	pb := &heartbeatLazyPlayback{
		fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4},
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
	lazy, err := NewLazyStreams(db, b, protocol, grants, time.Hour, func(*http.Request) bool { return false })
	if err != nil {
		t.Fatal(err)
	}
	inst, err := surface.Mount(ctx, frontend.Host{
		Identity: frontendtest.Identity{ResolveFunc: func(ctx context.Context, token string) (*core.Viewer, error) {
			return grants.Resolve(ctx, string(protocol), token)
		}},
		Sessions: BindSurface(b, protocol), LazyStreams: lazy, Capabilities: frontendtest.Capabilities{},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close(ctx)
	call := func(method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		r.Header.Set("Authorization", `MediaBrowser Token="`+token+`", DeviceId="device"`)
		if method == http.MethodGet {
			r.Header.Set("Range", "bytes=0-4")
		}
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		return w
	}
	get := func(key core.RatingKey) *httptest.ResponseRecorder {
		return call(http.MethodGet, "/Videos/"+ids.RatingKeyGUID(key)+"/stream?Static=true", "")
	}
	check := func(w *httptest.ResponseRecorder) {
		t.Helper()
		if w.Code != http.StatusOK || w.Body.String() != "range" {
			t.Fatalf("read returned %d %q", w.Code, w.Body.String())
		}
	}
	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- get(1) }()
	defer func() { cancel(); <-first }()
	select {
	case <-pb.started:
	case w := <-first:
		first <- w
		t.Fatalf("first read failed before it reached the source: %d %q", w.Code, w.Body.String())
	}
	check(get(2))
	clock.Add(int64(rangeIdleTimeout))
	b.expireRangeSessions()
	checkItems := func(items ...core.RatingKey) {
		t.Helper()
		viewer, err := active(ctx, viewerID)
		if err != nil {
			t.Fatal(err)
		}
		rows, err := b.Sessions(ctx, frontend.SessionAccess{Viewer: viewer, Device: core.Device{ID: "device"}, Protocol: protocol})
		if err != nil || len(rows) != len(items) {
			t.Fatalf("expected sessions for %v, got %+v (%v)", items, rows, err)
		}
		for _, row := range rows {
			if row.Device.ID != "device" || !slices.Contains(items, row.Item) {
				t.Fatalf("unexpected item or device: %+v", row)
			}
		}
	}
	checkItems(1)
	close(pb.release)
	w := <-first
	first <- w
	check(w)
	check(get(1))
	if pb.prepares != 2 {
		t.Fatalf("same-item ranges did not reuse the source: %d prepares", pb.prepares)
	}

	play := func(key core.RatingKey) {
		t.Helper()
		w := call(http.MethodPost, "/Items/"+ids.RatingKeyGUID(key)+"/PlaybackInfo", `{"IsPlayback":true,"EnableDirectPlay":true}`)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "/sessions/media/") {
			t.Fatalf("playback start failed: %d %s", w.Code, w.Body)
		}
	}
	play(2)
	checkItems(2)
	check(get(1))
	checkItems(1, 2)
	play(3)
	checkItems(3)
	check(get(1))
	w = call(http.MethodPost, "/Sessions/Playing", `{"ItemId":"`+ids.RatingKeyGUID(1)+`"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("start report failed: %d %s", w.Code, w.Body)
	}
	checkItems(1)
}
