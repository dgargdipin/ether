package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/mediabrowser"
	"github.com/braedonsaunders/ether/internal/frontends/silo"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/store"
)

const routeFixtureSubtitle = "WEBVTT\n\n00:00:00.000 --> 00:00:01.000\nA subtitle\n"

type routeFixturePlayback struct{ coldFixturePlayback }

func (p routeFixturePlayback) PrepareSurface(ctx context.Context, v *core.Viewer, item core.RatingKey, caps core.ClientCaps, release string, exact bool) (*core.PlaySession, error) {
	play, err := p.coldFixturePlayback.PrepareSurface(ctx, v, item, caps, release, exact)
	if err == nil {
		play.Info.Streams = []core.StreamInfo{
			{Index: 0, Type: "video", Codec: "h264", Width: 640, Height: 360},
			{Index: 2, Type: "subtitle", Codec: "subrip", External: true, ExternalURL: "ether-subtitle:test"},
		}
	}
	return play, err
}

func (p routeFixturePlayback) ServeRange(w http.ResponseWriter, r *http.Request, playID string) {
	if _, ok := p.Session(playID); !ok {
		http.NotFound(w, r)
		return
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, playID)
	}
}

type routeFixtureIdentity struct {
	frontendtest.Identity
	scopeActive atomic.Bool
}

func (*routeFixtureIdentity) GrantScope(_ context.Context, token string, device frontend.Device) (string, error) {
	if token == "account" && device.ID == "vela-tv" {
		return "vela-family", nil
	}
	return "", core.ErrUnauthorized
}

func (i *routeFixtureIdentity) GrantScopeCurrent(ctx context.Context, scope string, device frontend.Device) (*core.Viewer, error) {
	if i.scopeActive.Load() && scope == "vela-family" && device.ID == "vela-tv" {
		return i.Resolve(ctx, "account")
	}
	return nil, core.ErrUnauthorized
}

func TestFrontendSessionMediaRoutes(t *testing.T) {
	ctx := t.Context()
	viewer := &core.Viewer{ID: 2}
	title := core.Title{Key: core.PluginKey(5), Type: core.TypeMovie, Title: "Plugin movie"}
	active := func(_ context.Context, id int64) (*core.Viewer, error) {
		if id != viewer.ID {
			return nil, core.ErrUnauthorized
		}
		return viewer, nil
	}
	resolve := func(ctx context.Context, token string) (*core.Viewer, error) {
		if token != "account" {
			return nil, core.ErrUnauthorized
		}
		return active(ctx, viewer.ID)
	}
	identity := &routeFixtureIdentity{Identity: frontendtest.Identity{
		ResolveFunc: resolve,
		ResolveDeviceFunc: func(ctx context.Context, token string, _ core.Device) (*core.Viewer, time.Time, error) {
			v, err := resolve(ctx, token)
			return v, time.Now().Add(time.Hour), err
		},
	}}
	identity.scopeActive.Store(true)
	events := sessions.NewEventBus(nil, active)
	defer events.Close()
	broker, err := sessions.NewBroker(sessions.BrokerDeps{
		SurfacePolicy: sessionPolicy,
		Lookup: func(_ context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
			if key != title.Key {
				return nil, core.ErrNotFound
			}
			return &title, nil
		},
		Playback:     routeFixturePlayback{coldFixturePlayback{&activityPlayback{entries: map[string]*core.PlaySession{}}}},
		Transcoder:   activityTranscoder{},
		Progress:     activityProgress{},
		ActiveViewer: active,
		CanPlay:      func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 },
		OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Events:       events,
		OpenSubtitle: func(id, format string) (io.ReadCloser, string, error) {
			if id != "ether-subtitle:test" || format != "vtt" {
				return nil, "", core.ErrNotFound
			}
			return io.NopCloser(strings.NewReader(routeFixtureSubtitle)), "vtt", nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close(context.Background())

	reg := frontend.NewRegistry(func(id frontend.Protocol) frontend.Host {
		host := frontend.Host{
			Identity: identity,
			Sessions: sessions.BindSurface(broker, id),
			Experience: frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
				if req.Key != title.Key {
					return frontend.ItemDetail{}, core.ErrNotFound
				}
				return frontend.ItemDetail{Title: title}, nil
			}},
			Capabilities: frontendtest.Capabilities{},
			SurfaceURL: func(ctx context.Context, _ *http.Request) (string, error) {
				prefix, _ := frontend.MountPrefix(ctx, id)
				return "https://client.example" + prefix, nil
			},
		}
		if id == "vela" {
			host.Config = func() frontend.Settings { return frontend.Settings{"port": float64(8098)} }
		}
		return host
	})
	m := newFrontendListeners(reg)
	m.ephemeralPorts = true
	defer m.close(context.Background())
	for _, surface := range []frontend.Frontend{
		mediabrowser.Jellyfin{MachineID: "test"}, mediabrowser.Emby{MachineID: "test"},
		silo.Frontend{MachineID: "test"}, vela.Frontend{DB: store.OpenTest(t), ReplayKey: make([]byte, 32)},
	} {
		if err := reg.Register(surface); err != nil {
			t.Fatal(err)
		}
		if err := m.start(ctx, surface.Describe().ID); err != nil {
			t.Fatal(err)
		}
	}
	dedicated := func(id frontend.Protocol) http.Handler { return m.running[id].servers[0].Handler }
	rt := frontendRuntime{control: &frontendControl{listeners: m}, registry: reg}
	shared := rt.plexHandler()
	proxiedShared := http.StripPrefix("/proxy", shared)
	proxiedJellyfin := http.StripPrefix("/proxy", dedicated("jellyfin"))
	call := func(h http.Handler, method, path, body, auth, velaDevice string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, path, strings.NewReader(body))
		if auth != "" {
			r.Header.Set("Authorization", auth)
		}
		if velaDevice != "" {
			r.Header.Set("X-Vela-Device-Id", velaDevice)
		}
		h.ServeHTTP(w, r)
		return w
	}
	type mediaLinks struct{ file, subtitle, playID string }
	play := func(h http.Handler, device string) mediaLinks {
		t.Helper()
		path := "/Items/" + ids.RatingKeyGUID(title.Key) + "/PlaybackInfo"
		auth := fmt.Sprintf(`MediaBrowser Client="TV", DeviceId="%s", Token="account"`, device)
		w := call(h, http.MethodPost, path, `{"IsPlayback":true,"EnableDirectPlay":true}`, auth, "")
		var result struct {
			PlaySessionId string
			MediaSources  []struct {
				Path         string
				MediaStreams []struct{ DeliveryUrl string }
			}
		}
		if err := json.Unmarshal(w.Body.Bytes(), &result); w.Code != http.StatusOK || err != nil || len(result.MediaSources) != 1 {
			t.Fatalf("PlaybackInfo for %s returned %d %s (%v)", device, w.Code, w.Body, err)
		}
		source := result.MediaSources[0]
		u, err := url.Parse(source.Path)
		if err != nil || u.Host != "client.example" || !strings.HasPrefix(u.Path, "/sessions/media/"+result.PlaySessionId+"/") || !strings.HasSuffix(u.Path, "/file") {
			t.Fatalf("unexpected PlaybackInfo Path for %s: %q", device, source.Path)
		}
		for _, stream := range source.MediaStreams {
			if strings.HasPrefix(stream.DeliveryUrl, "/sessions/media/"+result.PlaySessionId+"/") && strings.Contains(stream.DeliveryUrl, "/subtitles/2.vtt") {
				if id := broker.PlayIDFor(result.PlaySessionId); id != "" {
					return mediaLinks{u.RequestURI(), stream.DeliveryUrl, id}
				}
			}
		}
		t.Fatalf("missing subtitle DeliveryUrl or session for %s: %s", device, w.Body)
		return mediaLinks{}
	}
	jellyfin := play(dedicated("jellyfin"), "jf-tv")
	otherJellyfin := play(dedicated("jellyfin"), "jf-tablet")
	emby := play(dedicated("emby"), "emby-tv")
	if jellyfin.playID == otherJellyfin.playID {
		t.Fatal("Jellyfin clients shared a broker session")
	}
	velaBody := fmt.Sprintf(`{"titleId":%q,"positionSeconds":0,"idempotencyKey":"play","client":{"device":{"id":"vela-tv"}}}`, ids.RatingKeyGUID(title.Key))
	w := call(dedicated("jellyfin"), http.MethodPost, "/vela/v0/playback", velaBody, "Bearer account", "vela-tv")
	var velaPlan struct {
		SessionID string
		Paths     []struct{ URL string }
	}
	if err := json.Unmarshal(w.Body.Bytes(), &velaPlan); w.Code != http.StatusOK || err != nil || len(velaPlan.Paths) == 0 {
		t.Fatalf("Vela playback returned %d %s (%v)", w.Code, w.Body, err)
	}
	velaPath, velaPlayID := velaPlan.Paths[0].URL, broker.PlayIDFor(velaPlan.SessionID)
	if !strings.HasPrefix(velaPath, "/sessions/media/"+velaPlan.SessionID+"/") || velaPlayID == "" {
		t.Fatalf("missing Vela file or broker session: %s", w.Body)
	}

	assert := func(t *testing.T, h http.Handler, method, path string, status int, body string) {
		t.Helper()
		w := call(h, method, path, "", "", "")
		if w.Code != status || status == http.StatusOK && w.Body.String() != body {
			t.Fatalf("%s %s returned %d %q, want %d %q", method, path, w.Code, w.Body, status, body)
		}
	}
	for _, velaEnabled := range []bool{true, false} {
		t.Run(fmt.Sprintf("Vela enabled=%t", velaEnabled), func(t *testing.T) {
			if !velaEnabled {
				if err := m.stop(ctx, "vela"); err != nil {
					t.Fatal(err)
				}
			}
			for _, route := range []struct {
				handler http.Handler
				prefix  string
				links   mediaLinks
			}{
				{dedicated("jellyfin"), "", jellyfin},
				{dedicated("jellyfin"), "", otherJellyfin},
				{dedicated("emby"), "", emby},
				{shared, "/jellyfin", jellyfin},
				{shared, "/emby", emby},
				{proxiedShared, "/proxy/jellyfin", jellyfin},
				{proxiedJellyfin, "/proxy", jellyfin},
			} {
				assert(t, route.handler, http.MethodGet, route.prefix+route.links.file, http.StatusOK, route.links.playID)
				assert(t, route.handler, http.MethodHead, route.prefix+route.links.file, http.StatusOK, "")
				assert(t, route.handler, http.MethodGet, route.prefix+route.links.subtitle, http.StatusOK, routeFixtureSubtitle)
			}
			for _, path := range []string{jellyfin.file, jellyfin.subtitle} {
				assert(t, dedicated("emby"), http.MethodGet, path, http.StatusNotFound, "")
				assert(t, shared, http.MethodGet, "/emby"+path, http.StatusNotFound, "")
				assert(t, shared, http.MethodGet, path, http.StatusNotFound, "")
				parts := strings.Split(path, "/")
				parts[4] = strings.Split(otherJellyfin.file, "/")[4]
				assert(t, dedicated("jellyfin"), http.MethodGet, strings.Join(parts, "/"), http.StatusNotFound, "")
			}
			assert(t, dedicated("jellyfin"), http.MethodGet, emby.file, http.StatusNotFound, "")
			assert(t, shared, http.MethodGet, "/jellyfin"+velaPath, http.StatusNotFound, "")
			if !velaEnabled {
				assert(t, shared, http.MethodGet, velaPath, http.StatusNotFound, "")
				assert(t, dedicated("jellyfin"), http.MethodGet, velaPath, http.StatusNotFound, "")
				return
			}
			for _, handler := range []http.Handler{dedicated("jellyfin"), dedicated("emby"), dedicated("silo"), dedicated("vela"), shared} {
				assert(t, handler, http.MethodGet, velaPath, http.StatusOK, velaPlayID)
			}
			assert(t, proxiedJellyfin, http.MethodGet, "/proxy"+velaPath, http.StatusOK, velaPlayID)
			assert(t, dedicated("vela"), http.MethodGet, jellyfin.file, http.StatusNotFound, "")
			assert(t, dedicated("silo"), http.MethodGet, jellyfin.file, http.StatusNotFound, "")
			parts := strings.Split(velaPath, "/")
			parts[4] = strings.Split(jellyfin.file, "/")[4]
			assert(t, dedicated("jellyfin"), http.MethodGet, strings.Join(parts, "/"), http.StatusNotFound, "")
			parts = strings.Split(jellyfin.file, "/")
			parts[4] = strings.Split(velaPath, "/")[4]
			assert(t, dedicated("jellyfin"), http.MethodGet, strings.Join(parts, "/"), http.StatusNotFound, "")
			identity.scopeActive.Store(false)
			assert(t, dedicated("jellyfin"), http.MethodGet, velaPath, http.StatusNotFound, "")
			assert(t, dedicated("jellyfin"), http.MethodGet, jellyfin.file, http.StatusOK, jellyfin.playID)
		})
	}
}
