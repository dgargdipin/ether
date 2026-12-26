package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
)

type stubBrokerPlayback struct {
	core.Playback
	n int
}

func (s *stubBrokerPlayback) Sessions() []*core.PlaySession {
	return make([]*core.PlaySession, s.n)
}

func TestSystemLoadStatusNilSampler(t *testing.T) {
	a := &App{}
	if got := a.systemLoadStatus(context.Background()); got != nil {
		t.Fatalf("expected nil system load when sampler is nil, got %#v", got)
	}
	// Neighboring hardware retest callback must also tolerate nil transcoder/encoder.
	a.retestHardware()
	a.deployment = &deploymentRuntime{}
	a.retestHardware()
}

func TestNodeLoadUsesBrokerPlayback(t *testing.T) {
	if got := (&App{}).nodeLoad(); got != 0 {
		t.Fatalf("empty app nodeLoad = %d, want 0", got)
	}
	stub := &stubBrokerPlayback{n: 3}
	a := &App{brokerPlayback: stub}
	if got := a.nodeLoad(); got != 3 {
		t.Fatalf("brokerPlayback nodeLoad = %d, want 3", got)
	}
	stub.n = 0
	if got := a.nodeLoad(); got != 0 {
		t.Fatalf("brokerPlayback nodeLoad after clearing = %d, want 0", got)
	}
}

func TestAdminReadyEndpoint(t *testing.T) {
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()

	avail := store.NewAvailability(nil)
	a := &App{dbAvail: avail}
	h := admin.NewHandler(admin.Deps{
		Config:     cfg,
		Version:    "v0.4.2-test",
		ReadyCheck: a.readyCheck,
	})

	type readyPayload struct {
		OK      bool   `json:"ok"`
		Reason  string `json:"reason"`
		Version string `json:"version"`
	}
	call := func(path string) (int, string, readyPayload) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		var body readyPayload
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("decode %s body %q: %v", path, rec.Body.String(), err)
		}
		return rec.Code, rec.Header().Get("Cache-Control"), body
	}

	code, cc, body := call("/ether/api/ready")
	if code != http.StatusOK || cc != "no-store" || !body.OK || body.Reason != "" || body.Version != "v0.4.2-test" {
		t.Fatalf("ready state: code=%d cc=%q body=%+v", code, cc, body)
	}

	a.draining.Store(true)
	code, cc, body = call("/ether/api/ready")
	if code != http.StatusServiceUnavailable || cc != "no-store" || body.OK || body.Reason != "draining" || body.Version != "v0.4.2-test" {
		t.Fatalf("draining state: code=%d cc=%q body=%+v", code, cc, body)
	}

	// Liveness (/ether/api/health) stays 200 OK while draining.
	code, cc, body = call("/ether/api/health")
	if code != http.StatusOK || cc != "no-store" || !body.OK || body.Version != "v0.4.2-test" {
		t.Fatalf("health while draining: code=%d cc=%q body=%+v", code, cc, body)
	}

	a.draining.Store(false)
	avail.Fail(errors.New("connection refused"))
	code, cc, body = call("/ether/api/ready")
	if code != http.StatusServiceUnavailable || cc != "no-store" || body.OK || body.Reason != "database_unavailable" || body.Version != "v0.4.2-test" {
		t.Fatalf("db degraded state: code=%d cc=%q body=%+v", code, cc, body)
	}

	avail.OK()
	code, cc, body = call("/ether/api/ready")
	if code != http.StatusOK || cc != "no-store" || !body.OK || body.Reason != "" || body.Version != "v0.4.2-test" {
		t.Fatalf("recovered state: code=%d cc=%q body=%+v", code, cc, body)
	}
}

func TestSpecialistRolesWireConfigNotifier(t *testing.T) {
	t.Run("source", func(t *testing.T) {
		ctx := context.Background()
		dir := t.TempDir()
		cfg, err := config.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer cfg.Close()
		db := store.OpenTest(t)
		a := &App{opts: Options{DataDir: dir}, cfg: cfg, db: db, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
		if err := a.buildCluster(store.SQLite); err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		membership := &clusteredMembership{Cluster: a.cluster, topics: map[string]bool{}}
		a.cluster = membership
		a.dbAvail = store.NewAvailability(nil)
		probePath, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		sourceCfg := cfg.Read()
		sourceCfg.Transcode.FFprobePath = probePath
		if err := a.buildSourceRole(ctx, sourceCfg); err != nil {
			t.Fatal(err)
		}
		if !membership.subscribed(config.SharedTopic) {
			t.Fatalf("source role did not subscribe to %q", config.SharedTopic)
		}
	})

	t.Run("delivery", func(t *testing.T) {
		ctx := context.Background()
		dir := t.TempDir()
		cfg, err := config.Open(dir)
		if err != nil {
			t.Fatal(err)
		}
		defer cfg.Close()
		ca, key := privateIssuerFiles(t, dir)
		a := &App{
			opts: Options{DataDir: dir},
			cfg:  cfg,
			db:   store.OpenTest(t),
			log:  slog.New(slog.NewTextHandler(io.Discard, nil)),
			deployment: &deploymentRuntime{
				settings: clusterconfig.Deployment{
					Roles:           config.NodeRoles{config.RoleDelivery},
					LedgerCapacity:  4096,
					Capacity:        1,
					ClockBoundKnown: true,
					CAFile:          ca,
					CAKeyFile:       key,
					RootsFile:       ca,
					InternalAddress: "https://127.0.0.1:32401",
				},
			},
		}
		if err := a.buildCluster(store.SQLite); err != nil {
			t.Fatal(err)
		}
		defer a.Close()
		membership := &clusteredMembership{Cluster: a.cluster, topics: map[string]bool{}}
		a.cluster = membership
		if err := a.buildDeliveryRole(ctx, cfg.Read()); err != nil {
			t.Fatal(err)
		}
		if !membership.subscribed(config.SharedTopic) {
			t.Fatalf("delivery role did not subscribe to %q", config.SharedTopic)
		}
	})
}

func TestSpecialistProbeHandlerAndFrontDoorOpen(t *testing.T) {
	avail := store.NewAvailability(nil)
	a := &App{
		opts:    Options{Version: "v0.4.2-spec"},
		dbAvail: avail,
		log:     slog.New(slog.NewTextHandler(io.Discard, nil)),
		deployment: &deploymentRuntime{
			autoManaged: true,
			settings: clusterconfig.Deployment{
				Roles: config.NodeRoles{config.RoleTranscode},
			},
		},
	}
	tracker := startup.NewTracker("v0.4.2-spec", time.Now)
	front := newFrontDoor(tracker, a.log)
	tracker.Begin()

	// Before opening the front door gate, /ether/api/health reports 503
	// starting to LAN clients. The LAN-only console gate answers non-LAN
	// clients first with 403.
	lanReq := httptest.NewRequest(http.MethodGet, "/ether/api/health", nil)
	lanReq.RemoteAddr = "192.168.1.50:55001"
	rec := httptest.NewRecorder()
	front.gate.ServeHTTP(rec, lanReq)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("closed gate LAN /ether/api/health = %d %s, want 503", rec.Code, rec.Body)
	}
	remoteReq := httptest.NewRequest(http.MethodGet, "/ether/api/health", nil)
	remoteReq.RemoteAddr = "203.0.113.7:55001"
	rec = httptest.NewRecorder()
	front.gate.ServeHTTP(rec, remoteReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("closed gate non-LAN /ether/api/health = %d %s, want 403", rec.Code, rec.Body)
	}

	h := a.specialistProbeHandler()
	front.open(h, h)

	type probeBody struct {
		OK      bool   `json:"ok"`
		Reason  string `json:"reason"`
		Version string `json:"version"`
	}
	call := func(path string) (int, string, probeBody) {
		t.Helper()
		r := httptest.NewRecorder()
		front.gate.ServeHTTP(r, httptest.NewRequest(http.MethodGet, path, nil))
		var b probeBody
		_ = json.Unmarshal(r.Body.Bytes(), &b)
		return r.Code, r.Header().Get("Cache-Control"), b
	}

	// Liveness is 200 OK once the specialist front door opens.
	code, cc, body := call("/ether/api/health")
	if code != http.StatusOK || cc != "no-store" || !body.OK || body.Version != "v0.4.2-spec" {
		t.Fatalf("specialist /ether/api/health = %d cc=%q body=%+v", code, cc, body)
	}
	// Readiness is 503 until the specialist private runtime reports ready.
	code, cc, body = call("/ether/api/ready")
	if code != http.StatusServiceUnavailable || cc != "no-store" || body.OK || body.Reason != "not_ready" {
		t.Fatalf("unready specialist /ether/api/ready = %d cc=%q body=%+v", code, cc, body)
	}
	// Unrelated console/API routes stay 404 on private-only specialists.
	r404 := httptest.NewRecorder()
	front.gate.ServeHTTP(r404, httptest.NewRequest(http.MethodGet, "/ether/api/bootstrap", nil))
	if r404.Code != http.StatusNotFound {
		t.Fatalf("specialist /ether/api/bootstrap = %d, want 404", r404.Code)
	}

	// Once deployment.ready is true, /ether/api/ready flips to 200 OK.
	a.deployment.ready.Store(true)
	code, cc, body = call("/ether/api/ready")
	if code != http.StatusOK || cc != "no-store" || !body.OK || body.Reason != "" || body.Version != "v0.4.2-spec" {
		t.Fatalf("ready specialist /ether/api/ready = %d cc=%q body=%+v", code, cc, body)
	}

	// Draining flips /ether/api/ready to 503 draining while /health stays 200.
	a.draining.Store(true)
	code, _, body = call("/ether/api/ready")
	if code != http.StatusServiceUnavailable || body.OK || body.Reason != "draining" {
		t.Fatalf("draining specialist /ether/api/ready = %d body=%+v", code, body)
	}
	code, _, body = call("/ether/api/health")
	if code != http.StatusOK || !body.OK {
		t.Fatalf("draining specialist /ether/api/health = %d body=%+v", code, body)
	}
	a.draining.Store(false)

	// DB unavailable flips /ether/api/ready to 503 database_unavailable.
	avail.Fail(errors.New("db down"))
	code, _, body = call("/ether/api/ready")
	if code != http.StatusServiceUnavailable || body.OK || body.Reason != "database_unavailable" {
		t.Fatalf("db-down specialist /ether/api/ready = %d body=%+v", code, body)
	}
	avail.OK()

	shutdown, done := context.WithTimeout(context.Background(), time.Second)
	defer done()
	front.closeGates(shutdown)
}
