package backup

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
)

func openBackupTestDatabase(t *testing.T) (*sql.DB, string) {
	t.Helper()
	ctx := t.Context()
	dir := t.TempDir()
	// Exercise the real SQLite pool and backup schema without migrating the
	// unrelated catalogue. The cluster setup tests cover the full schema.
	ceiling := store.KnownMigrations()
	for component := range ceiling {
		if component != "backup" {
			ceiling[component] = 0
		}
	}
	db, err := store.Open(store.WithMigrationCeiling(ctx, ceiling), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.ExecContext(ctx, "CREATE TABLE fixture_history(id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	return db, dir
}

func TestDatabaseChangeReusesOnlyCurrentCompleteBackup(t *testing.T) {
	ctx := t.Context()
	db, dir := openBackupTestDatabase(t)
	configPath := filepath.Join(dir, "config.json")
	writeConfig := func(name string) {
		t.Helper()
		if err := os.WriteFile(configPath, []byte(`{"server":{"friendlyName":"`+name+`"}}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig("before")
	s := New(db, configPath, filepath.Join(dir, "backups"), 7)
	s.TrackRecentDatabaseBackups()
	defer s.Close()

	last, err := s.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.ToSlash(filepath.Join(dir, "ether.db"))
	if filepath.VolumeName(path) != "" {
		path = "/" + path
	}
	dsn := (&url.URL{Scheme: "file", Path: path, RawQuery: "mode=rw&_pragma=busy_timeout(0)"}).String()
	// This handle bypasses Ether's writer gate, as another process would.
	external, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer external.Close()
	var externalErr error
	snap, err := s.CreateForDatabaseChange(ctx, func() {
		_, externalErr = external.ExecContext(ctx, "INSERT INTO fixture_history DEFAULT VALUES")
	})
	if err != nil || snap.Name != last.Name {
		t.Fatalf("unchanged manual backup should be reused: %q vs %q (%v)", snap.Name, last.Name, err)
	}
	if !store.IsDatabaseWriteContention(externalErr) {
		t.Fatalf("external writer was not fenced through acceptance: %v", externalErr)
	}
	if _, err := external.ExecContext(ctx, "INSERT INTO fixture_history DEFAULT VALUES"); err != nil {
		t.Fatalf("archive acceptance did not release the gate: %v", err)
	}

	wantNew := func() {
		t.Helper()
		snap, err := s.CreateForDatabaseChange(ctx, nil)
		if err != nil || snap.Name == last.Name {
			t.Fatalf("need a fresh backup instead of %q, got %q: %v", last.Name, snap.Name, err)
		}
		last = snap
	}
	// The just-committed external write invalidates the original archive.
	wantNew()
	writeConfig("after")
	wantNew()
	if err := os.WriteFile(filepath.Join(dir, config.CredentialKeyFile), make([]byte, 32), 0600); err != nil {
		t.Fatal(err)
	}
	wantNew()
	if err := os.Remove(filepath.Join(s.dir, last.Name)); err != nil {
		t.Fatal(err)
	}
	wantNew()

	s.mu.Lock()
	recent := s.recent
	if recent != nil {
		recent.expires = time.Now().Add(-time.Second)
	}
	s.mu.Unlock()
	if recent == nil {
		t.Fatal("successful backup did not record its freshness")
	}
	wantNew()

	disconnected, cancel := context.WithCancel(ctx)
	cancel()
	if snap, err := s.createFreshSnapshot(disconnected); err != nil || snap.Name == "" {
		t.Fatalf("start-fresh backup after disconnect: %+v, %v", snap, err)
	}

	if err := s.Configure(ctx, Settings{SkipVault: true, Retain: 7}); err != nil {
		t.Fatal(err)
	}
	last, err = s.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	wantNew()
}

func TestDatabaseChangeBackupStopsCleanlyOnShutdown(t *testing.T) {
	ctx := t.Context()
	db, dir := openBackupTestDatabase(t)
	configPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(configPath, []byte(`{"server":{"friendlyName":"shutdown-fixture"}}`), 0600); err != nil {
		t.Fatal(err)
	}

	backupDir := filepath.Join(dir, "backups")
	s := New(db, configPath, backupDir, 7)
	t.Cleanup(s.Close)
	s.TrackRecentDatabaseBackups()
	first, err := s.Create(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// The first service still holds its observer for a reusable archive.
	if s.recent == nil || db.Stats().InUse != 1 {
		t.Fatal("the completed backup did not retain an observer")
	}
	observer := s.recent.conn
	s.Close()
	if err := observer.PingContext(ctx); !errors.Is(err, sql.ErrConnDone) || db.Stats().InUse != 0 {
		t.Fatalf("shutdown left the observer checked out: conn error=%v, in use=%d", err, db.Stats().InUse)
	}

	// A fresh service on the same data directory cannot reuse an archive
	// whose observation was lost. Stop it with a new backup in staging.
	s = New(db, configPath, backupDir, 7)
	t.Cleanup(s.Close)
	s.TrackRecentDatabaseBackups()
	copying := make(chan struct{})
	s.SetOnAirMedia(OnAirMedia{List: func(ctx context.Context, _ *sql.DB) ([]string, error) {
		close(copying)
		<-ctx.Done()
		return nil, ctx.Err()
	}})
	result := make(chan error, 1)
	accepted := make(chan struct{}, 1)
	go func() {
		_, err := s.CreateForDatabaseChange(ctx, func() { accepted <- struct{}{} })
		result <- err
	}()
	select {
	case <-copying:
	case err := <-result:
		t.Fatalf("new backup ended before staging: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("new backup did not enter staging")
	}
	done := s.BeginShutdown()
	if done == nil {
		t.Fatal("shutdown missed the admitted backup")
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown did not cancel the staged backup")
	}
	if err := <-result; !errors.Is(err, context.Canceled) {
		t.Fatalf("staged backup returned %v", err)
	}
	if len(accepted) != 0 {
		t.Fatal("shutdown queued a transition after cancelling its backup")
	}
	if _, err := s.CreateForDatabaseChange(ctx, nil); !errors.Is(err, errBackupStopping) {
		t.Fatalf("shutdown admitted another backup: %v", err)
	}
	checkCtx, finishCheck := context.WithTimeout(ctx, time.Second)
	defer finishCheck()
	release, err := vault.PinPacks(checkCtx, db)
	if err != nil {
		t.Fatalf("shutdown held the vault pack pin: %v", err)
	}
	release()
	if db.Stats().InUse != 0 {
		t.Fatalf("shutdown left %d SQLite connections in use", db.Stats().InUse)
	}
	archives, err := s.List()
	if err != nil || len(archives) != 1 || archives[0].Name != first.Name {
		t.Fatalf("shutdown did not preserve just the completed archive: %+v (%v)", archives, err)
	}
	entries, err := os.ReadDir(backupDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), snapshotStagePrefix) {
			t.Fatalf("shutdown left a staging directory: %s", entry.Name())
		}
	}
	archive, err := os.Open(filepath.Join(backupDir, first.Name))
	if err != nil {
		t.Fatal(err)
	}
	defer archive.Close()
	if err := RestoreBundle(ctx, archive, filepath.Join(dir, "restore")); err != nil {
		t.Fatalf("completed archive after shutdown did not restore: %v", err)
	}
}
