package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/backup"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestSQLiteIntegrityChecksDeferWhileUpgradeIsPending(t *testing.T) {
	ctx := t.Context()
	opts := serverStoreOptions(false)
	opts.DataDir, opts.Logger = t.TempDir(), quietLog()
	legacy := store.WithMigrationCeiling(ctx, map[string]int{"availability_console_reads": 0, "availability_title_checks_retired": 0})
	db, _, err := store.OpenWith(legacy, opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	opts.OnlineUpgrade, opts.DeferMigrationScan = true, true
	db, _, err = store.OpenWith(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := &App{db: db, log: quietLog(), cluster: cluster.NewSolo(cluster.Local{}, nil)}
	defer a.background.Close()
	last := store.Integrity{OK: true, Checked: time.Now()}
	a.recordIntegrity(last)
	if !store.OnlineUpgrade(ctx, db).Pending() {
		t.Fatal("fixture has no pending online migration")
	}
	status, err := a.checkDatabase(ctx)
	if err != nil {
		t.Fatal(err)
	}
	health := status.(databaseHealth)
	check, err := json.Marshal(health.Check)
	if err != nil || string(check) != `{"deferred":true}` {
		t.Fatalf("manual check returned %s, err %v", check, err)
	}
	if err := a.maintainDatabase(ctx); !errors.Is(err, errIntegrityDeferred) {
		t.Fatalf("maintenance check during upgrade: %v", err)
	}
	if _, err := a.startCompaction(ctx); !errors.Is(err, store.ErrCompactBlocked) {
		t.Fatalf("manual compaction during upgrade: %v", err)
	}
	if _, err := a.checkUpgrade(ctx); !errors.Is(err, errIntegrityDeferred) {
		t.Fatalf("automatic check during upgrade: %v", err)
	}
	if a.integrityChecking.Load() || a.background.Idle() != nil || health.Integrity == nil || !health.Integrity.Checked.Equal(last.Checked) {
		t.Fatalf("deferral started a reader or replaced the last integrity result: %+v", health)
	}
	t.Run("maintenance queue remains available", func(t *testing.T) {
		cfg, err := config.Open(opts.DataDir)
		if err != nil {
			t.Fatal(err)
		}
		defer cfg.Close()
		if err := cfg.Update(func(c *config.Config) error {
			c.Updates.MaintenanceStart, c.Updates.MaintenanceEnd = "00:00", "00:00"
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		a.cfg = cfg
		a.maintenance.wake = make(chan struct{}, 1)
		var vaultRuns int
		a.vaultCompact = func(context.Context) error { vaultRuns++; return nil }
		now := time.Now().Truncate(time.Second)
		due, lastRun := now.Add(-time.Minute), now.Add(-24*time.Hour)
		for id, next := range map[string]time.Time{"retention": now.Add(time.Hour), "database": due, "vault": due} {
			if err := a.saveMaintenance(ctx, id, lastRun, next, "", nil); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := a.requestMaintenance(ctx, "database", true); !errors.Is(err, errIntegrityDeferred) || a.maintenance.request != nil {
			t.Fatalf("deferred database request claimed the queue: request=%+v, err=%v", a.maintenance.request, err)
		}
		// The upgrade may appear after a manual request has been queued.
		a.maintenance.request = &maintenanceRequest{id: "database", confirmed: true}
		quietest := 0
		if err := a.maintenancePass(ctx, &quietest); err != nil || vaultRuns != 1 || a.maintenance.request != nil {
			t.Fatalf("scheduled vault task blocked by deferred database maintenance: runs=%d, request=%+v, err=%v", vaultRuns, a.maintenance.request, err)
		}
		if _, err := a.requestMaintenance(ctx, "vault", true); err != nil {
			t.Fatalf("manual vault task blocked: %v", err)
		}
		if err := a.maintenancePass(ctx, &quietest); err != nil || vaultRuns != 2 {
			t.Fatalf("manual vault task did not run: runs=%d, err=%v", vaultRuns, err)
		}
		var gotLast, gotNext int64
		var failure string
		if err := db.QueryRowContext(ctx, `SELECT last_run,next_due,failure FROM maintenance_task WHERE id='database'`).Scan(&gotLast, &gotNext, &failure); err != nil {
			t.Fatal(err)
		}
		if gotLast != lastRun.Unix() || gotNext != due.Unix() || failure != "" {
			t.Fatalf("deferred database task changed its schedule: last=%d next=%d failure=%q", gotLast, gotNext, failure)
		}
	})

	t.Run("overdue backup with a continuous stream", func(t *testing.T) {
		cfg, err := config.Open(opts.DataDir)
		if err != nil {
			t.Fatal(err)
		}
		defer cfg.Close()
		backups := backup.New(db, cfg.Path(), filepath.Join(opts.DataDir, "backups"), 7)
		b := &App{db: db, cfg: cfg, backups: backups, log: quietLog(), cluster: a.cluster}
		b.maintenance.wake = make(chan struct{}, 1)
		work := store.MaintenanceWrite(ctx)
		quietest := 0
		pass := func() {
			t.Helper()
			if err := b.maintenancePass(work, &quietest); err != nil {
				t.Fatal(err)
			}
		}
		count := func(want int) []backup.Snapshot {
			t.Helper()
			snapshots, err := backups.List()
			if err != nil || len(snapshots) != want {
				t.Fatalf("backups = %d, want %d: %v", len(snapshots), want, err)
			}
			return snapshots
		}
		pass()
		count(0)
		if _, err := backups.RunScheduled(ctx, time.Now(), &backup.ScheduledAttempts{}); !errors.Is(err, backup.ErrScheduledDeferred) {
			t.Fatalf("scheduled backup bypassed its final eligibility check: %v", err)
		}
		// On volumes without file cloning, the safety copy runs before
		// upgrade turns can wait for an owner-initiated backup.
		if store.UpgradeSnapshotPending(ctx, db) {
			if status := b.databaseUpgrade(); status == nil || status.Step == nil || status.Step.Activity != "snapshot" {
				t.Fatalf("pending safety copy was not visible: %+v", status)
			}
			if err := store.FinishUpgradeSnapshot(ctx, db); err != nil {
				t.Fatal(err)
			}
		}
		end := store.BeginLongRead(db, store.BackupRead)
		if status := b.databaseUpgrade(); status == nil || status.Step == nil || status.Step.Activity != "waiting_backup" {
			end()
			t.Fatalf("upgrade waiting for a backup was not visible: %+v", status)
		}
		end()
		if _, err := backups.Create(ctx); err != nil {
			t.Fatalf("owner backup during upgrade: %v", err)
		}
		count(1)
		if _, err := b.requestMaintenance(ctx, "backup", true); err != nil {
			t.Fatalf("queue manual maintenance backup: %v", err)
		}
		pass()
		count(2)
		// Stay at one active stream in the quietest part of a real
		// maintenance window. Age the last backup instead of waiting
		// for several nights.
		now := time.Now()
		openWindow := func(c *config.Config) error {
			c.Updates.MaintenanceStart = now.Add(-time.Hour).Format("15:04")
			c.Updates.MaintenanceEnd = now.Add(10 * time.Minute).Format("15:04")
			return nil
		}
		if err := cfg.Update(openWindow); err != nil {
			t.Fatal(err)
		}
		playback := &activityPlayback{}
		b.brokerPlayback = playback
		setStreams := func(count int) {
			playback.mu.Lock()
			defer playback.mu.Unlock()
			playback.entries = make(map[string]*core.PlaySession, count)
			for _, id := range []string{"first", "second", "third"}[:count] {
				playback.entries[id] = &core.PlaySession{ID: id, Liveness: core.SessionLivenessPlaying}
			}
		}
		setStreams(1)
		quietest = 1
		if active := b.maintenanceStreams(ctx); active != 1 {
			t.Fatalf("fixture has %d active streams, want 1", active)
		}
		backupDue := func(missed, interval int) {
			t.Helper()
			last := now.AddDate(0, 0, -missed).Add(-24 * time.Hour)
			if _, err := db.ExecContext(ctx, `UPDATE backup_settings SET interval_hours=?,last_run=? WHERE id=1`, interval, last.Unix()); err != nil {
				t.Fatal(err)
			}
		}
		backupDue(3, 24)
		pass()
		count(2)
		if err := store.FinishOnlineUpgrade(ctx, db); err != nil {
			t.Fatal(err)
		}
		tasks, err := b.maintenanceTasks(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, task := range tasks {
			if task.id == "database" && task.due(now, now.AddDate(0, 0, -3), cfg.Read().Updates, 1, 1) {
				t.Fatal("an overdue database check can start during playback")
			}
		}
		// Observe backup admission independently of the other due tasks.
		for _, id := range []string{"retention", "database"} {
			if err := b.saveMaintenance(ctx, id, now, now.Add(time.Hour), "", nil); err != nil {
				t.Fatal(err)
			}
		}
		backupDue(3, 0)
		pass()
		count(2)
		backupDue(2, 24)
		pass()
		count(2)
		if _, err := db.ExecContext(ctx, `UPDATE backup_settings SET retain=2 WHERE id=1`); err != nil {
			t.Fatal(err)
		}
		backups.SetOnAirMedia(backup.OnAirMedia{List: func(ctx context.Context, _ *sql.DB) ([]string, error) {
			// Add a second and then a third viewer before the archive is
			// published, and give the playback guard a poll each time.
			for _, streams := range []int{2, 3} {
				setStreams(streams)
				if streams == 3 {
					if err := cfg.Update(func(c *config.Config) error {
						c.Updates.MaintenanceEnd = now.Add(-time.Minute).Format("15:04")
						return nil
					}); err != nil {
						return nil, err
					}
				}
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-time.After(500 * time.Millisecond):
				}
			}
			return nil, nil
		}})
		for _, initial := range []int{1, 0} {
			setStreams(initial)
			quietest = initial
			prior := count(2)
			backupDue(3, 24)
			pass()
			got := count(2)
			if got[0].Name == prior[0].Name || got[1].Name != prior[0].Name {
				t.Fatalf("overdue backup starting with %d streams did not replace the oldest snapshot", initial)
			}
			settings, err := backups.Settings(ctx)
			if err != nil || settings.LastRun < now.Unix() {
				t.Fatalf("overdue backup did not record success: last run=%d err=%v", settings.LastRun, err)
			}
			if active := b.maintenanceStreams(ctx); active != 3 {
				t.Fatalf("backup finished with %d active streams, want 3", active)
			}
			t.Logf("overdue backup started with %d streams and finished with 3 after the window closed", initial)
			if err := cfg.Update(openWindow); err != nil {
				t.Fatal(err)
			}
			pass()
			if repeat := count(2); repeat[0].Name != got[0].Name {
				t.Fatal("the next poll made another backup")
			}
		}
	})
	if a.databaseIntegrityDeferred(ctx) {
		t.Fatal("check is still deferred after the upgrade")
	}
	res, err := a.checkUpgrade(ctx)
	if err != nil || !res.OK || res.Skipped {
		t.Fatalf("post-upgrade integrity check: %+v, %v", res, err)
	}
}

func TestDatabaseHealthReportsHeldProgress(t *testing.T) {
	if h := (&App{cluster: cluster.NewSolo(cluster.Local{}, nil)}).databaseHealth(); h.Clustered || h.State != "ok" || !h.Reachable {
		t.Fatalf("standalone %+v", h)
	}
	db := store.OpenTest(t)
	avail := store.NewAvailability(nil)
	fm := &fakeMembers{Solo: cluster.NewSolo(cluster.Local{Identity: cluster.Identity{NodeID: "self"}}, nil)}
	a := &App{cluster: fm, dbAvail: avail, state: state.New(db, state.Options{Availability: avail})}
	defer a.state.Close(context.Background())
	if h := a.databaseHealth(); !h.Clustered || h.State != "ok" || h.Held != 0 {
		t.Fatalf("healthy %+v", h)
	}
	avail.Fail(syscall.ECONNREFUSED)
	if err := a.state.Progress(context.Background(), 1, core.MovieKey(1), 10*time.Minute, time.Hour, "playing"); err != nil {
		t.Fatal(err)
	}
	h := a.databaseHealth()
	if h.State != "degraded" || h.Reachable || h.DownSince == nil || h.Held != 1 || len(h.Outboxes) != 1 ||
		!strings.Contains(h.Message, "progress is being held") {
		t.Fatalf("degraded %+v", h)
	}
	avail.OK()
	deadline := time.Now().Add(5 * time.Second)
	for a.databaseHealth().State != "ok" {
		if time.Now().After(deadline) {
			t.Fatalf("never recovered: %+v", a.databaseHealth())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestDatabaseRecheckPreservesFindingsOnFailure(t *testing.T) {
	db := store.OpenTest(t)
	a := &App{db: db, log: quietLog(), cluster: cluster.NewSolo(cluster.Local{}, nil)}
	prior := store.Integrity{Findings: []string{"preserved evidence"}, Checked: time.Now()}
	a.recordIntegrity(prior)
	finished := func() {
		t.Helper()
		if idle := a.background.Idle(); idle != nil {
			<-idle
		}
	}
	check := func() databaseHealth {
		t.Helper()
		v, err := a.checkDatabase(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return v.(databaseHealth)
	}

	// A check that runs (the maintenance task's) is joined, not started again.
	a.integrityChecking.Store(true)
	if h := check(); h.Check == nil || h.Check.State != "running" {
		t.Fatalf("a click during a running check reported %+v", h.Check)
	}
	finished()
	if a.integrity.Load().OK || !a.integrityChecking.Load() {
		t.Fatal("a click during a running check started a second one")
	}
	a.integrityChecking.Store(false)

	// The click answers with the check running, and its result follows.
	if h := check(); h.Check == nil || h.Check.State != "running" {
		t.Fatalf("the started check reported %+v", h.Check)
	}
	finished()
	// PostgreSQL looks after its own files: nothing is read there, and the
	// last result stays.
	reads := store.DialectOf(db) != store.Postgres
	if h := a.databaseHealth(); h.Check != nil || h.Integrity == nil || h.Integrity.OK != reads {
		t.Fatalf("after the check the status is check=%+v integrity=%+v", h.Check, h.Integrity)
	}

	// A check that cannot run keeps the last result and says why.
	a.recordIntegrity(prior)
	db.Close()
	check()
	finished()
	h := a.databaseHealth()
	if h.Integrity == nil || h.Integrity.OK || h.Integrity.Findings[0] != "preserved evidence" {
		t.Fatalf("a check that could not run changed the result to %+v", h.Integrity)
	}
	if h.Check == nil || h.Check.State != "failed" || h.Check.Error == "" {
		t.Fatalf("a check that could not run reported %+v", h.Check)
	}

	// A stopping server starts no check.
	a.background.Close()
	if _, err := a.checkDatabase(context.Background()); err == nil {
		t.Fatal("a check started while the server stops")
	}
	if a.integrityChecking.Load() {
		t.Fatal("a check that never started is still marked running")
	}
}
