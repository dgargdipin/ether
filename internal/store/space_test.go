package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/livestat"
	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

func TestUpgradeSpaceCheckpointRequiresThePhysicalMainFileToShrink(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := sql.Open("sqlite", sqliteFileURI(path))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `PRAGMA auto_vacuum=INCREMENTAL; PRAGMA journal_mode=WAL;
		PRAGMA user_version=39; CREATE TABLE kept(id INTEGER PRIMARY KEY); INSERT INTO kept VALUES(1);
		CREATE TABLE abandoned(payload BLOB);
		INSERT INTO abandoned VALUES(zeroblob(65536)); DROP TABLE abandoned;`); err != nil {
		_ = db.Close()
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	want, err := livestat.Size(path)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a VFS that copied all WAL frames but retained the tail.
	// Only extend a stopped, disposable file, never an open SQLite file.
	if err := os.Truncate(path, want+4*4096); err != nil {
		t.Fatal(err)
	}
	db, err = sql.Open("sqlite", sqliteFileURI(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if complete, err := CheckpointUpgradeSpace(ctx, db, path); err != nil || complete {
		t.Fatalf("oversized main file marked complete=%v, err=%v", complete, err)
	}
	if err := retrySQLiteMainFileTruncation(ctx, db, 1); err != nil {
		t.Fatal(err)
	}
	if complete, err := CheckpointUpgradeSpace(ctx, db, path); err != nil || !complete {
		var busy, log, copied int
		_ = db.QueryRowContext(ctx, `PRAGMA wal_checkpoint(NOOP)`).Scan(&busy, &log, &copied)
		var pages, free int64
		_ = db.QueryRowContext(ctx, `SELECT page_count,freelist_count FROM pragma_page_count(),pragma_freelist_count()`).Scan(&pages, &free)
		size, _ := livestat.Size(path)
		wal, _ := os.ReadFile(path + "-wal")
		var walPages uint32
		if len(wal) >= 40 {
			walPages = binary.BigEndian.Uint32(wal[36:40])
		}
		t.Fatalf("reissued checkpoint complete=%v err=%v physical=%d expected=%d pages=%d freelist=%d WAL busy=%d log=%d copied=%d commitPages=%d",
			complete, err, size, want, pages, free, busy, log, copied, walPages)
	}
	var version, rows int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil || version != 39 {
		t.Fatalf("version after reissuing the checkpoint = %d, err=%v", version, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM kept`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("live rows after reissuing the checkpoint = %d, err=%v", rows, err)
	}
	if after, err := livestat.Size(path); err != nil || after >= want {
		t.Fatalf("physical size = %d, want less than %d, err=%v", after, want, err)
	} else {
		t.Logf("physical file shrank from %d to %d bytes after another incremental step", want+4*4096, after)
	}
}

func TestCompactSpaceBudgetForLargeDatabase(t *testing.T) {
	// Most of the file is free, as an upgrade leaves it. Only the 6 GB in use
	// are copied.
	const size, used = 31 << 30, 6 << 30
	const oneCopy = used + 256<<20
	for _, tc := range []struct {
		name                string
		shared, incremental bool
		diskFree, tempFree  int64
		wantDisk, wantTemp  int64
		wantBlocked         string
	}{
		{
			name: "shared volume cannot fund both copies", shared: true,
			diskFree: 12 << 30, tempFree: 12 << 30, wantDisk: 2 * oneCopy, wantBlocked: "disk",
		},
		{
			name: "shared volume can fund both copies", shared: true,
			diskFree: 2 * oneCopy, tempFree: 2 * oneCopy, wantDisk: 2 * oneCopy,
		},
		{
			name: "lower shared volume measurement is one byte short", shared: true,
			diskFree: 2 * oneCopy, tempFree: 2*oneCopy - 1, wantDisk: 2 * oneCopy, wantBlocked: "disk",
		},
		{
			name:     "separate volumes fund one copy each",
			diskFree: oneCopy, tempFree: oneCopy, wantDisk: oneCopy, wantTemp: oneCopy,
		},
		{
			name:     "separate temp volume is short",
			diskFree: 2 * oneCopy, tempFree: oneCopy - 1, wantDisk: oneCopy, wantTemp: oneCopy, wantBlocked: "temp",
		},
		{
			name:     "database volume is short",
			diskFree: oneCopy - 1, tempFree: 2 * oneCopy, wantDisk: oneCopy, wantTemp: oneCopy, wantBlocked: "disk",
		},
		{
			name: "once converted compaction stays unnecessary", shared: true, incremental: true,
			diskFree: 2 * oneCopy, tempFree: 2 * oneCopy, wantDisk: 2 * oneCopy, wantBlocked: "incremental",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := CompactPlan{
				DatabaseBytes: size, ReclaimableBytes: size - used, Incremental: tc.incremental,
				DiskFreeBytes: tc.diskFree, TempFreeBytes: tc.tempFree,
			}
			plan.checkSpace(tc.shared)
			if plan.NeedBytes != tc.wantDisk || plan.TempNeedBytes != tc.wantTemp ||
				plan.Blocked != tc.wantBlocked || plan.Ready != (tc.wantBlocked == "") {
				t.Fatalf("plan %+v, want disk=%d temp=%d blocked=%q", plan, tc.wantDisk, tc.wantTemp, tc.wantBlocked)
			}
		})
	}
}

func TestPlanCompactMeasuresSelectedSQLiteVolume(t *testing.T) {
	dbDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", sqliteFileURI(filepath.Join(dbDir, "ether.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE keep(id INTEGER PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	tempDir, err := compactTempDir("")
	if err != nil {
		t.Fatal(err)
	}
	probeErr := errors.New("volume probe failed")
	for _, tc := range []struct {
		name, failed      string
		shared, wantReady bool
	}{
		{name: "distinct volumes", wantReady: true},
		{name: "shared volume", shared: true},
		{name: "database measurement error", failed: "database volume"},
		{name: "temp measurement error", failed: "temporary volume"},
		{name: "identity error with successful measurements", failed: "compare SQLite"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var measured []string
			usage := func(dir string) (int64, int64, error) {
				measured = append(measured, dir)
				if len(measured) == 1 && tc.failed == "database volume" || len(measured) == 2 && tc.failed == "temporary volume" {
					return 0, 0, probeErr
				}
				return 1 << 30, 400 << 20, nil
			}
			var compared bool
			identity := func(disk, temp string) (bool, error) {
				compared = true
				if disk != dbDir || temp != tempDir {
					t.Fatalf("compared %q and %q, want %q and %q", disk, temp, dbDir, tempDir)
				}
				if tc.failed == "compare SQLite" {
					return false, probeErr
				}
				return tc.shared, nil
			}
			plan, err := planCompact(t.Context(), db, usage, identity)
			if tc.failed == "" {
				if err != nil || plan.Ready != tc.wantReady || tc.shared && plan.Blocked != "disk" {
					t.Fatalf("plan %+v, err %v, want ready=%v", plan, err, tc.wantReady)
				}
			} else if !errors.Is(err, probeErr) || !strings.Contains(err.Error(), tc.failed) || plan.Ready {
				t.Fatalf("plan %+v, err %v, want %s error and no admission", plan, err, tc.failed)
			}
			wantMeasured := []string{dbDir, tempDir}
			if tc.failed == "database volume" {
				wantMeasured = wantMeasured[:1]
			}
			if !slices.Equal(measured, wantMeasured) || compared != (tc.failed == "" || tc.failed == "compare SQLite") {
				t.Fatalf("measured %v, want %v, compared=%v", measured, wantMeasured, compared)
			}
		})
	}
}

// Open a disposable database via the same public C API the driver uses.
// Its file control supplies the VFS answer without accessing driver internals.
func sqliteVFSTempFilename(t *testing.T, dbPath string) func() string {
	t.Helper()
	tls := libc.NewTLS()
	t.Cleanup(tls.Close)
	path, err := libc.CString(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer libc.Xfree(tls, path)
	out := libc.Xcalloc(tls, 1, 8)
	if out == 0 {
		t.Fatal("allocate SQLite output pointer")
	}
	t.Cleanup(func() { libc.Xfree(tls, out) })
	rc := sqlite3.Xsqlite3_open_v2(tls, path, out, sqlite3.SQLITE_OPEN_READWRITE|sqlite3.SQLITE_OPEN_CREATE, 0)
	handle := libc.AtomicLoadPUintptr(out)
	if handle != 0 {
		t.Cleanup(func() { sqlite3.Xsqlite3_close_v2(tls, handle) })
	}
	if rc != sqlite3.SQLITE_OK {
		t.Fatalf("SQLite open %q returned %d", dbPath, rc)
	}
	return func() string {
		t.Helper()
		libc.AtomicStorePUintptr(out, 0)
		rc := sqlite3.Xsqlite3_file_control(tls, handle, 0, sqlite3.SQLITE_FCNTL_TEMPFILENAME, out)
		name := libc.AtomicLoadPUintptr(out)
		if name != 0 {
			defer sqlite3.Xsqlite3_free(tls, name)
		}
		if rc != sqlite3.SQLITE_OK || name == 0 {
			t.Fatalf("SQLite temp filename returned %d", rc)
		}
		return libc.GoString(name)
	}
}

// A database created before incremental vacuum converts once, when asked, and then
// hands freed pages back to the filesystem, keeping its rows.
func TestConvertAutoVacuumThenReleaseFreePages(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "ether.db")
	old, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.ExecContext(ctx, `CREATE TABLE space_test_t(id INTEGER PRIMARY KEY, v BLOB); WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<4000) INSERT INTO space_test_t SELECT i, randomblob(4000) FROM n`); err != nil {
		t.Fatal(err)
	}
	old.Close()

	db, err := OpenPath(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	pragma := func(name string) int64 {
		var v int64
		if err := db.QueryRowContext(ctx, `PRAGMA `+name).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	if pragma("auto_vacuum") != 0 {
		t.Fatal("an existing database must not convert on an ordinary open")
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM space_test_t WHERE id>3500`); err != nil {
		t.Fatal(err)
	}
	legacyPages := pragma("page_count")
	if freed, err := ReleaseFreePages(ctx, db); err != nil || freed != 0 || pragma("page_count") != legacyPages {
		t.Fatalf("legacy release returned %d pages, err %v", freed, err)
	}
	plan, err := Compact(ctx, db)
	if err != nil || !plan.Incremental || plan.Ready {
		t.Fatalf("compact: %+v %v", plan, err)
	}
	if _, err := Compact(ctx, db); !errors.Is(err, ErrCompactBlocked) {
		t.Fatalf("second compact: %v", err)
	}
	if pragma("auto_vacuum") != autoVacuumIncremental {
		t.Fatalf("auto_vacuum = %d after conversion", pragma("auto_vacuum"))
	}
	if after := pragma("page_count"); after >= legacyPages {
		t.Fatalf("legacy conversion did not shrink the database: %d to %d pages", legacyPages, after)
	}
	if _, err := db.ExecContext(ctx, `DELETE FROM space_test_t WHERE id>1000`); err != nil {
		t.Fatal(err)
	}
	before := pragma("page_count")
	n, err := ReleaseFreePages(ctx, db)
	if err != nil || n == 0 {
		t.Fatalf("released %d pages, err %v", n, err)
	}
	if free := pragma("freelist_count"); free > vacuumSlackPages {
		t.Fatalf("freelist %d after release", free)
	}
	if after := pragma("page_count"); after > before-n { // pointer-map pages go too
		t.Fatalf("page_count %d -> %d, released %d", before, after, n)
	}
	var rows int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM space_test_t`).Scan(&rows); err != nil || rows != 1000 {
		t.Fatalf("rows %d err %v", rows, err)
	}
}

func TestUpgradeSpaceCheckpointRearmsWithoutFreePages(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "ether.db")
	db, err := sql.Open("sqlite", sqliteFileURI(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `PRAGMA auto_vacuum=INCREMENTAL; PRAGMA journal_mode=WAL;
		CREATE TABLE kept(id INTEGER PRIMARY KEY); INSERT INTO kept VALUES(17);`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	want, err := livestat.Size(path)
	if err != nil {
		t.Fatal(err)
	}
	// Model the physical tail a Windows mapping left behind. The logical
	// database and its schema are fully checkpointed with no free pages.
	if err := os.Truncate(path, want+4*4096); err != nil {
		t.Fatal(err)
	}
	db, err = sql.Open("sqlite", sqliteFileURI(path))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := CheckpointFull(ctx, db); err != nil {
		t.Fatal(err)
	}
	if size, err := livestat.Size(path); err != nil || size == want {
		t.Fatalf("a checkpoint unexpectedly removed the oversized tail: size=%d err=%v", size, err)
	}
	var free int64
	if err := db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free); err != nil || free != 0 {
		t.Fatalf("fixture must have zero free pages: pages=%d err=%v", free, err)
	}

	if err := retrySQLiteMainFileTruncation(ctx, db, free); err != nil {
		t.Fatal(err)
	}
	if complete, err := CheckpointUpgradeSpace(ctx, db, path); err != nil || !complete {
		t.Fatalf("zero-free-page checkpoint: complete=%v err=%v", complete, err)
	}
	if size, err := livestat.Size(path); err != nil || size != want {
		t.Fatalf("reclaimed main file: size=%d want=%d err=%v", size, want, err)
	}
	var id, scratchTables int64
	if err := db.QueryRowContext(ctx, `SELECT id FROM kept`).Scan(&id); err != nil || id != 17 {
		t.Fatalf("the original row changed: id=%d err=%v", id, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE name='__ether_upgrade_reclaim_page'`).Scan(&scratchTables); err != nil || scratchTables != 0 {
		t.Fatalf("scratch page left a schema object: tables=%d err=%v", scratchTables, err)
	}
	if err := db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free); err != nil || free != 0 {
		t.Fatalf("scratch page left free pages: pages=%d err=%v", free, err)
	}
	t.Logf("checkpoint shrank %d to %d bytes with zero free pages and no other writes", want+4*4096, want)
}

func TestUpgradeSpaceThrottlesScratchRearms(t *testing.T) {
	var gate writeGate
	now := time.Now()
	if !gate.allowUpgradeScratch(now) {
		t.Fatal("the first scratch attempt must be immediate")
	}
	if gate.allowUpgradeScratch(now.Add(walCheckpointInterval)) ||
		gate.allowUpgradeScratch(now.Add(onlineRetryCap-time.Nanosecond)) {
		t.Fatal("the scratch transaction retried before the maintenance interval")
	}
	if !gate.allowUpgradeScratch(now.Add(onlineRetryCap)) {
		t.Fatal("the scratch transaction could not retry at the interval boundary")
	}
}
