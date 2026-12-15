package playback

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
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestExactVariantNeverSubstitutes(t *testing.T) {
	ctx := context.Background()
	t.Run("missing selection", func(t *testing.T) {
		h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"})
		if _, err := h.m.PrepareExactVariant(ctx, owner, movieKey, defaultCaps("exact"), "B"); !errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("missing exact selection: %v", err)
		}
		if len(h.m.Sessions()) != 0 {
			t.Fatal("fallback session was installed")
		}
	})
	t.Run("unhealthy selection", func(t *testing.T) {
		broken := mkv("B", 10000, time.Minute)
		broken.setFail(0, broken.Size, nil)
		h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute), broken}, []string{"A", "B"})
		if _, err := h.m.PrepareExactVariant(ctx, owner, movieKey, defaultCaps("exact"), "B"); !errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("broken exact selection: %v", err)
		}
		if len(h.m.Sessions()) != 0 {
			t.Fatal("unhealthy exact selection fell back")
		}
	})
	t.Run("failover and reuse", func(t *testing.T) {
		h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute), mkv("B", 20000, time.Minute)}, []string{"A", "B"})
		caps := defaultCaps("exact")
		old, err := h.m.PrepareVariant(ctx, owner, movieKey, caps, "B")
		if err != nil {
			t.Fatal(err)
		}
		exact, err := h.m.PrepareExactVariant(ctx, owner, movieKey, caps, "B")
		if err != nil {
			t.Fatal(err)
		}
		if exact.ID == old.ID || exact.Resolution.Release.ID != "B" {
			t.Fatal("exact selection reused a fallback-enabled session")
		}
		if _, err = h.m.Failover(ctx, exact.ID, 0); !errors.Is(err, core.ErrNotAvailable) {
			t.Fatalf("exact failover: %v", err)
		}
		current, ok := h.m.Session(exact.ID)
		if !ok || current.Resolution.Release.ID != "B" {
			t.Fatalf("exact session changed source: %+v", current)
		}
	})
}

func TestExplicitVelaVersionWinsOverStoredRelease(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	h := newHarness(t, []*fakeRelease{mkv("remembered", 10000, time.Minute), mkv("picked", 20000, time.Minute)}, []string{"remembered", "picked"},
		func(h *harness, _ *Options) { h.db = db })
	caps := defaultCaps("firefox")
	caps.Protocol = "vela"
	remembered := &core.Resolution{Title: movieKey, Release: core.Release{ID: "remembered", Name: lastPlayedName}, NZB: []byte("nzb-remembered")}
	if err := h.m.Remember(ctx, owner, movieKey, caps, remembered); err != nil {
		t.Fatal(err)
	}
	title := h.catalog.titles[movieKey]
	profile := h.m.selectProfile(caps, owner, movieKey)
	if stored := h.m.resumeResolution(ctx, owner.ID, movieKey, profile, caps, title.Language); !stored.MatchesVersion("remembered") {
		t.Fatalf("stored release = %+v", stored)
	}
	viewer := func(context.Context, int64) (*core.Viewer, error) { return owner, nil }
	events := sessions.NewEventBus(nil, viewer)
	defer events.Close()
	const slot = core.VersionSelectorPrefix + "eyJrIjoiYWx0ZXJuYXRpdmUiLCJvIjoxfQ"
	broker, err := sessions.NewBroker(sessions.BrokerDeps{
		DB: db, Playback: h.m, Transcoder: h.tr, Events: events, ActiveViewer: viewer, Progress: versionTestProgress{},
		CanPlay:      func(*core.Viewer, bool, time.Time) bool { return true },
		BitrateLimit: func(*core.Viewer) int { return 0 },
		OnTimeline:   func(*core.Viewer, core.RatingKey, time.Duration, time.Duration, string) {},
		Lookup: func(context.Context, *core.Viewer, core.Device, core.RatingKey) (*core.Title, error) {
			return title, nil
		},
		ProjectVersionSlots: func(context.Context, core.ResolveRequest, int, bool) ([]core.ReleaseVariant, error) {
			return []core.ReleaseVariant{{ID: slot, Release: core.Release{ID: "picked"}}}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer broker.Close(ctx)
	handles, err := sessions.NewVersionHandles(db, broker, "vela", make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	scope := frontend.VersionScope{Viewer: owner, Device: core.Device{ID: "firefox"}, Protocol: "vela"}
	issued, err := handles.(frontend.ProjectedVersionHandles).IssueProjectedVersions(ctx, scope, movieKey, []string{slot, "picked"})
	if err != nil {
		t.Fatal(err)
	}
	inst, err := (vela.Frontend{DB: db, ReplayKey: make([]byte, 32)}).Mount(ctx, frontend.Host{
		Identity:   versionTestIdentity{},
		Experience: frontendtest.Experience{}, Sessions: broker, VersionHandles: handles, Editions: versionTestEditions{},
		Capabilities: frontendtest.Capabilities{BuildFunc: func(context.Context, frontend.CapabilityRequest) (frontend.CapabilityResult, error) {
			return frontend.CapabilityResult{Client: caps}, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close(ctx)
	body := `{"idempotencyKey":"start","titleId":"` + ids.RatingKeyGUID(movieKey) + `","versionId":"` + issued[slot] +
		`","positionSeconds":0,"client":{"device":{"id":"firefox"},"containers":["mkv"],"videoCodecs":["h264","av1"],"audioCodecs":["aac"]}}`
	req := httptest.NewRequest(http.MethodPost, "/vela/v0/playback", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer token")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Vela-Device-Id", "firefox")
	out := httptest.NewRecorder()
	inst.Handler().ServeHTTP(out, req)
	var plan struct {
		SessionID         string
		SelectedVersionID string
		PlayingVersionID  string
	}
	if out.Code != http.StatusOK || json.Unmarshal(out.Body.Bytes(), &plan) != nil ||
		plan.SelectedVersionID != issued["picked"] || plan.PlayingVersionID != issued["picked"] {
		t.Fatalf("Vela playback = %d %s", out.Code, out.Body.String())
	}
	playing, err := broker.PlayingRelease(ctx, frontend.SessionAccess{Viewer: owner, Device: scope.Device, Protocol: "vela"}, plan.SessionID)
	if err != nil || playing.Release.ID != "picked" {
		t.Fatalf("active source = %q, err=%v", playing.Release.ID, err)
	}
}

type versionTestIdentity struct{ frontendtest.Identity }

func (versionTestIdentity) ResolveDevice(context.Context, string, core.Device) (*core.Viewer, time.Time, error) {
	return owner, time.Now().Add(time.Hour), nil
}

func (versionTestIdentity) GrantScope(context.Context, string, core.Device) (string, error) {
	return "family", nil
}

func (versionTestIdentity) GrantScopeCurrent(context.Context, string, core.Device) (*core.Viewer, error) {
	return owner, nil
}

type versionTestEditions struct{}

func (versionTestEditions) Editions(context.Context, *core.Viewer, core.Device, core.RatingKey) ([]frontend.Version, error) {
	return nil, nil
}

func (versionTestEditions) Available(context.Context, core.RatingKey) (bool, bool) {
	return true, true
}

func (versionTestEditions) RefillSearchCache(*core.Title) <-chan struct{} {
	done := make(chan struct{})
	close(done)
	return done
}

func (versionTestEditions) Variants(context.Context, core.ResolveRequest, int) ([]core.ReleaseVariant, error) {
	return nil, nil
}

type versionTestProgress struct{}

func (versionTestProgress) Progress(context.Context, int64, core.RatingKey, time.Duration, time.Duration, string) error {
	return nil
}

func TestConcurrentExactFlightNeverInheritsFallbackSession(t *testing.T) {
	for i := 0; i < 5; i++ {
		h := newHarness(t, []*fakeRelease{mkv("A", 10000, time.Minute)}, []string{"A"})
		h.resolver.delay = 30 * time.Millisecond
		caps := defaultCaps("same")
		start := make(chan struct{})
		exactResult := make(chan *core.PlaySession, 1)
		errs := make(chan error, 1)
		normalDone := make(chan struct{})
		go func() {
			<-start
			ps, err := h.m.PrepareExactVariant(context.Background(), owner, movieKey, caps, "A")
			exactResult <- ps
			errs <- err
		}()
		go func() {
			defer close(normalDone)
			<-start
			_, _ = h.m.PrepareVariant(context.Background(), owner, movieKey, caps, "A")
		}()
		close(start)
		ps, err := <-exactResult, <-errs
		<-normalDone
		if err == nil {
			if ps == nil {
				t.Fatal("nil exact session")
			}
			s := h.m.lookup(ps.ID)
			if s == nil || !s.exact {
				t.Fatal("exact caller inherited fallback-enabled flight")
			}
		}
	}
}
