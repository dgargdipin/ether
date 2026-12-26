package vela

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
	"github.com/braedonsaunders/ether/internal/disc/bdj/stream"
	"github.com/braedonsaunders/ether/internal/disc/dvd"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

type testDiscBackend struct {
	open func(context.Context, context.Context, frontend.PlanRequest) (frontend.DiscSource, error)
}

type cachedTestDiscBackend struct{ testDiscBackend }

func (cachedTestDiscBackend) CachedDisc(int64, frontend.RatingKey) (string, disc.DiscFormat) {
	return "bluray", disc.HDMV
}

type prewarmCountingDiscBackend struct {
	testDiscBackend
	prewarms atomic.Int32
}

func (b *prewarmCountingDiscBackend) PrewarmDisc(frontend.PlanRequest, string) {
	b.prewarms.Add(1)
}

func (b testDiscBackend) OpenDisc(ctx, lifetime context.Context, req frontend.PlanRequest, _ string) (frontend.DiscSource, error) {
	return b.open(ctx, lifetime, req)
}

type testDiscEngine struct {
	d      disc.Disc
	closed chan struct{}
}

func (e *testDiscEngine) Start(_ context.Context, d disc.Disc) (disc.DiscState, error) {
	e.d = d
	url, err := d.Asset("image/png", []byte("test-atlas"))
	if err != nil {
		return disc.DiscState{}, err
	}
	stream, err := d.Stream(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.m3u8":
			_, _ = w.Write([]byte("#EXTM3U\nfragment.m4s\n"))
		case "/fragment.m4s":
			_, _ = w.Write([]byte("fragment"))
		default:
			http.NotFound(w, r)
		}
	}))
	return disc.DiscState{Mode: disc.Scene, Scene: &disc.MenuScene{
		ID: "top", Width: 720, Height: 480, Aspect: "4:3",
		Background: &disc.MenuBackground{Kind: "still", URL: url}, Sounds: map[string]string{"stream": stream + "index.m3u8"},
	}}, err
}

func (e *testDiscEngine) Input(ctx context.Context, in disc.DiscInput) (disc.DiscState, error) {
	if in.Action == "playback" {
		return disc.DiscState{Mode: disc.Ended, Reason: "stopped"}, nil
	}
	plan, err := e.d.Playback(ctx, disc.PlaybackTarget{DVD: &disc.DVDTarget{Title: 2, VTS: 1, PGC: 3, FirstSector: 10, LastSector: 25}, StartSeconds: 5})
	return disc.DiscState{Mode: disc.Play, Plan: plan, Menus: &disc.DiscMenus{Top: true}}, err
}

func (e *testDiscEngine) Close() error {
	close(e.closed)
	return nil
}

type discTestIdentity struct{ identityFake }

func (discTestIdentity) ResolveDevice(_ context.Context, token string, _ frontend.Device) (*frontend.Viewer, time.Time, error) {
	id := int64(1)
	if token == "other" {
		id = 2
	}
	return &frontend.Viewer{ID: id}, time.Now().Add(time.Hour), nil
}

func (discTestIdentity) GrantScope(_ context.Context, token string, _ frontend.Device) (string, error) {
	return token, nil
}

func testDiscSessions(factories map[disc.DiscFormat]disc.Factory, enabled func() bool) func(context.Context) frontend.DiscMenuSessions {
	return func(ctx context.Context) frontend.DiscMenuSessions {
		return disc.NewService(ctx, disc.ServiceOptions{Factories: factories, Enabled: enabled})
	}
}

type unreadyDiscSidecar struct{ *stream.FakeSidecar }

func (unreadyDiscSidecar) Start(context.Context, disc.Disc, stream.Feed) error { return nil }

func TestDiscInputNavigationNotReady(t *testing.T) {
	ctx := t.Context()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE vela_replays(key TEXT PRIMARY KEY,digest TEXT NOT NULL,response BLOB,expires INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}

	engine := stream.NewEngine(func() stream.Sidecar {
		return unreadyDiscSidecar{stream.NewFakeSidecar(stream.FakeSidecarConfig{})}
	}, stream.WithEncoderDisabled(true))
	discs := disc.NewService(ctx, disc.ServiceOptions{Factories: map[disc.DiscFormat]disc.Factory{
		disc.BDJ: func() disc.Engine { return engine },
	}})
	t.Cleanup(discs.Close)
	f := Frontend{DB: db, ReplayKey: make([]byte, 32), NewDiscSessions: func(context.Context) frontend.DiscMenuSessions { return discs }}
	inst, err := f.Mount(ctx, frontend.Host{
		Identity: discTestIdentity{}, Experience: frontendtest.Experience{},
		Sessions: frontendtest.Sessions{}, Capabilities: frontendtest.Capabilities{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })

	owner := disc.Owner{Viewer: 1, Grant: "viewer"}
	created, err := discs.Create(ctx, owner, disc.DiscSessionRequest{
		TitleID: ids.RatingKeyGUID(1), Start: "topMenu", FormatHint: disc.BDJ,
		Viewport: disc.Viewport{Width: 640, Height: 480},
	}, func(context.Context, context.Context) (disc.Binding, error) {
		return disc.Binding{Format: disc.BDJ}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	state, err := discs.Poll(ctx, owner, created.ID, &created.Revision)
	if err != nil || state.State.Mode != disc.Stream || state.Revision != 2 || state.State.NavigationReady {
		t.Fatalf("initial BD-J stream = %+v, %v", state, err)
	}

	post := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/vela/v0/disc-sessions/"+created.ID+"/input",
			strings.NewReader(`{"idempotencyKey":"early-key","revision":2,"action":"key","key":"down"}`))
		req.Header.Set("Authorization", "Bearer viewer")
		req.Header.Set("X-Vela-Device-Id", "device")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, req)
		return w
	}
	w := post()
	if w.Code != http.StatusTooEarly || w.Header().Get("Retry-After") != "1" ||
		!strings.Contains(w.Body.String(), `"code":"navigation_not_ready"`) {
		t.Fatalf("BD-J input: status=%d retry=%q body=%s", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
	if err := engine.Session().PushMediaEvent(ctx, stream.MediaEvent{Kind: stream.MediaEventPlaylist, Playlist: 0}); err != nil {
		t.Fatal(err)
	}
	ready, err := discs.Poll(ctx, owner, created.ID, &state.Revision)
	if err != nil || !ready.State.NavigationReady {
		t.Fatalf("authored playlist did not publish readiness: %+v, %v", ready, err)
	}
	if w := post(); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"stale_revision"`) {
		t.Fatalf("retry should see the new revision: status=%d body=%s", w.Code, w.Body)
	}
}

func TestDiscWarmMenuUnavailable(t *testing.T) {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/vela/v0/disc-sessions/test/input", nil)
	(&instance{}).discProblem(w, r, nil, disc.WarmMenuUnavailable{})
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"code":"warm_menu_unavailable"`) {
		t.Fatalf("warm menu outcome: status=%d body=%s", w.Code, w.Body)
	}
}

func TestDiscSessionHTTP(t *testing.T) {
	ctx := t.Context()
	discMenusEnabled := true
	closed := make(chan struct{})
	bindingClosed := make(chan struct{})
	prepareStarted := make(chan struct{})
	prepareRelease := make(chan struct{})
	var prepareStartOnce, prepareReleaseOnce sync.Once
	t.Cleanup(func() { prepareReleaseOnce.Do(func() { close(prepareRelease) }) })
	item := frontend.RatingKey(1)
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE vela_replays(key TEXT PRIMARY KEY,digest TEXT NOT NULL,response BLOB,expires INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	f := Frontend{
		DB: db, ReplayKey: make([]byte, 32),
		DiscMenusEnabled: func() bool { return discMenusEnabled },
		NewDiscSessions:  testDiscSessions(map[disc.DiscFormat]disc.Factory{disc.DVD: func() disc.Engine { return &testDiscEngine{closed: closed} }}, func() bool { return discMenusEnabled }),
		DiscSources: cachedTestDiscBackend{testDiscBackend{open: func(op context.Context, _ context.Context, r frontend.PlanRequest) (frontend.DiscSource, error) {
			if r.Viewer.ID != 1 {
				return frontend.DiscSource{}, frontend.ErrUnauthorized
			}
			prepareStartOnce.Do(func() { close(prepareStarted) })
			select {
			case <-prepareRelease:
			case <-op.Done():
				return frontend.DiscSource{}, op.Err()
			}
			if r.Item != item || r.Protocol != "vela" || r.Device.ID != "device" {
				t.Error("incorrect disc admission")
			}
			return frontend.DiscSource{
				Binding: disc.Binding{Format: disc.DVD, Close: func() { close(bindingClosed) }},
				Plan: func(_ context.Context, target disc.PlaybackTarget, intent frontend.PlayIntent) (frontend.PlayPlan, error) {
					if target.DVD == nil || target.DVD.PGC != 3 || target.DVD.LastSector != 25 || target.StartSeconds != 5 ||
						intent.Position != 5*time.Second || !intent.ViewerPlay {
						t.Error("incorrect authored target or player intent")
					}
					return frontend.PlayPlan{ID: "disc-plan", HLS: true, Decision: frontend.Decision{Kind: frontend.DecisionRemux}}, nil
				},
			}, nil
		}}},
	}
	playerClosed := make(chan struct{})
	player := frontendtest.Sessions{
		OpenFunc: func(_ context.Context, request frontend.OpenRequest) (frontend.Session, error) {
			if request.Viewer.ID != 1 || request.Device.ID != "device" || request.PlanID != "disc-plan" {
				t.Error("incorrect broker open")
			}
			return frontend.Session{ID: "playback", Item: item}, nil
		},
		StartStreamFunc: func(_ context.Context, access frontend.SessionAccess, id string, req frontend.StreamRequest) (string, error) {
			if id != "playback" || access.Viewer.ID != 1 || req.Position != 5*time.Second || req.Format != frontend.StreamHLS || !req.PrimeOpening {
				t.Error("incorrect broker stream")
			}
			return "/sessions/media/playback/test/index.m3u8", nil
		},
		StopFunc: func(_ context.Context, _ frontend.SessionAccess, id string) error {
			if id != "playback" {
				t.Error("incorrect broker stop")
			}
			close(playerClosed)
			return nil
		},
	}
	editions := &versionsEditionsFake{}
	inst, err := f.Mount(ctx, frontend.Host{
		Identity: discTestIdentity{}, Experience: frontendtest.Experience{
			ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
				return frontend.ItemDetail{Title: frontend.Title{Key: item, Type: frontend.TypeMovie}}, nil
			},
		},
		Editions: editions, VersionHandles: &versionsHandlesFake{item: item},
		Sessions: player, Capabilities: frontendtest.Capabilities{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	h := inst.Handler()
	request := func(method, path, token, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(payload))
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
			req.Header.Set("X-Vela-Device-Id", "device")
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	root := "/vela/v0/disc-sessions"
	payload := `{"idempotencyKey":"create","titleId":"` + ids.RatingKeyGUID(item) + `","start":"topMenu","viewport":{"width":720,"height":480},"pointer":true}`
	unauthorized := request("POST", root, "other", payload)
	var refused disc.DiscSession
	if json.Unmarshal(unauthorized.Body.Bytes(), &refused) != nil || unauthorized.Code != http.StatusOK || !refused.State.Preparing {
		t.Fatalf("unauthorized create placeholder: %d %s", unauthorized.Code, unauthorized.Body)
	}
	if failed := request("GET", root+"/"+refused.ID+"/state?after=1", "other", ""); failed.Code != http.StatusOK || !strings.Contains(failed.Body.String(), `"mode":"ended"`) || !strings.Contains(failed.Body.String(), `"code":"unauthorized"`) {
		t.Fatalf("unauthorized terminal state: %d %s", failed.Code, failed.Body)
	}
	// Source preparation is parked on prepareRelease: create can only
	// return here because it does not wait for it.
	w := request("POST", root, "viewer", payload)
	var s disc.DiscSession
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil || w.Code != 200 || s.Revision != 1 || s.Format != disc.HDMV || s.State.Scene == nil || s.State.Scene.Buttons == nil || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("create: %d %s (%v)", w.Code, w.Body, err)
	}
	if replay := request("POST", root, "viewer", payload); replay.Code != 200 || replay.Body.String() != w.Body.String() {
		t.Fatalf("create replay: %d %s", replay.Code, replay.Body)
	}
	<-prepareStarted // background preparation started
	prepareReleaseOnce.Do(func() { close(prepareRelease) })
	root += "/" + s.ID
	w = request("GET", root+"/state?after=1", "viewer", "")
	s = disc.DiscSession{}
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil || w.Code != 200 || s.Revision != 2 || s.Format != disc.DVD || s.State.Preparing {
		t.Fatalf("ready: %d %s (%v)", w.Code, w.Body, err)
	}
	asset := s.State.Scene.Background.URL
	streamURL := s.State.Scene.Sounds["stream"]
	if !strings.HasPrefix(streamURL, "/sessions/media/"+s.ID+"/") {
		t.Fatalf("signed stream is outside the media broker: %s", streamURL)
	}
	if w := request("GET", streamURL, "", ""); w.Code != 200 || w.Body.String() != "#EXTM3U\nfragment.m4s\n" {
		t.Fatalf("signed stream: %d %s", w.Code, w.Body)
	}
	fragmentURL := strings.TrimSuffix(streamURL, "index.m3u8") + "fragment.m4s"
	if w := request("GET", fragmentURL, "", ""); w.Code != 200 || w.Body.String() != "fragment" {
		t.Fatalf("signed fragment: %d %s", w.Code, w.Body)
	}
	badGrant := "/sessions/media/" + s.ID + "/invalid/disc/fragment.m4s"
	matcher := inst.(frontend.DedicatedSharedRouteMatcher)
	for _, path := range []string{streamURL, fragmentURL, badGrant} {
		if !matcher.MatchesDedicatedSharedRoute(path) {
			t.Fatalf("Vela did not claim its disc session route: %s", path)
		}
	}
	if matcher.MatchesDedicatedSharedRoute("/sessions/media/unknown/invalid/disc/fragment.m4s") {
		t.Fatal("Vela claimed a disc route for an unknown session")
	}
	if w := request("GET", badGrant, "", ""); w.Code != 404 {
		t.Fatalf("invalid media grant: %d %s", w.Code, w.Body)
	}
	if w := request("GET", asset, "", ""); w.Code != 200 || w.Body.String() != "test-atlas" {
		t.Fatalf("signed asset: %d %s", w.Code, w.Body)
	}
	if w := request("GET", asset+"0", "", ""); w.Code != 404 {
		t.Fatalf("invalid signature: %d", w.Code)
	}
	if w := request("GET", root+"/state", "other", ""); w.Code != 404 {
		t.Fatalf("cross-viewer: %d", w.Code)
	}
	poll := make(chan *httptest.ResponseRecorder, 1)
	go func() { poll <- request("GET", root+"/state?after=2", "viewer", "") }()
	w = request("POST", root+"/input", "viewer", `{"idempotencyKey":"play","revision":2,"action":"activate","button":"2"}`)
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil || w.Code != 200 || s.Revision != 3 || s.State.Mode != disc.Play || s.State.Plan["positionSeconds"] != float64(5) || s.State.Plan["sessionId"] != "playback" {
		t.Fatalf("play: %d %s (%v)", w.Code, w.Body, err)
	}
	editions.mu.Lock()
	requests := editions.slotRequests
	editions.mu.Unlock()
	if requests != 0 {
		t.Fatalf("disc title handoff queried %d version menus before publishing the plan", requests)
	}
	select {
	case w := <-poll:
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"revision":3`) {
			t.Fatalf("poll: %d %s", w.Code, w.Body)
		}
	case <-time.After(time.Second):
		t.Fatal("poll did not observe new revision")
	}
	w = request("POST", root+"/input", "viewer", `{"idempotencyKey":"stale","revision":2,"action":"key","key":"ok"}`)
	if w.Code != 409 || !strings.Contains(w.Body.String(), `"code":"stale_revision"`) || !strings.Contains(w.Body.String(), `"detail":{"session"`) {
		t.Fatalf("stale revision: %d %s", w.Code, w.Body)
	}
	w = request("POST", root+"/input", "viewer", `{"idempotencyKey":"ended","revision":3,"action":"playback","event":"ended","positionSeconds":0}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"mode":"ended"`) {
		t.Fatalf("ended: %d %s", w.Code, w.Body)
	}
	if w := request("DELETE", root, "viewer", ""); w.Code != 204 {
		t.Fatalf("delete: %d %s", w.Code, w.Body)
	}
	select {
	case <-bindingClosed:
	default:
		select {
		case <-bindingClosed:
		case <-time.After(time.Second):
			t.Fatal("binding did not close")
		}
	}
	<-closed
	<-playerClosed
	if w := request("GET", asset, "", ""); w.Code != 404 {
		t.Fatalf("deleted asset: %d", w.Code)
	}
	if w := request("GET", fragmentURL, "", ""); w.Code != 404 {
		t.Fatalf("deleted fragment: %d", w.Code)
	}
	discMenusEnabled = false
	w = request("GET", "/vela/v0/capabilities", "", "")
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"discMenus":{"available":false`) {
		t.Fatalf("disabled disc capability: %d %s", w.Code, w.Body)
	}
	disabledPayload := strings.Replace(payload, `"idempotencyKey":"create"`, `"idempotencyKey":"disabled"`, 1)
	if w := request("POST", "/vela/v0/disc-sessions", "viewer", disabledPayload); w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), `"code":"feature_unavailable"`) {
		t.Fatalf("disabled disc create: %d %s", w.Code, w.Body)
	}
	i := inst.(*instance)
	projected := object{}
	i.projectCachedDisc(httptest.NewRequest(http.MethodGet, "/", nil), projected, &frontend.Viewer{ID: 1}, frontend.Title{Key: item})
	if _, ok := projected["disc"]; ok {
		t.Fatalf("disabled title projected disc action: %+v", projected)
	}
	if _, ok := i.discVersionMeta(1, item, frontend.ReleaseVariant{DiscFormat: "dvd"}); ok {
		t.Fatal("disabled disc version remained a menu target")
	}
}

func TestDiscMenusOffTitleDetailDoesNoDiscWork(t *testing.T) {
	item := frontend.MovieKey(901)
	db := openVelaTestReplayDB(t)
	backend := &prewarmCountingDiscBackend{testDiscBackend: testDiscBackend{open: func(context.Context, context.Context, frontend.PlanRequest) (frontend.DiscSource, error) {
		t.Fatal("disabled title detail opened a disc source")
		return frontend.DiscSource{}, disc.ErrUnsupported
	}}}
	editions := &versionsEditionsFake{slots: []frontend.ReleaseVariant{{
		ID: "slot:disc", DiscFormat: "dvd", Release: frontend.Release{ID: "disc-release", Name: "Movie.DVD9-GRP"},
	}}}
	host := frontend.Host{
		Identity: identityFake{}, Capabilities: frontendtest.Capabilities{}, Editions: editions,
		Sessions:       &versionsSessionsFake{},
		VersionHandles: &versionsHandlesFake{item: item, toUUID: map[string]string{"slot:disc": "11111111-1111-4111-8111-111111111111"}},
		Experience: frontendtest.Experience{
			ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
				return frontend.ItemDetail{Title: frontend.Title{Key: item, Type: frontend.TypeMovie, Title: "Disc Movie"}}, nil
			},
			UserDataFunc: func(context.Context, *frontend.Viewer, []frontend.RatingKey) (map[frontend.RatingKey]frontend.WatchStatus, error) {
				return map[frontend.RatingKey]frontend.WatchStatus{}, nil
			},
		},
	}
	inst, err := (Frontend{
		DB: db, ReplayKey: make([]byte, 32), DiscSources: backend,
		DiscMenusEnabled: func() bool { return false },
		NewDiscSessions:  testDiscSessions(map[disc.DiscFormat]disc.Factory{disc.DVD: dvd.NewEngine}, func() bool { return false }),
	}).Mount(t.Context(), host)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, velaReq(http.MethodGet, "/vela/v0/titles/"+ids.RatingKeyGUID(item), ""))
	if w.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", w.Code, w.Body)
	}
	if got := backend.prewarms.Load(); got != 0 {
		t.Fatalf("disabled title detail queued %d disc prewarms", got)
	}
	if got := editions.slotRequests; got != 0 {
		t.Fatalf("disabled title detail performed %d disc candidate projections", got)
	}
}

func TestDiscSessionFormatHintPrefersRequestedVersion(t *testing.T) {
	item := frontend.MovieKey(902)
	service := disc.NewService(t.Context(), disc.ServiceOptions{Factories: map[disc.DiscFormat]disc.Factory{
		disc.DVD: dvd.NewEngine, disc.HDMV: dvd.NewEngine,
	}})
	t.Cleanup(service.Close)
	handle := "11111111-1111-4111-8111-222222222222"
	release := "release:bluray"
	i := &instance{
		discs:       service,
		discSources: cachedTestDiscBackend{},
		host: frontend.Host{
			VersionHandles: &versionsHandlesFake{item: item, toUUID: map[string]string{release: handle}},
			Editions: &versionsEditionsFake{slots: []frontend.ReleaseVariant{{
				ID: release, DiscFormat: "bluray", Release: frontend.Release{ID: release, Name: "Movie.COMPLETE.BLURAY"},
			}}},
			Experience: frontendtest.Experience{ItemFunc: func(context.Context, frontend.ItemRequest) (frontend.ItemDetail, error) {
				return frontend.ItemDetail{Title: frontend.Title{Key: item, Type: frontend.TypeMovie}}, nil
			}},
		},
	}
	got := i.discSessionFormatHint(t.Context(), &frontend.Viewer{ID: 1}, frontend.Device{ID: "device"}, item, handle, frontend.ClientCaps{})
	if got != disc.HDMV {
		t.Fatalf("requested Blu-ray hint = %q, want hdmv (cached title offer is DVD)", got)
	}
	i.host.Capabilities = frontendtest.Capabilities{}
	title := frontend.Title{Key: item, Type: frontend.TypeMovie}
	viewer := &frontend.Viewer{ID: 1}
	projected := object{}
	request := httptest.NewRequest(http.MethodGet, "/vela/v0/titles/"+ids.RatingKeyGUID(item), nil)
	i.projectDiscVersion(request, projected, viewer, title, true)
	meta, ok := projected["disc"].(frontend.TitleDisc)
	if !ok || meta.Format != "bluray" || meta.VersionID != handle || meta.MenuFormat != "" || meta.Menus != "none" {
		t.Fatalf("unverified Blu-ray must identify its copy without offering a menu: %+v", projected)
	}
}

func TestDiscSessionInheritsNegotiatedCapabilitiesAndViewport(t *testing.T) {
	ctx := t.Context()
	item := frontend.RatingKey(1)
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE vela_replays(key TEXT PRIMARY KEY,digest TEXT NOT NULL,response BLOB,expires INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}

	var gotCapReqs []frontend.CapabilityRequest
	var gotPlanReqs []frontend.PlanRequest
	var gotIntents []frontend.PlayIntent
	var gotStreamReqs []frontend.StreamRequest

	f := Frontend{
		DB: db, ReplayKey: make([]byte, 32),
		NewDiscSessions: testDiscSessions(map[disc.DiscFormat]disc.Factory{
			disc.DVD: func() disc.Engine { return &testDiscEngine{closed: make(chan struct{})} },
		}, nil),
		DiscSources: testDiscBackend{open: func(_ context.Context, _ context.Context, r frontend.PlanRequest) (frontend.DiscSource, error) {
			gotPlanReqs = append(gotPlanReqs, r)
			return frontend.DiscSource{
				Binding: disc.Binding{Format: disc.DVD},
				Plan: func(_ context.Context, _ disc.PlaybackTarget, intent frontend.PlayIntent) (frontend.PlayPlan, error) {
					gotIntents = append(gotIntents, intent)
					return frontend.PlayPlan{ID: "disc-plan", HLS: true, Decision: frontend.Decision{Kind: frontend.DecisionTranscode}}, nil
				},
			}, nil
		}},
	}
	player := frontendtest.Sessions{
		OpenFunc: func(_ context.Context, request frontend.OpenRequest) (frontend.Session, error) {
			return frontend.Session{ID: "playback-" + request.Device.ID, Item: item}, nil
		},
		StartStreamFunc: func(_ context.Context, _ frontend.SessionAccess, _ string, req frontend.StreamRequest) (string, error) {
			gotStreamReqs = append(gotStreamReqs, req)
			return "/sessions/media/playback/test/index.m3u8", nil
		},
		StopFunc: func(_ context.Context, _ frontend.SessionAccess, _ string) error { return nil },
	}
	capFake := frontendtest.Capabilities{
		BuildFunc: func(_ context.Context, req frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
			gotCapReqs = append(gotCapReqs, req)
			return frontend.CapabilityResult{
				Client: frontend.ClientCaps{
					VideoCodecs:    slices.Clone(req.Device.VideoCodecs),
					HDR10:          req.Device.HDR10,
					MaxHeight:      req.Device.MaxHeight,
					MaxBitrateKbps: req.Device.MaxBitrateKbps,
				},
			}, nil
		},
	}
	inst, err := f.Mount(ctx, frontend.Host{
		Identity: discTestIdentity{}, Experience: frontendtest.Experience{},
		Sessions: player, Capabilities: capFake,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	h := inst.Handler()

	do := func(method, path, deviceID, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer viewer")
		req.Header.Set("X-Vela-Device-Id", deviceID)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	awaitReady := func(deviceID string, s *disc.DiscSession) {
		t.Helper()
		w := do(http.MethodGet, "/vela/v0/disc-sessions/"+s.ID+"/state?after=1", deviceID, "")
		*s = disc.DiscSession{}
		if err := json.Unmarshal(w.Body.Bytes(), s); err != nil || w.Code != http.StatusOK || s.Revision != 2 || s.State.Preparing {
			t.Fatalf("ready %s: %d %s (%v)", deviceID, w.Code, w.Body, err)
		}
	}

	// 1. Negotiate a 4K HDR10 + HEVC + AdaptiveHLS Android TV device.
	negBody := `{
		"idempotencyKey": "neg-hdr",
		"client": {
			"device": {"id": "tv-hdr", "name": "TV", "platform": "android-tv", "appVersion": "0.2.0"},
			"protocolVersions": [0],
			"containers": ["mp4", "mkv"],
			"videoCodecs": ["h264", "hevc"],
			"audioCodecs": ["aac", "ac3"],
			"subtitleFormats": ["webvtt"],
			"hls": true,
			"maxWidth": 3840,
			"maxHeight": 2160,
			"maxBitrate": 80000000,
			"hdr": ["hdr10"],
			"features": {"adaptiveHLS": true}
		}
	}`
	if w := do(http.MethodPost, "/vela/v0/negotiate", "tv-hdr", negBody); w.Code != http.StatusOK {
		t.Fatalf("negotiate: %d %s", w.Code, w.Body)
	}

	createBody := `{"idempotencyKey":"create-hdr","titleId":"` + ids.RatingKeyGUID(item) + `","start":"topMenu","viewport":{"width":1920,"height":1080},"pointer":false}`
	w := do(http.MethodPost, "/vela/v0/disc-sessions", "tv-hdr", createBody)
	if w.Code != http.StatusOK {
		t.Fatalf("create negotiated: %d %s", w.Code, w.Body)
	}
	var s disc.DiscSession
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	awaitReady("tv-hdr", &s)
	if w := do(http.MethodPost, "/vela/v0/disc-sessions/"+s.ID+"/input", "tv-hdr", `{"idempotencyKey":"play-hdr","revision":2,"action":"activate","button":"2"}`); w.Code != http.StatusOK {
		t.Fatalf("play negotiated: %d %s", w.Code, w.Body)
	}
	if w := do(http.MethodDelete, "/vela/v0/disc-sessions/"+s.ID, "tv-hdr", ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete negotiated: %d %s", w.Code, w.Body)
	}

	if len(gotPlanReqs) != 1 {
		t.Fatalf("expected 1 OpenDisc call for negotiated device, got %d", len(gotPlanReqs))
	}
	hdrReq := gotPlanReqs[0]
	if !slices.Contains(hdrReq.Caps.VideoCodecs, "hevc") || !hdrReq.Caps.HDR10 || hdrReq.Caps.MaxHeight != 2160 || hdrReq.Caps.MaxBitrateKbps != 80000 {
		t.Fatalf("negotiated disc caps lost: %+v", hdrReq.Caps)
	}
	if got := hdrReq.Intent.Options; got.MaxWidth != 3840 || got.MaxHeight != 2160 || got.MaxBitrateKbps != 80000 || got.ToneMapMaxHeight != 1080 || !got.DirectStream {
		t.Fatalf("negotiated disc DecideOptions = %+v", got)
	}
	if len(gotIntents) != 1 || gotIntents[0].Options.ToneMapMaxHeight != 1080 || gotIntents[0].Options.MaxHeight != 2160 || !gotIntents[0].DeclaredCaps {
		t.Fatalf("negotiated plan intent options = %+v", gotIntents)
	}
	if len(gotStreamReqs) != 1 || !gotStreamReqs[0].AdaptiveHLS {
		t.Fatalf("negotiated stream AdaptiveHLS = %+v, want true", gotStreamReqs)
	}

	// 2. Cold/unnegotiated device falls back to baseline codecs and caps output to viewport.
	coldBody := `{"idempotencyKey":"create-cold","titleId":"` + ids.RatingKeyGUID(item) + `","start":"topMenu","viewport":{"width":1920,"height":1080},"pointer":false}`
	w = do(http.MethodPost, "/vela/v0/disc-sessions", "cold-dev", coldBody)
	if w.Code != http.StatusOK {
		t.Fatalf("create cold: %d %s", w.Code, w.Body)
	}
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	awaitReady("cold-dev", &s)
	if w := do(http.MethodPost, "/vela/v0/disc-sessions/"+s.ID+"/input", "cold-dev", `{"idempotencyKey":"play-cold","revision":2,"action":"activate","button":"2"}`); w.Code != http.StatusOK {
		t.Fatalf("play cold: %d %s", w.Code, w.Body)
	}
	if w := do(http.MethodDelete, "/vela/v0/disc-sessions/"+s.ID, "cold-dev", ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete cold: %d %s", w.Code, w.Body)
	}

	if len(gotPlanReqs) != 2 {
		t.Fatalf("expected 2 OpenDisc calls, got %d", len(gotPlanReqs))
	}
	coldReq := gotPlanReqs[1]
	if !slices.Equal(coldReq.Caps.VideoCodecs, []string{"h264"}) || coldReq.Caps.HDR10 || coldReq.Caps.MaxHeight != 1080 {
		t.Fatalf("cold disc caps = %+v, want baseline h264 SDR with MaxHeight=1080", coldReq.Caps)
	}
	if got := coldReq.Intent.Options; got.MaxWidth != 1920 || got.MaxHeight != 1080 || got.ToneMapMaxHeight != 1080 || !got.DirectStream {
		t.Fatalf("cold disc DecideOptions = %+v, want viewport 1920x1080 + ToneMapMaxHeight=1080", got)
	}
	if len(gotStreamReqs) != 2 || gotStreamReqs[1].AdaptiveHLS {
		t.Fatalf("cold stream AdaptiveHLS = %+v, want false", gotStreamReqs[1])
	}
	if len(gotCapReqs) == 0 {
		t.Fatal("expected Capabilities.Build calls")
	}
}

type menuBackgroundDiscEngine struct {
	d disc.Disc
}

func (e *menuBackgroundDiscEngine) Start(ctx context.Context, d disc.Disc) (disc.DiscState, error) {
	e.d = d
	pl := 100
	target := disc.PlaybackTarget{Playlist: &pl, StartSeconds: 126.208, Menu: true}
	plan, err := d.Playback(ctx, target)
	if err != nil {
		if errors.Is(err, disc.ErrBackgroundUnavailable) && d.MenuStill != nil {
			ct, data, stillErr := d.MenuStill(ctx, target)
			if stillErr == nil {
				stillURL, assetErr := d.Asset(ct, data)
				if assetErr == nil {
					var audio *disc.MenuAudio
					audioTarget := target
					audioTarget.AudioOnly = true
					if audioPlan, audioErr := d.Playback(ctx, audioTarget); audioErr == nil {
						if u := disc.PrimaryPlanURL(audioPlan); u != "" {
							audio = &disc.MenuAudio{URL: u, Loop: true}
						}
					}
					return disc.DiscState{Mode: disc.Scene, Scene: &disc.MenuScene{
						ID: "top", Width: 1920, Height: 1080, Aspect: "16:9",
						Background: &disc.MenuBackground{Kind: "still", URL: stillURL},
						Audio:      audio,
					}}, nil
				}
			}
		}
		return disc.DiscState{}, err
	}
	return disc.DiscState{Mode: disc.Scene, Scene: &disc.MenuScene{
		ID: "top", Width: 1920, Height: 1080, Aspect: "16:9",
		Background: &disc.MenuBackground{Kind: "video", Plan: plan},
	}}, nil
}

func (e *menuBackgroundDiscEngine) Input(ctx context.Context, _ disc.DiscInput) (disc.DiscState, error) {
	pl := 200
	plan, err := e.d.Playback(ctx, disc.PlaybackTarget{Playlist: &pl, StartSeconds: 0, Menu: false})
	if err != nil {
		return disc.DiscState{}, err
	}
	return disc.DiscState{Mode: disc.Play, Plan: plan}, nil
}

func (e *menuBackgroundDiscEngine) Close() error { return nil }

func TestDiscMenuBackgroundClearsDeclaredCaps(t *testing.T) {
	ctx := t.Context()
	item := frontend.RatingKey(1)
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE vela_replays(key TEXT PRIMARY KEY,digest TEXT NOT NULL,response BLOB,expires INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}

	var gotIntent frontend.PlayIntent
	f := Frontend{
		DB: db, ReplayKey: make([]byte, 32),
		NewDiscSessions: testDiscSessions(map[disc.DiscFormat]disc.Factory{
			disc.HDMV: func() disc.Engine { return &menuBackgroundDiscEngine{} },
		}, nil),
		DiscSources: testDiscBackend{open: func(_ context.Context, _ context.Context, _ frontend.PlanRequest) (frontend.DiscSource, error) {
			return frontend.DiscSource{
				Binding: disc.Binding{Format: disc.HDMV},
				Plan: func(_ context.Context, _ disc.PlaybackTarget, intent frontend.PlayIntent) (frontend.PlayPlan, error) {
					gotIntent = intent
					return frontend.PlayPlan{ID: "menu-plan", HLS: true, Decision: frontend.Decision{Kind: frontend.DecisionTranscode}}, nil
				},
			}, nil
		}},
	}
	player := frontendtest.Sessions{
		OpenFunc: func(_ context.Context, _ frontend.OpenRequest) (frontend.Session, error) {
			return frontend.Session{ID: "menu-playback", Item: item}, nil
		},
		StartStreamFunc: func(_ context.Context, _ frontend.SessionAccess, _ string, _ frontend.StreamRequest) (string, error) {
			return "/sessions/media/menu-playback/test/index.m3u8", nil
		},
		StopFunc: func(_ context.Context, _ frontend.SessionAccess, _ string) error { return nil },
	}
	inst, err := f.Mount(ctx, frontend.Host{
		Identity: discTestIdentity{}, Experience: frontendtest.Experience{},
		Sessions: player, Capabilities: frontendtest.Capabilities{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })

	req := httptest.NewRequest(http.MethodPost, "/vela/v0/disc-sessions", strings.NewReader(`{"idempotencyKey":"menu","titleId":"`+ids.RatingKeyGUID(item)+`","start":"topMenu","viewport":{"width":1280,"height":720},"pointer":false}`))
	req.Header.Set("Authorization", "Bearer viewer")
	req.Header.Set("X-Vela-Device-Id", "tx1-box")
	w := httptest.NewRecorder()
	inst.Handler().ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	var created disc.DiscSession
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	readyReq := httptest.NewRequest(http.MethodGet, "/vela/v0/disc-sessions/"+created.ID+"/state?after=1", nil)
	readyReq.Header.Set("Authorization", "Bearer viewer")
	readyReq.Header.Set("X-Vela-Device-Id", "tx1-box")
	ready := httptest.NewRecorder()
	inst.Handler().ServeHTTP(ready, readyReq)
	if ready.Code != http.StatusOK || !strings.Contains(ready.Body.String(), `"revision":2`) {
		t.Fatalf("ready: %d %s", ready.Code, ready.Body)
	}
	if gotIntent.DeclaredCaps || gotIntent.ViewerPlay || !gotIntent.Queued || gotIntent.Options.ToneMapMaxHeight != 720 {
		t.Fatalf("menu intent = %+v, want DeclaredCaps=false ViewerPlay=false Queued=true ToneMapMaxHeight=720", gotIntent)
	}
}

func TestDiscMenuStillFallbackAndAuthoredPlaybackErrors(t *testing.T) {
	ctx := t.Context()
	item := frontend.RatingKey(1)
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE vela_replays(key TEXT PRIMARY KEY,digest TEXT NOT NULL,response BLOB,expires INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}

	authoredPlanErr := error(&frontend.NoCompatiblePathError{
		RejectedPaths: []frontend.RejectedPlaybackPath{{Path: "transcode", Reasons: []string{"tone_map_unavailable"}}},
	})
	var authoredStreamErr error

	f := Frontend{
		DB: db, ReplayKey: make([]byte, 32),
		NewDiscSessions: testDiscSessions(map[disc.DiscFormat]disc.Factory{
			disc.HDMV: func() disc.Engine { return &menuBackgroundDiscEngine{} },
		}, nil),
		DiscSources: testDiscBackend{open: func(_ context.Context, _ context.Context, _ frontend.PlanRequest) (frontend.DiscSource, error) {
			return frontend.DiscSource{
				Binding: disc.Binding{
					Format: disc.HDMV,
					MenuStill: func(_ context.Context, _ disc.PlaybackTarget) (string, []byte, error) {
						return "image/jpeg", []byte("\xff\xd8menu-still\xff\xd9"), nil
					},
				},
				Plan: func(_ context.Context, target disc.PlaybackTarget, _ frontend.PlayIntent) (frontend.PlayPlan, error) {
					if target.Menu && !target.AudioOnly {
						return frontend.PlayPlan{}, &frontend.NoCompatiblePathError{
							RejectedPaths: []frontend.RejectedPlaybackPath{{Path: "transcode", Reasons: []string{"tone_map_unavailable"}}},
						}
					}
					if target.Menu && target.AudioOnly {
						return frontend.PlayPlan{
							ID:            "menu-audio-plan",
							HTTP:          true,
							HTTPContainer: "mp4",
							Media: frontend.MediaInfo{
								Container: "mpegts",
								Duration:  time.Minute,
								Streams:   []frontend.StreamInfo{{Index: 1, Type: "audio", Codec: "aac", Channels: 2}},
							},
							Decision: frontend.Decision{Kind: frontend.DecisionTranscode, Container: "mp4", AudioCodec: "aac"},
						}, nil
					}
					if authoredPlanErr != nil {
						return frontend.PlayPlan{}, authoredPlanErr
					}
					return frontend.PlayPlan{ID: "feature-plan", HLS: true, Decision: frontend.Decision{Kind: frontend.DecisionTranscode}}, nil
				},
			}, nil
		}},
	}
	player := frontendtest.Sessions{
		OpenFunc: func(_ context.Context, req frontend.OpenRequest) (frontend.Session, error) {
			return frontend.Session{ID: "sess-" + req.PlanID, Item: item}, nil
		},
		StartStreamFunc: func(_ context.Context, _ frontend.SessionAccess, id string, req frontend.StreamRequest) (string, error) {
			if id == "sess-menu-audio-plan" {
				if req.Format != frontend.StreamHTTP {
					t.Errorf("menu audio stream format = %q, want http", req.Format)
				}
				return "/sessions/media/menu-audio/grant/stream.m4a", nil
			}
			if authoredStreamErr != nil {
				return "", authoredStreamErr
			}
			return "/sessions/media/feature/grant/master.m3u8", nil
		},
		StopFunc: func(_ context.Context, _ frontend.SessionAccess, _ string) error { return nil },
	}
	inst, err := f.Mount(ctx, frontend.Host{
		Identity: discTestIdentity{}, Experience: frontendtest.Experience{},
		Sessions: player, Capabilities: frontendtest.Capabilities{},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	h := inst.Handler()
	do := func(method, path, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer viewer")
		req.Header.Set("X-Vela-Device-Id", "tx1-box")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}

	// 1. Menu background conversion failure falls back to still + looping audio (200 scene).
	w := do(http.MethodPost, "/vela/v0/disc-sessions", `{"idempotencyKey":"still-menu","titleId":"`+ids.RatingKeyGUID(item)+`","start":"topMenu","viewport":{"width":1280,"height":720},"pointer":false}`)
	if w.Code != http.StatusOK {
		t.Fatalf("create menu still fallback: %d %s", w.Code, w.Body)
	}
	var s disc.DiscSession
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	w = do(http.MethodGet, "/vela/v0/disc-sessions/"+s.ID+"/state?after=1", "")
	s = disc.DiscSession{}
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil || w.Code != http.StatusOK || s.Revision != 2 || s.State.Preparing {
		t.Fatalf("ready menu still fallback: %d %s (%v)", w.Code, w.Body, err)
	}
	if s.State.Mode != disc.Scene || s.State.Scene == nil || s.State.Scene.Background == nil || s.State.Scene.Background.Kind != "still" || s.State.Scene.Background.URL == "" {
		t.Fatalf("expected still scene background, got %+v", s.State)
	}
	if s.State.Scene.Audio == nil || s.State.Scene.Audio.URL != "/sessions/media/menu-audio/grant/stream.m4a" || !s.State.Scene.Audio.Loop {
		t.Fatalf("expected looping menu audio, got %+v", s.State.Scene.Audio)
	}
	assetResp := do(http.MethodGet, s.State.Scene.Background.URL, "")
	if assetResp.Code != http.StatusOK || assetResp.Header().Get("Content-Type") != "image/jpeg" || assetResp.Body.String() != "\xff\xd8menu-still\xff\xd9" {
		t.Fatalf("still asset GET: %d %q %q", assetResp.Code, assetResp.Header().Get("Content-Type"), assetResp.Body.String())
	}

	// 2. Authored playback NoCompatiblePathError surfaces Vela's normal 422 no_compatible_path.
	w = do(http.MethodPost, "/vela/v0/disc-sessions/"+s.ID+"/input", `{"idempotencyKey":"play-fail-422","revision":2,"action":"activate","button":"b1"}`)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), `"code":"no_compatible_path"`) {
		t.Fatalf("authored 422: %d %s", w.Code, w.Body)
	}

	// 3. Authored playback stream limit during StartStream surfaces Vela's normal 503 playback_capacity.
	authoredPlanErr = nil
	authoredStreamErr = frontend.ErrStreamLimit
	w = do(http.MethodPost, "/vela/v0/disc-sessions/"+s.ID+"/input", `{"idempotencyKey":"play-fail-503","revision":2,"action":"activate","button":"b1"}`)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"code":"playback_capacity"`) {
		t.Fatalf("authored 503 playback_capacity: %d %s", w.Code, w.Body)
	}

	// 4. Authored playback transcode capacity error preserves Retry-After verbatim.
	authoredStreamErr = &frontend.TranscodeCapacityError{RetryAfter: 5 * time.Second}
	w = do(http.MethodPost, "/vela/v0/disc-sessions/"+s.ID+"/input", `{"idempotencyKey":"play-fail-cap","revision":2,"action":"activate","button":"b1"}`)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), `"code":"playback_capacity"`) || w.Header().Get("Retry-After") != "5" {
		t.Fatalf("authored 503 Retry-After: %d retry=%q %s", w.Code, w.Header().Get("Retry-After"), w.Body)
	}
}

func TestDiscSessionSub1080pViewportCapAndPlaybackClientMemory(t *testing.T) {
	ctx := t.Context()
	item := frontend.RatingKey(1)
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE vela_replays(key TEXT PRIMARY KEY,digest TEXT NOT NULL,response BLOB,expires INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}

	var gotPlanReqs []frontend.PlanRequest
	f := Frontend{
		DB: db, ReplayKey: make([]byte, 32),
		NewDiscSessions: testDiscSessions(map[disc.DiscFormat]disc.Factory{
			disc.DVD: func() disc.Engine { return &testDiscEngine{closed: make(chan struct{})} },
		}, nil),
		DiscSources: testDiscBackend{open: func(_ context.Context, _ context.Context, r frontend.PlanRequest) (frontend.DiscSource, error) {
			gotPlanReqs = append(gotPlanReqs, r)
			return frontend.DiscSource{
				Binding: disc.Binding{Format: disc.DVD},
				Plan: func(_ context.Context, _ disc.PlaybackTarget, _ frontend.PlayIntent) (frontend.PlayPlan, error) {
					return frontend.PlayPlan{ID: "disc-plan", HLS: true, Decision: frontend.Decision{Kind: frontend.DecisionTranscode}}, nil
				},
			}, nil
		}},
	}
	player := frontendtest.Sessions{
		PlanFunc: func(_ context.Context, _ frontend.PlanRequest) (frontend.PlayPlan, error) {
			return frontend.PlayPlan{ID: "normal-plan", HLS: true, Decision: frontend.Decision{Kind: frontend.DecisionTranscode}}, nil
		},
		OpenFunc: func(_ context.Context, _ frontend.OpenRequest) (frontend.Session, error) {
			return frontend.Session{ID: "normal-sess", Item: item}, nil
		},
		StartStreamFunc: func(_ context.Context, _ frontend.SessionAccess, _ string, _ frontend.StreamRequest) (string, error) {
			return "/sessions/media/normal/grant/master.m3u8", nil
		},
		StopFunc: func(_ context.Context, _ frontend.SessionAccess, _ string) error { return nil },
	}
	capFake := frontendtest.Capabilities{
		BuildFunc: func(_ context.Context, req frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
			return frontend.CapabilityResult{
				Client: frontend.ClientCaps{
					VideoCodecs: slices.Clone(req.Device.VideoCodecs),
					HDR10:       req.Device.HDR10,
					MaxHeight:   req.Device.MaxHeight,
				},
			}, nil
		},
	}
	inst, err := f.Mount(ctx, frontend.Host{
		Identity: discTestIdentity{}, Experience: frontendtest.Experience{},
		Sessions: player, Capabilities: capFake,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	h := inst.Handler()
	do := func(method, path, deviceID, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer viewer")
		req.Header.Set("X-Vela-Device-Id", deviceID)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	openAndClose := func(deviceID, key string, vw, vh int) {
		t.Helper()
		body := `{"idempotencyKey":"` + key + `","titleId":"` + ids.RatingKeyGUID(item) + `","start":"topMenu","viewport":{"width":` + jsonNum(vw) + `,"height":` + jsonNum(vh) + `},"pointer":false}`
		w := do(http.MethodPost, "/vela/v0/disc-sessions", deviceID, body)
		if w.Code != http.StatusOK {
			t.Fatalf("open %s: %d %s", deviceID, w.Code, w.Body)
		}
		var s disc.DiscSession
		if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
			t.Fatal(err)
		}
		if del := do(http.MethodDelete, "/vela/v0/disc-sessions/"+s.ID, deviceID, ""); del.Code != http.StatusNoContent {
			t.Fatalf("delete %s: %d %s", deviceID, del.Code, del.Body)
		}
	}

	// 1. Negotiated device omitting maxWidth/maxHeight with a 720p viewport gets capped to 1280x720.
	negUnlimited := func(id string) string {
		return `{"idempotencyKey":"neg-` + id + `","client":{"device":{"id":"` + id + `","name":"Box","platform":"android-tv","appVersion":"0.2.0"},"protocolVersions":[0],"containers":["mp4"],"videoCodecs":["h264","hevc"],"audioCodecs":["aac"],"hls":true,"hdr":["hdr10"]}}`
	}
	if w := do(http.MethodPost, "/vela/v0/negotiate", "box-720", negUnlimited("box-720")); w.Code != http.StatusOK {
		t.Fatalf("negotiate box-720: %d %s", w.Code, w.Body)
	}
	openAndClose("box-720", "open-720", 1280, 720)
	if got := gotPlanReqs[0].Intent.Options; got.MaxWidth != 1280 || got.MaxHeight != 720 {
		t.Fatalf("720p viewport device options = %+v, want MaxWidth=1280 MaxHeight=720", got)
	}

	// 2. Negotiated device omitting maxWidth/maxHeight with a 1080p UI viewport stays uncapped (4K TVs render 1080p UI).
	if w := do(http.MethodPost, "/vela/v0/negotiate", "tv-4k-ui", negUnlimited("tv-4k-ui")); w.Code != http.StatusOK {
		t.Fatalf("negotiate tv-4k-ui: %d %s", w.Code, w.Body)
	}
	openAndClose("tv-4k-ui", "open-1080ui", 1920, 1080)
	if got := gotPlanReqs[1].Intent.Options; got.MaxWidth != 0 || got.MaxHeight != 0 {
		t.Fatalf("1080p UI 4K TV options = %+v, want uncapped MaxWidth=0 MaxHeight=0", got)
	}

	// 3. Normal POST /vela/v0/playback remembers the client caps so subsequent disc sessions inherit them.
	playBody := `{"idempotencyKey":"norm-play","titleId":"` + ids.RatingKeyGUID(item) + `","positionSeconds":0,"client":{"device":{"id":"play-720","name":"TX1","platform":"android-tv","appVersion":"0.2.0"},"containers":["mp4"],"videoCodecs":["h264"],"audioCodecs":["aac"],"hls":true,"maxWidth":1280,"maxHeight":720}}`
	if w := do(http.MethodPost, "/vela/v0/playback", "play-720", playBody); w.Code != http.StatusOK {
		t.Fatalf("normal playback: %d %s", w.Code, w.Body)
	}
	openAndClose("play-720", "open-after-play", 1920, 1080)
	if got := gotPlanReqs[2]; !slices.Equal(got.Caps.VideoCodecs, []string{"h264"}) || got.Caps.HDR10 || got.Intent.Options.MaxWidth != 1280 || got.Intent.Options.MaxHeight != 720 {
		t.Fatalf("disc session after POST /playback = caps:%+v opts:%+v, want h264 SDR 1280x720", got.Caps, got.Intent.Options)
	}
}

func TestDiscSessionEnforcesSub1080pTVDisplayAndInlineClientCaps(t *testing.T) {
	ctx := t.Context()
	item := frontend.RatingKey(1)
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(`CREATE TABLE vela_replays(key TEXT PRIMARY KEY,digest TEXT NOT NULL,response BLOB,expires INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}

	var gotPlanReqs []frontend.PlanRequest
	var gotAuthoredIntents []frontend.PlayIntent
	f := Frontend{
		DB: db, ReplayKey: make([]byte, 32),
		NewDiscSessions: testDiscSessions(map[disc.DiscFormat]disc.Factory{
			disc.DVD: func() disc.Engine { return &testDiscEngine{closed: make(chan struct{})} },
		}, nil),
		DiscSources: testDiscBackend{open: func(_ context.Context, _ context.Context, r frontend.PlanRequest) (frontend.DiscSource, error) {
			gotPlanReqs = append(gotPlanReqs, r)
			return frontend.DiscSource{
				Binding: disc.Binding{Format: disc.DVD},
				Plan: func(_ context.Context, target disc.PlaybackTarget, intent frontend.PlayIntent) (frontend.PlayPlan, error) {
					if !target.Menu {
						gotAuthoredIntents = append(gotAuthoredIntents, intent)
					}
					return frontend.PlayPlan{ID: "disc-plan", HLS: true, Decision: frontend.Decision{Kind: frontend.DecisionTranscode}}, nil
				},
			}, nil
		}},
	}
	player := frontendtest.Sessions{
		OpenFunc: func(_ context.Context, request frontend.OpenRequest) (frontend.Session, error) {
			return frontend.Session{ID: "playback-" + request.Device.ID, Item: item}, nil
		},
		StartStreamFunc: func(_ context.Context, _ frontend.SessionAccess, _ string, _ frontend.StreamRequest) (string, error) {
			return "/sessions/media/playback/test/index.m3u8", nil
		},
		StopFunc: func(_ context.Context, _ frontend.SessionAccess, _ string) error { return nil },
	}
	capFake := frontendtest.Capabilities{
		BuildFunc: func(_ context.Context, req frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
			return frontend.CapabilityResult{
				Client: frontend.ClientCaps{
					VideoCodecs:    slices.Clone(req.Device.VideoCodecs),
					HDR10:          req.Device.HDR10,
					MaxHeight:      req.Device.MaxHeight,
					MaxBitrateKbps: req.Device.MaxBitrateKbps,
				},
			}, nil
		},
	}
	inst, err := f.Mount(ctx, frontend.Host{
		Identity: discTestIdentity{}, Experience: frontendtest.Experience{},
		Sessions: player, Capabilities: capFake,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(context.Background()) })
	h := inst.Handler()
	do := func(method, path, deviceID, payload string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer viewer")
		req.Header.Set("X-Vela-Device-Id", deviceID)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	openPlayClose := func(deviceID, key, payload string) {
		t.Helper()
		w := do(http.MethodPost, "/vela/v0/disc-sessions", deviceID, payload)
		if w.Code != http.StatusOK {
			t.Fatalf("open %s: %d %s", deviceID, w.Code, w.Body)
		}
		var s disc.DiscSession
		if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
			t.Fatal(err)
		}
		ready := do(http.MethodGet, "/vela/v0/disc-sessions/"+s.ID+"/state?after=1", deviceID, "")
		s = disc.DiscSession{}
		if err := json.Unmarshal(ready.Body.Bytes(), &s); err != nil || ready.Code != http.StatusOK || s.Revision != 2 || s.State.Preparing {
			t.Fatalf("ready %s: %d %s (%v)", deviceID, ready.Code, ready.Body, err)
		}
		if play := do(http.MethodPost, "/vela/v0/disc-sessions/"+s.ID+"/input", deviceID, `{"idempotencyKey":"play-`+key+`","revision":2,"action":"activate","button":"2"}`); play.Code != http.StatusOK {
			t.Fatalf("play %s: %d %s", deviceID, play.Code, play.Body)
		}
		if del := do(http.MethodDelete, "/vela/v0/disc-sessions/"+s.ID, deviceID, ""); del.Code != http.StatusNoContent {
			t.Fatalf("delete %s: %d %s", deviceID, del.Code, del.Body)
		}
	}

	// 1. Android TV box whose MediaCodec declared 4K HDR10 (3840x2160, 60 Mbps)
	// on a 720p HDMI sink (viewport 1280x720) must clamp authored playback to
	// 720p SDR while preserving its 60 Mbps bitrate cap.
	negTX1 := `{"idempotencyKey":"neg-tx1","client":{"device":{"id":"tx1","name":"Android TV","platform":"androidtv","appVersion":"0.2.87"},"protocolVersions":[0],"containers":["mp4"],"videoCodecs":["h264","hevc"],"audioCodecs":["aac"],"hls":true,"maxWidth":3840,"maxHeight":2160,"maxBitrate":60000000,"hdr":["hdr10"]}}`
	if w := do(http.MethodPost, "/vela/v0/negotiate", "tx1", negTX1); w.Code != http.StatusOK {
		t.Fatalf("negotiate tx1: %d %s", w.Code, w.Body)
	}
	openPlayClose("tx1", "tx1", `{"idempotencyKey":"open-tx1","titleId":"`+ids.RatingKeyGUID(item)+`","start":"topMenu","viewport":{"width":1280,"height":720},"pointer":false}`)
	if got := gotPlanReqs[0]; got.Caps.HDR10 || got.Caps.MaxHeight != 720 || !got.Caps.ExplicitMaxHeight || got.Caps.MaxBitrateKbps != 60000 {
		t.Fatalf("tx1 OpenDisc caps = %+v, want SDR 720p explicit + 60000 kbps", got.Caps)
	}
	if got := gotAuthoredIntents[0].Options; got.MaxWidth != 1280 || got.MaxHeight != 720 || got.MaxBitrateKbps != 60000 || got.ToneMapMaxHeight != 720 {
		t.Fatalf("tx1 authored options = %+v, want 1280x720 60000 kbps ToneMapMaxHeight=720", got)
	}

	// 2. Non-TV mobile client (iOS) with logical-point viewport (844x390) keeps
	// its explicit 4K HDR10 declaration instead of being crushed to 390p SDR.
	negIOS := `{"idempotencyKey":"neg-ios","client":{"device":{"id":"iphone","name":"iPhone","platform":"ios","appVersion":"0.2.87"},"protocolVersions":[0],"containers":["mp4"],"videoCodecs":["h264","hevc"],"audioCodecs":["aac"],"hls":true,"maxWidth":3840,"maxHeight":2160,"hdr":["hdr10"]}}`
	if w := do(http.MethodPost, "/vela/v0/negotiate", "iphone", negIOS); w.Code != http.StatusOK {
		t.Fatalf("negotiate iphone: %d %s", w.Code, w.Body)
	}
	openPlayClose("iphone", "iphone", `{"idempotencyKey":"open-ios","titleId":"`+ids.RatingKeyGUID(item)+`","start":"topMenu","viewport":{"width":844,"height":390},"pointer":true}`)
	if got := gotPlanReqs[1]; !got.Caps.HDR10 || got.Caps.MaxHeight != 2160 || got.Intent.Options.MaxWidth != 3840 || got.Intent.Options.MaxHeight != 2160 {
		t.Fatalf("ios OpenDisc caps/opts = %+v / %+v, want preserved 4K HDR10", got.Caps, got.Intent.Options)
	}

	// 3. Inline client declaration in POST /vela/v0/disc-sessions is honoured
	// directly (even without prior /negotiate) and rejects mismatched device IDs.
	inlineBad := `{"idempotencyKey":"inline-bad","titleId":"` + ids.RatingKeyGUID(item) + `","start":"topMenu","viewport":{"width":1920,"height":1080},"client":{"device":{"id":"other-dev"},"hls":true,"videoCodecs":["h264"]}}`
	if w := do(http.MethodPost, "/vela/v0/disc-sessions", "inline-dev", inlineBad); w.Code != http.StatusBadRequest {
		t.Fatalf("mismatched inline client device: %d %s", w.Code, w.Body)
	}
	inlineOK := `{"idempotencyKey":"inline-ok","titleId":"` + ids.RatingKeyGUID(item) + `","start":"topMenu","viewport":{"width":1920,"height":1080},"client":{"device":{"id":"inline-dev","name":"Box","platform":"androidtv","appVersion":"0.2.87"},"containers":["mp4"],"videoCodecs":["h264","hevc"],"audioCodecs":["aac"],"hls":true,"maxWidth":1280,"maxHeight":720,"maxBitrate":60000000}}`
	openPlayClose("inline-dev", "inline", inlineOK)
	if got := gotPlanReqs[2]; got.Caps.HDR10 || got.Caps.MaxHeight != 720 || got.Caps.MaxBitrateKbps != 60000 || got.Intent.Options.MaxWidth != 1280 || got.Intent.Options.MaxHeight != 720 || got.Intent.Options.MaxBitrateKbps != 60000 {
		t.Fatalf("inline client OpenDisc caps/opts = %+v / %+v, want SDR 1280x720 60000 kbps", got.Caps, got.Intent.Options)
	}
}

func jsonNum(n int) string {
	b, _ := json.Marshal(n)
	return string(b)
}

func TestDiscPreparationErrorReasons(t *testing.T) {
	i := &instance{}
	for _, tc := range []struct {
		err    error
		code   string
		reason string
	}{
		{errors.Join(disc.ErrMenuResourcesMissing, disc.ErrUnsupported), "feature_unavailable", "menu_resources_missing"},
		{disc.ErrNeedsBDJ, "feature_unavailable", "bdj_runtime_missing"},
		{&frontend.PreparingError{Err: frontend.ErrDownloadQueued}, "preparing", "preparing"},
		{disc.ErrUnsupported, "feature_unavailable", "disc_source_unsupported"},
		{frontend.ErrVideoTranscodingDisabled, "no_compatible_path", "video_conversion_disabled"},
		{context.DeadlineExceeded, "preparation_pending", "preparation_timeout"},
		{errors.New("disc read failed"), "service_unavailable", "disc_preparation_failed"},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			s := frontend.DiscSession{State: disc.DiscState{Mode: disc.Ended, Reason: "error", PreparationError: tc.err}}
			i.projectDiscPreparationError(httptest.NewRequest("GET", "/vela/v0/disc-sessions/x/state", nil), nil, &s)
			detail, _ := s.State.Error["detail"].(map[string]any)
			if s.State.Error["code"] != tc.code || detail["reason"] != tc.reason || s.State.Message == "" {
				t.Fatalf("projected state = %+v", s.State)
			}
			if tc.reason == "bdj_runtime_missing" {
				w := httptest.NewRecorder()
				i.discProblem(w, httptest.NewRequest(http.MethodPost, "/", nil), nil, tc.err)
				if w.Code != http.StatusUnprocessableEntity || s.State.Error["class"] != "source" {
					t.Fatalf("BD-J unavailability = HTTP %d, state error %+v", w.Code, s.State.Error)
				}
			}
			if tc.reason == "preparing" {
				retry, _ := s.State.Error["retry"].(map[string]any)
				if retry["allowed"] != true {
					t.Fatalf("download wait must be retryable: %+v", s.State.Error)
				}
			}
		})
	}
}

func TestDiscSourceWaitRetriesPreparingCopy(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls, closes := 0, 0
		source, err := waitForDiscSource(t.Context(), func() (frontend.DiscSource, error) {
			calls++
			switch calls {
			case 1:
				return frontend.DiscSource{Binding: frontend.DiscBinding{Close: func() { closes++ }}},
					&frontend.PreparingError{Err: frontend.ErrDownloadQueued}
			case 2:
				return frontend.DiscSource{}, frontend.ErrSourceUnavailable
			default:
				return frontend.DiscSource{Binding: frontend.DiscBinding{Format: disc.DVD}}, nil
			}
		})
		if err != nil || source.Format != disc.DVD || calls != 3 || closes != 1 {
			t.Fatalf("disc source = %s, err = %v, opens = %d, closes = %d", source.Format, err, calls, closes)
		}
	})
}
