package store

import (
	"context"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/perftrace"
)

// The database census.
//
// Every gate the performance tests have (the route sweep, the performance
// gate, the lab's Home probes) measures a request. A census measures what
// the server does to its database when nobody asks: every statement and
// transaction this process runs, on either dialect, grouped by the origin
// its context names (perftrace.WithOrigin). Work whose context names none is
// grouped by where it runs (Unattributed): the loop that started the
// goroutine and the statement's call site. Only tests take a census; with
// none running it costs one atomic load per statement.

// CensusCounts is the database work of one origin.
type CensusCounts struct {
	// Statements run, and the rows they returned.
	Statements, Rows int64
	// Reads and Writes classify the statements as QueryStats does.
	Reads, Writes int64
	// ReadTxns and WriteTxns count transactions begun: BeginTx, read-only
	// or not, and BEGIN in SQL text.
	ReadTxns, WriteTxns int64
	// SQLite writer turns taken, by the class the gate gave them:
	// Foreground (a client's), Background (WithSQLiteBackgroundWriter) and
	// IndexBuild (a background turn building an index or copying its table).
	ForegroundTurns, BackgroundTurns, IndexBuildTurns int64
	// QueuedBehindIndexBuild counts client (foreground) writers of this
	// origin that found an online index build holding the writer and queued
	// behind it;
	// PassedOverIndexBuild counts the times a foreground writer of this
	// origin took the turn ahead of a waiting index build.
	QueuedBehindIndexBuild, PassedOverIndexBuild int64
	// BackgroundBehindIndexBuild counts background writers of this origin
	// that queued behind an online index build: the order the gate wants,
	// so the upgrade gate reports them instead of failing them.
	BackgroundBehindIndexBuild int64
	// RequestBackgroundTurns counts background writer turns taken by work a
	// request waits on (its context still carries the request's QueryStats).
	// A client write marked background could hide behind the narrowed
	// upgrade gate, so any is a failure.
	RequestBackgroundTurns int64
	// BackgroundHoldWaits counts background writers of this origin that
	// waited, holding nothing, while an online database move held
	// background writers (HoldBackgroundWriters). A request's write is
	// never held.
	BackgroundHoldWaits int64
	// CaptureInstallsInTurn counts the write turns of this origin whose
	// connection installed an online move's change capture first.
	CaptureInstallsInTurn int64
	// PoolWaits, PoolOpens and WriterWaits count the statements of this
	// origin that found every connection of the read/write pool in use and
	// waited, that opened a connection, and that waited for the writer.
	PoolWaits, PoolOpens, WriterWaits int64
	DBTime                            time.Duration
}

// Transactions is every transaction begun, read or write.
func (c CensusCounts) Transactions() int64 { return c.ReadTxns + c.WriteTxns }

// CensusStatement is one SQL text's share of an origin's work.
type CensusStatement struct {
	SQL   string
	Site  string // where it was first issued
	Count int64
	Rows  int64
}

// CensusOrigin is one origin's work since the census began.
type CensusOrigin struct {
	Origin string
	// Unattributed is set when no context named the work: Origin is then
	// the loop that runs it and the call site of its first statement.
	Unattributed bool
	CensusCounts
	// Top statements, most frequent first.
	SQL []CensusStatement
}

// CensusBackfill counts yields and client writes that waited for an online
// PostgreSQL backfill's gate, including the writes that ended in an error.
type CensusBackfill struct {
	ChunkYields  int64
	GateWaits    int64
	FailedWrites int64
}

// Census collects database work by origin. See StartCensus.
type Census struct {
	mu        sync.Mutex
	origins   map[string]*censusEntry
	backfills map[string]CensusBackfill
	// collect gates recording: Reset clears it while it swaps the maps.
	stopped atomic.Bool
}

type censusEntry struct {
	origin       string
	unattributed bool
	CensusCounts
	sql map[string]*CensusStatement
}

const maxCensusStatements = 64

var activeCensus atomic.Pointer[Census]

// StartCensus begins counting every statement and transaction of this
// process, until Stop. Only one census runs at a time: a second start
// replaces the first. Tests that take one must not run in parallel with
// other tests that use a database, whose work would be counted too.
func StartCensus() *Census {
	c := &Census{origins: map[string]*censusEntry{}}
	activeCensus.Store(c)
	return c
}

// Stop ends the census. Its counts stay readable.
func (c *Census) Stop() {
	c.stopped.Store(true)
	activeCensus.CompareAndSwap(c, nil)
}

// Reset forgets everything counted so far: a test resets once start-up has
// settled, so the census holds only what the idle server did.
func (c *Census) Reset() {
	c.mu.Lock()
	c.origins = map[string]*censusEntry{}
	clear(c.backfills)
	c.mu.Unlock()
}

// Backfill returns the activity recorded for a migration as component/version.
func (c *Census) Backfill(migration string) CensusBackfill {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.backfills[migration]
}

func (c *Census) countBackfill(migration string, counts CensusBackfill) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.backfills == nil {
		c.backfills = make(map[string]CensusBackfill)
	}
	current := c.backfills[migration]
	current.ChunkYields += counts.ChunkYields
	current.GateWaits += counts.GateWaits
	current.FailedWrites += counts.FailedWrites
	c.backfills[migration] = current
}

// Origins returns each origin's work, sorted by name.
func (c *Census) Origins() []CensusOrigin {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]CensusOrigin, 0, len(c.origins))
	for _, e := range c.origins {
		o := CensusOrigin{Origin: e.origin, Unattributed: e.unattributed, CensusCounts: e.CensusCounts}
		for _, st := range e.sql {
			o.SQL = append(o.SQL, *st)
		}
		sort.Slice(o.SQL, func(i, j int) bool {
			if o.SQL[i].Count != o.SQL[j].Count {
				return o.SQL[i].Count > o.SQL[j].Count
			}
			return o.SQL[i].SQL < o.SQL[j].SQL
		})
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Origin < out[j].Origin })
	return out
}

func runningCensus() *Census {
	c := activeCensus.Load()
	if c == nil || c.stopped.Load() {
		return nil
	}
	return c
}

// entry returns the origin ctx names, or the unattributed origin of the
// calling goroutine, and where the caller is.
func (c *Census) entry(ctx context.Context) (*censusEntry, string) {
	origin := ""
	if ctx != nil {
		origin = perftrace.Origin(ctx)
	}
	loop, site := censusCaller()
	unattributed := origin == ""
	if unattributed {
		origin = "unattributed: " + loop
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.origins[origin]
	if e == nil {
		e = &censusEntry{origin: origin, unattributed: unattributed}
		c.origins[origin] = e
	}
	return e, site
}

func (c *Census) update(ctx context.Context, fn func(*censusEntry)) {
	e, _ := c.entry(ctx)
	c.mu.Lock()
	fn(e)
	c.mu.Unlock()
}

// censusSiteDepth is how many callers a statement's site names, innermost
// first: enough to find where a loop's context was dropped.
const censusSiteDepth = 8

// censusSkip are goroutine entry wrappers that say nothing about the loop
// they run: the census names the loop inside them.
var censusSkip = []string{
	"(*backgroundGroup).start.func", "(*backgroundGroup).run.func", "app.originated.func", "(*App).Run.func",
	"lifecycle.(*Group).Start.func", "(*Solo).RunAsLeader", "(*Postgres).RunAsLeader",
}

// censusCaller is the calling goroutine's loop: its outermost frame of this
// module that is not a wrapper, which names work without an origin; and the
// first frame outside database/sql and this package: where its statement
// was issued.
func censusCaller() (loop, site string) {
	pcs := make([]uintptr, 128)
	n := runtime.Callers(3, pcs)
	frames := runtime.CallersFrames(pcs[:n])
	sites := 0
	for {
		f, more := frames.Next()
		fn := f.Function
		if strings.Contains(fn, "/ether/internal/") || strings.Contains(fn, "/ether/cmd/") {
			short := fn[strings.LastIndex(fn, "/")+1:]
			if sites < censusSiteDepth && !strings.HasPrefix(fn, storePackage) {
				file := f.File
				if i := strings.Index(file, "/internal/"); i >= 0 {
					file = file[i+1:]
				}
				if sites > 0 {
					site += " < "
				}
				site += file + ":" + strconv.Itoa(f.Line)
				sites++
			}
			wrapper := strings.HasPrefix(fn, storePackage)
			for _, skip := range censusSkip {
				wrapper = wrapper || strings.Contains(short, skip)
			}
			if !wrapper {
				loop = short
			}
		}
		if !more {
			break
		}
	}
	if loop == "" {
		loop = "?"
	}
	return loop, site
}

func (e *censusEntry) statement(query, site string, rows int64, d time.Duration) {
	e.Statements++
	e.Rows += rows
	e.DBTime += d
	st := e.sql[query]
	if st == nil {
		// Keep writes even when a read-heavy origin fills the display limit.
		if len(e.sql) >= maxCensusStatements && !MutatesSQL(query, true) {
			return
		}
		if e.sql == nil {
			e.sql = map[string]*CensusStatement{}
		}
		st = &CensusStatement{SQL: strings.Join(strings.Fields(query), " "), Site: site}
		e.sql[query] = st
	}
	st.Count++
	st.Rows += rows
}

// censusRecorder records a statement into a census beside the request's
// own QueryStats (inner, which may be nil).
type censusRecorder struct {
	census *Census
	entry  *censusEntry
	site   string
	inner  recorder
}

// withCensus adds the running census, if there is one, to what a driver
// records a statement into.
func withCensus(ctx context.Context, inner recorder) recorder {
	c := runningCensus()
	if c == nil {
		return inner
	}
	e, site := c.entry(ctx)
	return &censusRecorder{census: c, entry: e, site: site, inner: inner}
}

func (r *censusRecorder) record(query, site string, rows int64, d time.Duration) {
	r.census.mu.Lock()
	r.entry.statement(query, r.site, rows, d)
	r.census.mu.Unlock()
	if r.inner != nil {
		r.inner.record(query, site, rows, d)
	}
}

func (r *censusRecorder) addSQLCounts(reads, writes, transactions int64) {
	r.census.mu.Lock()
	r.entry.Reads += reads
	r.entry.Writes += writes
	r.entry.WriteTxns += transactions
	r.census.mu.Unlock()
	if r.inner != nil {
		r.inner.addSQLCounts(reads, writes, transactions)
	}
}

func (r *censusRecorder) waited(d time.Duration) {
	if r.inner != nil {
		r.inner.waited(d)
	}
}

func (r *censusRecorder) beganWrite() {
	r.census.mu.Lock()
	r.entry.WriteTxns++
	r.census.mu.Unlock()
	if r.inner != nil {
		r.inner.beganWrite()
	}
}

// unwrapCensus records a finished statement into the census of rec, if it
// has one, and returns what else rec records into.
func unwrapCensus(rec recorder, query string, rows int64, d time.Duration, record bool) recorder {
	c, ok := rec.(*censusRecorder)
	if !ok {
		return rec
	}
	if record {
		c.census.mu.Lock()
		c.entry.statement(query, c.site, rows, d)
		c.census.mu.Unlock()
	}
	return c.inner
}

// censusBeganRead counts a read-only transaction.
func censusBeganRead(ctx context.Context) {
	if c := runningCensus(); c != nil {
		c.update(ctx, func(e *censusEntry) { e.ReadTxns++ })
	}
}

// censusTurn counts a SQLite writer turn by its class.
func censusTurn(ctx context.Context, background, indexBuild bool) {
	c := runningCensus()
	if c == nil {
		return
	}
	c.update(ctx, func(e *censusEntry) {
		switch {
		case indexBuild:
			e.IndexBuildTurns++
		case background:
			e.BackgroundTurns++
		default:
			e.ForegroundTurns++
		}
	})
}

// censusQueuedBehindBuild counts a writer that queued while an index build
// held the writer.
func censusQueuedBehindBuild(ctx context.Context) {
	if c := runningCensus(); c != nil {
		c.update(ctx, func(e *censusEntry) { e.QueuedBehindIndexBuild++ })
	}
}

// censusBackgroundBehindBuild counts a background writer that queued while
// an index build held the writer.
func censusBackgroundBehindBuild(ctx context.Context) {
	if c := runningCensus(); c != nil {
		c.update(ctx, func(e *censusEntry) { e.BackgroundBehindIndexBuild++ })
	}
}

// censusRequestBackgroundTurn counts a background turn requested by work a
// request waits on.
func censusRequestBackgroundTurn(ctx context.Context) {
	if c := runningCensus(); c != nil {
		c.update(ctx, func(e *censusEntry) { e.RequestBackgroundTurns++ })
	}
}

// censusCaptureInTurn counts a write turn whose connection installed an
// online move's capture first.
func censusCaptureInTurn(ctx context.Context) {
	if c := runningCensus(); c != nil {
		c.update(ctx, func(e *censusEntry) { e.CaptureInstallsInTurn++ })
	}
}

// censusPoolWait counts a statement that found every connection of a
// read/write pool in use and waited for one; censusPoolOpen one that opened
// a connection; censusWriterWait one that waited for the writer's turn.
func censusPoolWait(ctx context.Context) {
	if c := runningCensus(); c != nil {
		c.update(ctx, func(e *censusEntry) { e.PoolWaits++ })
	}
}

func censusPoolOpen(ctx context.Context) {
	if c := runningCensus(); c != nil {
		c.update(ctx, func(e *censusEntry) { e.PoolOpens++ })
	}
}

func censusWriterWait(ctx context.Context) {
	if c := runningCensus(); c != nil {
		c.update(ctx, func(e *censusEntry) { e.WriterWaits++ })
	}
}

// censusBackgroundHoldWait counts a background writer that waited for a
// hold on background writers.
func censusBackgroundHoldWait(ctx context.Context) {
	if c := runningCensus(); c != nil {
		c.update(ctx, func(e *censusEntry) { e.BackgroundHoldWaits++ })
	}
}

// censusPassedOver counts a foreground writer that took its turn ahead of
// a waiting index build. origin is the one its waiter recorded.
func censusPassedOver(origin string) {
	c := runningCensus()
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.origins[origin]
	if e == nil {
		e = &censusEntry{origin: origin, unattributed: strings.HasPrefix(origin, "unattributed: ")}
		c.origins[origin] = e
	}
	e.PassedOverIndexBuild++
}

// censusOriginOf is the origin a census would record ctx's work under, or
// "" when no census runs.
func censusOriginOf(ctx context.Context) string {
	if runningCensus() == nil {
		return ""
	}
	if origin := perftrace.Origin(ctx); origin != "" {
		return origin
	}
	loop, _ := censusCaller()
	return "unattributed: " + loop
}

var indexBuildHold atomic.Pointer[func(ctx context.Context, index string)]

// HoldIndexBuilds makes every online index build call hold before it builds
// its index: on SQLite inside the build's writer turn, so the build holds the
// writer for as long as hold runs, and on PostgreSQL before each deferred
// index. Tests use it to keep a build open for as long as they measure
// around it. restore removes it.
func HoldIndexBuilds(hold func(ctx context.Context, index string)) (restore func()) {
	indexBuildHold.Store(&hold)
	return func() { indexBuildHold.CompareAndSwap(&hold, nil) }
}

func holdCensusIndexBuild(ctx context.Context, index string) {
	if hold := indexBuildHold.Load(); hold != nil {
		(*hold)(ctx, index)
	}
}
