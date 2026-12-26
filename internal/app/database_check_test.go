package app

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/store"
)

func checkApp(t *testing.T) *App {
	t.Helper()
	cfg, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cfg.Close() })
	if err := cfg.Update(func(c *config.Config) error {
		c.Updates.MaintenanceStart, c.Updates.MaintenanceEnd = "00:00", "00:00"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	db, err := store.Open(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	a := &App{db: db, cfg: cfg, log: quietLog(), cluster: cluster.NewSolo(cluster.Local{}, nil), opts: Options{DataDir: dir}}
	t.Cleanup(a.background.Close)
	a.maintenance.wake = make(chan struct{}, 1)
	return a
}

// The check after an upgrade can wait for a quiet server for hours. Run now
// ends it, and the task's own check settles that one too.
func TestMaintenanceEndsAWaitingCheck(t *testing.T) {
	a := checkApp(t)
	run := a.startCheckRun(t.Context())
	ended := make(chan struct{})
	go func() {
		<-run.ctx.Done()
		run.end()
		close(ended)
	}()
	if _, err := a.requestMaintenance(t.Context(), "database", true); err != nil {
		t.Fatal(err)
	}
	quietest := 0
	if err := a.maintenancePass(t.Context(), &quietest); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ended:
	default:
		t.Fatal("maintenance did not end the check")
	}
	rows, err := a.maintenanceRows(t.Context(), []maintenanceTask{{id: "database", interval: 24 * time.Hour}}, time.Now())
	if err != nil || rows[0].LastRun == nil || rows[0].Queued || rows[0].Failure != "" {
		t.Fatalf("maintenance after ending the check: %+v, %v", rows, err)
	}
	if res := a.integrity.Load(); res == nil || !res.OK || a.integrityChecking.Load() {
		t.Fatalf("the task's own check: %+v, still checking %v", res, a.integrityChecking.Load())
	}
}

// A check that never finishes says so, keeps the last result, does not fail the
// maintenance around it, and rests after three nights until the owner asks.
func TestUnfinishedCheckRestsAfterThreeNights(t *testing.T) {
	a := checkApp(t)
	ctx := t.Context()
	if err := a.maintainDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	last := a.integrity.Load()
	a.checkLimits = store.CheckLimits{Time: time.Nanosecond}
	for night := 1; night <= 3; night++ {
		if !a.checkDue(ctx, time.Now().Add(checkRetry)) {
			t.Fatalf("night %d: the check already rests", night)
		}
		h := a.checkHistory(ctx)
		h.last = h.last.Add(-checkRetry)
		a.saveCheckHistory(ctx, h)
		for range 2 { // the second run of a night does not try again
			if err := a.maintainDatabase(ctx); err != nil {
				t.Fatal(err)
			}
		}
		if h := a.checkHistory(ctx); h.tries != night {
			t.Fatalf("night %d counted %d tries", night, h.tries)
		}
		if state := a.databaseCheckState(); state == nil || state.State != "failed" || a.integrity.Load() != last {
			t.Fatalf("night %d: state %+v, result %+v", night, state, a.integrity.Load())
		}
	}
	if a.checkDue(ctx, time.Now().Add(365*24*time.Hour)) {
		t.Fatal("the check does not rest after three nights")
	}
	a.checkLimits = store.CheckLimits{}
	run := a.startCheckRun(context.WithoutCancel(ctx))
	a.runDatabaseCheck(run)
	if state := a.databaseCheckState(); state != nil || a.integrity.Load() == last || !a.checkDue(ctx, time.Now()) {
		t.Fatalf("after the owner's check: %+v, due %v", state, a.checkDue(ctx, time.Now()))
	}
}

// Maintenance checks in place of a check it ended, whatever the last night's try
// says, and the ended one is not a try.
func TestMaintenanceMakesUpForTheCheckItEnds(t *testing.T) {
	defer func(d time.Duration) { checkCounts = d }(checkCounts)
	checkCounts = 0
	a := checkApp(t)
	ctx := t.Context()
	a.saveCheckHistory(ctx, checkHistory{tries: 1, last: time.Now()})
	run := a.startCheckRun(ctx)
	reading := make(chan struct{})
	go func() {
		defer run.end()
		a.checkLimits = store.CheckLimits{Time: time.Hour}
		var once sync.Once
		_, _ = a.runCheck(run.ctx, func() bool { once.Do(func() { close(reading) }); return true })
		a.checkLimits = store.CheckLimits{}
	}()
	<-reading
	if err := a.maintainDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	if res := a.integrity.Load(); res == nil || !res.OK || a.checkHistory(ctx).tries != 0 {
		t.Fatalf("after maintenance: %+v, %+v", res, a.checkHistory(ctx))
	}
}

// A check that rests begins again with the next upgrade, and one that could not
// begin does not count.
func TestUpgradeWakesARestingCheck(t *testing.T) {
	a := checkApp(t)
	ctx := t.Context()
	a.saveCheckHistory(ctx, checkHistory{tries: checkTries, last: time.Now().Add(-time.Hour)})
	if a.checkDue(ctx, time.Now().Add(checkRetry)) {
		t.Fatal("the check does not rest")
	}
	marker := a.databasePath() + store.PreMigrateSuffix + ".incomplete"
	if err := os.WriteFile(marker, []byte("awaiting full integrity check\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !a.checkDue(ctx, time.Now()) {
		t.Fatal("the check for a new upgrade rests")
	}
	a.checkLimits = store.CheckLimits{WALGrowth: 1}
	if err := a.maintainDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	if h := a.checkHistory(ctx); h.tries != 0 || a.integrity.Load() != nil {
		t.Fatalf("a check that never began: %+v, result %+v", h, a.integrity.Load())
	}
	a.checkLimits = store.CheckLimits{}
	if err := a.maintainDatabase(ctx); err != nil || a.integrity.Load() == nil {
		t.Fatalf("the next one: %+v, %v", a.integrity.Load(), err)
	}
}
