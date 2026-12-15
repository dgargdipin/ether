package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"
)

func TestSQLiteHealthReadsPastHeldWriter(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "test # database.db")
	db, err := OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, "CREATE TABLE probe_test (n INTEGER)"); err != nil {
		t.Fatal(err)
	}
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	if _, err := writer.ExecContext(ctx, "INSERT INTO probe_test VALUES (42)"); err != nil {
		t.Fatal(err)
	}
	reader, err := OpenSQLiteReader(path, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	var count int
	if err := reader.QueryRowContext(ctx, "SELECT count(*) FROM probe_test").Scan(&count); err != nil || count != 0 {
		t.Fatalf("reader saw %d uncommitted rows, err=%v", count, err)
	}
	gate := gateFor(sqliteFileURI(path))
	gate.mu.Lock()
	gate.started = time.Now().Add(-2 * writerStallThreshold)
	gate.mu.Unlock()
	m := &SQLiteMonitor{gate: gate}
	if h := m.Snapshot(); h.State != "degraded" || h.Writer == "" {
		t.Fatalf("stalled writer missing from health: %+v", h)
	}
	if err := writer.Rollback(); err != nil {
		t.Fatal(err)
	}
	m.probe.Store(&sqliteHealthProbe{started: time.Now().Add(-2 * sqliteProbeTimeout)})
	if h := m.Snapshot(); h.State != "degraded" || h.Probe != "timed out" {
		t.Fatalf("stalled reader missing from health: %+v", h)
	}
}

func TestSQLiteFileURIRelativePath(t *testing.T) {
	const want = "file:config%20%3F/ether.db"
	if got := sqliteFileURI("config ?/ether.db"); got != want {
		t.Fatalf("relative SQLite URI = %q, want %q", got, want)
	}
}
