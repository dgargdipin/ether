package app

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

func TestMaintenanceSchedule(t *testing.T) {
	now := time.Date(2026, 12, 3, 17, 0, 0, 0, time.Local)
	due := now
	cfg := config.Updates{}
	check := func(active, fewest int, light, want bool) {
		t.Helper()
		if got := maintenanceDue(now, due, cfg, active, fewest, light); got != want {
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
}

func TestMaintenanceOvernight(t *testing.T) {
	cfg := config.Updates{MaintenanceStart: "23:00", MaintenanceEnd: "02:00"}
	now := time.Date(2026, 12, 3, 22, 59, 0, 0, time.UTC)
	opening := nextMaintenanceOpening(now, cfg)
	if want := now.Add(time.Minute); !opening.Equal(want) {
		t.Fatalf("opening = %s, want %s", opening, want)
	}
	if !maintenanceDue(opening.Add(2*time.Hour), now, cfg, 0, 0, false) {
		t.Fatal("a window can span midnight")
	}
	if maintenanceDue(opening.Add(3*time.Hour), now, cfg, 0, 0, false) {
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
