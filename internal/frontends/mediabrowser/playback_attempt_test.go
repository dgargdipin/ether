package mediabrowser

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/sessions"
)

type attemptCatalog struct{ core.Catalog }

func (attemptCatalog) Get(_ context.Context, key core.RatingKey) (*core.Title, error) {
	return &core.Title{Key: key, Type: core.TypeMovie, Title: "Test Movie"}, nil
}

type blockedAttemptResolver struct {
	core.Resolver
	entered chan struct{}
}

func (r blockedAttemptResolver) Resolve(ctx context.Context, _ core.ResolveRequest) (*core.Resolution, error) {
	select {
	case r.entered <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestPlaybackInfoCancellationReachesAttemptTelemetry(t *testing.T) {
	for _, tc := range []struct {
		protocol frontend.Protocol
		mount    func(context.Context, frontend.Host) (frontend.Instance, error)
	}{
		{"jellyfin", (Jellyfin{MachineID: "test"}).Mount},
		{"emby", (Emby{MachineID: "test"}).Mount},
	} {
		t.Run(string(tc.protocol), func(t *testing.T) {
			ctx, stop := context.WithTimeout(t.Context(), 5*time.Second)
			defer stop()
			resolver := blockedAttemptResolver{entered: make(chan struct{}, 1)}
			catalog := attemptCatalog{}
			manager, err := playback.New(playback.Deps{
				Resolver: resolver, Catalog: catalog, Engine: struct{ core.Engine }{}, Transcoder: mbTestTranscoder{},
				SelectProfile: func(core.ClientCaps, *core.User, string) core.QualityProfile { return core.QualityProfile{} },
			}, config.Defaults(t.TempDir()), playback.Options{AbandonedPrepareGrace: time.Millisecond})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = manager.Close() })
			attempts := make(chan playback.Event, 1)
			defer manager.Subscribe(func(ev playback.Event) {
				if ev.Kind == "attempt" {
					attempts <- ev
				}
			})()
			viewer := &core.Viewer{ID: 1, Username: "owner", IsOwner: true}
			active := func(context.Context, int64) (*core.Viewer, error) { return viewer, nil }
			events := sessions.NewEventBus(nil, active)
			defer events.Close()
			broker, err := sessions.NewBroker(sessions.BrokerDeps{
				SurfacePolicy: SessionPolicy, Playback: manager, Transcoder: mbTestTranscoder{},
				Progress: mbTestProgress{}, Events: events, ActiveViewer: active,
				OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
				CanPlay:      func(*core.Viewer, bool, time.Time) bool { return true },
				BitrateLimit: func(*core.Viewer) int { return 0 },
				Lookup: func(ctx context.Context, _ *core.Viewer, _ core.Device, key core.RatingKey) (*core.Title, error) {
					return catalog.Get(ctx, key)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer broker.Close(context.Background())
			host := frontend.Host{
				Sessions: sessions.BindSurface(broker, tc.protocol),
				Capabilities: frontendtest.Capabilities{BuildFunc: func(_ context.Context, req frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
					return frontend.CapabilityResult{Client: core.ClientCaps{Protocol: req.Device.Protocol, ClientID: req.Device.ClientID}}, nil
				}},
				Identity: frontendtest.Identity{ResolveFunc: func(context.Context, string) (*core.Viewer, error) { return viewer, nil }},
			}
			inst, err := tc.mount(ctx, host)
			if err != nil {
				t.Fatal(err)
			}
			defer inst.Close(context.Background())
			key := core.MovieKey(55)
			requestCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			req := httptest.NewRequestWithContext(requestCtx, http.MethodPost, "/Items/"+ids.RatingKeyGUID(key)+"/PlaybackInfo", strings.NewReader(`{"IsPlayback":true}`))
			req.Header.Set("X-Emby-Token", "grant")
			req.Header.Set("X-Emby-Authorization", `MediaBrowser Client="Test Player", DeviceId="test-device"`)
			done := make(chan struct{})
			response := httptest.NewRecorder()
			go func() {
				defer close(done)
				inst.Handler().ServeHTTP(response, req)
			}()
			select {
			case <-resolver.entered:
				cancel()
			case <-done:
				t.Fatalf("PlaybackInfo finished before preparing: %d %s", response.Code, response.Body.String())
			case <-ctx.Done():
				t.Fatal("PlaybackInfo did not reach source resolution")
			}
			<-done
			select {
			case ev := <-attempts:
				if p := ev.Session; p == nil || p.Key != key || p.Client.Protocol != tc.protocol || p.ClientID != frontend.PlaybackClientID(tc.protocol, "test-device") ||
					p.Experience == nil || p.Experience.AttemptMS == nil || ev.Error != playback.OwnerError(context.Canceled) {
					t.Fatalf("unexpected attempt: %+v", ev)
				}
			case <-ctx.Done():
				t.Fatal("cancelled PlaybackInfo did not publish a playback attempt")
			}
		})
	}
}
