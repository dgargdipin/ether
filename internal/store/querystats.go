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
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/perftrace"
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
	reads        atomic.Int64
	queries      atomic.Int64
	writes       atomic.Int64
	rows         atomic.Int64
	maxRows      atomic.Int64
	dbNanos      atomic.Int64
	lockWait     atomic.Int64

	mu             sync.Mutex
	stmts          map[string]*StatementStat
	trackAll       atomic.Bool
	trackOpen      atomic.Bool
	trackLongest   atomic.Bool
	longest        StatementStat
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
	// Args holds the arguments of the statement's first executions, in
	// order, set only while CaptureStatementArgs is on (the performance
	// harness re-runs them to measure the rows they read).
	Args [][]any `json:"-"`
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

// CarryQueryStats attributes detached work to the initiating request without
// inheriting the request's deadline or other request-local values.
func CarryQueryStats(ctx, request context.Context) context.Context {
	if rec := recorderFrom(request); rec != nil {
		return context.WithValue(ctx, queryStatsKey{}, rec)
	}
	return ctx
}

// QueryAttribution holds the recorder and SQL origin of a queued action.
type QueryAttribution struct {
	rec    recorder
	origin string
}

// CaptureQueryAttribution captures SQL accounting without retaining ctx.
func CaptureQueryAttribution(ctx context.Context) QueryAttribution {
	return QueryAttribution{rec: recorderFrom(ctx), origin: perftrace.Origin(ctx)}
}

// WithContext restores the action's attribution on the context doing the work.
// An action queued without a recorder remains background work even when
// another request replays it inline.
func (a QueryAttribution) WithContext(ctx context.Context) context.Context {
	return context.WithValue(perftrace.RestoreOrigin(ctx, a.origin), queryStatsKey{}, a)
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
	value := ctx.Value(queryStatsKey{})
	if attribution, ok := value.(QueryAttribution); ok {
		value = attribution.rec
	}
	switch v := value.(type) {
	case *QueryStats:
		return v
	case *chainedStats:
		return v.inner
	}
	return nil
}

// recorder is what a driver records into: a QueryStats, or a chain of nested measurements.
type recorder interface {
	// record counts one finished statement. site is where it was issued,
	// set only while call sites are captured.
	record(query, site string, rows int64, d time.Duration)
	addSQLCounts(reads, writes, transactions int64)
	waited(d time.Duration)
	beganWrite()
}

type chainedStats struct {
	inner *QueryStats
	outer recorder
}

func (c *chainedStats) record(q, site string, rows int64, d time.Duration) {
	c.inner.record(q, site, rows, d)
	c.outer.record(q, site, rows, d)
}

func (c *chainedStats) beganWrite() { c.inner.beganWrite(); c.outer.beganWrite() }

func (c *chainedStats) addSQLCounts(reads, writes, transactions int64) {
	c.inner.addSQLCounts(reads, writes, transactions)
	c.outer.addSQLCounts(reads, writes, transactions)
}

func (c *chainedStats) waited(d time.Duration) {
	c.inner.waited(d)
	c.outer.waited(d)
}

func recorderFrom(ctx context.Context) recorder {
	if ctx == nil {
		return lineageRecorder()
	}
	switch v := ctx.Value(queryStatsKey{}).(type) {
	case *QueryStats:
		return v
	case *chainedStats:
		return v
	case QueryAttribution:
		return v.rec
	}
	// Work a request started on a context without its QueryStats is still
	// its work while the harness tracks lineage.
	return lineageRecorder()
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

func (s *QueryStats) record(query, site string, rows int64, d time.Duration) {
	s.recordStatement(query, site, rows, d, nil)
}

func (s *QueryStats) recordStatement(query, site string, rows int64, d time.Duration, open *openStatement) {
	s.queries.Add(1)
	s.rows.Add(rows)
	for max := s.maxRows.Load(); rows > max && !s.maxRows.CompareAndSwap(max, rows); max = s.maxRows.Load() {
	}
	s.mu.Lock()
	delete(s.openStatements, open)
	s.dbNanos.Add(int64(d))
	if s.trackLongest.Load() && d > s.longest.Time {
		s.longest = StatementStat{SQL: query, Time: d}
	}
	if st := s.statementLocked(query, site); st != nil {
		st.Count++
		st.Rows += rows
		st.Time += d
	}
	s.mu.Unlock()
}

// statementLocked returns the entry for query issued at site, adding it
// while the breakdown has room. Each call site has its own entry, so a
// statement two code paths share is counted where each ran it. s.mu must
// be held.
func (s *QueryStats) statementLocked(query, site string) *StatementStat {
	key := query
	if site != "" {
		key += "\x00" + site
	}
	st := s.stmts[key]
	if st == nil && (len(s.stmts) < maxTrackedStatements || s.trackAll.Load()) {
		if s.stmts == nil {
			s.stmts = make(map[string]*StatementStat)
		}
		st = &StatementStat{SQL: query, Site: site}
		s.stmts[key] = st
	}
	return st
}

// statementSite names where a statement is being issued, while call sites
// are captured for rec. Callers take it when the statement starts: rows are
// often closed in a deferred call or by another function, whose stack would
// name the wrong site.
func statementSite(rec recorder) string {
	if rec == nil || !captureSites.Load() {
		return ""
	}
	return callSite()
}

var captureArgs atomic.Bool

// CaptureStatementArgs makes every statement recorded into a QueryStats keep
// the arguments of its first executions, so the performance harness can run
// it again with them. Only the harness turns it on.
func CaptureStatementArgs(on bool) { captureArgs.Store(on) }

// maxCapturedArgs bounds the argument sets kept per statement. The harness
// scales what the kept executions read to the statement's count.
const maxCapturedArgs = 64

// noteStatementArgs records the arguments a statement is about to run with
// into every QueryStats rec reaches.
func noteStatementArgs(rec recorder, query, site string, args []driver.NamedValue) {
	if rec == nil || !captureArgs.Load() {
		return
	}
	values := make([]any, len(args))
	for i, arg := range args {
		if b, ok := arg.Value.([]byte); ok {
			arg.Value = slices.Clone(b)
		}
		values[i] = arg.Value
	}
	noteArgs(rec, query, site, values)
}

func noteArgs(rec recorder, query, site string, values []any) {
	switch r := rec.(type) {
	case *censusRecorder:
		if r.inner != nil {
			noteArgs(r.inner, query, site, values)
		}
	case *QueryStats:
		r.mu.Lock()
		if st := r.statementLocked(query, site); st != nil && len(st.Args) < maxCapturedArgs {
			st.Args = append(st.Args, values)
		}
		r.mu.Unlock()
	case *chainedStats:
		noteArgs(r.inner, query, site, values)
		noteArgs(r.outer, query, site, values)
	case *detachedRecorder:
		noteArgs(r.binding.rec, query, site, values)
	}
}

func (s *QueryStats) waited(d time.Duration) { s.lockWait.Add(int64(d)) }

func (s *QueryStats) beganWrite() { s.transactions.Add(1) }

// WriteTransactions counts admitted write transactions, independently of rows.
func (s *QueryStats) WriteTransactions() int64 { return s.transactions.Load() }

func (s *QueryStats) addSQLCounts(reads, writes, transactions int64) {
	s.reads.Add(reads)
	s.writes.Add(writes)
	s.transactions.Add(transactions)
}

// Reads counts non-mutating SQL statements and SELECTs with modifying CTEs.
func (s *QueryStats) Reads() int64 { return s.reads.Load() }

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
		c := *st
		c.Args = slices.Clone(st.Args)
		out = append(out, c)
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

// TrackLongestStatement records the slowest individual execution, including
// statements still running when the request returns.
func (s *QueryStats) TrackLongestStatement() {
	s.trackLongest.Store(true)
	s.TrackOpenStatements()
}

// LongestStatement returns a log-safe fingerprint and the driver duration.
func (s *QueryStats) LongestStatement() (fingerprint string, duration time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	longest := s.longest
	now := time.Now()
	for st := range s.openStatements {
		if current := st.snapshot(now); current.Time > longest.Time {
			longest = current
		}
	}
	if longest.SQL != "" {
		_, fingerprint = sqlFingerprint(longest.SQL)
	}
	return fingerprint, longest.Time
}

// TrackAllStatements keeps the full SQL breakdown for a controlled replay.
func (s *QueryStats) TrackAllStatements() { s.trackAll.Store(true) }

type openStatement struct {
	query   string
	site    string // where it was issued, while call sites are captured
	mu      sync.Mutex
	started time.Time // nonzero while inside a driver call
	spent   time.Duration
	rows    int64
}

func trackStatement(rec recorder, query, site string, start time.Time) *openStatement {
	if census, ok := rec.(*censusRecorder); ok {
		rec = census.inner
	}
	var open *openStatement
	for rec != nil {
		var s *QueryStats
		switch r := rec.(type) {
		case *chainedStats:
			s, rec = r.inner, r.outer
		case *QueryStats:
			s, rec = r, nil
		case *detachedRecorder:
			rec = r.binding.rec
			continue
		default:
			rec = nil
			continue
		}
		if !s.trackOpen.Load() {
			continue
		}
		if open == nil {
			open = &openStatement{query: query, site: site, started: start}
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
	return StatementStat{SQL: s.query, Site: s.site, Count: 1, Rows: s.rows, Time: d, Open: 1}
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

func finishStatement(rec recorder, open *openStatement, query, site string, rows int64, d time.Duration) {
	if rec = unwrapCensus(rec, query, rows, d, true); rec == nil {
		return
	}
	if open == nil {
		rec.record(query, site, rows, d)
		return
	}
	switch r := rec.(type) {
	case *QueryStats:
		r.recordStatement(query, site, rows, d, open)
	case *chainedStats:
		r.inner.recordStatement(query, site, rows, d, open)
		finishStatement(r.outer, open, query, site, rows, d)
	case *detachedRecorder:
		finishStatement(r.binding.rec, open, query, site, rows, d)
		r.binding.note(r.binding.detached, query, rows, d)
	default:
		rec.record(query, site, rows, d)
	}
}

// countedRows wraps driver rows to count the rows read and the time spent
// stepping them, and records the statement when the rows are closed.
type countedRows struct {
	rowsExtras
	rec   recorder
	query string
	site  string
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
	finishStatement(r.rec, r.open, r.query, r.site, r.n, r.spent)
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
func countRows(rows driver.Rows, rec recorder, query, site string, spent time.Duration, open *openStatement) driver.Rows {
	open.pause(spent, 0)
	return &countedRows{rowsExtras: rowsExtras{rows}, rec: rec, query: query, site: site, spent: spent, open: open}
}
