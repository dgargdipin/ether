package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"sync/atomic"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

type sqliteIOError struct {
	Code int       `json:"code"`
	At   time.Time `json:"at"`
}

type sqliteHealthProbe struct {
	started time.Time
	done    bool
	failed  bool
}

// SQLiteHealth is an in-memory snapshot. Taking it never opens a connection
// or waits for SQLite, even when the probe is stuck inside a filesystem call.
type SQLiteHealth struct {
	State             string         `json:"state"`
	Writer            string         `json:"writer,omitempty"`
	WriterHeldSeconds int64          `json:"writerHeldSeconds,omitempty"`
	IOErrors          int64          `json:"ioErrors"`
	LastIOError       *sqliteIOError `json:"lastIOError,omitempty"`
	Probe             string         `json:"probe"`
}

type SQLiteMonitor struct {
	gate  *writeGate
	probe atomic.Pointer[sqliteHealthProbe]
}

const (
	sqliteProbeTimeout = time.Second
	sqliteProbePeriod  = 5 * time.Second
	sqliteIOQuiet      = time.Minute
)

// MonitorSQLite probes the schema on a single read-only connection. At most
// one probe can be stuck in the driver. A stuck probe publishes its start
// before entering SQLite so Snapshot can diagnose it without a new query.
func MonitorSQLite(path string) (*SQLiteMonitor, context.CancelFunc) {
	uri := sqliteReadDSN(path, "250")
	m := &SQLiteMonitor{gate: gateFor(uri)}
	ctx, cancel := context.WithCancel(context.Background())
	go m.run(ctx, path)
	return m, cancel
}

// OpenSQLiteReader opens a separate read-only pool for interactive reads.
func OpenSQLiteReader(path string, connections int) (*sql.DB, error) {
	db, err := sql.Open("sqlite-cached", sqliteReadDSN(path, "250"))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(connections)
	db.SetMaxIdleConns(connections)
	return db, nil
}

func (m *SQLiteMonitor) run(ctx context.Context, path string) {
	db, err := OpenSQLiteReader(path, 1)
	if err != nil {
		m.probe.Store(&sqliteHealthProbe{done: true, failed: true})
		return
	}
	defer db.Close()
	tick := time.NewTicker(sqliteProbePeriod)
	defer tick.Stop()
	for ctx.Err() == nil {
		start := time.Now()
		m.probe.Store(&sqliteHealthProbe{started: start})
		probe, cancel := context.WithTimeout(ctx, sqliteProbeTimeout)
		var one int
		err := db.QueryRowContext(probe, `SELECT 1 FROM sqlite_schema LIMIT 1`).Scan(&one)
		cancel()
		m.probe.Store(&sqliteHealthProbe{started: start, done: true, failed: err != nil})
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func (m *SQLiteMonitor) Snapshot() SQLiteHealth {
	now := time.Now()
	h := SQLiteHealth{State: "ok", Probe: "checking"}
	m.gate.mu.Lock()
	h.Writer, h.IOErrors, h.LastIOError = m.gate.holder, m.gate.ioErrors, m.gate.lastIOError
	if started := m.gate.started; !started.IsZero() {
		age := now.Sub(started)
		h.WriterHeldSeconds = int64(age / time.Second)
		if age >= writerStallThreshold {
			h.State = "degraded"
		}
	}
	m.gate.mu.Unlock()
	if p := m.probe.Load(); p != nil {
		switch {
		case p.done && p.failed:
			h.Probe = "failed"
		case !p.done && now.Sub(p.started) >= sqliteProbeTimeout:
			h.Probe = "timed out"
		case p.done:
			h.Probe = "ok"
		}
	}
	if h.Probe == "failed" || h.Probe == "timed out" ||
		(h.LastIOError != nil && now.Sub(h.LastIOError.At) < sqliteIOQuiet) {
		h.State = "degraded"
	}
	return h
}

func (g *writeGate) observeIO(err error) error {
	if g == nil || err == nil {
		return err
	}
	var se *sqlite.Error
	if errors.As(err, &se) && se.Code()&0xff == sqlite3.SQLITE_IOERR {
		g.mu.Lock()
		g.ioErrors++
		g.lastIOError = &sqliteIOError{Code: se.Code(), At: time.Now().UTC()}
		g.mu.Unlock()
	}
	return err
}

type ioRows struct {
	rowsExtras
	gate *writeGate
}

func (r ioRows) NextResultSet() error { return r.gate.observeIO(r.rowsExtras.NextResultSet()) }

func (r ioRows) Next(dest []driver.Value) error { return r.gate.observeIO(r.Rows.Next(dest)) }
func (r ioRows) Close() error                   { return r.gate.observeIO(r.Rows.Close()) }
