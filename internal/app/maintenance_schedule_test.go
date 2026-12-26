package app

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestManualDatabaseMaintenanceWaitsForIntegrityCheck(t *testing.T) {
	ctx := t.Context()
	cfg, err := config.Open(t.TempDir())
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
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a := &App{db: db, cfg: cfg, log: quietLog(), cluster: cluster.NewSolo(cluster.Local{}, nil)}
	defer a.background.Close()
	a.maintenance.wake = make(chan struct{}, 1)
	now := time.Now().Truncate(time.Second)
	if err := a.saveMaintenance(ctx, "retention", now, now.Add(time.Hour), "", nil); err != nil {
		t.Fatal(err)
	}
	var vaultRuns int
	a.vaultCompact = func(context.Context) error { vaultRuns++; return nil }
	a.integrityChecking.Store(true)
	if _, err := a.requestMaintenance(ctx, "database", true); err != nil {
		t.Fatal(err)
	}
	task := maintenanceTask{"database", 24 * time.Hour, false, a.maintainDatabase}
	queued := a.maintenance.request
	// Exercise the race where the check takes its slot after the scheduler
	// selected database maintenance.
	if err := a.performMaintenance(ctx, now, task, maintenanceRow{ID: task.id}, queued, 0); err != nil {
		t.Fatal(err)
	}
	databaseRow := func() maintenanceRow {
		t.Helper()
		rows, err := a.maintenanceRows(ctx, []maintenanceTask{task}, now)
		if err != nil {
			t.Fatal(err)
		}
		return rows[0]
	}
	quietest := 0
	if err := a.maintenancePass(ctx, &quietest); err != nil || vaultRuns != 1 {
		t.Fatalf("scheduled maintenance while the check runs: vault runs=%d, err=%v", vaultRuns, err)
	}
	if row := databaseRow(); !row.Queued || row.Running || row.LastRun != nil || row.Failure != "" || a.maintenance.request != queued {
		t.Fatalf("database task should still be waiting: %+v", row)
	}
	a.integrityChecking.Store(false)
	if err := a.maintenancePass(ctx, &quietest); err != nil {
		t.Fatal(err)
	}
	if row := databaseRow(); row.Queued || row.Running || row.LastRun == nil || row.Failure != "" || a.maintenance.request != nil {
		t.Fatalf("database task should have completed: %+v", row)
	}
}

func TestMaintenanceSchedule(t *testing.T) {
	now := time.Date(2026, 12, 3, 17, 0, 0, 0, time.Local)
	due := now
	cfg := config.Updates{}
	task := maintenanceTask{id: "retention"}
	check := func(active, fewest int, light, want bool) {
		t.Helper()
		task.allowBusy = light
		if got := task.due(now, due, cfg, active, fewest); got != want {
			t.Errorf("at %s with %d streams, light=%v: admitted=%v, want %v", now, active, light, got, want)
		}
	}
	check(0, 0, false, false)
	now = nextMaintenanceOpening(now, cfg)
	if now.Hour() != 3 || now.Day() != 4 {
		t.Fatalf("next opening = %s", now)
	}
	check(1, 1, false, false)
	check(1, 1, true, false)
	check(0, 0, false, true)
	now = now.Add(3 * time.Hour)
	check(0, 0, true, false)
	now = now.AddDate(0, 0, 3).Add(-10 * time.Minute)
	check(2, 1, true, false)
	check(1, 1, true, true)
	check(1, 1, false, false)
	now = now.Add(10 * time.Minute)
	check(1, 1, true, false)

	cfg.MaintenanceStart, cfg.MaintenanceEnd = "00:00", "00:00"
	task.id = "backup"
	due = now.AddDate(0, 0, -3).Add(time.Second)
	check(1, 1, true, false)
	due = due.Add(-time.Second)
	check(1, 1, true, true)
	task.id = "retention"
	check(1, 1, true, false)
}

func TestFirstQuietCollectionPassKeepsOnlyInMemorySchedule(t *testing.T) {
	ctx := t.Context()
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer cfg.Close()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	task := maintenanceTask{id: collectionRefreshTask, interval: 15 * time.Minute, run: func(context.Context) error {
		return errNothingDue
	}}
	now := time.Date(2026, 12, 3, 17, 0, 0, 0, time.Local)
	for range 2 {
		a := &App{db: db, cfg: cfg}
		rows, err := a.maintenanceRows(ctx, []maintenanceTask{task}, now)
		if err != nil || len(rows) != 1 || rows[0].LastRun != nil {
			t.Fatalf("startup maintenance rows = %+v, %v", rows, err)
		}
		if err := a.performMaintenance(ctx, now, task, rows[0], nil, 0); err != nil {
			t.Fatal(err)
		}
		rows, err = a.maintenanceRows(ctx, []maintenanceTask{task}, now)
		if want := now.Add(task.interval); err != nil || len(rows) != 1 || !rows[0].due.Equal(want) {
			t.Fatalf("quiet collection pass did not schedule %s: %+v, %v", want, rows, err)
		}
	}
	var count int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM maintenance_task WHERE id=?`, task.id).Scan(&count); err != nil || count != 0 {
		t.Fatalf("quiet collection passes stored %d schedule rows, %v", count, err)
	}
}

func TestMaintenanceOvernight(t *testing.T) {
	cfg := config.Updates{MaintenanceStart: "23:00", MaintenanceEnd: "02:00"}
	now := time.Date(2026, 12, 3, 22, 59, 0, 0, time.UTC)
	opening := nextMaintenanceOpening(now, cfg)
	if want := now.Add(time.Minute); !opening.Equal(want) {
		t.Fatalf("opening = %s, want %s", opening, want)
	}
	task := maintenanceTask{id: "database"}
	if !task.due(opening.Add(2*time.Hour), now, cfg, 0, 0) {
		t.Fatal("a window can span midnight")
	}
	if task.due(opening.Add(3*time.Hour), now, cfg, 0, 0) {
		t.Fatal("window end is exclusive")
	}
}

func TestCollectionRefreshDueOutsideMaintenance(t *testing.T) {
	cfg := config.Updates{MaintenanceStart: "03:00", MaintenanceEnd: "06:00"}
	due := time.Date(2026, 12, 3, 6, 35, 0, 0, time.Local)
	collections := maintenanceTask{id: collectionRefreshTask}
	if collections.due(due.Add(-time.Minute), due, cfg, 1, 1) {
		t.Fatal("collection refresh admitted before it was due")
	}
	if !collections.due(due, due, cfg, 1, 1) {
		t.Fatal("collection refresh should run when due, even outside the window")
	}
	for _, id := range []string{"retention", "database", "backup"} {
		task := maintenanceTask{id: id}
		if task.due(due, due, cfg, 0, 0) {
			t.Errorf("%s admitted outside the window", id)
		}
	}
}
