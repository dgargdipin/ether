package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/hoststat"
	"github.com/braedonsaunders/ether/internal/service"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/updater"
)

var errClusterSetup = errors.New("cluster setup requested")

const clusterSetupFile = "cluster-setup-status"

var clusterSetupInterrupted = extend.T("Cluster setup was interrupted. Ether is still using SQLite. Check the Ether logs before trying again.").Source

const clusterSetupPending = "pending"

type clusterSetup struct {
	move     *databaseMove
	check    func(context.Context, clusterconfig.SetupRequest) error
	execute  func(context.Context, string, clusterconfig.SetupRequest) error
	progress func(store.Progress)
	mu       sync.Mutex
	request  *clusterconfig.SetupRequest
	state    string
	message  string
	checking bool
	log      *slog.Logger
	stop     chan struct{}
}

// Serve owns the complete application lifetime. It binds the port as soon
// as the data directory is locked, so the console can show a starting
// server's progress (startup.Gate), and keeps it across App instances. A UI
// cluster transition first stops HTTP and every background writer and
// closes SQLite, then migrates and starts a fresh App. A start that fails
// after the port is bound does not exit (a service manager would only
// restart it into the same failure): the status page explains the failure,
// offers a restore on a standalone server, and the start is retried with
// backoff. It works in the foreground and under every OS supervisor.
func Serve(ctx context.Context, opts Options) error {
	return serveWithConstructor(ctx, opts, New)
}

// serveWithConstructor keeps the executable supervisor lifecycle testable with
// explicit offline runtime dependencies; production always supplies New.
func serveWithConstructor(ctx context.Context, opts Options, construct func(context.Context, Options) (*App, error)) error {
	setup := &clusterSetup{state: "idle", stop: make(chan struct{}, 1)}
	opts.clusterSetup = setup
	if opts.Version == "" {
		opts.Version = updater.Version
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}
	setup.log = log
	// Bound the heap before anything allocates in earnest: a
	// container/RAM-aware soft limit, unless GOMEMLIMIT was set.
	hoststat.ApplyMemoryLimit(log)
	if opts.DataDir == "" {
		opts.DataDir = config.DefaultDataDir()
	}
	// The lock is held across every start, so a retried start never lets
	// a second instance take the data directory (and the port) meanwhile.
	lock, err := acquireInstanceLock(opts.DataDir)
	if err != nil {
		return err
	}
	defer lock.Release()
	opts.lock = lock
	setup.loadStatus(opts.DataDir)
	front := newFrontDoor(startup.NewTracker(opts.Version, time.Now), log)
	defer func() { front.close() }()
	opts.front = front
	setup.move = &databaseMove{dir: opts.DataDir, status: databaseMoveStatus{State: "idle"}, tracker: front.tracker, log: log}
	if err := setup.move.recoverInterrupted(); err != nil {
		return err
	}
	rc := newRecovery(opts.DataDir, front, log)
	front.recovery.Store(ptr(rc.handler()))
	failures := 0
	for {
		if rc.beginAttempt(ctx) != nil {
			return nil
		}
		a, err := construct(ctx, opts)
		rc.endAttempt(err == nil)
		if err != nil {
			if setup.move.opening() && ctx.Err() == nil {
				if err := setup.moveStartupFailed(ctx, front, err); err != nil {
					return err
				}
				continue
			}
			if !front.bound() || ctx.Err() != nil || errors.Is(err, service.ErrRestartRequested) {
				return err
			}
			if errors.Is(err, errRestoreRolledBack) {
				// The original data is back in place: start on it now.
				log.Error("the restored backup could not start; starting again on the original data", "err", err)
				continue
			}
			failures++
			wait := startRetryDelay(failures)
			f := failureOf(err, readNodeFacts(opts.DataDir, os.Getenv).Standalone())
			front.tracker.Fail(f, failures, wait)
			log.Error("Ether could not start; the console at /ether/ explains why. Retrying", "err", err, "attempt", failures, "retry", wait)
			if f.Recoverable {
				rc.prepare(ctx)
			}
			if !rc.wait(ctx, wait) {
				return nil
			}
			continue
		}
		setup.started(opts.DataDir, a.clustered())
		rc.clear()
		failures = 0
		finish := func(bool) error { return nil }
		if opts.NotificationExecutable != "" && a.notifications != nil {
			watch, watchErr := a.WatchNotifications(opts.NotificationExecutable)
			if watchErr != nil {
				a.log.Warn("crash notification watcher unavailable")
			} else {
				finish = watch
			}
		}
		err = a.Run(ctx)
		// A cluster transition deliberately replaces this App within the same
		// process. Close its watcher cleanly before starting the replacement.
		_ = finish(err == nil || errors.Is(err, errClusterSetup) || errors.Is(err, service.ErrRestartRequested))
		portChanged := errors.Is(err, service.ErrRestartRequested) && a.cfg.Get().Server.Port != front.port
		a.Close()
		if setup.move.opening() && ctx.Err() == nil {
			if err := setup.moveStartupFailed(ctx, front, err); err != nil {
				return err
			}
			continue
		}
		if portChanged && ctx.Err() == nil {
			front.close()
			front = newFrontDoor(startup.NewTracker(opts.Version, time.Now), log)
			opts.front = front
			setup.move.tracker = front.tracker
			rc = newRecovery(opts.DataDir, front, log)
			front.recovery.Store(ptr(rc.handler()))
			continue
		}
		// A restore this start applied but never confirmed (Run stopped
		// before serving) puts the original data back.
		if a.rollbackUnconfirmed(err) && ctx.Err() == nil {
			continue
		}
		if !errors.Is(err, errClusterSetup) {
			return err
		}
		if ctx.Err() != nil {
			return nil
		}
		front.tracker.Begin()
		front.tracker.Work("cluster_prepare", 0, 0)
		applyCtx := store.WithWorkProgress(ctx, front.tracker.Work)
		setup.progress = func(p store.Progress) {
			if p.Stage == store.StageMigrate {
				front.tracker.Set(startup.PhaseMigrating)
				front.tracker.Progress(p.Done+1, p.Total)
			}
		}
		if err := setup.apply(applyCtx, a.opts.DataDir); err != nil {
			front.tracker.Fail(failureOf(startFail(startup.FailConfig, err), false), 1, 0)
			log.Error("cluster setup could not restore the local files", "err", err)
			// The data folder may contain a mismatched settings/key pair.
			// Keep the startup status available and wait for an operator.
			<-ctx.Done()
			return nil
		}
	}
}

func (s *clusterSetup) moveStartupFailed(ctx context.Context, front *frontDoor, cause error) error {
	s.log.Error("database change did not reach readiness; restoring saved settings", "err", cause)
	reason := extend.T("Ether could not start with the new database settings. Check the Ether logs before trying again.").Source
	var start *startError
	if errors.As(cause, &start) {
		switch start.code {
		case startup.FailDatabaseUnreachable, startup.FailDatabaseRejected:
			reason = extend.T("Ether could not open PostgreSQL after restarting. Check the connection before trying again.").Source
		case startup.FailCredentialKey:
			reason = extend.T("The copied credentials did not match this server's key. Check the Ether logs before trying again.").Source
		}
	}
	if err := s.move.fail(reason); err != nil {
		front.tracker.Fail(failureOf(startFail(startup.FailConfig, err), false), 1, 0)
		s.log.Error("could not restore database settings", "err", err)
		<-ctx.Done()
		return err
	}
	return nil
}

// startRetryDelay is the wait before retrying a failed start: 15s,
// doubling, at most 10 minutes.
func startRetryDelay(failures int) time.Duration {
	return min(15*time.Second<<min(failures-1, 6), 10*time.Minute)
}

func ptr[T any](v T) *T { return &v }

func (s *clusterSetup) loadStatus(dir string) {
	raw, err := os.ReadFile(filepath.Join(dir, clusterSetupFile))
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		s.log.Warn("could not read cluster setup status", "err", err)
		return
	}
	s.state, s.message = "failed", string(raw)
	if s.message == clusterSetupPending {
		s.message = clusterSetupInterrupted
	}
}

func (s *clusterSetup) started(dir string, clustered bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if clustered && (s.state == "starting" || s.state == "failed") {
		s.state, s.message = "complete", ""
		if err := os.Remove(filepath.Join(dir, clusterSetupFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			s.log.Warn("could not clear cluster setup status", "err", err)
		}
	} else if s.state == "starting" {
		s.state, s.message = "failed", clusterSetupInterrupted
	}
}

func (s *clusterSetup) apply(ctx context.Context, dir string) error {
	s.mu.Lock()
	req := s.request
	s.request = nil
	if req != nil && (req.Mode == "move" || req.Mode == "promote") {
		s.mu.Unlock()
		if err := s.move.stage("prepare"); err != nil {
			return s.move.fail(clusterconfig.SetupError(err))
		}
		return s.move.apply(ctx, *req, s.progress)
	}
	s.state = "applying"
	s.mu.Unlock()
	if req == nil {
		return nil
	}
	// Preserve the local settings and encryption key together. SQLite stays intact.
	files := []string{"config.json", config.CredentialKeyFile}
	originals := make(map[string][]byte)
	var err error
	for _, name := range files {
		var b []byte
		b, err = os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			break
		}
		originals[name] = b
	}
	if err != nil {
		err = errors.Join(clusterconfig.ErrSetupLocalRead, err)
	}
	wroteSettings := false
	if err == nil {
		actx, cancel := context.WithTimeout(ctx, 15*time.Minute)
		if s.execute != nil {
			wroteSettings = true
			err = s.execute(actx, dir, *req)
		} else if req.Mode == "create" {
			wroteSettings = true
			err = clusterconfig.Init(actx, clusterconfig.InitOptions{
				DataDir: dir, DatabaseURL: req.URL(), Logger: s.log, Progress: s.progress, RequireEmpty: true,
			})
		} else {
			wroteSettings = true
			_, err = clusterconfig.Join(actx, clusterconfig.JoinOptions{DataDir: dir, DatabaseURL: req.DatabaseURL, Token: req.Token, Force: req.Replace, Logger: s.log})
		}
		cancel()
	}
	// Never leave a failed join's credential key paired with the old settings.
	if err != nil && wroteSettings {
		for name, b := range originals {
			path := filepath.Join(dir, name)
			if current, readErr := os.ReadFile(path); readErr == nil && bytes.Equal(current, b) {
				continue
			}
			if e := atomicfile.Write(path, b, 0600); e != nil {
				return errors.New("cluster setup failed and local settings could not be restored; recover the automatic backup")
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.state, s.message = "failed", clusterconfig.SetupError(err)
		if s.log != nil {
			s.log.Error("cluster setup failed; starting with the previous local settings", "err", err)
			if writeErr := atomicfile.Write(filepath.Join(dir, clusterSetupFile), []byte(s.message), 0600); writeErr != nil {
				s.log.Warn("could not save cluster setup failure", "err", writeErr)
			}
		}
	} else {
		s.state, s.message = "starting", ""
	}
	return nil
}

func (a *App) clusterSetupHandler() http.Handler {
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	fail := func(w http.ResponseWriter, code int, message string) {
		reply(w, code, map[string]any{"error": map[string]string{"code": "cluster_setup", "message": message}})
	}
	s := a.opts.clusterSetup
	available := s != nil && os.Getenv(config.DatabaseURLEnv) == "" &&
		!strings.EqualFold(strings.TrimSpace(os.Getenv(config.DatabaseModeEnv)), config.DatabaseModeStandalone)
	mux.HandleFunc("GET /setup", func(w http.ResponseWriter, r *http.Request) {
		if s == nil {
			reply(w, 200, map[string]any{"available": false, "state": "idle"})
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		state, message := s.state, s.message
		if s.move != nil {
			move := s.move.snapshot()
			if move.Kind == "promote" && move.State == "failed" {
				state, message = move.State, move.Message
			}
		}
		reply(w, 200, map[string]any{"available": available, "state": state, "message": message, "canPromote": a.promoteAvailable()})
	})
	for _, path := range []string{"/setup/check", "/setup/apply"} {
		mux.HandleFunc("POST "+path, func(w http.ResponseWriter, r *http.Request) {
			if !available {
				fail(w, 409, "This deployment fixes the database through its environment; change that deployment setting before using guided setup.")
				return
			}
			if a.clustered() {
				fail(w, 409, "This server already belongs to a cluster.")
				return
			}
			var req clusterconfig.SetupRequest
			if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&req); err != nil {
				fail(w, 400, "Invalid setup request.")
				return
			}
			if err := req.Validate(); err != nil {
				fail(w, 400, err.Error())
				return
			}
			if req.Mode == "create" && a.dbConfig.IsPostgres() {
				fail(w, 409, extend.T("Use Add node to keep this server's PostgreSQL database.").Source)
				return
			}
			if req.Mode == "create" && !a.cfg.Get().SetupComplete {
				fail(w, 403, "Finish this server's setup before creating a cluster.")
				return
			}
			if req.Mode == "join" && a.cfg.Get().SetupComplete && !req.Replace {
				fail(w, 409, "Confirm that this server will adopt the cluster's identity and settings. Its local data will be backed up.")
				return
			}
			s.mu.Lock()
			if s.checking || s.request != nil || (s.move != nil && s.move.snapshot().State == "running") || s.state == "restarting" || s.state == "applying" || s.state == "starting" {
				s.mu.Unlock()
				fail(w, 409, "Cluster setup is already running.")
				return
			}
			s.checking = true
			s.mu.Unlock()
			queued := false
			defer func() {
				if !queued {
					s.mu.Lock()
					s.checking = false
					s.mu.Unlock()
				}
			}()
			cctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			check := s.check
			if check == nil {
				check = clusterconfig.CheckSetup
			}
			err := check(cctx, req)
			cancel()
			if err != nil {
				fail(w, 400, err.Error())
				return
			}
			if r.URL.Path == "/setup/check" {
				reply(w, 200, map[string]any{"ok": true})
				return
			}
			// Block admissions before checking active sessions or taking the snapshot.
			(&clusterUpdates{a: a}).SetDraining(true)
			defer func() {
				if !queued {
					(&clusterUpdates{a: a}).SetDraining(false)
				}
			}()
			if a.activeSessionCount() > 0 {
				fail(w, 409, "Stop active streams on this server before changing its cluster membership.")
				return
			}
			// The supported snapshot includes settings, the credential key and local data.
			bctx, bcancel := context.WithTimeout(r.Context(), 5*time.Minute)
			defer bcancel()
			if _, err := a.backups.Create(bctx); err != nil {
				fail(w, 500, "Could not create the automatic backup. Check the backup directory and try again.")
				return
			}
			// Keep a secret-free record of acceptance before acknowledging the
			// request, so a process restart cannot silently lose the attempt.
			if err := atomicfile.Write(filepath.Join(a.opts.DataDir, clusterSetupFile), []byte(clusterSetupPending), 0600); err != nil {
				fail(w, 500, extend.T("Ether could not save the setup request. Check that its data folder is writable and has free space.").Source)
				return
			}
			s.mu.Lock()
			s.checking = false
			s.request, s.state, s.message = &req, "restarting", ""
			s.mu.Unlock()
			queued = true
			reply(w, http.StatusAccepted, map[string]any{"state": "restarting"})
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			s.stop <- struct{}{}
		})
	}
	return mux
}
