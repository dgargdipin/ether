package store

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// A check that waits for a busy server keeps its snapshot, and the log grows
// behind it. It ends at its limits all the same, the log is emptied, and the
// next try starts from there: the log does not grow from round to round.
func TestCheckEndsAtItsLimits(t *testing.T) {
	db, gate, path := openHoldDB(t)
	gate.walBudget.Store(1 << 40) // nothing waits for the log here
	ctx := t.Context()
	const growth = journalSizeLimit + 8<<20
	always := func() bool { return true }
	longReads := func() int {
		gate.mu.Lock()
		defer gate.mu.Unlock()
		return len(gate.walLongReads)
	}
	blob := make([]byte, 4_000_000)
	write := func() {
		t.Helper()
		if _, err := db.ExecContext(ctx, `INSERT OR REPLACE INTO hold_rows(id,v) VALUES (1,?)`, blob); err != nil {
			t.Fatal(err)
		}
	}
	for round := range 3 {
		done, reading := make(chan error, 1), make(chan struct{})
		began := sync.OnceFunc(func() { close(reading) })
		go func() {
			defer began()
			_, err := CheckDatabase(ctx, db, CheckLimits{WALGrowth: growth, WALWait: time.Minute, Busy: func() bool { began(); return true }})
			done <- err
		}()
		<-reading
		for written := 0; written < 2*growth; written += len(blob) {
			write() // more than it may grow, whatever the speed
		}
		if err := <-done; !errors.Is(err, ErrCheckUnfinished) || longReads() != 0 {
			t.Fatalf("round %d: %v, %d still reading", round, err, longReads())
		}
		// Only what the running server does.
		if err := checkpointPass(ctx, db); err != nil {
			t.Fatal(err)
		}
		if size, err := WALSize(ctx, db); err != nil || size > journalSizeLimit {
			t.Fatalf("round %d left a log of %d bytes, %v", round, size, err)
		}
	}
	if err := CheckpointFull(ctx, db); err != nil {
		t.Fatal(err)
	}
	// The time goes on while it waits.
	if _, err := CheckDatabase(ctx, db, CheckLimits{Time: time.Millisecond, Busy: always}); !errors.Is(err, ErrCheckUnfinished) {
		t.Fatalf("a check that waits for ever: %v", err)
	}
	// It does not start behind a large log that somebody reads.
	end := pinSnapshot(t, db)
	for written := 0; written < growth+len(blob); written += len(blob) {
		write()
	}
	if _, err := CheckDatabase(ctx, db, CheckLimits{WALGrowth: growth}); !errors.Is(err, ErrCheckNotBegun) {
		t.Fatalf("a check behind a large log: %v", err)
	}
	end()
	if err := CheckpointFull(ctx, db); err != nil {
		t.Fatal(err)
	}
	marker := path + PreMigrateSuffix + preMigrateIncomplete
	if err := os.WriteFile(marker, []byte(migrationScanPending), 0o600); err != nil {
		t.Fatal(err)
	}
	if res, err := CheckDatabase(ctx, db, CheckLimits{WALGrowth: growth}); err != nil || !res.OK || MigrationScanPending(path) {
		t.Fatalf("a quiet check: %+v, %v, still pending %v", res, err, MigrationScanPending(path))
	}
}

// Another long read keeps the log, and returning free pages waits for it. The
// upkeep goes on without the rest, and the next one returns it.
func TestUpkeepDoesNotWaitForAReaderForever(t *testing.T) {
	defer func(d time.Duration) { upkeepSpaceLimit = d }(upkeepSpaceLimit)
	db, _, _ := openHoldDB(t)
	ctx := t.Context()
	for _, q := range []string{
		`INSERT INTO hold_rows(v) WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<6000) SELECT zeroblob(3000) FROM n`,
		`DELETE FROM hold_rows`,
	} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	free := func() (n int64) {
		t.Helper()
		if err := db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	end := pinSnapshot(t, db)
	upkeepSpaceLimit = 50 * time.Millisecond
	if err := Upkeep(ctx, db); err != nil {
		t.Fatal(err)
	}
	if n := free(); n <= vacuumSlackPages {
		t.Fatalf("%d free pages: the reader held nothing up", n)
	}
	end()
	upkeepSpaceLimit = time.Hour
	if err := Upkeep(ctx, db); err != nil {
		t.Fatal(err)
	}
	if n := free(); n > vacuumSlackPages {
		t.Fatalf("%d free pages left after the reader ended", n)
	}
}

// The copy from before an upgrade does not stay for ever because no check
// finishes.
func TestUncheckedCopyRetiresByAge(t *testing.T) {
	db, _, path := openHoldDB(t)
	copyPath, marker := path+PreMigrateSuffix, path+PreMigrateSuffix+preMigrateIncomplete
	for file, text := range map[string]string{copyPath: "copy", marker: migrationScanPending} {
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for _, step := range []struct {
		after time.Duration
		kept  bool
	}{{PreMigrateMaxAge - time.Hour, true}, {PreMigrateMaxAge + time.Hour, false}} {
		RetireUncheckedPreMigrate(context.Background(), db, path, time.Now().Add(step.after))
		if _, err := os.Stat(copyPath); (err == nil) != step.kept || MigrationScanPending(path) != step.kept {
			t.Fatalf("after %v: copy %v, pending %v, want kept=%v", step.after, err, MigrationScanPending(path), step.kept)
		}
	}
	if left, _ := filepath.Glob(copyPath + "*"); len(left) != 0 {
		t.Fatalf("left behind: %v", left)
	}
}

// Damage that a check has reported counts, whatever cut the check off after.
func TestCutOffCheckKeepsItsFindings(t *testing.T) {
	found := Integrity{OK: true, Findings: []string{"wrong page"}}
	for name, tc := range map[string]struct{ err, ended, stopped error }{
		"to its end": {}, "a limit": {context.Canceled, nil, ErrCheckUnfinished}, "the server stops": {context.Canceled, context.Canceled, context.Canceled},
	} {
		if res, err := checkOutcome(found, tc.err, tc.ended, tc.stopped); err != nil || res.OK || len(res.Findings) != 1 {
			t.Errorf("%s: %+v, %v", name, res, err)
		}
		if res, err := checkOutcome(Integrity{OK: true}, tc.err, tc.ended, tc.stopped); (err == nil) != (tc.err == nil) || err == nil && !res.OK {
			t.Errorf("%s, nothing found: %+v, %v", name, res, err)
		}
	}
	// And a damaged file under limits is reported as one without.
	db, err := OpenPath(t.Context(), corruptDatabase(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if res, err := CheckDatabase(t.Context(), db, DefaultCheckLimits); err != nil || res.OK || len(res.Findings) == 0 {
		t.Fatalf("damaged database: %+v, %v", res, err)
	}
}

// A log can keep the size of an earlier use with nothing in it. A running server
// cuts it, or it would hold background writers and checks up again and again.
func TestLargeLogWithoutFramesIsCut(t *testing.T) {
	db, gate, path := openHoldDB(t)
	ctx := t.Context()
	fill := func() {
		t.Helper()
		if err := CheckpointFull(ctx, db); err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path+"-wal", journalSizeLimit+(8<<20)); err != nil {
			t.Fatal(err)
		}
	}
	size := func() int64 {
		t.Helper()
		n, err := WALSize(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	fill()
	if err := checkpointPass(ctx, db); err != nil || size() != 0 {
		t.Fatalf("the checkpointer left %d bytes, %v", size(), err)
	}
	fill()
	waiting, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	if err := WaitWALBudget(waiting, db); err != nil || gate.walHolding.Load() || size() != 0 {
		t.Fatalf("a background writer: %v, held %v, %d bytes left", err, gate.walHolding.Load(), size())
	}
	fill()
	if res, err := CheckDatabase(ctx, db, CheckLimits{WALGrowth: 1 << 20, WALWait: 30 * time.Second}); err != nil || !res.OK {
		t.Fatalf("a check: %+v, %v", res, err)
	}
}
