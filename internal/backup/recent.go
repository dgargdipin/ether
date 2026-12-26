package backup

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

const databaseBackupReuseWindow = 3 * time.Minute

type recentDatabaseBackup struct {
	conn     *sql.Conn
	version  int64
	snapshot Snapshot
	archive  fs.FileInfo
	manifest Manifest
	expires  time.Time
	release  *time.Timer
}

// TrackRecentDatabaseBackups lets a database change reuse a locally completed
// snapshot. Close releases the observation before the application's database.
func (s *Service) TrackRecentDatabaseBackups() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trackRecent = true
}

// Close finishes draining admitted requests and releases the observer.
func (s *Service) Close() {
	if done := s.BeginShutdown(); done != nil {
		<-done
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.trackRecent = false
	s.forgetRecentBackup()
}

func (s *Service) forgetRecentBackup() {
	if r := s.recent; r != nil {
		s.recent = nil
		r.release.Stop()
		_ = r.conn.Close()
	}
}

func (s *Service) observeDatabaseBackup(ctx context.Context, complete, local bool) *recentDatabaseBackup {
	s.forgetRecentBackup()
	maxConns := s.db.Stats().MaxOpenConnections
	if !s.trackRecent || !complete || !local || store.DialectOf(s.db) != store.SQLite || (maxConns > 0 && maxConns < 3) {
		return nil
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil
	}
	r := &recentDatabaseBackup{conn: conn}
	// This counter is meaningful on this connection only. The copy uses
	// another connection, so commits from other connections at any time
	// between this read and reuse make the backup ineligible.
	if err := conn.QueryRowContext(ctx, "PRAGMA data_version").Scan(&r.version); err != nil {
		_ = conn.Close()
		return nil
	}
	return r
}

func (s *Service) rememberDatabaseBackup(r *recentDatabaseBackup, snap Snapshot, path string, manifest Manifest) {
	if manifest.OnAirSkipped || manifest.OnAirMissing != 0 {
		_ = r.conn.Close()
		return
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		_ = r.conn.Close()
		return
	}
	r.snapshot, r.archive, r.manifest = snap, info, manifest
	r.expires = time.Now().Add(databaseBackupReuseWindow)
	r.release = time.AfterFunc(databaseBackupReuseWindow, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.recent == r {
			s.forgetRecentBackup()
		}
	})
	s.recent = r
}

func (s *Service) reusableDatabaseBackup(ctx context.Context, accept func()) (Snapshot, bool) {
	r := s.recent
	if r == nil || ctx.Err() != nil || !time.Now().Before(r.expires) {
		return Snapshot{}, false
	}
	path := filepath.Join(s.dir, r.snapshot.Name)
	archive, err := os.Stat(path)
	if err != nil || !os.SameFile(r.archive, archive) || archive.Size() != r.archive.Size() || !archive.ModTime().Equal(r.archive.ModTime()) {
		return Snapshot{}, false
	}
	if !matchesBackupHash(ctx, s.configPath, r.manifest.SHA256["config.json"]) ||
		!matchesBackupHash(ctx, filepath.Join(filepath.Dir(s.configPath), config.CredentialKeyFile), r.manifest.SHA256[config.CredentialKeyFile]) {
		return Snapshot{}, false
	}
	if r.manifest.VaultPackCount > 0 {
		if err := priorPacks(path, func(ref packRef) error {
			if err := ctx.Err(); err != nil {
				return err
			}
			file, err := os.Stat(filepath.Join(path+".packs", ref.Name))
			if err != nil {
				return err
			}
			if !file.Mode().IsRegular() || file.Size() != ref.Size+packOverhead {
				return errMissingVaultPack
			}
			return nil
		}); err != nil {
			return Snapshot{}, false
		}
	}
	// The file-backed pool uses BEGIN IMMEDIATE. Fence the final check
	// and acceptance against writers in this process and other processes.
	tx, err := r.conn.BeginTx(store.WithoutSQLiteWriterWait(ctx), nil)
	if err != nil {
		return Snapshot{}, false
	}
	defer tx.Rollback()
	var version int64
	if err := tx.QueryRowContext(ctx, "PRAGMA data_version").Scan(&version); err != nil ||
		version != r.version || !s.acceptDatabaseChange(accept) {
		return Snapshot{}, false
	}
	return r.snapshot, true
}

func matchesBackupHash(ctx context.Context, path, want string) bool {
	have, err := hashFileContext(ctx, path)
	if want == "" {
		return errors.Is(err, fs.ErrNotExist)
	}
	return err == nil && have == want
}
