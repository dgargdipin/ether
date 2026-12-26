package app

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/livestat"
	"github.com/braedonsaunders/ether/internal/perfharness"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestQuietSQLiteUpgradeFinishesTableCopyBeforeIntegrityCheck(t *testing.T) {
	dir := t.TempDir()
	opts := serverStoreOptions(false)
	opts.DataDir, opts.Logger = dir, quietLog()
	ctx := store.WithMigrationCeiling(t.Context(), map[string]int{catalog.TitleIndexMigration: 1})
	db, _, err := store.OpenWith(ctx, opts)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `INSERT INTO auth_users(username,title,is_owner,active,origin,created_at,updated_at)
		VALUES('fixture-owner','Fixture Owner',1,1,'local',1,1)`); err != nil {
		t.Fatal(err)
	}
	viewers, err := perfharness.MintCredentials(ctx, db, 1)
	if err != nil {
		t.Fatal(err)
	}
	const titles = 12003
	// Their year is known: the job that looks it up would write every title
	// while the copy runs, and the copy follows each write.
	if _, err := db.ExecContext(ctx, `WITH RECURSIVE rows(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM rows WHERE n<?)
		INSERT INTO catalog_titles(key,type,title,imdb,tvdb,year_source)
		SELECT n,'movie','Quiet upgrade title '||n,printf('tt%010d',n),n,'tmdb' FROM rows`, titles); err != nil {
		t.Fatal(err)
	}
	// Leave enough free pages to survive allocations made by the index copy.
	// This makes physical reclamation observable in the main file.
	if _, err := db.ExecContext(ctx, `CREATE TABLE free_pages_fixture(payload BLOB);
		WITH RECURSIVE rows(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM rows WHERE n<8192)
		INSERT INTO free_pages_fixture SELECT zeroblob(4096) FROM rows;
		DROP TABLE free_pages_fixture;`); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckpointFull(ctx, db); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	configurePerfScale(t, dir, true, nil)
	withoutInternet(t)

	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		copyStarted := make(chan struct{})
		finishCopyTurn := make(chan struct{})
		releaseCopyTurn := sync.OnceFunc(func() { close(finishCopyTurn) })
		var firstCopy sync.Once
		restore := store.HoldIndexBuilds(func(ctx context.Context, name string) {
			if name != "catalog_titles_swap" {
				return
			}
			firstCopy.Do(func() {
				close(copyStarted)
				select {
				case <-ctx.Done():
				case <-finishCopyTurn:
				}
			})
		})
		defer restore()
		s := startIdleServerPrepared(t, dir, viewers[0], func(a *App) {
			store.SwapEveryTable(ctx, a.db)
		})
		defer s.stop()
		defer releaseCopyTurn()
		a := s.a
		checkPath := filepath.Join(dir, "ether.db")
		beforeBytes, err := livestat.Size(checkPath)
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-copyStarted:
		case <-time.After(90 * time.Second):
			t.Fatalf("the title indexes never reached a real catalog_titles copy turn: %+v; %s",
				store.OnlineUpgrade(ctx, a.db), s.log.String())
		}
		before := store.OnlineUpgrade(ctx, a.db)
		if !before.Pending() || !store.MigrationScanPending(checkPath) {
			t.Fatalf("fixture needs both a pending online copy and a pending scan: %+v", before)
		}

		// Let this actual copy turn commit and keep the following turn out
		// of the writer. Backup uses a separate read during the upgrade.
		releaseBackground := sync.OnceFunc(store.HoldBackgroundWriters(ctx, a.db))
		defer releaseBackground()
		releaseCopyTurn()
		synctest.Wait()
		var copied int
		if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles_swap`).Scan(&copied); err != nil ||
			copied <= 0 || copied >= titles {
			state := queryLines(t, a.db, `SELECT cursor,copied FROM catalog_titles_swap_state`)
			t.Fatalf("expected a partial table copy, got %d of %d (%s): %v", copied, titles, state, err)
		}
		if snapshot, err := a.backups.Create(ctx); err != nil || snapshot.Name == "" {
			t.Fatalf("requested backup during the copy: snapshot %q, err %v", snapshot.Name, err)
		}

		// A quiet beta 9 opened its automatic snapshot after 30 seconds
		// even with this upgrade pending. The retry marker must still be
		// present after that interval, which also detects a fast completed
		// check that we never observed running.
		time.Sleep(35 * time.Second)
		if got := store.OnlineUpgrade(ctx, a.db); !got.Pending() || got.Done != before.Done {
			t.Fatalf("the held table copy unexpectedly advanced: initial %+v, now %+v", before, got)
		}
		if a.integrityChecking.Load() || a.integrity.Load() != nil || !store.MigrationScanPending(checkPath) {
			t.Fatal("automatic integrity checking ran before the copy completed")
		}
		if !a.upgradeSpacePending.Load() {
			t.Fatal("space cleanup ceased being due during the table copy")
		}
		releaseBackground()

		deadline := time.Now().Add(90 * time.Second)
		for time.Now().Before(deadline) {
			upgrade := store.OnlineUpgrade(ctx, a.db)
			if !upgrade.Pending() && upgrade.Done > before.Done {
				if a.integrityChecking.Load() || a.integrity.Load() != nil ||
					!store.MigrationScanPending(checkPath) {
					t.Fatal("integrity checking preceded completed upgrade steps")
				}
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		final := store.OnlineUpgrade(ctx, a.db)
		if final.Pending() || final.Done != final.Steps || final.Done <= before.Done {
			t.Fatalf("catalogue upgrade did not complete: initial %+v, final %+v", before, final)
		}

		deadline = time.Now().Add(45 * time.Second)
		for a.upgradeSpacePending.Load() && time.Now().Before(deadline) {
			if a.integrityChecking.Load() || a.integrity.Load() != nil {
				t.Fatal("integrity checking started before space cleanup completed")
			}
			time.Sleep(100 * time.Millisecond)
		}
		afterBytes, err := livestat.Size(checkPath)
		if err != nil || a.upgradeSpacePending.Load() || beforeBytes-afterBytes < 4<<20 {
			t.Fatalf("cleanup did not shrink the main file before checking: before=%d after=%d pending=%v err=%v",
				beforeBytes, afterBytes, a.upgradeSpacePending.Load(), err)
		}
		t.Logf("main file before integrity check shrank from %d to %d bytes", beforeBytes, afterBytes)
		if a.integrity.Load() != nil || a.integrityChecking.Load() {
			t.Fatal("quiet integrity check did not wait for the space cleanup")
		}
		deadline = time.Now().Add(45 * time.Second)
		for a.integrity.Load() == nil && time.Now().Before(deadline) {
			time.Sleep(time.Second)
		}
		if result := a.integrity.Load(); result == nil || !result.OK || store.MigrationScanPending(checkPath) {
			t.Fatalf("automatic integrity check did not finish cleanly after upgrade: %+v", result)
		}
		var count, matchingIndexes int
		if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles WHERE tvdb=key`).Scan(&count); err != nil || count != titles {
			t.Errorf("copied catalogue rows=%d, want %d: %v", count, titles, err)
		}
		if err := a.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_master
			WHERE name IN ('catalog_titles_children','catalog_titles_released')`).Scan(&matchingIndexes); err != nil ||
			matchingIndexes != 2 {
			t.Errorf("title indexes=%d, want 2: %v", matchingIndexes, err)
		}
		t.Logf("catalog_titles copy held at %d/%d rows, completed steps advanced %d→%d before a clean check",
			copied, titles, before.Done, final.Done)
	})
}
