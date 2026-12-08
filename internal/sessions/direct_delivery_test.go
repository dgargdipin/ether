package sessions

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// strictTestPlayback adds a provider link and counts relay attempts, so a test
// can prove an opted-in request never fell back to serving bytes.
type strictTestPlayback struct {
	*fakePlayback
	link       core.DirectSourceLink
	haveLink   bool
	directHits int
	rangeHits  int
}

func (p *strictTestPlayback) DirectDelivery(string) (core.DirectSourceLink, bool) {
	p.directHits++
	return p.link, p.haveLink
}

func (p *strictTestPlayback) ServeRange(w http.ResponseWriter, r *http.Request, id string) {
	p.rangeHits++
	p.fakePlayback.ServeRange(w, r, id)
}

type strictTestEnv struct {
	broker     *Broker
	playback   *strictTestPlayback
	transcoder *fakeMediaTranscoder
	live       *policyLive
	viewer     *core.Viewer
	device     core.Device
	owner      bool
	deny       bool
}

func newStrictTestEnv(t *testing.T) *strictTestEnv {
	t.Helper()
	env := &strictTestEnv{
		owner:  true,
		viewer: &core.Viewer{ID: 2, Username: "owner", IsOwner: true},
		device: core.Device{ID: "tv"},
		live:   &policyLive{allowed: true},
	}
	active := func(_ context.Context, id int64) (*core.Viewer, error) {
		return &core.Viewer{ID: id, Username: "viewer", IsOwner: env.owner}, nil
	}
	events := NewEventBus(nil, active)
	t.Cleanup(events.Close)
	env.playback = &strictTestPlayback{
		fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 4},
		link:         core.DirectSourceLink{URL: "https://edge.indi.tb-cdn.pw/dld/file?token=fixture"},
		haveLink:     true,
	}
	env.transcoder = &fakeMediaTranscoder{sessions: map[string]*fakeMediaSession{}}
	lookup := func(_ context.Context, _ *core.Viewer, _ core.Device, k core.RatingKey) (*core.Title, error) {
		if env.deny {
			return nil, core.ErrUnauthorized
		}
		return &core.Title{Key: k}, nil
	}
	broker, err := NewBroker(BrokerDeps{
		SurfacePolicy:           testSessionPolicy,
		Events:                  events,
		Playback:                env.playback,
		Transcoder:              env.transcoder,
		Live:                    env.live,
		Progress:                &fakeProgress{},
		ActiveViewer:            active,
		CanPlay:                 func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit:            func(*core.Viewer) int { return 0 },
		OnTimeline:              func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup:                  lookup,
		MediaLookup:             lookup,
		SiloOwnerDirectDelivery: func() bool { return true },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { broker.Close(context.Background()) })
	env.broker = broker
	return env
}

func (e *strictTestEnv) access() frontend.SessionAccess {
	return frontend.SessionAccess{Viewer: e.viewer, Device: e.device, Protocol: "silo"}
}

// start opens an ordinary direct-file session and returns its id and media path.
func (e *strictTestEnv) start(t *testing.T, strict bool) (string, string) {
	t.Helper()
	ctx := context.Background()
	plan, err := e.broker.Plan(ctx, frontend.PlanRequest{
		Viewer: e.viewer, Device: e.device, Protocol: "silo", Item: core.MovieKey(1),
		Intent: frontend.PlayIntent{Options: core.DecideOptions{DirectPlay: true, DirectStream: true}},
	})
	if err != nil {
		t.Fatal(err)
	}
	session, err := e.broker.Open(ctx, frontend.OpenRequest{Viewer: e.viewer, Device: e.device, Protocol: "silo", PlanID: plan.ID})
	if err != nil {
		t.Fatal(err)
	}
	path, err := e.broker.StartStream(ctx, e.access(), session.ID, frontend.StreamRequest{Format: frontend.StreamDirect, RequireProviderRedirect: strict})
	if err != nil {
		t.Fatal(err)
	}
	return session.ID, path
}

func (e *strictTestEnv) get(path string, mutate func(*http.Request)) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodGet, path, nil)
	if mutate != nil {
		mutate(r)
	}
	w := httptest.NewRecorder()
	BindSurface(e.broker, "silo").(frontend.ScopedMedia).ServeMediaAccess(w, r, e.access())
	return w
}

func directReason(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		Code   string `json:"code"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("problem body %q: %v", w.Body.String(), err)
	}
	if body.Code != "direct_delivery_unavailable" {
		t.Fatalf("code %q body %s", body.Code, w.Body.String())
	}
	return body.Reason
}

func TestStrictStartRejectsConversionBeforeEncoder(t *testing.T) {
	env := newStrictTestEnv(t)
	ctx := context.Background()
	id, _ := env.start(t, true)
	if _, err := env.broker.StartStream(ctx, env.access(), id, frontend.StreamRequest{Format: frontend.StreamHLS}); err == nil {
		t.Fatal("HLS start on an opted-in session was accepted")
	} else {
		var direct *frontend.DirectDeliveryUnavailableError
		if !errors.As(err, &direct) || direct.Reason != frontend.DirectDeliveryOriginalRequired {
			t.Fatalf("conversion error %v", err)
		}
	}
	if len(env.transcoder.sessions) != 0 {
		t.Fatalf("encoder started for an opted-in conversion: %d", len(env.transcoder.sessions))
	}
}

func TestStrictStartRejectsLiveBeforeTuning(t *testing.T) {
	env := newStrictTestEnv(t)
	ctx := context.Background()
	plan, err := env.broker.Plan(ctx, frontend.PlanRequest{Viewer: env.viewer, Device: env.device, Protocol: "silo", Channel: "channel"})
	if err != nil {
		t.Fatal(err)
	}
	session, err := env.broker.Open(ctx, frontend.OpenRequest{Viewer: env.viewer, Device: env.device, Protocol: "silo", PlanID: plan.ID})
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.broker.StartStream(ctx, env.access(), session.ID, frontend.StreamRequest{Format: frontend.StreamHLS, RequireProviderRedirect: true})
	var direct *frontend.DirectDeliveryUnavailableError
	if !errors.As(err, &direct) {
		t.Fatalf("live strict start %v", err)
	}
	if env.live.served != 0 {
		t.Fatalf("live backend served %d", env.live.served)
	}
}

func TestStrictMediaRedirectsAndNeverRelays(t *testing.T) {
	env := newStrictTestEnv(t)
	_, path := env.start(t, true)
	for _, tc := range []struct {
		name   string
		path   string
		mutate func(*http.Request)
	}{
		{name: "flag alone", path: path},
		{name: "explicit marker", path: path + "?ether_delivery=redirect_only"},
		{name: "single range", path: path, mutate: func(r *http.Request) { r.Header.Set("Range", "bytes=10-99") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := env.get(tc.path, tc.mutate)
			if w.Code != http.StatusTemporaryRedirect {
				t.Fatalf("status %d body %s", w.Code, w.Body.String())
			}
			if got := w.Header().Get("Location"); got != env.playback.link.URL {
				t.Fatalf("location %q", got)
			}
			if w.Header().Get("Cache-Control") != "private, no-store" || w.Header().Get("Referrer-Policy") != "no-referrer" || w.Body.Len() != 0 {
				t.Fatalf("headers %v body %q", w.Header(), w.Body.String())
			}
			if env.playback.rangeHits != 0 {
				t.Fatalf("relay served %d opted-in requests", env.playback.rangeHits)
			}
		})
	}
}

func TestStrictMediaFailsClosed(t *testing.T) {
	t.Run("marker without negotiation", func(t *testing.T) {
		env := newStrictTestEnv(t)
		_, path := env.start(t, false)
		w := env.get(path+"?ether_delivery=redirect_only", nil)
		if w.Code != http.StatusConflict || directReason(t, w) != frontend.DirectDeliveryNotNegotiated {
			t.Fatalf("status %d body %s", w.Code, w.Body.String())
		}
		if env.playback.rangeHits != 0 {
			t.Fatal("marker fallback relayed bytes")
		}
	})
	t.Run("unknown marker shape", func(t *testing.T) {
		env := newStrictTestEnv(t)
		_, path := env.start(t, true)
		w := env.get(path+"?ether_delivery=other", nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("status %d body %s", w.Code, w.Body.String())
		}
	})
	t.Run("missing TorBox link", func(t *testing.T) {
		env := newStrictTestEnv(t)
		_, path := env.start(t, true)
		env.playback.haveLink = false
		w := env.get(path, nil)
		if w.Code != http.StatusConflict || directReason(t, w) != frontend.DirectDeliveryProviderUnavailable {
			t.Fatalf("status %d body %s", w.Code, w.Body.String())
		}
		if env.playback.rangeHits != 0 {
			t.Fatal("missing link fell back to relay")
		}
	})
	t.Run("unsupported range", func(t *testing.T) {
		env := newStrictTestEnv(t)
		_, path := env.start(t, true)
		w := env.get(path, func(r *http.Request) { r.Header.Set("Range", "bytes=0-1,3-4") })
		if w.Code != http.StatusConflict || directReason(t, w) != frontend.DirectDeliveryUnsupportedRequest {
			t.Fatalf("status %d body %s", w.Code, w.Body.String())
		}
		if env.playback.rangeHits != 0 {
			t.Fatal("unsupported range fell back to relay")
		}
	})
	t.Run("non-owner", func(t *testing.T) {
		env := newStrictTestEnv(t)
		env.owner = false
		env.viewer = &core.Viewer{ID: 2, Username: "viewer"}
		_, path := env.start(t, true)
		w := env.get(path, nil)
		if w.Code != http.StatusConflict || directReason(t, w) != frontend.DirectDeliveryOwnerRequired {
			t.Fatalf("status %d body %s", w.Code, w.Body.String())
		}
	})
	t.Run("same viewer wrong device", func(t *testing.T) {
		env := newStrictTestEnv(t)
		_, path := env.start(t, true)
		r := httptest.NewRequest(http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		BindSurface(env.broker, "silo").(frontend.ScopedMedia).ServeMediaAccess(w, r, frontend.SessionAccess{Viewer: env.viewer, Device: core.Device{ID: "phone"}, Protocol: "silo"})
		if w.Code != http.StatusNotFound {
			t.Fatalf("status %d body %s", w.Code, w.Body.String())
		}
	})
	t.Run("stale revision", func(t *testing.T) {
		env := newStrictTestEnv(t)
		id, path := env.start(t, true)
		env.broker.mu.Lock()
		env.broker.sessions[id].sourcePinned = true
		env.broker.sessions[id].sourceETag = "expected"
		env.broker.mu.Unlock()
		w := env.get(path, nil)
		if w.Code != http.StatusNotFound {
			t.Fatalf("status %d body %s", w.Code, w.Body.String())
		}
	})
	t.Run("revoked policy", func(t *testing.T) {
		env := newStrictTestEnv(t)
		_, path := env.start(t, true)
		env.deny = true
		w := env.get(path, nil)
		if w.Code != http.StatusNotFound {
			t.Fatalf("status %d body %s", w.Code, w.Body.String())
		}
	})
}

func TestStrictMediaAllowsAuthorizedSubtitleResource(t *testing.T) {
	env := newStrictTestEnv(t)
	id, _ := env.start(t, true)
	r := httptest.NewRequest(http.MethodGet, "/api/v2/stream/"+id+"/subtitles/3", nil)
	w := httptest.NewRecorder()
	BindSurface(env.broker, "silo").(frontend.ScopedMedia).ServeMediaAccess(w, r, env.access())
	if w.Code == http.StatusConflict {
		t.Fatalf("text sidecar was refused as strict media: %s", w.Body.String())
	}
}

func TestVelaRedirectStaysOutsideStrictDelivery(t *testing.T) {
	p := &strictTestPlayback{
		fakePlayback: &fakePlayback{sessions: map[string]*core.PlaySession{}, limit: 1},
		link:         core.DirectSourceLink{URL: "https://edge.indi.tb-cdn.pw/dld/file?token=fixture"},
		haveLink:     true,
	}
	b := &Broker{deps: BrokerDeps{Playback: p, SiloOwnerDirectDelivery: func() bool { return true }}}
	r := httptest.NewRequest(http.MethodGet, "/sessions/media/session/grant/file", nil)
	w := httptest.NewRecorder()
	if !b.redirectVelaOriginal(w, r, "source-id") || w.Code != http.StatusTemporaryRedirect {
		t.Fatalf("vela redirect %d %v", w.Code, w.Header())
	}
	if strings.Contains(w.Header().Get("Location"), "ether_delivery") {
		t.Fatal("vela redirect gained a silo marker")
	}
}
