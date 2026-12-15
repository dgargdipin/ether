package store

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/debuggate"
)

// SQLite has one writer. Left to SQLite, connections that want to write at
// the same moment poll the lock with growing sleeps (up to 100 ms each), so
// a waiter can sleep well past the moment the lock came free, and a burst of
// writers starves whoever arrived first. writeGate makes this process's
// connections to one database file take turns in Go instead: a writer waits
// on a channel and runs as soon as the previous one finishes. Reads never
// wait on it. Another process writing the same file is still handled by
// SQLite's busy_timeout.
type writeGate struct {
	slot chan struct{}
	// bg is the admission slots for background chunk writers (see
	// BackgroundWrite). Nil on a gate built without them: no limit.
	bg chan struct{}
	// pausedUntil, while a maintenance rewrite holds the gate (pause),
	// is how long a writer waits for it instead of writeGateWait.
	pausedUntil time.Time
	// maintRefs counts maintenance holds (MaintenanceHold, migration):
	// startup work that writes through the gate itself in many steps.
	// While any hold is active, other writers queue until maintUntil
	// instead of failing at writeGateWait. Unlike pausedUntil it is not
	// cleared by a holder's release, only when the last hold ends.
	maintRefs   int
	maintUntil  time.Time
	mu          sync.Mutex
	holder      string
	started     time.Time
	watchdog    *time.Timer
	ioErrors    int64
	lastIOError *sqliteIOError
}

// queueWaitLocked is how long a new writer waits for the gate: the plain
// busy wait, or until a pause/maintenance deadline when one runs longer.
func (g *writeGate) queueWaitLocked() time.Duration {
	wait := max(writeGateWait, time.Until(g.pausedUntil))
	if g.maintRefs > 0 {
		wait = max(wait, time.Until(g.maintUntil))
	}
	return wait
}

// queueRemainingLocked is how much longer a writer whose wait just
// elapsed keeps queueing because a pause or maintenance hold is still
// running; zero once neither deadline is in the future.
func (g *writeGate) queueRemainingLocked() time.Duration {
	rem := time.Until(g.pausedUntil)
	if g.maintRefs > 0 {
		rem = max(rem, time.Until(g.maintUntil))
	}
	return rem
}

func (g *writeGate) beginMaintenance(until time.Time) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.maintRefs++
	if until.After(g.maintUntil) {
		g.maintUntil = until
	}
	g.mu.Unlock()
}

func (g *writeGate) extendMaintenance(until time.Time) {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.maintRefs > 0 && until.After(g.maintUntil) {
		g.maintUntil = until
	}
	g.mu.Unlock()
}

func (g *writeGate) endMaintenance() {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.maintRefs--
	if g.maintRefs <= 0 {
		g.maintRefs, g.maintUntil = 0, time.Time{}
	}
	g.mu.Unlock()
}

// writeGateWait matches busy_timeout: a writer that waits longer fails the
// way SQLite would have.
const writeGateWait = 10 * time.Second

var errWriteGateTimeout = errors.New("database is locked (waited 10s for this process's other writer)")

// IsWriteContention recognises writer contention and deadlines for callers
// whose operation is already scoped to a write.
func IsWriteContention(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || IsDatabaseWriteContention(err)
}

var errWriterWait = errors.New("waiting for a database writer")

// IsDatabaseWriteContention requires evidence from the database boundary.
// A bare deadline may come from an unrelated operation, such as a provider read.
func IsDatabaseWriteContention(err error) bool {
	if err == nil {
		return false
	}
	if err == errWriterWait {
		return true
	}
	switch e := err.(type) {
	case interface{ Unwrap() []error }:
		// The gate attaches its original deadline as a second cause.
		if slices.Contains(e.Unwrap(), errWriterWait) {
			return true
		}
		for _, cause := range e.Unwrap() {
			if !IsDatabaseWriteContention(cause) {
				return false
			}
		}
		return true
	case interface{ Unwrap() error }:
		return errors.Is(err, errWriterWait) || IsDatabaseWriteContention(e.Unwrap())
	}
	msg := err.Error()
	return err == errWriteGateTimeout || strings.Contains(msg, "database is locked") || strings.Contains(msg, "SQLITE_BUSY") || strings.Contains(msg, "SQLITE_LOCKED")
}

func writerWaitError(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w: %w", errWriterWait, err)
	}
	return err
}

var (
	gatesMu sync.Mutex
	gates   = map[string]*writeGate{}
)

// gateFor returns the gate shared by every connection to the database a
// DSN names. In-memory databases are private to their connection and
// ungated.
func gateFor(dsn string) *writeGate {
	path, params, _ := strings.Cut(dsn, "?")
	if uri, ok := strings.CutPrefix(path, "file:"); ok {
		options, _ := url.ParseQuery(params)
		if options.Get("mode") == "memory" {
			return nil
		}
		// SQLite decodes the path in a file URI and accepts localhost.
		if strings.HasPrefix(uri, "//localhost/") {
			uri = strings.TrimPrefix(uri, "//localhost")
		}
		if decoded, err := url.PathUnescape(uri); err == nil {
			uri = decoded
		}
		path = uri
	}
	if path == "" || path == ":memory:" {
		return nil
	}
	if abs, err := filepath.Abs(filepath.FromSlash(path)); err == nil {
		path = abs
	}
	gatesMu.Lock()
	defer gatesMu.Unlock()
	g := gates[path]
	if g == nil {
		g = &writeGate{slot: make(chan struct{}, 1), bg: make(chan struct{}, backgroundWriters)}
		gates[path] = g
	}
	return g
}

// backgroundWriters is how many background chunk writers may queue at the
// write gate at once. The gate is first come, first served, so a foreground
// write (playback progress, play queue) waits for every writer queued ahead
// of it; with this limit at most this many background chunks, plus the one
// running, are ever ahead of it.
const backgroundWriters = 2

// SQLiteWAL reports whether readers and a write transaction can run in parallel.
func SQLiteWAL(ctx context.Context, db *sql.DB) (bool, error) {
	if db == nil || DialectOf(db) != SQLite {
		return false, nil
	}
	var mode string
	err := db.QueryRowContext(ctx, `PRAGMA journal_mode`).Scan(&mode)
	return strings.EqualFold(mode, "wal"), err
}

// BackgroundWrite admits a background batch writer (a chunked catalogue or
// plugin-item transaction) to queue at db's write gate. Call it before
// BeginTx and call the returned func once the transaction has ended.
// Foreground writers do not call it. On PostgreSQL and in-memory databases
// it admits at once.
func BackgroundWrite(ctx context.Context, db *sql.DB) (release func(), err error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	g := gateOfDB(ctx, db)
	if g == nil || g.bg == nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return func() {}, nil
	}
	if err := g.admitBackground(ctx); err != nil {
		return nil, err
	}
	var once sync.Once
	return func() { once.Do(g.endBackground) }, nil
}

func (g *writeGate) admitBackground(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case g.bg <- struct{}{}:
		return nil
	default:
	}
	if finish := trackQueryWait(ctx, backgroundAdmission); finish != nil {
		defer finish()
	}
	select {
	case g.bg <- struct{}{}:
		return nil
	case <-ctx.Done():
		return writerWaitError(ctx.Err())
	}
}

func (g *writeGate) endBackground() { <-g.bg }

type noSQLiteWriterWaitKey struct{}

// WithoutSQLiteWriterWait makes this context fail immediately when this
// process already holds the SQLite writer gate. PostgreSQL is unaffected.
func WithoutSQLiteWriterWait(ctx context.Context) context.Context {
	return context.WithValue(ctx, noSQLiteWriterWaitKey{}, true)
}

func (g *writeGate) acquire(ctx context.Context) error {
	start := time.Now()
	select {
	case g.slot <- struct{}{}:
		g.held()
		return nil
	default:
	}
	if ctx.Value(noSQLiteWriterWaitKey{}) != nil {
		return errWriterWait
	}
	if finish := trackQueryWait(ctx, writerGate); finish != nil {
		defer finish()
	}
	g.mu.Lock()
	prior, priorStart := g.holder, g.started
	wait := g.queueWaitLocked()
	g.mu.Unlock()
	t := time.NewTimer(wait)
	defer t.Stop()
	for {
		select {
		case g.slot <- struct{}{}:
			g.held()
			wait := time.Since(start)
			args := []any{"wait", wait}
			if prior != "" && !priorStart.IsZero() {
				args = append(args, "holder_at_start", prior, "holder_age_at_start", max(0, start.Sub(priorStart)))
			}
			if wait >= time.Second {
				storeLog().Warn("sqlite writer waited", args...)
			} else if wait >= 20*time.Millisecond {
				if debuggate.Enabled(ctx, slog.Default()) {
					storeLog().DebugContext(ctx, "sqlite writer waited", args...)
				} else {
					storeLog().DebugContext(ctx, "sqlite writer waited", "wait", wait)
				}
			}
			return nil
		case <-ctx.Done():
			g.logHolder(time.Since(start))
			return writerWaitError(ctx.Err())
		case <-t.C:
			g.mu.Lock()
			rem := g.queueRemainingLocked()
			g.mu.Unlock()
			if rem > 0 {
				t.Reset(rem)
				continue
			}
			g.logHolder(time.Since(start))
			return errWriteGateTimeout
		}
	}
}

// pause takes the gate for a whole-database rewrite (Compact) that SQLite
// runs under its own write lock: this process's writers then queue on the
// gate, in order, for up to until, instead of failing on busy_timeout
// after 10 s. release ends the pause.
func (g *writeGate) pause(ctx context.Context, until time.Time) (release func(), err error) {
	select {
	case g.slot <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	g.held()
	g.mu.Lock()
	g.pausedUntil = until
	g.mu.Unlock()
	return func() {
		g.mu.Lock()
		g.pausedUntil = time.Time{}
		g.mu.Unlock()
		g.release()
	}, nil
}

func (g *writeGate) held() {
	var pcs [32]uintptr
	n := runtime.Callers(3, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	label := "unknown"
	for {
		frame, more := frames.Next()
		if strings.Contains(frame.Function, "/ether/internal/") && !strings.Contains(frame.Function, "/ether/internal/store.") {
			label = frame.Function
			break
		}
		if !more {
			break
		}
	}
	// runtime.Stack identifies the acquiring goroutine. Keep its call
	// frames as a fallback if database/sql hands rollback to another goroutine.
	var header [128]byte
	nHeader := runtime.Stack(header[:], false)
	id, _, _ := bytes.Cut(header[:nHeader], []byte(" ["))
	started := time.Now()
	g.mu.Lock()
	g.holder, g.started = label, started
	g.watchdog = time.AfterFunc(writerStallThreshold, func() {
		g.logStall(label, started, string(id), pcs[:n])
	})
	g.mu.Unlock()
}

const writerStallThreshold = 30 * time.Second

func (g *writeGate) logStall(holder string, started time.Time, goroutine string, callers []uintptr) {
	g.mu.Lock()
	active := !started.IsZero() && g.started == started
	g.mu.Unlock()
	if !active {
		return
	}
	duration := time.Since(started)
	var stack string
	for size := 64 << 10; size <= 4<<20; size *= 2 {
		buf := make([]byte, size)
		n := runtime.Stack(buf, true)
		for _, trace := range bytes.Split(buf[:n], []byte("\n\n")) {
			if bytes.HasPrefix(trace, []byte(goroutine+" [")) {
				stack = string(trace)
				break
			}
		}
		if stack != "" || n < size {
			break
		}
	}
	var acquired strings.Builder
	frames := runtime.CallersFrames(callers)
	for {
		frame, more := frames.Next()
		acquired.WriteString(frame.Function + "\n\t" + frame.File + ":" + strconv.Itoa(frame.Line) + "\n")
		if !more {
			break
		}
	}
	storeLog().Warn("sqlite writer stalled", "holder", holder, "duration", duration, "stack", stack, "acquired_at", acquired.String())
}

func (g *writeGate) logHolder(wait time.Duration) {
	if wait < time.Second {
		return
	}
	g.mu.Lock()
	label, started := g.holder, g.started
	g.mu.Unlock()
	if !started.IsZero() {
		storeLog().Warn("sqlite writer blocked", "wait", wait, "holder", label, "held", time.Since(started))
	}
}

// extendHeld lets a known long maintenance transaction (CreateIndexAnalyzed,
// analyzeFull) that already holds the gate keep in-process writers queued up
// to until, subject to each caller's own context deadline, instead of failing
// at writeGateWait (10 s). release clears pausedUntil when the holder finishes.
func (g *writeGate) extendHeld(until time.Time) {
	if g == nil {
		return
	}
	g.mu.Lock()
	if until.After(g.pausedUntil) {
		g.pausedUntil = until
	}
	g.mu.Unlock()
}

func (g *writeGate) release() {
	g.mu.Lock()
	label, started := g.holder, g.started
	if g.watchdog != nil {
		g.watchdog.Stop()
		g.watchdog = nil
	}
	g.holder, g.started = "", time.Time{}
	g.pausedUntil = time.Time{}
	g.mu.Unlock()
	<-g.slot
	if started.IsZero() {
		return
	}
	elapsed := time.Since(started)
	writeGateHolds.add(elapsed)
	if elapsed >= time.Second {
		storeLog().Warn("sqlite writer held", "holder", label, "duration", elapsed)
	} else if elapsed >= 50*time.Millisecond && debuggate.Enabled(context.Background(), slog.Default()) {
		storeLog().Debug("sqlite writer held", "holder", label, "duration", elapsed)
	}
}

// WriteGateHolds is how often and how long this process's SQLite writers
// held the write gate, for benchmarks (etherperf syncbench). Buckets count
// holds under 1, 5, 20, 100 and 1000 ms and over.
type WriteGateHolds struct {
	Holds   int64
	Held    time.Duration
	Max     time.Duration
	Buckets [6]int64
}

var writeGateHolds gateHoldStats

type gateHoldStats struct {
	mu sync.Mutex
	s  WriteGateHolds
}

var gateHoldBounds = [5]time.Duration{time.Millisecond, 5 * time.Millisecond, 20 * time.Millisecond, 100 * time.Millisecond, time.Second}

func (g *gateHoldStats) add(d time.Duration) {
	b := len(gateHoldBounds)
	for i, bound := range gateHoldBounds {
		if d < bound {
			b = i
			break
		}
	}
	g.mu.Lock()
	g.s.Holds++
	g.s.Held += d
	g.s.Max = max(g.s.Max, d)
	g.s.Buckets[b]++
	g.mu.Unlock()
}

// ResetWriteGateHolds starts the counts again.
func ResetWriteGateHolds() {
	writeGateHolds.mu.Lock()
	writeGateHolds.s = WriteGateHolds{}
	writeGateHolds.mu.Unlock()
}

// ReadWriteGateHolds returns the write-gate holds since the last reset.
func ReadWriteGateHolds() WriteGateHolds {
	writeGateHolds.mu.Lock()
	defer writeGateHolds.mu.Unlock()
	return writeGateHolds.s
}

// writes reports whether SQL takes SQLite's writer gate.
func writes(query string) bool {
	return classifySQL(query, false)&sqliteWriter != 0
}

// gatedTx releases the gate when its transaction ends.
type gatedTx struct {
	driver.Tx
	conn *stmtConn
}

func (t gatedTx) Commit() error {
	defer t.conn.endTx()
	return t.conn.gate.observeIO(t.Tx.Commit())
}

func (t gatedTx) Rollback() error {
	defer t.conn.endTx()
	return t.conn.gate.observeIO(t.Tx.Rollback())
}

// gatedRows releases the gate when a writing query's rows are closed
// (INSERT ... RETURNING).
type gatedRows struct {
	rowsExtras
	release func()
	once    sync.Once
}

func (r *gatedRows) Close() error {
	err := r.Rows.Close()
	r.once.Do(r.release)
	return err
}
