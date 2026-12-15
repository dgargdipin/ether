package app

import (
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

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/backup"
	"github.com/braedonsaunders/ether/internal/clusterconfig"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
)

const (
	databaseMoveFile     = "database-move-status.json"
	databaseMovePrevious = ".database-move-previous-config"
)

type databaseMoveStatus struct {
	Kind    string `json:"kind,omitempty"`
	State   string `json:"state"`
	Stage   string `json:"stage,omitempty"`
	Message string `json:"message,omitempty"`
	Tables  int    `json:"tables,omitempty"`
	Total   int    `json:"total,omitempty"`
	Rows    int64  `json:"rows,omitempty"`
}

type databaseMove struct {
	mu      sync.Mutex
	dir     string
	status  databaseMoveStatus
	tracker *startup.Tracker
	log     *slog.Logger
}

func (m *databaseMove) snapshot() databaseMoveStatus {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status
}

func (m *databaseMove) record(st databaseMoveStatus) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	raw, err := json.Marshal(st)
	if err != nil {
		return err
	}
	if err := atomicfile.Write(filepath.Join(m.dir, databaseMoveFile), raw, 0600); err != nil {
		return err
	}
	m.status = st
	m.publish()
	return nil
}

// The public startup endpoint only shows stages and counters during the
// restart. The outcome and the reason are available through the owner API.
func (m *databaseMove) publish() {
	var work *startup.DatabaseMove
	if m.status.State == "running" {
		work = &startup.DatabaseMove{Kind: m.status.Kind, Stage: m.status.Stage, Tables: m.status.Tables, Total: m.status.Total, Rows: m.status.Rows}
	}
	m.tracker.SetDatabaseMove(work)
}

func (m *databaseMove) stage(stage string) error {
	st := m.snapshot()
	st.Stage = stage
	return m.record(st)
}

func (m *databaseMove) progress(p store.CopyProgress) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.status.Tables, m.status.Total, m.status.Rows = p.Tables, p.Total, p.Rows
	m.publish()
}

func (m *databaseMove) recoverInterrupted() error {
	raw, err := os.ReadFile(filepath.Join(m.dir, databaseMoveFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, &m.status); err != nil {
		return err
	}
	if m.status.State == "running" {
		return m.fail(extend.T("Ether stopped before the change finished. Check the Ether logs before trying again.").Source)
	}
	return nil
}

func (m *databaseMove) fail(reason string) error {
	st := m.snapshot()
	if st.Stage == "restart" {
		previous, err := os.ReadFile(filepath.Join(m.dir, databaseMovePrevious))
		if err != nil {
			return err
		}
		if err := atomicfile.Write(filepath.Join(m.dir, "config.json"), previous, 0600); err != nil {
			return err
		}
	}
	st.State, st.Message = "failed", reason
	if err := m.record(st); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(m.dir, databaseMovePrevious))
	return nil
}

func (m *databaseMove) opening() bool {
	if m == nil {
		return false
	}
	st := m.snapshot()
	return st.State == "running" && st.Stage == "restart"
}

func (m *databaseMove) confirm(ctx context.Context, a *App) error {
	if !m.opening() {
		return nil
	}
	st := m.snapshot()
	if !a.dbConfig.IsPostgres() || a.clustered() != (st.Kind == "promote") {
		return errors.New("database switch did not take effect")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := a.db.PingContext(ctx); err != nil {
		return err
	}
	st.State = "complete"
	if err := m.record(st); err != nil {
		return err
	}
	_ = os.Remove(filepath.Join(m.dir, databaseMovePrevious))
	return nil
}

func (m *databaseMove) apply(ctx context.Context, req clusterconfig.SetupRequest, progress func(store.Progress)) error {
	if p, err := backup.ReadPending(m.dir); err != nil || p != nil {
		return m.fail(extend.T("Finish or cancel the pending restore before changing databases.").Source)
	}
	// Save the final sealed config after every writer has stopped. A crash
	// after changing the connection can undo it until readiness is recorded.
	savePrevious := func() error {
		b, err := os.ReadFile(filepath.Join(m.dir, "config.json"))
		if err != nil {
			return err
		}
		if err := atomicfile.Write(filepath.Join(m.dir, databaseMovePrevious), b, 0600); err != nil {
			return err
		}
		return m.stage("restart")
	}
	if req.Mode == "promote" {
		if err := clusterconfig.EnableCluster(ctx, m.dir, req.DatabaseURL, savePrevious); err != nil {
			m.log.Error("could not enable clustering", "err", err)
			return m.fail(clusterconfig.SetupError(err))
		}
		return nil
	}
	err := clusterconfig.Init(ctx, clusterconfig.InitOptions{
		DataDir: m.dir, DatabaseURL: req.DatabaseURL, Logger: m.log,
		RequireEmpty: true, Standalone: true, Progress: progress,
		Stage: m.stage, CopyProgress: m.progress, BeforeSwitch: savePrevious,
	})
	if err != nil {
		m.log.Error("database move failed; returning to SQLite", "err", err)
		return m.fail(clusterconfig.SetupError(err))
	}
	return nil
}

func (a *App) moveAvailable() bool {
	return a.opts.clusterSetup != nil && a.deployment == nil && a.cfg.Get().SetupComplete &&
		!a.dbConfig.IsPostgres() && strings.TrimSpace(os.Getenv(config.DatabaseURLEnv)) == "" &&
		!strings.EqualFold(strings.TrimSpace(os.Getenv(config.DatabaseModeEnv)), config.DatabaseModeCluster)
}

func (a *App) promoteAvailable() bool {
	return a.opts.clusterSetup != nil && a.deployment == nil && a.cfg.Get().SetupComplete &&
		a.dbConfig.IsPostgres() && !a.clustered() &&
		!strings.EqualFold(strings.TrimSpace(os.Getenv(config.DatabaseModeEnv)), config.DatabaseModeStandalone)
}

func (a *App) databaseHandler() http.Handler {
	mux := &route.Mux{}
	mux.HandleFunc("GET /{$}", databaseOwner(func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		var bytes int64
		var size *int64
		query := `SELECT page_size * page_count FROM pragma_page_size(), pragma_page_count()`
		if a.dbConfig.IsPostgres() {
			query = `SELECT COALESCE(SUM(pg_total_relation_size(c.oid)),0)::bigint FROM pg_class c
				JOIN pg_namespace n ON n.oid=c.relnamespace WHERE n.nspname=current_schema() AND c.relkind IN ('r','m')`
		}
		if err := a.db.QueryRowContext(ctx, query).Scan(&bytes); err == nil {
			size = &bytes
		}
		st := databaseMoveStatus{State: "idle"}
		if s := a.opts.clusterSetup; s != nil && s.move != nil {
			st = s.move.snapshot()
		}
		var envURL string
		envDB := (config.Database{}).Effective(os.Getenv)
		if envDB.IsPostgres() && envDB.URL == a.dbConfig.URL {
			envURL = a.dbConfig.Redacted().URL
		}
		databaseReply(w, 200, map[string]any{
			"engine": a.dbConfig.Driver, "sizeBytes": size, "health": a.databaseHealth().State,
			"environmentUrl": envURL, "moveAvailable": a.moveAvailable(), "promoteAvailable": a.promoteAvailable(),
			"move": st,
		})
	}))
	mux.HandleFunc("POST /check", databaseOwner(a.handleDatabaseTransition("check")))
	mux.HandleFunc("POST /move", databaseOwner(a.handleDatabaseTransition("move")))
	mux.HandleFunc("POST /promote", databaseOwner(a.handleDatabaseTransition("promote")))
	return mux
}

func databaseOwner(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if access, _ := admin.RequestAccess(r.Context()); !access.Owner {
			databaseReply(w, http.StatusForbidden, map[string]any{"error": map[string]string{"code": "forbidden", "message": "Owner access required"}})
			return
		}
		next(w, r)
	}
}

func databaseReply(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func (a *App) handleDatabaseTransition(kind string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		fail := func(status int, message string) {
			databaseReply(w, status, map[string]any{"error": map[string]string{"code": "database_move", "message": message}})
		}
		allowed := a.moveAvailable()
		if kind == "promote" {
			allowed = a.promoteAvailable()
		}
		if !allowed {
			fail(409, extend.T("This server's database settings do not allow this change.").Source)
			return
		}
		req := clusterconfig.SetupRequest{Mode: kind}
		if kind == "promote" {
			req.DatabaseURL = a.dbConfig.URL
		} else if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384)).Decode(&req); err != nil {
			fail(400, extend.T("Check the PostgreSQL connection details and try again.").Source)
			return
		}
		req.Mode = kind
		s := a.opts.clusterSetup
		s.mu.Lock()
		busy := s.checking || s.request != nil || s.move.snapshot().State == "running"
		if !busy {
			s.checking = true
		}
		s.mu.Unlock()
		if busy {
			fail(409, extend.T("A database change is already running.").Source)
			return
		}
		defer func() {
			s.mu.Lock()
			s.checking = false
			s.mu.Unlock()
		}()
		cctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
		var err error
		if kind == "promote" {
			err = clusterconfig.CheckPromotion(cctx, a.db)
		} else {
			err = clusterconfig.CheckDestination(cctx, req.DatabaseURL)
		}
		cancel()
		if err != nil {
			fail(400, clusterconfig.SetupError(err))
			return
		}
		if kind == "check" {
			databaseReply(w, 200, map[string]bool{"ok": true})
			return
		}
		pending, err := backup.ReadPending(a.opts.DataDir)
		if err != nil || pending != nil {
			fail(409, extend.T("Finish or cancel the pending restore before changing databases.").Source)
			return
		}

		drain := &clusterUpdates{a: a}
		if a.nodeDraining() {
			fail(409, extend.T("Resume playback on this server before changing databases.").Source)
			return
		}
		drain.SetDraining(true)
		queued := false
		defer func() {
			if !queued {
				drain.SetDraining(false)
			}
		}()
		if a.activeSessionCount() > 0 {
			fail(409, extend.T("Wait for active streams to finish, then try again.").Source)
			return
		}
		st := databaseMoveStatus{Kind: kind, State: "running", Stage: "backup"}
		if err := s.move.record(st); err != nil {
			fail(500, extend.T("Ether could not save the setup request. Check that its data folder is writable and has free space.").Source)
			return
		}
		bctx, finish := context.WithTimeout(context.WithoutCancel(r.Context()), 30*time.Minute)
		_, err = a.backups.Create(bctx)
		finish()
		if err != nil {
			message := extend.T("Could not create the automatic backup. Check the backup directory and try again.").Source
			if ferr := s.move.fail(message); ferr != nil {
				a.log.Error("could not save database move failure", "err", ferr)
			}
			fail(500, message)
			return
		}
		s.mu.Lock()
		s.request = &req
		s.mu.Unlock()
		queued = true
		databaseReply(w, http.StatusAccepted, st)
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		s.stop <- struct{}{}
	}
}
