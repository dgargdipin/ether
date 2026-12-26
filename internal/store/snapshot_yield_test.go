package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
)

func TestSnapshotYieldIsBounded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		quick := snapshotYield{slow: snapshotSlowStep, last: snapshotSlowStep - 1, busy: func() bool { return true }}
		if err := quick.wait(t.Context()); err != nil || time.Since(start) != 0 || quick.waited != 0 {
			t.Fatalf("a quick disk waited %v: %v", time.Since(start), err)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		always := snapshotYield{slow: snapshotSlowStep, last: snapshotSlowStep, busy: func() bool { return true }}
		if err := always.wait(t.Context()); err != nil || time.Since(start) != snapshotYieldStep {
			t.Fatalf("one step waited %v: %v", time.Since(start), err)
		}
		for range 10 * snapshotYieldTotal / snapshotYieldStep {
			if err := always.wait(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		if waited := time.Since(start); waited != snapshotYieldTotal || always.waited != waited {
			t.Fatalf("a client that never stops held the copy for %v (counted %v)", waited, always.waited)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		brief := snapshotYield{slow: snapshotSlowStep, last: snapshotSlowStep, busy: func() bool { return time.Since(start) < 300*time.Millisecond }}
		if err := brief.wait(t.Context()); err != nil || time.Since(start) > 300*time.Millisecond+snapshotYieldPoll {
			t.Fatalf("went on %v after the start: %v", time.Since(start), err)
		}
	})
	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		stopped := snapshotYield{slow: snapshotSlowStep, last: snapshotSlowStep, busy: func() bool { return true }}
		if err := stopped.wait(ctx); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Second {
			t.Fatalf("a stop ended the wait after %v: %v", time.Since(start), err)
		}
	})
}

// A client writes while the copy waits for it. The copy still holds the
// database from before the upgrade.
func TestSnapshotCopyGivesWayToClients(t *testing.T) {
	ctx := t.Context()
	dir, gate := holdLibrary(t)
	addMigrations(migration{component: "hold", version: 2, registered: true,
		sql: `CREATE TABLE small_upgrade(id INTEGER PRIMARY KEY)`})
	db, err := openAsServer(ctx, dir, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if !UpgradeSnapshotPending(ctx, db) {
		t.Fatal("fixture did not install the snapshot fence")
	}
	path := filepath.Join(dir, "ether.db")
	before, err := sql.Open("sqlite", sqliteFileURI(path)+"?mode=ro&immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	want := snapshotContents(t, before)
	if err := before.Close(); err != nil {
		t.Fatal(err)
	}
	asked := 0
	// Every step counts as slow, whatever disk the test runs on.
	yield := &snapshotYield{busy: func() bool {
		asked++
		if asked == 1 {
			if _, err := db.ExecContext(ctx, `INSERT INTO small_upgrade VALUES (1)`); err != nil {
				t.Error(err)
			}
		}
		return asked <= 2
	}}
	if err := finishFencedSnapshot(ctx, gate, db, []byte(migrationScanPending), yield); err != nil {
		t.Fatal(err)
	}
	if yield.waited == 0 || asked < 3 || UpgradeSnapshotPending(ctx, db) {
		t.Fatalf("asked %d times, copy pending: %v", asked, UpgradeSnapshotPending(ctx, db))
	}
	snapshot, err := sql.Open("sqlite", sqliteFileURI(path+PreMigrateSuffix)+"?mode=ro&immutable=1")
	if err != nil {
		t.Fatal(err)
	}
	defer snapshot.Close()
	if got := snapshotContents(t, snapshot); got != want {
		t.Fatalf("the copy holds %q, want %q", got, want)
	}
}

func snapshotContents(t *testing.T, db *sql.DB) string {
	t.Helper()
	var check, tables string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&check); err != nil || check != "ok" {
		t.Fatalf("integrity check: %q, %v", check, err)
	}
	var pages string
	if err := db.QueryRow(`SELECT group_concat(name||':'||sql, ';') FROM (SELECT name, sql FROM sqlite_schema ORDER BY name)`).Scan(&tables); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow(`PRAGMA page_count`).Scan(&pages); err != nil {
		t.Fatal(err)
	}
	return pages + " " + tables
}
