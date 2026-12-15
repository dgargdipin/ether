package store

import (
	"context"
	"crypto/sha256"
	"database/sql/driver"
	"encoding/hex"
	"io"
	"log/slog"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/debuggate"
)

// QueryStats accumulates the database work done on behalf of one unit of
// work, usually one HTTP request. Both drivers (SQLite and PostgreSQL)
// record into the QueryStats carried by the statement's context, so a
// handler's cost is measured where it is paid: statement count, rows read
// back into Go, time inside the driver, and time spent waiting for the write
// lock. It is safe for concurrent use; a request may fan out.
//
// The counters are what the performance gate asserts on: a request path
// whose statement or row count grows with the library is O(library).
type QueryStats struct {
	transactions atomic.Int64
	queries      atomic.Int64
	writes       atomic.Int64
	rows         atomic.Int64
	maxRows      atomic.Int64
	dbNanos      atomic.Int64
	lockWait     atomic.Int64

	mu             sync.Mutex
	stmts          map[string]*StatementStat
	trackOpen      atomic.Bool
	openStatements map[*openStatement]struct{}
	activeWaits    map[*queryWait]struct{}
	waitTotals     [queryWaitKinds]time.Duration
}

// StatementStat is one SQL text's share of a QueryStats.
type StatementStat struct {
	SQL string `json:"sql"`
	// Site is the first caller outside database/sql and this package, set
	// only while CaptureCallSites is on (the performance harness).
	Site  string        `json:"site,omitempty"`
	Count int64         `json:"count"`
	Rows  int64         `json:"rows"`
	Time  time.Duration `json:"time"`
	Open  int64         `json:"open,omitempty"`
}

type queryStatsKey struct{}

// WithQueryStats returns ctx carrying a fresh QueryStats. Work already
// carrying stats keeps recording into the outer one as well, so a nested
// measurement never hides cost from the request that paid for it.
func WithQueryStats(ctx context.Context) (context.Context, *QueryStats) {
	s := &QueryStats{}
	if outer := recorderFrom(ctx); outer != nil {
		return context.WithValue(ctx, queryStatsKey{}, &chainedStats{inner: s, outer: outer}), s
	}
	return context.WithValue(ctx, queryStatsKey{}, s), s
}

const slowQueryThreshold = 100 * time.Millisecond

func storeLog() *slog.Logger {
	return slog.Default().With("component", "store")
}

// DebugTimingEnabled reports whether the store times statements for debug
// logs: only when a sink at the configured level wants Debug (see debuggate).
func DebugTimingEnabled(ctx context.Context) bool { return storeDebugEnabled(ctx) }

func storeDebugEnabled(ctx context.Context) bool {
	return debuggate.Enabled(ctx, slog.Default())
}

// The app's in-memory log sink keeps thresholded timing signals even when
// detailed debug logs are off. No SQL fingerprint is needed for those rows.
func slowSignalsEnabled(ctx context.Context) bool {
	return slog.Default().Enabled(ctx, slog.LevelDebug)
}

// sqlVerbs is the set of statement verbs sql_op may report. Anything else is
// "OTHER", so a malformed or hostile statement can't put its own text in a log.
var sqlVerbs = map[string]bool{
	"SELECT": true, "INSERT": true, "UPDATE": true, "DELETE": true, "WITH": true,
	"BEGIN": true, "COMMIT": true, "ROLLBACK": true, "SAVEPOINT": true, "RELEASE": true,
	"CREATE": true, "ALTER": true, "DROP": true, "TRUNCATE": true, "REINDEX": true,
	"VACUUM": true, "ANALYZE": true, "EXPLAIN": true, "PRAGMA": true, "COPY": true,
	"SET": true, "SHOW": true, "REPLACE": true, "VALUES": true,
}

func sqlFingerprint(query string) (verb, hash string) {
	fields := strings.Fields(query)
	verb = "OTHER"
	if len(fields) > 0 {
		first := strings.ToUpper(strings.TrimLeft(fields[0], "("))
		if sqlVerbs[first] {
			verb = first
		}
	}
	normalized := strings.Join(fields, " ")
	sum := sha256.Sum256([]byte(normalized))
	return verb, hex.EncodeToString(sum[:6])
}

func logSlowQuery(ctx context.Context, op, query string, d time.Duration) {
	if d < slowQueryThreshold {
		return
	}
	if log := storeLog(); debuggate.Enabled(ctx, log) {
		verb, hash := sqlFingerprint(query)
		log.Debug("store: slow query", "op", op, "duration", d, "sql_op", verb, "sql_hash", hash)
	} else {
		log.Debug("store: slow query", "duration", d)
	}
}

func logSlowTxBegin(ctx context.Context, d time.Duration) {
	if d < slowQueryThreshold {
		return
	}
	storeLog().DebugContext(ctx, "store: slow tx begin", "duration", d)
}

// DetachQueryStats returns ctx without its QueryStats: work a request starts
// but does not wait for (a refresh behind the read) is not the request's
// work, and must not show as its statements, writes or lock waits.
func DetachQueryStats(ctx context.Context) context.Context {
	if QueryStatsFrom(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, queryStatsKey{}, nil)
}

// QueryStatsFrom returns the QueryStats ctx carries, or nil.
func QueryStatsFrom(ctx context.Context) *QueryStats {
	switch v := ctx.Value(queryStatsKey{}).(type) {
	case *QueryStats:
		return v
	case *chainedStats:
		return v.inner
	}
	return nil
}

// recorder is what a driver records into: a QueryStats, or a chain of nested measurements.
type recorder interface {
	record(query string, rows int64, d time.Duration)
	wrote()
	waited(d time.Duration)
	beganWrite()
}

type chainedStats struct {
	inner *QueryStats
	outer recorder
}

func (c *chainedStats) record(q string, rows int64, d time.Duration) {
	c.inner.record(q, rows, d)
	c.outer.record(q, rows, d)
}

func (c *chainedStats) beganWrite() { c.inner.beganWrite(); c.outer.beganWrite() }

func (c *chainedStats) wrote() {
	c.inner.wrote()
	c.outer.wrote()
}

func (c *chainedStats) waited(d time.Duration) {
	c.inner.waited(d)
	c.outer.waited(d)
}

func recorderFrom(ctx context.Context) recorder {
	if ctx == nil {
		return nil
	}
	switch v := ctx.Value(queryStatsKey{}).(type) {
	case *QueryStats:
		return v
	case *chainedStats:
		return v
	}
	return nil
}

var captureSites atomic.Bool

var siteDepth atomic.Int32

// CaptureCallSites makes every statement's first execution in a QueryStats
// record where it was issued. It costs a stack walk per new statement, so
// only the performance harness turns it on.
func CaptureCallSites(on bool) { captureSites.Store(on) }

// SetCallSiteDepth records up to depth callers per site (default 1), to
// find which caller issues a statement once per item.
func SetCallSiteDepth(depth int) { siteDepth.Store(int32(max(depth, 1))) }

// callSite returns "file:line" of the first frame outside the runtime,
// database/sql and this package, followed by its callers up to the site
// depth, each after " < ".
func callSite() string {
	pcs := make([]uintptr, 48)
	n := runtime.Callers(3, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	depth := max(int(siteDepth.Load()), 1)
	var out []string
	for {
		f, more := frames.Next()
		fn := f.Function
		if len(out) > 0 || (!strings.HasPrefix(fn, "runtime.") && !strings.HasPrefix(fn, "database/sql.") && !strings.HasPrefix(fn, storePackage)) {
			file := f.File
			if i := strings.Index(file, "/internal/"); i >= 0 {
				file = file[i+1:]
			} else if i := strings.Index(file, "/cmd/"); i >= 0 {
				file = file[i+1:]
			}
			out = append(out, file+":"+strconv.Itoa(f.Line))
			if len(out) == depth {
				break
			}
		}
		if !more {
			break
		}
	}
	return strings.Join(out, " < ")
}

const storePackage = "github.com/braedonsaunders/ether/internal/store."

// maxTrackedStatements bounds the per-statement map: a request that runs
// thousands of distinct SQL texts (an IN list built per call) is still
// counted in the totals; only the breakdown stops growing.
const maxTrackedStatements = 256

func (s *QueryStats) record(query string, rows int64, d time.Duration) {
	s.recordStatement(query, rows, d, nil)
}

func (s *QueryStats) recordStatement(query string, rows int64, d time.Duration, open *openStatement) {
	s.queries.Add(1)
	s.rows.Add(rows)
	for max := s.maxRows.Load(); rows > max && !s.maxRows.CompareAndSwap(max, rows); max = s.maxRows.Load() {
	}
	s.mu.Lock()
	delete(s.openStatements, open)
	s.dbNanos.Add(int64(d))
	st := s.stmts[query]
	if st == nil && len(s.stmts) < maxTrackedStatements {
		if s.stmts == nil {
			s.stmts = make(map[string]*StatementStat)
		}
		st = &StatementStat{SQL: query}
		if captureSites.Load() {
			st.Site = callSite()
		}
		s.stmts[query] = st
	}
	if st != nil {
		st.Count++
		st.Rows += rows
		st.Time += d
	}
	s.mu.Unlock()
}

func (s *QueryStats) waited(d time.Duration) { s.lockWait.Add(int64(d)) }

func (s *QueryStats) beganWrite() { s.transactions.Add(1) }

// WriteTransactions counts admitted write transactions, independently of rows.
func (s *QueryStats) WriteTransactions() int64 { return s.transactions.Load() }

func (s *QueryStats) wrote() { s.writes.Add(1) }

// Writes counts executed statements classified as mutations, including
// statements that return rows.
func (s *QueryStats) Writes() int64 { return s.writes.Load() }

// Queries is the number of statements executed.
func (s *QueryStats) Queries() int64 { return s.queries.Load() }

// Rows is the number of result rows read back from the database.
func (s *QueryStats) Rows() int64 { return s.rows.Load() }

// MaxRows is the most rows read from any one statement, across its result sets.
func (s *QueryStats) MaxRows() int64 { return s.maxRows.Load() }

// DBTime is the time spent inside the driver (executing, stepping rows).
func (s *QueryStats) DBTime() time.Duration {
	if !s.trackOpen.Load() {
		return time.Duration(s.dbNanos.Load())
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	d := time.Duration(s.dbNanos.Load())
	now := time.Now()
	for st := range s.openStatements {
		snapshot := st.snapshot(now)
		d += snapshot.Time
	}
	return d
}

// LockWait is the time spent waiting to begin a transaction (SQLite's write
// lock, a PostgreSQL BEGIN).
func (s *QueryStats) LockWait() time.Duration { return time.Duration(s.lockWait.Load()) }

// Statements returns the per-SQL breakdown, most expensive first.
func (s *QueryStats) Statements() []StatementStat {
	s.mu.Lock()
	out := make([]StatementStat, 0, len(s.stmts)+len(s.openStatements))
	for _, st := range s.stmts {
		out = append(out, *st)
	}
	now := time.Now()
	for st := range s.openStatements {
		out = append(out, st.snapshot(now))
	}
	s.mu.Unlock()
	sort.Slice(out, func(i, j int) bool {
		if out[i].Time != out[j].Time {
			return out[i].Time > out[j].Time
		}
		return out[i].SQL < out[j].SQL
	})
	return out
}

// TrackOpenStatements lets a deadline observer account for a statement before
// database/sql has returned or closed its rows. Normal counters still record
// each statement once, on completion.
func (s *QueryStats) TrackOpenStatements() { s.trackOpen.Store(true) }

type openStatement struct {
	query   string
	mu      sync.Mutex
	started time.Time // nonzero while inside a driver call
	spent   time.Duration
	rows    int64
}

func trackStatement(rec recorder, query string, start time.Time) *openStatement {
	var open *openStatement
	for rec != nil {
		var s *QueryStats
		switch r := rec.(type) {
		case *chainedStats:
			s, rec = r.inner, r.outer
		case *QueryStats:
			s, rec = r, nil
		}
		if !s.trackOpen.Load() {
			continue
		}
		if open == nil {
			open = &openStatement{query: query, started: start}
		}
		s.mu.Lock()
		if s.openStatements == nil {
			s.openStatements = make(map[*openStatement]struct{})
		}
		s.openStatements[open] = struct{}{}
		s.mu.Unlock()
	}
	return open
}

func (s *openStatement) snapshot(now time.Time) StatementStat {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.spent
	if !s.started.IsZero() {
		d += max(0, now.Sub(s.started))
	}
	return StatementStat{SQL: s.query, Count: 1, Rows: s.rows, Time: d, Open: 1}
}

func (s *openStatement) resume(start time.Time) {
	if s != nil {
		s.mu.Lock()
		s.started = start
		s.mu.Unlock()
	}
}

func (s *openStatement) pause(spent time.Duration, rows int64) {
	if s != nil {
		s.mu.Lock()
		s.started, s.spent, s.rows = time.Time{}, spent, rows
		s.mu.Unlock()
	}
}

func finishStatement(rec recorder, open *openStatement, query string, rows int64, d time.Duration) {
	if open == nil {
		rec.record(query, rows, d)
		return
	}
	switch r := rec.(type) {
	case *QueryStats:
		r.recordStatement(query, rows, d, open)
	case *chainedStats:
		r.inner.recordStatement(query, rows, d, open)
		finishStatement(r.outer, open, query, rows, d)
	}
}

// countedRows wraps driver rows to count the rows read and the time spent
// stepping them, and records the statement when the rows are closed.
type countedRows struct {
	rowsExtras
	rec   recorder
	query string
	n     int64
	spent time.Duration
	done  bool
	open  *openStatement
}

func (r *countedRows) Next(dest []driver.Value) error {
	start := time.Now()
	r.open.resume(start)
	err := r.Rows.Next(dest)
	r.spent += time.Since(start)
	if err == nil {
		r.n++
	} else if err == io.EOF && !r.HasNextResultSet() {
		r.finish()
	}
	r.open.pause(r.spent, r.n)
	return err
}

func (r *countedRows) NextResultSet() error {
	start := time.Now()
	r.open.resume(start)
	err := r.rowsExtras.NextResultSet()
	r.spent += time.Since(start)
	if err == io.EOF {
		r.finish()
	}
	r.open.pause(r.spent, r.n)
	return err
}

func (r *countedRows) Close() error {
	start := time.Now()
	if !r.done {
		r.open.resume(start)
	}
	err := r.Rows.Close()
	r.spent += time.Since(start)
	r.finish()
	return err
}

func (r *countedRows) finish() {
	if r.done {
		return
	}
	r.done = true
	finishStatement(r.rec, r.open, r.query, r.n, r.spent)
}

// rowsExtras wraps driver rows keeping every optional column and result-set
// interface: each falls back to database/sql's own default when the wrapped
// rows lack it, so wrapping never changes what ColumnTypes, scanning or
// NextResultSet see.
type rowsExtras struct{ driver.Rows }

func (r rowsExtras) HasNextResultSet() bool {
	if n, ok := r.Rows.(driver.RowsNextResultSet); ok {
		return n.HasNextResultSet()
	}
	return false
}

func (r rowsExtras) NextResultSet() error {
	if n, ok := r.Rows.(driver.RowsNextResultSet); ok {
		return n.NextResultSet()
	}
	return io.EOF
}

func (r rowsExtras) ColumnTypeDatabaseTypeName(i int) string {
	if c, ok := r.Rows.(driver.RowsColumnTypeDatabaseTypeName); ok {
		return c.ColumnTypeDatabaseTypeName(i)
	}
	return ""
}

var anyType = reflect.TypeFor[any]()

func (r rowsExtras) ColumnTypeScanType(i int) reflect.Type {
	if c, ok := r.Rows.(driver.RowsColumnTypeScanType); ok {
		return c.ColumnTypeScanType(i)
	}
	return anyType
}

func (r rowsExtras) ColumnTypeNullable(i int) (nullable, ok bool) {
	if c, ok := r.Rows.(driver.RowsColumnTypeNullable); ok {
		return c.ColumnTypeNullable(i)
	}
	return false, false
}

func (r rowsExtras) ColumnTypeLength(i int) (length int64, ok bool) {
	if c, ok := r.Rows.(driver.RowsColumnTypeLength); ok {
		return c.ColumnTypeLength(i)
	}
	return 0, false
}

func (r rowsExtras) ColumnTypePrecisionScale(i int) (precision, scale int64, ok bool) {
	if c, ok := r.Rows.(driver.RowsColumnTypePrecisionScale); ok {
		return c.ColumnTypePrecisionScale(i)
	}
	return 0, 0, false
}

// countRows wraps rows for rec, starting from the time already spent
// executing the query.
func countRows(rows driver.Rows, rec recorder, query string, spent time.Duration, open *openStatement) driver.Rows {
	open.pause(spent, 0)
	return &countedRows{rowsExtras: rowsExtras{rows}, rec: rec, query: query, spent: spent, open: open}
}
