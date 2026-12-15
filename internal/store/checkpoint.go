package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/schedule"
)

// walCheckpointInterval is how often a background PASSIVE checkpoint copies
// WAL frames into the database. Short enough that one checkpoint stays a
// small fsync, long enough that an idle server is not rewriting the file
// continuously.
const walCheckpointInterval = time.Second

// Background writers stop adding frames while readers keep an oversized WAL
// from being recycled, even if PASSIVE has already copied all of its pages.
const activeWALLimit = 2 * journalSizeLimit

type checkpointFenceKey struct{}

// Checkpoint copies WAL frames back into the database using PASSIVE only.
// The truncate argument is retained for source compatibility, but no longer
// permits a strong checkpoint on a live pool. An idle InUse snapshot cannot
// fence the next writer, and TRUNCATE may copy/sync for longer than admission
// deadlines even after a successful PASSIVE. Physical reclamation requires the
// separate database-generation lifecycle, not a busy-timeout or idle hint.
// The existing journal_size_limit still bounds retained WAL upon full
// checkpoint plus subsequent writer reuse; it is not a peak-size/I/O bound.
// PostgreSQL owns its own checkpoints; no server CHECKPOINT is issued here.
func Checkpoint(ctx context.Context, db *sql.DB, _ bool) error {
	if db == nil || DialectOf(db) == Postgres {
		return nil
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var mode string
	if err := conn.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
		return err
	}
	if !strings.EqualFold(mode, "wal") {
		return nil
	}
	_, _, _, err = walCheckpoint(ctx, conn, "PASSIVE")
	return err
}

func walCheckpoint(ctx context.Context, conn *sql.Conn, mode string) (busy, logFrames, checkpointed int, err error) {
	var query string
	switch mode {
	case "PASSIVE":
		query = `PRAGMA wal_checkpoint(PASSIVE)`
	case "TRUNCATE":
		// This canonical statement is writer-admitted by writes(). The gate
		// stays held until QueryRow.Scan closes its rows, including busy=1.
		// Admission does not make SQLite checkpoint I/O preemptible.
		query = `PRAGMA wal_checkpoint(TRUNCATE)`
	default:
		return 0, 0, 0, fmt.Errorf("wal checkpoint %s: unknown mode", mode)
	}
	err = conn.QueryRowContext(ctx, query).Scan(&busy, &logFrames, &checkpointed)
	if err != nil {
		err = fmt.Errorf("wal checkpoint %s: %w", mode, err)
	}
	return busy, logFrames, checkpointed, err
}

// ErrCheckpointBusy means SQLite reported that the TRUNCATE checkpoint
// could not finish.
var ErrCheckpointBusy = errors.New("store: WAL truncate checkpoint did not finish")

// CheckpointFull copies every WAL frame into the database file with a
// TRUNCATE checkpoint, waiting up to the connection's busy_timeout for
// readers and writers. Under synchronous=NORMAL, which every pool
// connection uses, SQLite syncs the WAL before the copy and the database
// file after it, so on nil everything committed before the call is in the
// synced database file, frames that came with a restored WAL included.
// A checkpoint that cannot finish returns ErrCheckpointBusy or SQLite's
// error. Rollback-journal databases and PostgreSQL need no checkpoint.
func CheckpointFull(ctx context.Context, db *sql.DB) error {
	if db == nil || DialectOf(db) == Postgres {
		return nil
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	var mode string
	if err := conn.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode); err != nil {
		return err
	}
	if !strings.EqualFold(mode, "wal") {
		return nil
	}
	busy, _, _, err := walCheckpoint(ctx, conn, "TRUNCATE")
	if err != nil {
		return err
	}
	if busy != 0 {
		return ErrCheckpointBusy
	}
	return nil
}

// RunCheckpointer copies frames without writer admission. It reclaims an
// oversized WAL only after a complete copy and a fenced, non-waiting attempt.
// The old idle callback remains for source compatibility. onErr may be nil.
func RunCheckpointer(ctx context.Context, db *sql.DB, _ func() bool, onErr func(error)) {
	if db == nil || DialectOf(db) == Postgres {
		return
	}
	for schedule.Wait(ctx, time.Now, walCheckpointInterval) {
		large, err := walLargerThan(ctx, db, journalSizeLimit)
		if err == nil && large {
			_, err = checkpointLargeWAL(ctx, db)
		} else if err == nil {
			err = Checkpoint(ctx, db, false)
		}
		if err != nil && ctx.Err() == nil && onErr != nil {
			onErr(err)
		}
	}
}

func walLargerThan(ctx context.Context, db *sql.DB, limit int64) (bool, error) {
	path, err := sqlitePath(ctx, db)
	if err != nil || path == "" {
		return false, err
	}
	st, err := os.Stat(path + "-wal")
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil && st.Size() > limit, err
}

// walOverBudget also checks active frames: backfilled pages remain in the WAL
// until readers let it reset. The on-disk allocation may be larger than the
// current WAL, so it is only a fast precheck.
func walOverBudget(ctx context.Context, db *sql.DB, limit int64) (bool, int, error) {
	large, err := walLargerThan(ctx, db, limit)
	if err != nil || !large {
		return false, 0, err
	}
	state, err := checkpointLargeWAL(ctx, db)
	if err != nil {
		return false, 0, err
	}
	if state.busy || int64(state.frames)*state.frameBytes > activeWALLimit {
		return true, state.frames, nil
	}
	return int64(state.pending)*state.frameBytes > limit, state.pending, nil
}

type walProgress struct {
	frames, pending int
	frameBytes      int64
	busy            bool
}

func checkpointLargeWAL(ctx context.Context, db *sql.DB) (walProgress, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return walProgress{}, err
	}
	defer conn.Close()
	var version int64
	if err := conn.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&version); err != nil {
		return walProgress{}, err
	}
	busy, frames, copied, err := walCheckpoint(ctx, conn, "PASSIVE")
	if err != nil {
		return walProgress{}, err
	}
	if busy != 0 || frames < 0 {
		// A concurrent checkpoint owns the WAL. Leave admission decisions
		// to its result on the next poll.
		return walProgress{busy: busy != 0}, nil
	}
	var pageSize int64
	if err := conn.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		return walProgress{}, err
	}
	state := walProgress{frames: frames, pending: frames - copied, frameBytes: pageSize + 24}
	if int64(frames)*state.frameBytes > journalSizeLimit && state.pending == 0 {
		done, err := tryReclaimWAL(ctx, conn, version)
		if done || err != nil {
			return walProgress{}, err
		}
	}
	return state, nil
}

// The fence prevents an in-process writer from appending frames between the
// data-version check and TRUNCATE. SQLite's native busy handler stays off:
// a reader or an external writer wins immediately. PASSIVE did the copying
// before taking this fence, so it never queues a large copy behind writers.
func tryReclaimWAL(ctx context.Context, conn *sql.Conn, version int64) (bool, error) {
	gate := connGate(conn)
	if gate == nil {
		return false, nil
	}
	if _, err := conn.ExecContext(ctx, `PRAGMA busy_timeout=0`); err != nil {
		return false, err
	}
	defer func() {
		if _, err := conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA busy_timeout=10000`); err != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}()
	select {
	case gate.slot <- struct{}{}:
		gate.held()
		defer gate.release()
	default:
		return false, nil
	}
	var current int64
	if err := conn.QueryRowContext(ctx, `PRAGMA data_version`).Scan(&current); err != nil || version != current {
		return false, err
	}
	busy, _, _, err := walCheckpoint(context.WithValue(ctx, checkpointFenceKey{}, gate), conn, "TRUNCATE")
	return err == nil && busy == 0, err
}

// TruncateWAL runs a TRUNCATE checkpoint when the WAL file is larger than
// journalSizeLimit. Readers that never pause keep SQLite from restarting
// the WAL, so its file grows by everything written; a bulk job calls this
// between batches to bound it. It waits at most wait for readers on older
// snapshots (writers wait behind it meanwhile) and reports whether the WAL
// was truncated. PostgreSQL returns at once.
func TruncateWAL(ctx context.Context, db *sql.DB, wait time.Duration) (bool, error) {
	if db == nil || DialectOf(db) == Postgres {
		return false, nil
	}
	var seq int
	var name, path string
	if err := db.QueryRowContext(ctx, `PRAGMA database_list`).Scan(&seq, &name, &path); err != nil || path == "" {
		return false, err
	}
	st, err := os.Stat(path + "-wal")
	if err != nil || st.Size() <= journalSizeLimit {
		return false, nil
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, fmt.Sprintf(`PRAGMA busy_timeout=%d`, wait.Milliseconds())); err != nil {
		return false, err
	}
	defer conn.ExecContext(context.WithoutCancel(ctx), `PRAGMA busy_timeout=10000`)
	busy, _, _, err := walCheckpoint(ctx, conn, "TRUNCATE")
	if err != nil && strings.Contains(err.Error(), "SQLITE_BUSY") {
		return false, nil
	}
	return err == nil && busy == 0, err
}
