package startup

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newGate(t *testing.T) (*Gate, *time.Time) {
	t.Helper()
	now := time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC)
	tr := NewTracker("1.2.3", func() time.Time { return now })
	g := &Gate{
		Tracker:  tr,
		Shell:    http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("shell")) }),
		Recovery: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("recovery")) }),
	}
	return g, &now
}

func get(h http.Handler, method, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, nil))
	return w
}

func status(t *testing.T, h http.Handler) Status {
	t.Helper()
	w := get(h, "GET", StatusPath)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status: %d %v", w.Code, w.Header())
	}
	var s Status
	if err := json.Unmarshal(w.Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	return s
}

func TestStoppingStatusTimesTheStop(t *testing.T) {
	g, now := newGate(t)
	started := *now
	*now = now.Add(7 * time.Hour)
	stopping := *now
	g.Close(context.Background())
	g.Tracker.SetStopWork(StopWork{Kind: "plays"})
	*now = now.Add(3 * time.Second)
	// The second listener can close later without resetting the clock.
	g.Close(context.Background())
	s := status(t, g)
	if !s.Started.Equal(started) || s.StoppingStarted == nil ||
		!s.StoppingStarted.Equal(stopping) || s.Elapsed != 3 ||
		s.StopWork == nil || s.StopWork.Kind != "plays" {
		t.Fatalf("stopping status = %+v", s)
	}
	g.Tracker.Begin()
	s = status(t, g)
	if !s.Started.Equal(*now) || s.StoppingStarted != nil || s.StopWork != nil || s.Elapsed != 0 {
		t.Fatalf("new startup status = %+v", s)
	}
}

func TestGateBeforeReadyServesOnlyStatusAndShell(t *testing.T) {
	g, _ := newGate(t)
	if s := status(t, g); s.Phase != PhaseStarting || s.Ready || s.Version != "1.2.3" {
		t.Fatalf("status = %+v", s)
	}
	if w := get(g, "GET", "/ether/maintenance/backups"); w.Code != 200 || w.Body.String() != "shell" {
		t.Fatalf("console shell: %d %s", w.Code, w.Body)
	}
	if w := get(g, "GET", "/ether"); w.Code != http.StatusFound {
		t.Fatalf("/ether: %d", w.Code)
	}
	// The Plex API, the console API and every write wait for the server.
	for _, c := range []struct{ method, path string }{
		{"GET", "/identity"}, {"GET", "/library/sections"}, {"GET", "/:/websockets/notifications"},
		{"GET", "/ether/api/bootstrap"}, {"POST", "/ether/api/config"}, {"POST", "/ether/maintenance"},
		{"POST", StatusPath}, {"GET", RecoveryPrefix + "backups"},
	} {
		w := get(g, c.method, c.path)
		if c.path == StatusPath {
			if w.Code != http.StatusMethodNotAllowed {
				t.Fatalf("POST status: %d", w.Code)
			}
			continue
		}
		if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
			t.Fatalf("%s %s before ready: %d %v", c.method, c.path, w.Code, w.Header())
		}
	}
	if w := get(g, "GET", "/ether/api/bootstrap"); !strings.Contains(w.Body.String(), `"code":"starting"`) {
		t.Fatalf("console API 503 body: %s", w.Body)
	}
}

func TestGatePhasesAndProgress(t *testing.T) {
	g, now := newGate(t)
	tr := g.Tracker
	tr.SetDatabase(Database{Kind: "postgres", Host: "db.lan:5432"})
	*now = now.Add(2 * time.Second)
	tr.Waiting(PhaseWaitingDatabase, 3, 8*time.Second, errors.New("dial tcp: connect: connection refused"))
	s := status(t, g)
	if s.Phase != PhaseWaitingDatabase || s.Attempt != 3 || s.RetryAt == nil || s.Database.Kind != "postgres" ||
		s.Failure == nil || s.Failure.Code != FailDatabaseUnreachable || s.Elapsed != 2 {
		t.Fatalf("waiting = %+v", s)
	}
	tr.Set(PhaseMigrating)
	tr.Progress(4, 12)
	if s := status(t, g); s.Phase != PhaseMigrating || s.Step != 4 || s.Steps != 12 || s.Failure != nil || s.RetryAt != nil {
		t.Fatalf("migrating = %+v", s)
	}
	tr.Restoring("ether-20261030.tar.gz")
	if s := status(t, g); s.Phase != PhaseRestoring || s.Restoring != "ether-20261030.tar.gz" || s.Step != 0 {
		t.Fatalf("restoring = %+v", s)
	}
	tr.Set(PhaseStartingServices)
	if s := status(t, g); s.Restoring != "" || s.Message == "" {
		t.Fatalf("starting services = %+v", s)
	}
}

func TestStatusNeverCarriesCredentials(t *testing.T) {
	g, _ := newGate(t)
	g.Tracker.Waiting(PhaseWaitingDatabase, 1, time.Second,
		errors.New(`failed to connect to postgres://ether:hunter2secret@db.lan:5432/ether?password=hunter2secret`))
	g.Tracker.Fail(Failure{Code: FailDatabaseRejected, Detail: "connect postgres://ether:hunter2secret@db.lan/ether: password authentication failed"}, 2, time.Minute)
	w := get(g, "GET", StatusPath)
	if strings.Contains(w.Body.String(), "hunter2secret") {
		t.Fatalf("status leaks a password: %s", w.Body)
	}
	if s := g.Tracker.Snapshot(); strings.Contains(s.Failure.Detail, "hunter2secret") {
		t.Fatalf("detail keeps a password: %s", s.Failure.Detail)
	}
	g.Tracker.Fail(Failure{Code: FailUnknown, Detail: strings.Repeat("x", 5000)}, 1, 0)
	if s := g.Tracker.Snapshot(); len(s.Failure.Detail) > maxDetail+4 || s.RetryAt != nil {
		t.Fatalf("detail not bounded: %d", len(s.Failure.Detail))
	}
}

func TestGateRecoveryOnlyWhileFailed(t *testing.T) {
	g, _ := newGate(t)
	if w := get(g, "GET", RecoveryPrefix+"backups"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("recovery while starting: %d", w.Code)
	}
	g.Tracker.Fail(Failure{Code: FailDatabaseCorrupt, Recoverable: true}, 1, time.Minute)
	if w := get(g, "GET", RecoveryPrefix+"backups"); w.Code != 200 || w.Body.String() != "recovery" {
		t.Fatalf("recovery while failed: %d %s", w.Code, w.Body)
	}
	s := status(t, g)
	if s.Phase != PhaseFailed || !s.Failure.Recoverable || s.RetryAt == nil {
		t.Fatalf("failed = %+v", s)
	}
	g.Open(http.NotFoundHandler())
	if w := get(g, "GET", RecoveryPrefix+"backups"); w.Code != http.StatusNotFound {
		t.Fatalf("recovery after ready reached the gate: %d", w.Code)
	}
}

func TestGateConsolePolicyWrapsItsOwnRoutes(t *testing.T) {
	g, _ := newGate(t)
	g.Console = func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "lan only", http.StatusForbidden) })
	}
	for _, p := range []string{StatusPath, "/ether/", "/ether/api/bootstrap"} {
		if w := get(g, "GET", p); w.Code != http.StatusForbidden {
			t.Fatalf("%s: %d", p, w.Code)
		}
	}
	// Plex clients are not console users.
	if w := get(g, "GET", "/identity"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("/identity: %d", w.Code)
	}
}

func TestGateOpenAndCloseDrains(t *testing.T) {
	g, _ := newGate(t)
	release := make(chan struct{})
	entered := make(chan struct{})
	g.Open(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			close(entered)
			<-release
		}
		w.Write([]byte("app"))
	}))
	if s := status(t, g); !s.Ready || s.Phase != PhaseReady {
		t.Fatalf("after open = %+v", s)
	}
	if w := get(g, "GET", "/identity"); w.Body.String() != "app" {
		t.Fatalf("ready request: %s", w.Body)
	}
	go get(g, "GET", "/slow")
	<-entered
	closed := make(chan struct{})
	go func() { g.Close(context.Background()); close(closed) }()
	time.Sleep(20 * time.Millisecond)
	select {
	case <-closed:
		t.Fatal("Close returned with a request in flight")
	default:
	}
	// New requests already see the stopping server.
	if w := get(g, "GET", "/identity"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("request while stopping: %d", w.Code)
	}
	if s := status(t, g); s.Phase != PhaseStopping {
		t.Fatalf("phase while stopping = %s", s.Phase)
	}
	close(release)
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("Close did not return after the request finished")
	}
	// A deadline bounds the wait.
	g.Open(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest("GET", "/stream", nil).WithContext(ctx)
	go g.ServeHTTP(httptest.NewRecorder(), req)
	time.Sleep(10 * time.Millisecond)
	short, done := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer done()
	g.Close(short)
	cancel()
}

// A held gate keeps requests waiting across a swap of the server behind
// it, and they reach the new server: no 503 while it changes.
func TestGateHoldWaitsForTheNextOpen(t *testing.T) {
	g, _ := newGate(t)
	g.Open(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("old")) }))
	g.Hold()
	g.Close(context.Background()) // held requests are not in flight
	got := make(chan *httptest.ResponseRecorder, 1)
	go func() { got <- get(g, "GET", "/library/sections") }()
	for g.Waiting() == 0 {
		time.Sleep(time.Millisecond)
	}
	if s := status(t, g); s.Phase != PhaseStopping {
		t.Fatalf("status is still served while held: %s", s.Phase)
	}
	g.Open(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("new")) }))
	w := <-got
	if w.Code != 200 || w.Body.String() != "new" {
		t.Fatalf("held request: %d %s", w.Code, w.Body)
	}
	if g.Held() {
		t.Fatal("Open did not end the hold")
	}
	// Release without opening answers the waiting requests as while starting.
	g.Hold()
	g.Close(context.Background())
	go func() { got <- get(g, "GET", "/library/sections") }()
	for g.Waiting() == 0 {
		time.Sleep(time.Millisecond)
	}
	g.Release()
	if w := <-got; w.Code != http.StatusServiceUnavailable {
		t.Fatalf("released request: %d", w.Code)
	}
}

func TestStatusDetailHidesPathsAndUsers(t *testing.T) {
	g, _ := newGate(t)
	g.Tracker.Fail(Failure{Code: FailDatabaseCorrupt, Detail: `database: open /home/alice/.config/ether/ether.db: file is not a database (26)`}, 1, time.Minute)
	s := g.Tracker.Snapshot()
	if strings.Contains(s.Failure.Detail, "/home/alice") || !strings.Contains(s.Failure.Detail, "ether.db") {
		t.Fatalf("path detail = %q", s.Failure.Detail)
	}
	g.Tracker.Fail(Failure{Code: FailDatabaseRejected, Detail: `failed to connect to user=ether_admin database=ether: password authentication failed for user "ether_admin"`}, 1, time.Minute)
	if s := g.Tracker.Snapshot(); strings.Contains(s.Failure.Detail, "ether_admin") {
		t.Fatalf("user detail = %q", s.Failure.Detail)
	}
	g.Tracker.Fail(Failure{Code: FailConfig, Detail: `config: open C:\ProgramData\Ether\config.json: access denied`}, 1, time.Minute)
	if s := g.Tracker.Snapshot(); strings.Contains(s.Failure.Detail, "ProgramData") || !strings.Contains(s.Failure.Detail, "config.json") {
		t.Fatalf("windows path detail = %q", s.Failure.Detail)
	}
}

// Anyone who reaches the server reads the status: what it is doing and the
// failure's code, never the error, the database's address or an update's
// name (the owner reads the error after signing in, see app.recovery).
func TestPublicStatusOmitsInternals(t *testing.T) {
	g, _ := newGate(t)
	g.Tracker.SetDatabase(Database{Kind: "postgres", Host: "10.0.0.5:5432"})
	g.Tracker.Set(PhaseMigrating)
	g.Tracker.Progress(4, 12)
	g.Tracker.Work("problems/3", 0, 0)
	w := get(g, "GET", StatusPath)
	s := status(t, g)
	if strings.Contains(w.Body.String(), "problems/3") || strings.Contains(w.Body.String(), "10.0.0.5") ||
		s.Task != MigrationTask || s.Step != 4 || s.Steps != 12 || s.Database.Kind != "postgres" {
		t.Fatalf("migrating = %s", w.Body)
	}
	g.Tracker.Work("release_names", 10, 20)
	if s := status(t, g); s.Task != "release_names" || s.Completed != 10 || s.Total != 20 {
		t.Fatalf("named work = %+v", s)
	}
	g.Tracker.Fail(Failure{Code: FailMigration, Detail: "database: migration problems/3: SQL logic error: no such table: problems (1)", Recoverable: true}, 2, time.Minute)
	w = get(g, "GET", StatusPath)
	s = status(t, g)
	if strings.Contains(w.Body.String(), "no such table") || strings.Contains(w.Body.String(), "detail") ||
		s.Failure == nil || s.Failure.Code != FailMigration || !s.Failure.Recoverable || s.RetryAt == nil || s.Attempt != 2 {
		t.Fatalf("failed = %s", w.Body)
	}
	if d := g.Tracker.Snapshot().Failure.Detail; !strings.Contains(d, "no such table") {
		t.Fatalf("tracked detail = %q", d)
	}
}

func TestTrackerBackupCheckAndRestoreFailed(t *testing.T) {
	g, _ := newGate(t)
	tr := g.Tracker

	tr.CheckBackup(2048, 4096)
	s := status(t, g)
	if s.BackupCheck == nil || s.BackupCheck.Completed != 2048 || s.BackupCheck.Total != 4096 {
		t.Fatalf("backup check = %+v", s.BackupCheck)
	}
	tr.CheckBackup(0, 0)
	s = status(t, g)
	if s.BackupCheck == nil || s.BackupCheck.Completed != 0 || s.BackupCheck.Total != 0 {
		t.Fatalf("indeterminate backup check = %+v", s.BackupCheck)
	}
	tr.EndBackupCheck()
	if s := status(t, g); s.BackupCheck != nil {
		t.Fatalf("backup check not cleared: %+v", s.BackupCheck)
	}

	tr.Set(PhaseRebuilding)
	if s := status(t, g); s.Phase != PhaseRebuilding || s.Message == "" {
		t.Fatalf("rebuilding = %+v", s)
	}

	tr.RestoreFailed(true)
	if s := status(t, g); !s.RestoreFailed {
		t.Fatalf("restoreFailed = %v, want true", s.RestoreFailed)
	}
	tr.RestoreFailed(false)
	if s := status(t, g); s.RestoreFailed {
		t.Fatalf("restoreFailed = %v, want false", s.RestoreFailed)
	}
}

func TestFailedHealthBypassesConsoleAuthentication(t *testing.T) {
	g, now := newGate(t)
	g.Console = func(http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		})
	}
	g.Tracker.Fail(Failure{Code: FailConfig, Detail: "owner only", Setting: "server.nodeRoles"}, 1, 5*time.Second)
	*now = now.Add(1500 * time.Millisecond)
	w := get(g, http.MethodGet, "/ether/api/health")
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") != "4" {
		t.Fatalf("failed health returned %d %v", w.Code, w.Header())
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body) != 3 || body["status"] != "failed" || body["phase"] != "failed" || body["retryInSeconds"] != float64(4) {
		t.Fatalf("unexpected public health body: %v", body)
	}
	if w := get(g, http.MethodHead, "/ether/api/health"); w.Code != http.StatusServiceUnavailable || w.Body.Len() != 0 {
		t.Fatalf("HEAD health returned %d %q", w.Code, w.Body.String())
	}
	if w := get(g, http.MethodGet, RecoveryPrefix+"details"); w.Code != http.StatusForbidden {
		t.Fatalf("recovery bypassed console authentication: %d", w.Code)
	}
}
