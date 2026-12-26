package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"sync"
	"time"
)

// RunUpgradeIO runs on a disposable thread. Returning without unlocking it
// keeps a worker's reduced scheduling priority out of the normal Go pool.
func RunUpgradeIO(work func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		lowerUpgradePriority()
		work()
	}()
	<-done
}

// Only attach the pause hook to the private, short-lived integrity reader.
// A worker owns its OS thread throughout the scan. Normal connections keep
// the original cache with no extra work on their page reads.
var scanThreads sync.Map

func upgradePageCacheWait(purgeable bool) func() {
	if purgeable {
		if wait, ok := scanThreads.Load(upgradeThreadID()); ok {
			return wait.(func())
		}
	}
	return nil
}

type scanWaitKey struct{}

// CheckLimits bounds a whole-file check. It holds one read snapshot from its
// first page to its last, and behind that snapshot the WAL cannot be emptied.
type CheckLimits struct {
	Time time.Duration // 0 is no limit
	// WALGrowth is 0 for no limit, and otherwise more than journalSizeLimit: the
	// server cuts only a WAL larger than that before the next check.
	WALGrowth int64
	// WALWait is how long a check waits for a large WAL to be emptied before it
	// begins.
	WALWait time.Duration
	// Busy pauses the check while it reports true, keeping its place. The time
	// goes on. A check that cannot pause ends instead.
	Busy func() bool
}

// DefaultCheckLimits lets a check read as long as slow disks need: 7.5 GB took
// 10 seconds on an NVMe drive, and a file of 35 GB fits the limit from 5 MB/s.
var DefaultCheckLimits = CheckLimits{Time: 2 * time.Hour, WALGrowth: activeWALLimit, WALWait: 30 * time.Second}

// checkHoldLimit is how long background writers may wait for a check that is
// reading. A regular one must not end every check of a large file, which takes
// minutes. A check that itself waits for the server ends at once.
const checkHoldLimit = 5 * time.Minute

// ErrCheckUnfinished is a check that ended at its limits. It says nothing about
// the database.
var ErrCheckUnfinished = errors.New("the database check did not finish")

// ErrCheckNotBegun is a check that read nothing: the write-ahead log stayed
// large because something else was reading.
var ErrCheckNotBegun = errors.New("the database check could not begin: the write-ahead log has to be emptied first")

// CheckDatabase reads the whole database for damage within limits. A check that
// finds none also settles the one an upgrade left for later. Ended early, by
// its limits (ErrCheckUnfinished) or by ctx, it starts from the first page the
// next time, and its snapshot is released so the WAL can be emptied.
func CheckDatabase(ctx context.Context, db *sql.DB, limits CheckLimits) (Integrity, error) {
	if DialectOf(db) == Postgres {
		return QuickCheck(ctx, db)
	}
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return Integrity{}, err
	}
	scan, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	if limits.Time > 0 {
		var stop context.CancelFunc
		scan, stop = context.WithTimeoutCause(scan, limits.Time, fmt.Errorf("%w within %s", ErrCheckUnfinished, limits.Time))
		defer stop()
	}
	gate := gateOfDB(ctx, db)
	// The WAL that SQLite writes. One that cannot be measured may be
	// growing without bound behind the scan's snapshot, so the scan gives
	// it up as it does for one that grows (measureWAL logs why).
	wal := ""
	var startSize int64
	if strings.EqualFold(mode, "wal") && limits.WALGrowth > 0 {
		var err error
		if wal, err = SQLiteWALFile(ctx, db); err != nil {
			return Integrity{}, err
		}
		if startSize, err = measureWAL(wal); err != nil {
			return Integrity{}, err
		}
		// Behind a large log a check would let it grow from one try to the
		// next. Empty it first, unless another read keeps it.
		until := time.Now().Add(limits.WALWait)
		for startSize > limits.WALGrowth {
			if err := checkpointPass(ctx, db); err != nil {
				return Integrity{}, err
			}
			if startSize, err = measureWAL(wal); err != nil {
				return Integrity{}, err
			}
			if startSize > limits.WALGrowth {
				if !time.Now().Before(until) {
					return Integrity{}, ErrCheckNotBegun
				}
				select {
				case <-ctx.Done():
					return Integrity{}, ctx.Err()
				case <-time.After(walCheckpointInterval):
				}
			}
		}
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		tick := time.NewTicker(250 * time.Millisecond)
		defer tick.Stop()
		// A rollback-journal reader cannot pause with a shared lock held.
		var holding time.Time // since when background writers wait for the WAL
		canPause := strings.EqualFold(mode, "wal") && upgradeThreadID() != 0
		for {
			select {
			case <-scan.Done():
				return
			case <-tick.C:
				waiting := limits.Busy != nil && limits.Busy()
				if gate == nil || !gate.walHolding.Load() {
					holding = time.Time{}
				} else if holding.IsZero() {
					holding = time.Now()
				}
				switch {
				case !holding.IsZero() && (waiting || time.Since(holding) >= checkHoldLimit):
					cancel(fmt.Errorf("%w: background writers were waiting for it", ErrCheckUnfinished))
					return
				case !canPause && waiting:
					cancel(fmt.Errorf("%w: the server was busy", ErrCheckUnfinished))
					return
				}
				if wal != "" {
					if size, err := measureWAL(wal); err != nil || size > startSize+limits.WALGrowth {
						cancel(fmt.Errorf("%w: too much was written meanwhile", ErrCheckUnfinished))
						return
					}
				}
			}
		}
	}()
	var result Integrity
	var err error
	if limits.Busy == nil {
		result, err = QuickCheck(scan, db)
	} else {
		RunUpgradeIO(func() {
			wait := func() {
				for limits.Busy() && scan.Err() == nil {
					select {
					case <-scan.Done():
						return
					case <-time.After(100 * time.Millisecond):
					}
				}
			}
			result, err = QuickCheck(context.WithValue(scan, scanWaitKey{}, wait), db)
		})
	}
	stopped := context.Cause(scan)
	cancel(nil)
	<-done
	if result, err = checkOutcome(result, err, ctx.Err(), stopped); err != nil || !result.OK || result.Skipped {
		return result, err
	}
	if path, err := sqlitePath(ctx, db); err == nil && path != "" {
		finishMigrationScan(path)
		sweepPreMigrate(ctx, db, path, time.Now())
	}
	return result, nil
}

func MigrationScanPending(path string) bool {
	state, err := os.ReadFile(path + PreMigrateSuffix + preMigrateIncomplete)
	return err == nil && string(state) == migrationScanPending
}

// checkOutcome is what a check says that ended with err, and was cut off by its
// caller (ended) or a limit (stopped). Damage is damage, however far it came.
func checkOutcome(result Integrity, err, ended, stopped error) (Integrity, error) {
	switch {
	case len(result.Findings) > 0:
		result.OK = false
		return result, nil
	case ended != nil:
		return result, ended
	case stopped != nil:
		return result, stopped
	}
	return result, err
}

// MigrationScanSince is when the check an upgrade left for later was asked for,
// zero when none is.
func MigrationScanSince(path string) time.Time {
	if st, err := os.Stat(path + PreMigrateSuffix + preMigrateIncomplete); err == nil && MigrationScanPending(path) {
		return st.ModTime()
	}
	return time.Time{}
}
