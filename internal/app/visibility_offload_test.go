package app

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/clusterplayback"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type fakeDiagTranscoder struct {
	core.Transcoder
	used   int
	remote int
	hw     core.HWAccel
}

func (f *fakeDiagTranscoder) EncodingCount() int       { return f.used }
func (f *fakeDiagTranscoder) RemoteEncodingCount() int { return f.remote }
func (f *fakeDiagTranscoder) HWAccel() core.HWAccel    { return f.hw }

func TestFullServerNodeDiagnosticsReportsTranscodeAndRemoteCounts(t *testing.T) {
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.Transcode.MaxTranscodes = 6
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	solo := cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "full-1", Name: "Studio"}}, nil)
	member := &clockedCluster{
		Cluster: solo,
		clock:   cluster.ClockStatus{Ready: true, ClockSkew: 5 * time.Millisecond, SampledAt: time.Now().UTC()},
	}
	tc := &fakeDiagTranscoder{
		used:   3,
		remote: 2,
		hw:     core.HWAccel{Name: "nvenc", Encoders: []string{"h264_nvenc", "hevc_nvenc"}},
	}

	assertDiag := func(label string, d *cluster.Diagnostics) {
		t.Helper()
		if d == nil {
			t.Fatalf("%s: expected non-nil diagnostics", label)
		}
		if d.TranscodeCapacity == nil || *d.TranscodeCapacity != 6 {
			t.Fatalf("%s: TranscodeCapacity = %v, want 6", label, d.TranscodeCapacity)
		}
		if d.Transcodes == nil || *d.Transcodes != 3 {
			t.Fatalf("%s: Transcodes = %v, want 3", label, d.Transcodes)
		}
		if d.RemoteTranscodes == nil || *d.RemoteTranscodes != 2 {
			t.Fatalf("%s: RemoteTranscodes = %v, want 2", label, d.RemoteTranscodes)
		}
		if !slices.Equal(d.Codecs, []string{"h264_nvenc", "hevc_nvenc"}) {
			t.Fatalf("%s: Codecs = %v, want [h264_nvenc hevc_nvenc]", label, d.Codecs)
		}
	}

	// 1. Auto-managed full server without a deployment file (fullServerDiagnostics path).
	a := &App{
		cluster: member,
		cfg:     cfg,
		opts:    Options{FixtureTranscoder: tc},
	}
	a.serving.Store(true)
	assertDiag("fullServerDiagnostics", a.nodeDiagnostics())

	// 2. Auto-managed full server with a deployment runtime (uses fullServerDiagnostics).
	a.deployment = &deploymentRuntime{
		autoManaged: true,
		settings: clusterconfig.Deployment{
			Roles: config.NodeRoles{config.RoleServer, config.RoleSource, config.RoleTranscode, config.RoleDelivery, config.RoleBackground},
		},
	}
	assertDiag("auto-managed full server", a.nodeDiagnostics())

	// 3. Full server with an explicit deployment runtime (nodeDiagnostics deployment path).
	p := &deploymentRuntime{
		settings: clusterconfig.Deployment{
			Roles: config.NodeRoles{config.RoleServer, config.RoleSource, config.RoleTranscode, config.RoleDelivery, config.RoleBackground},
		},
	}
	p.ready.Store(true)
	p.quotaOpen.Store(true)
	a.deployment = p
	assertDiag("deployment full server", a.nodeDiagnostics())
}

type fakeConsolePlayback struct {
	assignments []clusterplayback.Assignment
	events      []clusterplayback.RecoveryEvent
}

func (f *fakeConsolePlayback) Handler() http.Handler      { return http.NotFoundHandler() }
func (f *fakeConsolePlayback) Tick(context.Context) error { return nil }
func (f *fakeConsolePlayback) Cleanup()                   {}
func (f *fakeConsolePlayback) Close() error               { return nil }
func (f *fakeConsolePlayback) Ready() bool                { return true }
func (f *fakeConsolePlayback) Assignments(context.Context) ([]clusterplayback.Assignment, error) {
	return append([]clusterplayback.Assignment(nil), f.assignments...), nil
}
func (f *fakeConsolePlayback) RecoveryEvents(context.Context, int) ([]clusterplayback.RecoveryEvent, error) {
	return append([]clusterplayback.RecoveryEvent(nil), f.events...), nil
}

type fakeBrokerPlayback struct {
	core.Playback
	sessions map[string]*core.PlaySession
}

func (f *fakeBrokerPlayback) Session(id string) (*core.PlaySession, bool) {
	ps, ok := f.sessions[id]
	return ps, ok
}

func (f *fakeBrokerPlayback) Sessions() []*core.PlaySession {
	out := make([]*core.PlaySession, 0, len(f.sessions))
	for _, session := range f.sessions {
		out = append(out, session)
	}
	return out
}

func TestClusterConsoleEnrichesNonPlexRemoteAssignments(t *testing.T) {
	ctx := context.Background()
	a, err := New(ctx, Options{
		DataDir: t.TempDir(),
		Logger:  slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()

	request := func(method, path, body, token string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, "http://localhost/ether/api"+path, strings.NewReader(body))
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("X-Ether-Request", "1")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Ether-Admin-Token", token)
		w := httptest.NewRecorder()
		a.Handler().ServeHTTP(w, req)
		return w
	}

	setup := request("POST", "/setup/local", `{"username":"console-owner","password":"console-owner-test-password"}`, "")
	if setup.Code != 200 {
		t.Fatalf("owner setup %d: %s", setup.Code, setup.Body.String())
	}
	var auth struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(setup.Body.Bytes(), &auth); err != nil {
		t.Fatal(err)
	}

	// The Problems run-marker worker reads brokerPlayback. Join it before
	// replacing the runtime backend for this console test.
	a.problemsService().Close()

	// Play 1: active non-Plex (Jellyfin) live session.
	a.brokerPlayback = &fakeBrokerPlayback{
		sessions: map[string]*core.PlaySession{
			"play-live-jf": {
				ID:        "play-live-jf",
				UserID:    11,
				Username:  "Jordan",
				Key:       core.MovieKey(335984),
				TitleName: "Blade Runner 2049 (2017)",
				Decision:  core.DecisionTranscode,
				DeliveryDecision: &core.Decision{
					Kind:        core.DecisionTranscode,
					VideoCodec:  "h264",
					MaxHeight:   1080,
					BitrateKbps: 12000,
					AudioCopy:   true,
				},
				DecisionAudioCopy: true,
				Info: core.MediaInfo{
					Streams: []core.StreamInfo{{Type: "video", Codec: "hevc", Height: 2160}},
				},
				Client: core.ClientCaps{
					Protocol:   core.Protocol("jellyfin"),
					DeviceName: "Living Room Apple TV",
					Product:    "Infuse",
				},
			},
		},
	}

	// Play 2: non-Plex (Vela/Web) session resolved via stats_plays fallback.
	now := time.Now().UTC()
	if err := a.stats.Record(ctx, &core.PlaySession{
		ID:                "play-stats-web",
		UserID:            12,
		ClientID:          "web-safari-1",
		Username:          "Casey",
		Key:               core.MovieKey(157336),
		TitleName:         "Interstellar (2014)",
		Decision:          core.DecisionTranscode,
		DecisionAudioCopy: true,
		TranscodeNodeID:   "node-gpu",
		StartedAt:         now,
		BytesServed:       16 << 20,
		Experience:        &core.PlayExperience{Requested: true, Pictured: true, PicturedAt: now},
		Client: core.ClientCaps{
			Protocol:   core.Protocol("vela"),
			DeviceName: "Safari",
			Product:    "Ether Web",
		},
	}, false, ""); err != nil {
		t.Fatal(err)
	}

	a.deployment = &deploymentRuntime{
		playback: &fakeConsolePlayback{
			assignments: []clusterplayback.Assignment{
				{
					PlayID:           "play-live-jf",
					SessionID:        "sess-jf-1",
					SourceNodeID:     "node-main",
					EncoderNodeID:    "node-gpu",
					ControllerNodeID: "node-main",
					Generation:       1,
				},
				{
					PlayID:           "play-stats-web",
					SessionID:        "sess-web-1",
					SourceNodeID:     "node-main",
					EncoderNodeID:    "node-gpu",
					ControllerNodeID: "node-main",
					Generation:       1,
				},
			},
		},
	}

	resp := request("GET", "/cluster/console", "", auth.Token)
	if resp.Code != 200 {
		t.Fatalf("GET /cluster/console status = %d: %s", resp.Code, resp.Body.String())
	}
	var body struct {
		Assignments []clusterplayback.Assignment `json:"assignments"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Assignments) != 2 {
		t.Fatalf("assignments len = %d, want 2", len(body.Assignments))
	}

	jf := body.Assignments[0].Playback
	if jf == nil || jf.Title != "Blade Runner 2049 (2017)" || jf.Viewer != "Jordan" || jf.Device != "Living Room Apple TV" ||
		jf.App != "Infuse" || jf.Protocol != "jellyfin" || jf.Decision != core.DecisionTranscode ||
		jf.Video != "H.264 1080p" || jf.BitrateKbps != 12000 {
		t.Fatalf("Jellyfin assignment playback display = %+v", jf)
	}

	web := body.Assignments[1].Playback
	if web == nil || web.Title != "Interstellar (2014)" || web.Viewer != "Casey" || web.Device != "Safari" ||
		web.App != "Ether Web" || web.Protocol != "vela" || web.Decision != core.DecisionTranscode {
		t.Fatalf("Web assignment playback display = %+v", web)
	}
}

type fakeNamedCluster struct {
	cluster.Cluster
	self  cluster.Node
	nodes []cluster.Node
	calls int
}

func (f *fakeNamedCluster) Self() cluster.Node { return f.self }
func (f *fakeNamedCluster) AllNodes(context.Context) ([]cluster.Node, error) {
	f.calls++
	return append([]cluster.Node(nil), f.nodes...), nil
}

func TestClusterNodeNameCache(t *testing.T) {
	c := &fakeNamedCluster{
		self: cluster.Node{ID: "node-self", Name: "Primary Server"},
		nodes: []cluster.Node{
			{ID: "node-self", Name: "Primary Server"},
			{ID: "node-gpu", Name: "GPU Worker"},
		},
	}
	a := &App{cluster: c}

	cache := &clusterNodeNameCache{}
	if got := cache.lookup(a, "node-gpu"); got != "GPU Worker" {
		t.Fatalf("cached lookup 1 = %q, want GPU Worker", got)
	}
	if got := cache.lookup(a, "node-gpu"); got != "GPU Worker" {
		t.Fatalf("cached lookup 2 = %q, want GPU Worker", got)
	}
	if c.calls != 1 {
		t.Fatalf("expected 1 AllNodes query with TTL cache, got %d", c.calls)
	}
}
