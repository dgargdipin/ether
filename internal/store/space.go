package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"time"

	"github.com/braedonsaunders/ether/internal/datafs"
)

// SQLite space policy.
//
// Deleted rows leave free pages that SQLite reuses for later writes, but the
// file never shrinks on its own (auto_vacuum NONE). Retention prunes and
// moved-out data can free hundreds of megabytes at once, so every database
// runs with auto_vacuum=INCREMENTAL and the daily Maintain returns free
// pages beyond a small reuse slack with PRAGMA incremental_vacuum, in short
// steps. New databases get INCREMENTAL from the DSN (it must be set before
// the first table exists, and it also makes VACUUM INTO copies, so backups
// and pre-migrate snapshots, incremental). An existing NONE database needs
// one whole-file rewrite before it can return pages incrementally. Ether
// performs that conversion during idle maintenance or on an owner's request.
//
// Measured with the modernc driver on a laptop SSD (2026-11-07):
//   - converting VACUUM: 1.05 GB in 9.5 s + 1.5 s checkpoint, 2.9 GB in 99 s + 34 s.
//     The WAL grows to the database size and the temp copy is a second
//     database size, so conversion needs about twice the database free.
//     With temp_store=MEMORY the temp copy is in RAM (2.66 GB RSS for the
//     1.05 GB database), so the conversion switches the connection to FILE.
//   - incremental_vacuum: 512-page steps hold the write lock ≤19 ms on 2.9 GB;
//     167 MB returned in 1 s; 335 MB of freed blob pages in 2.8 s at 2048 pages.
//   - pointer-map overhead of INCREMENTAL: 307 pages (0.12%) on 1.05 GB.
//
// PostgreSQL reuses dead tuples through autovacuum. Retention deletes there
// run in PruneBatch-row transactions so autovacuum keeps up; Ether never runs
// VACUUM FULL, which locks tables.
const (
	SQLiteAutoVacuumNone  = 0
	autoVacuumIncremental = 2
	// vacuumStepPages is one incremental_vacuum write transaction.
	vacuumStepPages = 512
	// vacuumSlackPages free pages are kept for reuse instead of being
	// returned and allocated again (8 MB at the default 4 KB page).
	vacuumSlackPages = 2048
	// vacuumStepPause lets queued writers run between steps. A step that
	// took longer is followed by a pause as long as itself: on a slow disk
	// the steps are what everything else waits for.
	vacuumStepPause = 5 * time.Millisecond
)

// SQLiteAutoVacuum reports how an SQLite database releases unused pages.
func SQLiteAutoVacuum(ctx context.Context, db *sql.DB) (int, error) {
	var mode int
	err := db.QueryRowContext(ctx, `PRAGMA auto_vacuum`).Scan(&mode)
	return mode, err
}

// ReleaseFreePages returns free pages beyond vacuumSlackPages to the
// filesystem in vacuumStepPages steps and reports how many it returned. A
// database still in auto_vacuum NONE (not converted yet) returns none.
// PostgreSQL does nothing.
func ReleaseFreePages(ctx context.Context, db *sql.DB) (int64, error) {
	if db == nil || DialectOf(db) == Postgres {
		return 0, nil
	}
	if mode, err := SQLiteAutoVacuum(ctx, db); err != nil || mode != autoVacuumIncremental {
		return 0, err
	}
	var released int64
	for {
		var free int64
		if err := db.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&free); err != nil {
			return released, err
		}
		if free <= vacuumSlackPages {
			return released, nil
		}
		step := min(free-vacuumSlackPages, vacuumStepPages)
		// incremental_vacuum returns no rows but must be stepped to run;
		// Exec steps it to completion in one write transaction.
		began := time.Now()
		if _, err := db.ExecContext(ctx, fmt.Sprintf(`PRAGMA incremental_vacuum(%d)`, step)); err != nil {
			return released, fmt.Errorf("incremental vacuum: %w", err)
		}
		released += step
		select {
		case <-ctx.Done():
			return released, ctx.Err()
		case <-time.After(max(vacuumStepPause, time.Since(began))):
		}
		if err := WaitWALBudget(ctx, db); err != nil {
			return released, err
		}
	}
}

// compactSecondsPerGB estimates a compaction on an idle machine: measured
// 11 s for 1.05 GB and 133 s for 2.9 GB (VACUUM plus checkpoint), rounded
// up. Writers wait for the VACUUM part, about three quarters of it.
const compactSecondsPerGB = 46

// CompactPlan is what compacting the database would take, for the owner
// to decide before starting it.
type CompactPlan struct {
	// Supported is false on PostgreSQL, which needs no compaction.
	Supported bool `json:"supported"`
	// Incremental means the database already returns free space daily;
	// compacting it again is not offered.
	Incremental bool `json:"incremental"`
	// DatabaseBytes is the file size; ReclaimableBytes its free pages now.
	DatabaseBytes    int64 `json:"databaseBytes"`
	ReclaimableBytes int64 `json:"reclaimableBytes"`
	// NeedBytes must be free on the database's volume. On a separate temp
	// volume, TempNeedBytes is what VACUUM's working copy also requires.
	NeedBytes       int64 `json:"needBytes"`
	DiskFreeBytes   int64 `json:"diskFreeBytes"`
	TempNeedBytes   int64 `json:"tempNeedBytes"`
	TempFreeBytes   int64 `json:"tempFreeBytes"`
	EstimateSeconds int64 `json:"estimateSeconds"`
	// Ready is whether Compact would start; Blocked says why not:
	// "incremental", "disk" or "temp".
	Ready   bool   `json:"ready"`
	Blocked string `json:"blocked,omitempty"`
}

// ErrCompactBlocked is returned by Compact when its plan is not ready.
var ErrCompactBlocked = errors.New("store: database compaction cannot start")
var ErrCompactForeground = errors.New("store: automatic database compaction yielded to a foreground writer")

// PlanCompact reports what Compact would cost on db.
func PlanCompact(ctx context.Context, db *sql.DB) (CompactPlan, error) {
	return planCompact(ctx, db, datafs.Usage, datafs.SameVolumeChecked)
}

func planCompact(ctx context.Context, db *sql.DB, usage func(string) (int64, int64, error), sameVolume func(string, string) (bool, error)) (CompactPlan, error) {
	if db == nil || DialectOf(db) == Postgres {
		return CompactPlan{}, nil
	}
	p := CompactPlan{Supported: true}
	path, err := sqlitePath(ctx, db)
	if err != nil || path == "" {
		return p, err
	}
	var mode, pageSize, pages, free int64
	for q, v := range map[string]*int64{`PRAGMA auto_vacuum`: &mode, `PRAGMA page_size`: &pageSize, `PRAGMA page_count`: &pages, `PRAGMA freelist_count`: &free} {
		if err := db.QueryRowContext(ctx, q).Scan(v); err != nil {
			return p, err
		}
	}
	// The size SQLite holds, not the file's: right after a compaction the
	// file shrinks only once the WAL is checkpointed in full.
	size := pages * pageSize
	p.Incremental = mode == autoVacuumIncremental
	p.DatabaseBytes, p.ReclaimableBytes = size, free*pageSize
	p.EstimateSeconds = max(5, (size*compactSecondsPerGB+(1<<30)-1)>>30)
	diskDir := filepath.Dir(path)
	if _, p.DiskFreeBytes, err = usage(diskDir); err != nil {
		return p, fmt.Errorf("measure SQLite database volume %q: %w", diskDir, err)
	}
	var configuredTemp sql.NullString
	if err := db.QueryRowContext(ctx, `PRAGMA temp_store_directory`).Scan(&configuredTemp); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return p, err
	}
	tempDir, err := compactTempDir(configuredTemp.String)
	if err != nil {
		return p, err
	}
	if _, p.TempFreeBytes, err = usage(tempDir); err != nil {
		return p, fmt.Errorf("measure SQLite temporary volume %q: %w", tempDir, err)
	}
	shared, err := sameVolume(diskDir, tempDir)
	if err != nil {
		return p, fmt.Errorf("compare SQLite database and temporary volumes: %w", err)
	}
	p.checkSpace(shared)
	return p, nil
}

// checkSpace asks for room for what VACUUM writes: a scratch copy and the WAL,
// each the size of the pages in use. Free pages are not copied. They can be
// most of a file that an upgrade has emptied.
func (p *CompactPlan) checkSpace(sharedVolume bool) {
	copyBytes := p.DatabaseBytes - min(p.ReclaimableBytes, p.DatabaseBytes) + 256<<20
	p.NeedBytes, p.TempNeedBytes = copyBytes, copyBytes
	if sharedVolume {
		// The scratch copy and the WAL coexist during the copy-back.
		// Count their needs against one pool of free space.
		p.NeedBytes += p.TempNeedBytes
		p.TempNeedBytes = 0
		p.DiskFreeBytes = min(p.DiskFreeBytes, p.TempFreeBytes)
	}
	switch {
	case p.Incremental:
		p.Blocked = "incremental"
	case p.DiskFreeBytes < p.NeedBytes:
		p.Blocked = "disk"
	case p.TempFreeBytes < p.TempNeedBytes:
		p.Blocked = "temp"
	default:
		p.Ready = true
	}
}

// Compact rewrites the database once with VACUUM, switching it to
// auto_vacuum=INCREMENTAL so daily maintenance returns free space from then
// on. It runs during maintenance or on an owner's request when PlanCompact
// is ready. Readers keep reading the last committed state
// throughout (WAL). This process's writers queue on the write gate while
// the VACUUM runs (not its checkpoint), for up to twice the estimate plus
// a minute; a write still waiting then fails as contention. Measured on the
// 1.05 GB lab copy with 4 readers and 2 writers: VACUUM 15.5 s; reads p99
// 2.6 ms, max 100 ms; all 60 writes succeeded, the longest after 15.5 s.
// Before the gate pause, 6 of 186 writes failed on busy_timeout.
func Compact(ctx context.Context, db *sql.DB) (CompactPlan, error) {
	return compact(ctx, db, false)
}

// CompactWhenIdle permits a foreground writer, such as a sign-in, to
// interrupt the automatic rewrite. A manual compaction keeps its writer turn.
func CompactWhenIdle(ctx context.Context, db *sql.DB) (CompactPlan, error) {
	return compact(ctx, db, true)
}

func compact(ctx context.Context, db *sql.DB, idle bool) (CompactPlan, error) {
	p, err := PlanCompact(ctx, db)
	if err != nil {
		return p, err
	}
	if !p.Ready {
		return p, fmt.Errorf("%w: %s", ErrCompactBlocked, p.Blocked)
	}
	// Writers queue for the estimate twice over plus a minute (a loaded
	// machine ran 6x slower than idle), then fail as before.
	until := time.Now().Add(2*time.Duration(p.EstimateSeconds)*time.Second + time.Minute)
	if err := vacuumIncremental(ctx, db, until, idle); err != nil {
		return p, err
	}
	return PlanCompact(ctx, db)
}

func sqlitePath(ctx context.Context, db *sql.DB) (string, error) {
	var seq int
	var name, path string
	err := db.QueryRowContext(ctx, `PRAGMA database_list`).Scan(&seq, &name, &path)
	return path, err
}

func vacuumIncremental(ctx context.Context, db *sql.DB, until time.Time, idle bool) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	gate := connGate(conn)
	// VACUUM builds its copy in a temp database; on this connection that is
	// RAM (temp_store=MEMORY) unless switched to a file first.
	if _, err := conn.ExecContext(ctx, `PRAGMA temp_store=FILE`); err != nil {
		return err
	}
	// Changing temp_store dropped the TEMP schema, and the commit work's
	// queue tables with it. The checkout has its connection now.
	_ = conn.Raw(func(dc any) error {
		if sc, ok := dc.(*stmtConn); ok && sc.sqliteConn != nil {
			sc.dropSession()
		}
		return nil
	})
	defer func() {
		_, _ = conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA temp_store=MEMORY`)
		// Changing temp_store drops TEMP triggers. Reinstall them before
		// this connection serves another caller.
		_ = conn.Raw(func(dc any) error {
			if sc, ok := dc.(*stmtConn); ok && sc.sqliteConn != nil {
				sc.dropSession()
			}
			return nil
		})
	}()
	if _, err := conn.ExecContext(ctx, `PRAGMA auto_vacuum=INCREMENTAL`); err != nil {
		return err
	}
	// SQLite holds its write lock for the whole VACUUM. Holding this
	// process's write gate too makes Ether's own writers queue on it until
	// the VACUUM ends (up to until) instead of failing on busy_timeout.
	vacuumCtx := ctx
	var foreground func()
	if idle {
		cancelCtx, cancel := context.WithCancelCause(ctx)
		defer cancel(nil)
		vacuumCtx = cancelCtx
		foreground = func() { cancel(ErrCompactForeground) }
	}
	resume := func() {}
	if gate != nil {
		if resume, err = gate.pause(ctx, until, foreground); err != nil {
			return err
		}
	}
	start := time.Now()
	_, err = conn.ExecContext(vacuumCtx, `VACUUM`)
	resume()
	if err != nil {
		if errors.Is(context.Cause(vacuumCtx), ErrCompactForeground) {
			return ErrCompactForeground
		}
		return err
	}
	vacuumed := time.Now()
	// The VACUUM went through the WAL. Copy it back with a PASSIVE
	// checkpoint, which writers do not wait on (TRUNCATE holds them off
	// while it runs: 34 s for 1 GB); the background checkpointer truncates
	// the WAL at its next idle moment.
	_, _, _, err = walCheckpoint(ctx, conn, "PASSIVE")
	storeLog().Info("store: database compacted", "vacuum", vacuumed.Sub(start).Round(time.Millisecond), "checkpoint", time.Since(vacuumed).Round(time.Millisecond), "err", err)
	return err
}
