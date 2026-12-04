package playback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/store"
)

type grantIdentity struct{ frontend.SurfaceIdentity }

func (grantIdentity) ResolveDevice(context.Context, string, frontend.Device) (*frontend.Viewer, time.Time, error) {
	return friend, time.Now().Add(time.Hour), nil
}

type noSessions interface{ frontend.Sessions }

type grantSessions struct{ noSessions }

// grantPolicy exposes the safety store's title policy and download receipts,
// without its playback confirmation, which reads a users table this harness
// does not have.
type grantPolicy struct {
	frontend.ViewerPolicy
	frontend.OfflineDownloadQuota
}

// A Vela download grant through the real opener and receipt store: the
// opener's walk past a blocked and a failing candidate rebinds the receipt
// once, and with the replacement blocked too the next grant is refused
// before anything is opened, though another candidate would open.
func TestVelaDownloadGrantRebindsOnceThroughTheRealOpener(t *testing.T) {
	ctx := context.Background()
	failing := mkv("x", 8<<20, time.Minute)
	failing.OpenErr = errors.New("articles missing")
	h := newHarness(t, []*fakeRelease{mkv("a", 8<<20, time.Minute), failing, mkv("b", 8<<20, time.Minute), mkv("c", 8<<20, time.Minute)}, []string{"a", "x", "b", "c"})
	receipts, err := safety.New(ctx, store.OpenTest(t))
	if err != nil {
		t.Fatal(err)
	}
	inst, err := vela.Frontend{ReplayKey: make([]byte, 32)}.Mount(ctx, frontend.Host{
		Identity: grantIdentity{}, Sessions: grantSessions{}, ViewerPolicy: grantPolicy{receipts, receipts},
		OfflineDownloads: sessions.NewOfflineDownloadSources(h.m, nil), Capabilities: frontendtest.Capabilities{},
		Now: h.clock.Now,
		HostConfig: func() frontend.HostConfig {
			var cfg frontend.HostConfig
			cfg.Downloads.Enabled, cfg.Downloads.AllowFriends = true, true
			return cfg
		},
		Experience: frontendtest.Experience{ItemFunc: func(_ context.Context, req frontend.ItemRequest) (frontend.ItemDetail, error) {
			return frontend.ItemDetail{Title: *h.catalog.titles[req.Key]}, nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = inst.Close(ctx) })
	grant := func() (int, string) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"idempotencyKey": "movie-download", "client": map[string]any{
			"device":           map[string]string{"id": "download-device"},
			"originalPlayback": frontend.OriginalPlaybackCapabilities{Version: 1, Range: true, DemuxContainers: []string{"mkv"}, VideoDecoders: []string{"h264"}, AudioDecoders: []string{"aac", "eac3"}},
		}})
		r := httptest.NewRequest("POST", "/vela/v0/titles/"+ids.RatingKeyGUID(movieKey)+"/download", bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer access")
		r.Header.Set("X-Vela-Device-Id", "download-device")
		w := httptest.NewRecorder()
		inst.Handler().ServeHTTP(w, r)
		var body struct {
			ETag  string
			Error struct{ Code string }
		}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		return w.Code, body.ETag + body.Error.Code
	}
	opens := func() []string {
		h.engine.mu.Lock()
		defer h.engine.mu.Unlock()
		return append([]string(nil), h.engine.opens...)
	}
	code, first := grant()
	if code != http.StatusOK {
		t.Fatalf("first grant %d %s", code, first)
	}
	if err := h.resolver.MarkBad(ctx, "a", "download source read failed"); err != nil {
		t.Fatal(err)
	}
	code, second := grant()
	if code != http.StatusOK || second == first {
		t.Fatalf("grant with a blocked = %d %s after %s", code, second, first)
	}
	if got := opens(); !reflect.DeepEqual(got, []string{"a", "x", "b"}) {
		t.Fatalf("engine opens %q, want the rebind to pass the failing x and land on b", got)
	}
	if err := h.resolver.MarkBad(ctx, "b", "download source read failed"); err != nil {
		t.Fatal(err)
	}
	before := opens()
	if code, got := grant(); code != http.StatusConflict || got != "version_unavailable" || len(opens()) != len(before) {
		t.Fatalf("grant with the replacement blocked = %d %s after engine opens %q, want version_unavailable before opening", code, got, opens()[len(before):])
	}
}
