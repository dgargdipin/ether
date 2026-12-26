package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/braedonsaunders/ether/internal/backup"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/identity"
	"github.com/braedonsaunders/ether/internal/startup"
	"github.com/braedonsaunders/ether/internal/store"
)

// startError tags a failed start with what failed, for the status page.
type startError struct {
	code    string
	err     error
	setting string
}

func (e *startError) Error() string { return e.err.Error() }
func (e *startError) Unwrap() error { return e.err }

func startFail(code string, err error) error { return &startError{code: code, err: err} }

// failureOf describes a failed start for the status page. standalone says
// whether the page may restore a backup: only on a standalone server,
// whose database is a file in its data directory, and not while a restore
// that could not be undone holds the data directory.
func failureOf(err error, standalone bool) startup.Failure {
	f := startup.Failure{Code: startup.FailUnknown, Detail: err.Error()}
	var se *startError
	if errors.As(err, &se) {
		f.Code = se.code
	}
	f.Recoverable = standalone && f.Code != startup.FailRestore
	if f.Recoverable && se != nil {
		f.Setting = se.setting
	}
	return f
}

// openFailure classifies a database that would not open.
func openFailure(err error, postgres bool) string {
	switch {
	case postgres && store.IsUnavailable(err):
		return startup.FailDatabaseUnreachable
	case postgres && !isMigrationError(err):
		return startup.FailDatabaseRejected
	case store.IsCorrupt(err):
		return startup.FailDatabaseCorrupt
	case isMigrationError(err):
		return startup.FailMigration
	default:
		return startup.FailUnknown
	}
}

func (a *App) reportDatabaseOpenRetry(db config.Database, attempt int, wait time.Duration, err error) {
	a.tracker.Waiting(startup.PhaseWaitingDatabase, attempt, wait, err)
	log := a.log.With("url", db.Redacted().URL, "attempt", attempt, "retry", wait, "err", err)
	if postgresStillStarting(err) {
		log.Warn("database: PostgreSQL is still starting; waiting for it to be ready")
		return
	}
	log.Error("database: PostgreSQL is unreachable; waiting for it before starting")
}

// 57P03 also covers other reasons PostgreSQL may refuse connections. pgx can
// join errors from multiple connection attempts, so require every cause to
// confirm startup before lowering the level of the retry log.
func postgresStillStarting(err error) bool {
	for err != nil {
		switch e := err.(type) {
		case *pgconn.PgError:
			return e.Code == "57P03" && e.Message == "the database system is starting up"
		case interface{ Unwrap() []error }:
			causes := e.Unwrap()
			for _, cause := range causes {
				if !postgresStillStarting(cause) {
					return false
				}
			}
			return len(causes) > 0
		}
		err = errors.Unwrap(err)
	}
	return false
}

// isMigrationError matches store's "migration component/version: ..." error.
func isMigrationError(err error) bool {
	for e := err; e != nil; e = errors.Unwrap(e) {
		if strings.HasPrefix(e.Error(), "migration ") {
			return true
		}
	}
	return false
}

// trackedDatabase names the database for the status page: the host and
// port of a PostgreSQL server, never its credentials.
func trackedDatabase(db config.Database) startup.Database {
	if !db.IsPostgres() {
		return startup.Database{Kind: "sqlite"}
	}
	return startup.Database{Kind: "postgres", Host: store.PostgresEndpoint(db.URL)}
}

// errRestoreRolledBack marks a failed start after which the original data
// was put back: Serve starts again at once, on the original data.
var errRestoreRolledBack = errors.New("the restored backup could not start, so the original data was put back")

// openFrontDoor binds Serve's listener the first time a start gets here,
// from the settings as they are on disk (opening them may rewrite them,
// and a pending restore is about to replace them). Unreadable settings
// bind loopback only.
func (a *App) openFrontDoor() error {
	f := a.opts.front
	if f.bound() {
		return nil
	}
	server := readNodeFacts(a.opts.DataDir, os.Getenv).Server
	port, err := envPort()
	if err != nil {
		return err
	}
	if port != 0 {
		server.Port = port
	}
	if consolePort, cerr := envConsolePort(); cerr != nil {
		return cerr
	} else if consolePort != 0 {
		server.ConsolePort = consolePort
	}
	if err := f.bind(server, port != 0); err != nil {
		return err
	}
	a.boundNow = true
	a.log.Info("Ether is starting; the console shows its progress", "ui", fmt.Sprintf("http://localhost:%d/ether/", f.activeConsolePort()))
	return nil
}

// keepListeningPort saves the port the front door listens on when the
// settings name another, but only where the settings are behind the
// listener: it was just bound (and moved off a busy default port), or a
// restore brought settings from before a port change. A listener kept from
// an earlier start (a cluster transition) leaves a port the owner has just
// saved for the next restart alone.
func (a *App) keepListeningPort() error {
	f := a.opts.front
	if f == nil || !f.bound() || a.cfg.Get().Server.Port == f.port {
		return nil
	}
	if !a.boundNow && a.restored == nil {
		return nil
	}
	if f.moved && a.boundNow {
		return a.saveMovedPort(f.port)
	}
	return a.cfg.Update(func(c *config.Config) error { c.Server.Port = f.port; return nil })
}

// applyPendingRestore swaps in a restore requested before the restart, or
// puts the original files back after one that never got its server ready.
// A node that shares a PostgreSQL database never applies one: the backup's
// settings would point it at the shared database.
func (a *App) applyPendingRestore(ctx context.Context) error {
	dir := a.opts.DataDir
	p, err := backup.ReadPending(dir)
	if err == nil && p == nil {
		rep, _ := backup.ReadReport(dir)
		a.tracker.RestoreFailed(rep != nil && rep.Status == "failed")
		backup.CleanStaged(dir, 24*time.Hour)
		return nil
	}
	if p != nil && p.Rollback == "" && !p.Fresh && !readNodeFacts(dir, os.Getenv).Standalone() {
		_ = backup.CancelPending(dir)
		a.log.Error("restore not applied: a restore replaces the database of a standalone server only")
		return nil
	}
	if p != nil && p.Rollback == "" {
		a.tracker.Restoring(p.Source)
		a.log.Info("restoring a backup", "source", p.Source, "kind", p.Kind)
	}
	if p != nil && p.Rollback == "" && p.Fresh {
		if err := a.prepareStartFresh(ctx, *p); err != nil {
			a.log.Error("Start fresh recovery could not be prepared", "error", err)
			if reportErr := backup.RecordStartFreshFailure(dir, *p, err); reportErr != nil {
				return startFail(startup.FailRestore, reportErr)
			}
			a.tracker.RestoreFailed(true)
			return nil
		}
	}
	rep, err := backup.ApplyPending(dir, time.Now)
	a.tracker.RestoreFailed(err != nil || (rep != nil && rep.Status == "failed"))
	if err != nil {
		return startFail(startup.FailRestore, err)
	}
	a.restored = rep
	switch {
	case rep == nil:
	case rep.Status == "applied":
	case rep.RolledBack:
		a.log.Error("a restored backup could not start; the original data was put back", "err", rep.Error)
	default:
		a.log.Error("restore failed; the original data was kept", "err", rep.Error)
	}
	backup.CleanStaged(dir, 24*time.Hour)
	return nil
}

// restoreApplied reports whether this start runs on a restore it applied
// and has not confirmed yet.
func (a *App) restoreApplied() bool {
	return a.restored != nil && a.restored.Status == "applied"
}

// confirmRestore records that the server is about to serve on the
// restored backup: the report says "restored" from here on. An error
// means the restore was not committed; the server must not serve on it
// (Serve then rolls it back).
func (a *App) confirmRestore() error {
	if !a.restoreApplied() {
		return nil
	}
	if err := backup.ConfirmRestore(a.opts.DataDir, a.restored); err != nil {
		// Committed only when the record is known to be gone: a record
		// that cannot be read (damaged since it was applied) is not.
		read := a.readPending
		if read == nil {
			read = backup.ReadPending
		}
		if p, rerr := read(a.opts.DataDir); rerr == nil && p == nil {
			// Committed; only the report could not be written.
			a.restored.Status = "restored"
			a.log.Warn("restore finished, but its report could not be saved", "err", err)
			return nil
		}
		return startFail(startup.FailRestore, fmt.Errorf("could not finish the restore: %w", err))
	}
	a.restored.Status = "restored"
	a.log.Info("restore finished", "source", a.restored.Source, "rollback", a.restored.RollbackPath)
	return nil
}

// rollbackUnconfirmed puts the original files back when a start on a
// restore it applied fails before the server is ready (the settings and
// database must be closed). It reports whether it did.
func (a *App) rollbackUnconfirmed(cause error) bool {
	if !a.restoreApplied() {
		return false
	}
	reason := "the server stopped before it was ready"
	if cause != nil {
		reason = cause.Error()
	}
	rep, err := backup.RollbackApplied(a.opts.DataDir, time.Now, reason)
	if err != nil {
		a.log.Error("a restored backup could not start and the original data could not be put back", "err", err)
		return false
	}
	a.restored = rep
	a.tracker.RestoreFailed(true)
	a.log.Error("the restored backup could not start; the original data was put back", "err", reason)
	return true
}

// storeProgress shows the database opening on the status page.
func (a *App) storeProgress(p store.Progress) {
	switch p.Stage {
	case store.StageSnapshot:
		a.tracker.Set(startup.PhaseBackingUp)
		a.upgradeProgress("snapshot", 0, 0)
	case store.StageMigrate:
		a.tracker.Set(startup.PhaseMigrating)
		a.tracker.Progress(p.Done+1, p.Total)
		a.upgradeProgress(p.Name, 0, 0)
	}
}

// checkRestoredIntegrity checks a database restored at this start before
// anything uses it, for the restore report. Routine checks run during scheduled maintenance.
func (a *App) checkRestoredIntegrity(ctx context.Context) error {
	if !a.restoreApplied() || store.DialectOf(a.db) == store.Postgres {
		return nil
	}
	a.tracker.Set(startup.PhaseCheckingIntegrity)
	res, err := store.QuickCheck(ctx, a.db)
	if err != nil {
		a.log.Warn("database integrity check could not run", "err", err)
		return nil
	}
	a.recordIntegrity(res)
	a.restored.Integrity = &res
	if !res.OK {
		return startFail(startup.FailRestore, fmt.Errorf("the restored database is damaged: %s", strings.Join(res.Findings, "; ")))
	}
	return nil
}

// importRestoredDump imports a restored PostgreSQL-style dump.
func (a *App) importRestoredDump(ctx context.Context) error {
	if _, err := os.Stat(filepath.Join(a.opts.DataDir, backup.LogicalDumpFile)); err != nil {
		return a.refuseUnfinishedRestore(ctx)
	}
	a.tracker.Set(startup.PhaseImporting)
	ctx = store.WithWorkProgress(ctx, func(name string, done, total int) {
		switch name {
		case "restore_indexes":
			a.tracker.Set(startup.PhaseRebuilding)
		case "restore_read", "restore_components":
			a.tracker.Work(name, done, total)
		}
	})
	ctx = context.WithValue(ctx, arrMigrationDirectory{}, a.opts.DataDir)
	imported, err := backup.ImportPending(ctx, a.db, a.opts.DataDir)
	a.tracker.Work("", 0, 0)
	if err != nil {
		if code := unfinishedRestoreCode(store.CheckRestoreFinished(ctx, a.db)); code != "" {
			// The import stopped and could not undo itself.
			return startFail(code, fmt.Errorf("database: %w", err))
		}
		return startFail(startup.FailRestore, fmt.Errorf("database: %w", err))
	}
	if err := a.refuseUnfinishedRestore(ctx); err != nil {
		return err
	}
	if imported {
		a.dumpImported = true
		a.log.Info("database: imported restored backup")
		if a.restoreApplied() {
			a.restored.Imported = true
		}
	}
	return nil
}

// refuseUnfinishedRestore stops the start on a PostgreSQL database whose
// restore or copy stopped part way: its tables hold only some of the rows.
func (a *App) refuseUnfinishedRestore(ctx context.Context) error {
	err := store.CheckRestoreFinished(ctx, a.db)
	if code := unfinishedRestoreCode(err); code != "" {
		return startFail(code, err)
	}
	if err != nil {
		return startFail(startup.FailRestore, fmt.Errorf("database: %w", err))
	}
	return nil
}

// unfinishedRestoreCode is the failure code for store.CheckRestoreFinished's
// refusals, or "" for any other result.
func unfinishedRestoreCode(err error) string {
	switch {
	case errors.Is(err, store.ErrRestoreSchemaChanged):
		return startup.FailRestoreUnfinishedUpdated
	case errors.Is(err, store.ErrRestoreUnfinished):
		return startup.FailRestoreUnfinished
	}
	return ""
}

// restoreCheckpoint is store.CheckpointFull; tests replace it.
var restoreCheckpoint = store.CheckpointFull

// revokeRestoredOwnerAPI revokes every owner API token when this start
// restored a backup (a database image or an imported dump), before
// anything serves: the backup may hold tokens revoked since it was taken.
// An imported dump has already revoked them in its own transaction. A
// restore stays unconfirmed until the server is ready, so a start that
// stops before then puts the original data back. Confirming removes the
// restore record and syncs that, while a pool commit on SQLite
// (synchronous=NORMAL) reaches the database file only at a checkpoint, and
// a token may already be revoked in a WAL that came with the restored
// files (an undo puts the original WAL back), where the update writes
// nothing. So on SQLite a full checkpoint follows whatever the update
// changed: the revocation is in the synced database file before the
// restore can be confirmed. A revocation or checkpoint that fails or is
// held off fails the start, which puts the original data back. With
// PostgreSQL's default durability settings, commit waits for the local WAL
// flush, and nothing more is done.
func (a *App) revokeRestoredOwnerAPI(ctx context.Context) error {
	if !a.restoreApplied() && !a.dumpImported {
		return nil
	}
	n, err := identity.RevokeAllOwnerAPI(ctx, a.db)
	if err != nil {
		return startFail(startup.FailRestore, fmt.Errorf("revoke owner API tokens after the restore: %w", err))
	}
	if a.restoreApplied() && store.DialectOf(a.db) != store.Postgres {
		if err := restoreCheckpoint(ctx, a.db); err != nil {
			return startFail(startup.FailRestore, fmt.Errorf("write the owner API token revocation to the database file: %w", err))
		}
	}
	if n > 0 {
		a.log.Info("restore: owner API tokens revoked; create new ones in the console", "tokens", n)
	}
	return nil
}

// recordIntegrity keeps a check's result for the console and logs damage
// once, with what to do about it.
func (a *App) recordIntegrity(res store.Integrity) {
	a.integrity.Store(&res)
	a.integrityCheckFailed.Store(nil)
	a.observeIntegrityResult(res)
	a.publishDashboard()
	if res.OK {
		a.log.Info("database integrity check passed", "took", time.Duration(res.Took*float64(time.Second)).Round(time.Millisecond))
		return
	}
	a.log.Error("database integrity check failed: the database file is damaged. Ether keeps running so you can restore a backup from Maintenance → Backups",
		"findings", res.Findings)
}

// upgradeProgress logs bounded progress without including credentials.
func (a *App) upgradeProgress(name string, done, total int) {
	if a.tracker == nil {
		return
	}
	a.tracker.Work(name, done, total)
	if total > 0 && (done == 0 || done == total || done%5000 == 0) {
		a.log.Info("startup: upgrade progress", "task", name, "done", done, "total", total)
	}
}
