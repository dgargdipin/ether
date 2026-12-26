package app

import (
	"bytes"
	"database/sql"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/backup"
	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/livestat"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestScheduledBackupYieldsToUpgradeSpaceReturn(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	db, err := store.Open(ctx, dir)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	cfg, err := config.Open(dir)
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
	backups := backup.New(db, cfg.Path(), filepath.Join(dir, "backups"), 7)
	a := &App{opts: Options{DataDir: dir}, db: db, cfg: cfg, backups: backups, log: quietLog(), cluster: cluster.NewSolo(cluster.Local{}, nil)}
	a.maintenance.wake = make(chan struct{}, 1)
	now := time.Now()
	if err := a.saveMaintenance(ctx, "retention", now, now.Add(time.Hour), "", nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "ether.db")
	marker := path + upgradeSpaceSuffix
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	a.prepareUpgradeSpace(ctx, path)
	if store.OnlineUpgrade(ctx, db).Pending() || !a.upgradeSpacePending.Load() {
		t.Fatal("fixture must have only space return pending")
	}
	resetDue := func() {
		t.Helper()
		if _, err := db.ExecContext(ctx, `UPDATE backup_settings SET last_run=0 WHERE id=1`); err != nil {
			t.Fatal(err)
		}
		if err := a.saveMaintenance(ctx, "backup", time.Time{}, now.Add(-time.Hour), "", nil); err != nil {
			t.Fatal(err)
		}
	}
	quietest := 0
	pass := func(want int) {
		t.Helper()
		if err := a.maintenancePass(store.MaintenanceWrite(ctx), &quietest); err != nil {
			t.Fatal(err)
		}
		snapshots, err := backups.List()
		if err != nil || len(snapshots) != want {
			t.Fatalf("backups = %d, want %d: %v", len(snapshots), want, err)
		}
	}
	pass(0)
	if _, err := a.requestMaintenance(ctx, "backup", true); err != nil {
		t.Fatal(err)
	}
	pass(1)
	resetDue()
	stale := now.Add(-24 * time.Hour)
	if err := os.Chtimes(marker, stale, stale); err != nil {
		t.Fatal(err)
	}
	pass(2)
	resetDue()
	if err := os.Chtimes(marker, now, now); err != nil {
		t.Fatal(err)
	}
	pass(2)
	if err := a.releaseUpgradeSpace(ctx, path); err != nil || a.upgradeSpacePending.Load() {
		t.Fatalf("space return did not finish: %v", err)
	}
	if err := a.saveMaintenance(ctx, "database", now, now.Add(time.Hour), "", nil); err != nil {
		t.Fatal(err)
	}
	pass(3)
}

func TestLegacyUpgradeLeavesSpaceReusableUntilConversion(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `CREATE TABLE abandoned(payload BLOB);
		INSERT INTO abandoned VALUES(zeroblob(32768)); DROP TABLE abandoned;`); err != nil {
		t.Fatal(err)
	}
	marker := path + upgradeSpaceSuffix
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := livestat.Size(path)
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	a := &App{db: db, log: slog.New(slog.NewTextHandler(&log, nil))}
	a.prepareUpgradeSpace(ctx, path)
	if !a.upgradeSpacePending.Load() {
		t.Fatal("the retained marker did not schedule space cleanup")
	}
	if err := a.releaseUpgradeSpace(ctx, path); err != nil {
		t.Fatal(err)
	}
	if a.upgradeSpacePending.Load() {
		t.Fatal("legacy pages waiting for routine conversion blocked the integrity check")
	}
	if after, err := livestat.Size(path); err != nil || after != before {
		t.Fatalf("legacy file changed size from %d to %d (%v)", before, after, err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("legacy marker disappeared: %v", err)
	}
	if strings.Contains(log.String(), "returned free space") {
		t.Fatalf("legacy cleanup falsely reported freeing space: %s", log.String())
	}
}
