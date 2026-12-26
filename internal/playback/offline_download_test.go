package playback

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/frontendtest"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
	"github.com/braedonsaunders/ether/internal/frontends/vela"
	etheridentity "github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/safety"
	"github.com/braedonsaunders/ether/internal/sessions"
	"github.com/braedonsaunders/ether/internal/store"
)

type grantIdentity struct {
	frontend.SurfaceIdentity
	grants *etheridentity.Grants
}

func (g grantIdentity) ResolveDevice(ctx context.Context, token string, device frontend.Device) (*frontend.Viewer, time.Time, error) {
	return g.grants.ResolveDevice(ctx, "vela", token, device)
}

func (g grantIdentity) GrantScope(ctx context.Context, token string, device frontend.Device) (string, error) {
	return g.grants.GrantScope(ctx, "vela", token, device)
}

func (g grantIdentity) GrantScopeCurrent(ctx context.Context, scope string, device frontend.Device) (*frontend.Viewer, error) {
	return g.grants.GrantScopeCurrent(ctx, "vela", scope, device)
}

type downloadViewer struct{}

func (downloadViewer) ActiveUser(_ context.Context, id int64) (*frontend.Viewer, error) {
	if id != friend.ID {
		return nil, frontend.ErrUnauthorized
	}
	return friend, nil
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

type downloadOpeningEngine struct {
	core.Engine
	opened atomic.Bool
	marked atomic.Bool
}

func (e *downloadOpeningEngine) Open(ctx context.Context, id string, payload []byte) (core.MediaSource, error) {
	e.opened.Store(true)
	// An ordinary stream.Open reapplies this marker while building its plan.
	if core.IsStartupArticle(core.WithStartupArticle(ctx)) {
		e.marked.Store(true)
	}
	return e.Engine.Open(ctx, id, payload)
}

func TestDownloadOpenSkipsStartupArticleRace(t *testing.T) {
	for _, name := range []string{"original", "queued"} {
		t.Run(name, func(t *testing.T) {
			var engine *downloadOpeningEngine
			h := newHarness(t, []*fakeRelease{mkv("a", 8<<20, time.Minute)}, []string{"a"}, func(h *harness, _ *Options) {
				engine = &downloadOpeningEngine{Engine: h.engine}
				h.testEngine = engine
			})
			ctx := core.WithStartupArticle(t.Context())
			caps := defaultCaps("download")
			if name == "original" {
				decl := &frontend.OriginalPlaybackCapabilities{
					Version: 1, Range: true, DemuxContainers: []string{"mkv"},
					VideoDecoders: []string{"h264"}, AudioDecoders: []string{"aac", "eac3"},
				}
				src, err := h.m.OpenOriginalDownload(ctx, owner, h.catalog.titles[movieKey], caps, "", nil, decl)
				if err != nil {
					t.Fatal(err)
				}
				defer src.Closer.Close()
			} else {
				caps.Download = true
				ps, err := h.m.Prepare(ctx, owner, movieKey, caps)
				if err != nil {
					t.Fatal(err)
				}
				defer h.m.Stop(ps.ID)
			}
			if !engine.opened.Load() || engine.marked.Load() {
				t.Fatalf("engine opened = %v, startup marker allowed = %v", engine.opened.Load(), engine.marked.Load())
			}
		})
	}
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
	db := store.OpenTest(t)
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(id,plex_id,created_at,updated_at) VALUES(?,?,0,0)`, friend.ID, friend.ID); err != nil {
		t.Fatal(err)
	}
	grants, err := etheridentity.NewGrants(db, downloadViewer{}, time.Hour, h.clock.Now)
	if err != nil {
		t.Fatal(err)
	}
	device := frontend.Device{ID: "download-device"}
	token, err := grants.Issue(ctx, friend.ID, nil, "vela", device)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := grants.IssueRefresh(ctx, "vela", token, device); err != nil {
		t.Fatal(err)
	}
	receipts, err := safety.New(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	inst, err := vela.Frontend{ReplayKey: make([]byte, 32)}.Mount(ctx, frontend.Host{
		Identity: grantIdentity{grants: grants}, Sessions: grantSessions{}, ViewerPolicy: grantPolicy{receipts, receipts},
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
			"device":           map[string]string{"id": device.ID},
			"originalPlayback": frontend.OriginalPlaybackCapabilities{Version: 1, Range: true, DemuxContainers: []string{"mkv"}, VideoDecoders: []string{"h264"}, AudioDecoders: []string{"aac", "eac3"}},
		}})
		r := httptest.NewRequest("POST", "/vela/v0/titles/"+ids.RatingKeyGUID(movieKey)+"/download", bytes.NewReader(raw))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("X-Vela-Device-Id", device.ID)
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
