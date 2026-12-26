package backup

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

// These folders are managed by Ether under its data directory. Source media,
// externally configured folders, and the backup directory are left alone.
var freshDirectories = []string{
	"cache", "cache-fallback", "cache-nas-local", "blobcache", "seek-previews-v1",
	"plugin-viewer-data", "plugin-blob-storage", "client-resume", "recordings", "onair", "artwork",
	"tmdb-exports", "flows-exports", "prerolls", "vela-skins",
}

var ErrFreshPeers = errors.New("Remove the other computers from this cluster before starting fresh.")
var ErrFreshPending = errors.New("Finish or cancel the pending recovery before starting fresh.")
var ErrFreshUnavailable = errors.New("Start fresh is unavailable on this server.")

type StartFreshResult struct {
	Snapshot string `json:"snapshot"`
}

func (s *Service) SetStartFresh(fn func(context.Context) (StartFreshResult, error)) {
	s.startFresh = fn
}

// RequestStartFresh saves the recovery snapshot and requests an offline
// copy of viewer state. The copy runs after playback and background writers
// have shut down so progress written during the backup is included.
func (s *Service) RequestStartFresh(ctx context.Context, cfg *config.Store, postgres bool) (StartFreshResult, error) {
	if !s.restoring.TryLock() {
		return StartFreshResult{}, ErrFreshPending
	}
	defer s.restoring.Unlock()
	dir := filepath.Dir(s.configPath)
	if p, err := ReadPending(dir); err != nil || p != nil {
		return StartFreshResult{}, ErrFreshPending
	}
	if s.restart == nil {
		return StartFreshResult{}, ErrFreshUnavailable
	}
	snap, err := s.createFreshSnapshot(ctx)
	if err != nil {
		return StartFreshResult{}, fmt.Errorf("could not save the recovery backup: %w", err)
	}
	stage, err := os.MkdirTemp(dir, StagedPrefix+"fresh-")
	if err != nil {
		return StartFreshResult{}, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = os.RemoveAll(stage)
		}
	}()
	schema := ""
	if postgres {
		schema = fmt.Sprintf("ether_fresh_%d", time.Now().UnixNano())
	}
	if err := cfg.WriteStartFreshConfig(filepath.Join(stage, "config.json"), schema); err != nil {
		return StartFreshResult{}, err
	}
	key, err := os.ReadFile(filepath.Join(dir, config.CredentialKeyFile))
	if err != nil {
		return StartFreshResult{}, err
	}
	if err := atomicfile.Write(filepath.Join(stage, config.CredentialKeyFile), key, 0o600); err != nil {
		return StartFreshResult{}, err
	}
	p := Pending{Fresh: true, ExternalDatabase: postgres, Staged: filepath.Base(stage), Kind: "start_fresh", Source: snap.Name, BackupCreated: snap.Created}
	if err := RequestRestore(dir, p); err != nil {
		return StartFreshResult{}, err
	}
	if err := s.restart("start fresh", false); err != nil {
		_ = CancelPending(dir)
		return StartFreshResult{}, err
	}
	keep = true
	return StartFreshResult{Snapshot: snap.Name}, nil
}

// Keep the recovery snapshot on this computer, where it is still visible
// after resetting the backup schedule and any shared folder setting.
func (s *Service) createFreshSnapshot(ctx context.Context) (Snapshot, error) {
	ctx, done, err := s.beginRequestedBackup(ctx, true)
	if err != nil {
		return Snapshot{}, err
	}
	defer done()
	if !s.mu.TryLock() {
		return Snapshot{}, ErrInProgress
	}
	defer s.mu.Unlock()
	settings, err := s.Settings(ctx)
	if err != nil {
		return Snapshot{}, err
	}
	settings.SharedDir, settings.SkipVault = "", false
	snap, _, _, err := s.createDetailedLocked(ctx, true, settings)
	if err == nil {
		err = s.shutdownChanges.Err()
	}
	return snap, err
}

var freshSchema = regexp.MustCompile(`^ether_fresh_[0-9]+$`)

var freshTables = map[string]bool{
	"auth_users": true, "auth_tokens": true, "auth_sessions": true, "auth_plex_defaults": true,
	"identity_links": true, "identity_directory_links": true, "identity_grants": true,
	"identity_refresh_families": true, "identity_refresh_tokens": true,
	"identity_viewer_times": true, "viewer_contact_info": true,
	"vela_profile_groups": true, "vela_profile_group_members": true, "vela_profile_pins": true, "vela_profile_sessions": true,
	"safety_policies": true, "safety_parents": true, "safety_parent_groups": true,
	"safety_watch_days": true, "libraries_seq": true, "safety_download_usage": true, "catalog_viewer_rules": true,
	"state_watch": true, "state_history": true, "state_continue_hidden": true, "state_fresh_titles": true,
	"state_history_events": true, "state_history_rank": true, "state_lifetime_events": true,
	"stats_device_registry": true, "stats_device_registry_counter": true,
}

// Managed deployments take the endpoint in their sealed settings, just as
// the serving process does. Other installations can supply it in the environment.
func freshDatabase(database config.Database) config.Database {
	if os.Getenv("ETHER_DEPLOYMENT_FILE") != "" {
		return database.Effective(nil)
	}
	return database.Effective(os.Getenv)
}

// PrepareStartFresh builds the replacement against fresh migrations, leaving
// the previous database untouched for undo. PostgreSQL uses a separate
// namespace under the same connection and credentials.
func PrepareStartFresh(ctx context.Context, dir string, p Pending, nodeID string) error {
	if !validStagedName(p.Staged) {
		return ErrNoStaged
	}
	stage := filepath.Join(dir, p.Staged)
	old, err := config.Read(dir)
	if err != nil {
		return err
	}
	targetConfig, err := config.Read(stage)
	if err != nil {
		return err
	}
	sourceCfg := freshDatabase(old.Database)
	targetCfg := freshDatabase(targetConfig.Database)
	src, dialect, err := store.OpenWith(ctx, store.Options{DataDir: dir, Driver: sourceCfg.Driver, URL: sourceCfg.URL})
	if err != nil {
		return err
	}
	defer src.Close()
	postgres := dialect == store.Postgres
	if postgres != p.ExternalDatabase || postgres != targetCfg.IsPostgres() {
		return ErrFreshUnavailable
	}
	if sourceCfg.Clustered() {
		if err := checkFreshPeers(ctx, src, nodeID); err != nil {
			return err
		}
	}
	prepared := false
	if postgres {
		name := targetCfg.ResetSchema
		if !freshSchema.MatchString(name) || name == sourceCfg.ResetSchema {
			return ErrFreshUnavailable
		}
		// A previous interrupted preparation may have left a private target.
		if _, err := src.ExecContext(ctx, `DROP SCHEMA IF EXISTS "`+name+`" CASCADE`); err != nil {
			return err
		}
		if _, err := src.ExecContext(ctx, `CREATE SCHEMA "`+name+`"`); err != nil {
			return err
		}
		defer func() {
			if !prepared {
				cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer cancel()
				_, _ = src.ExecContext(cleanup, `DROP SCHEMA IF EXISTS "`+name+`" CASCADE`)
			}
		}()
	} else {
		for _, name := range []string{"ether.db", "ether.db-wal", "ether.db-shm", "ether.db-journal"} {
			if err := os.Remove(filepath.Join(stage, name)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	dst, _, err := store.OpenWith(ctx, store.Options{DataDir: stage, Driver: targetCfg.Driver, URL: targetCfg.URL})
	if err != nil {
		return err
	}
	defer dst.Close()
	f, err := os.CreateTemp(stage, "viewer-state-")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	var titles []state.FreshTitle
	if err := store.ExportSelectedLogical(ctx, src, f, freshTables, func(tx *sql.Tx) error {
		var err error
		titles, err = state.FreshTitles(ctx, tx)
		return err
	}); err != nil {
		return err
	}
	if _, err := f.Seek(0, 0); err != nil {
		return err
	}
	if err := store.ImportLogical(ctx, dst, f); err != nil {
		return err
	}
	if err := state.ParkFreshTitles(ctx, dst, titles); err != nil {
		return err
	}
	if !postgres {
		return store.CheckpointFull(ctx, dst)
	}
	if sourceCfg.Clustered() {
		if err := fenceFreshSource(ctx, src, nodeID); err != nil {
			return err
		}
	}
	prepared = true
	return nil
}

func RecordStartFreshFailure(dir string, p Pending, cause error) error {
	if err := CancelPending(dir); err != nil {
		return err
	}
	code := "start_fresh_failed"
	message := "Ether couldn't prepare to start fresh. Your server was kept as it was."
	if errors.Is(cause, ErrFreshPeers) {
		code, message = "start_fresh_other_nodes", ErrFreshPeers.Error()
	}
	return saveReport(dir, &Report{Status: "failed", Kind: p.Kind, Source: p.Source, BackupCreated: p.BackupCreated,
		RestoredAt: time.Now().UTC(), Error: message, ErrorCode: code})
}

// CheckFreshUndo refuses to switch either side of an undo away from a live
// multi-node cluster.
func CheckFreshUndo(ctx context.Context, dir string, p Pending, nodeID string) error {
	if !validStagedName(p.Staged) {
		return ErrNoStaged
	}
	for _, root := range []string{filepath.Join(dir, filepath.FromSlash(p.Staged)), dir} {
		c, err := config.Read(root)
		if err != nil {
			return err
		}
		d := freshDatabase(c.Database)
		if !d.IsPostgres() {
			return ErrFreshUnavailable
		}
		if !d.Clustered() {
			continue
		}
		db, _, err := store.OpenWith(ctx, store.Options{Driver: d.Driver, URL: d.URL})
		if err != nil {
			return err
		}
		if root == dir {
			err = fenceFreshSource(ctx, db, nodeID)
		} else {
			err = checkFreshPeers(ctx, db, nodeID)
		}
		db.Close()
		if err != nil {
			return err
		}
	}
	return nil
}

func checkFreshPeers(ctx context.Context, db interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, nodeID string) error {
	var others int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM cluster_nodes WHERE id<>?`, nodeID).Scan(&others); err != nil {
		return err
	}
	if others != 0 {
		return ErrFreshPeers
	}
	return nil
}

// Check membership while holding the same table lock used to install the
// fence. An arriving node either appears in the check or cannot register
// after the check. The original server can still boot to recover or undo.
func fenceFreshSource(ctx context.Context, db *sql.DB, nodeID string) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `LOCK TABLE cluster_nodes IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return err
	}
	if err := checkFreshPeers(ctx, tx, nodeID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS cluster_fresh_fence (owner_id TEXT PRIMARY KEY)`); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO cluster_fresh_fence(owner_id) VALUES(?) ON CONFLICT DO NOTHING`, nodeID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n > 0 {
		var literal string
		if err := tx.QueryRowContext(ctx, `SELECT quote_literal(CAST(? AS TEXT))`, nodeID).Scan(&literal); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `ALTER TABLE cluster_nodes ADD CONSTRAINT cluster_fresh_owner CHECK (id = `+literal+`)`); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ReleaseFreshFence runs when the fenced database is serving again. The
// original node alone can reopen membership after a rollback or undo.
func ReleaseFreshFence(ctx context.Context, db *sql.DB, nodeID string) error {
	var found bool
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('cluster_fresh_fence') IS NOT NULL`).Scan(&found); err != nil || !found {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var owner bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM cluster_fresh_fence WHERE owner_id=?)`, nodeID).Scan(&owner); err != nil || !owner {
		return err
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE cluster_nodes DROP CONSTRAINT cluster_fresh_owner`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE cluster_fresh_fence`); err != nil {
		return err
	}
	return tx.Commit()
}
