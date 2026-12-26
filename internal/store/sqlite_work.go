package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync"
	"sync/atomic"

	"modernc.org/sqlite"
)

// Work accounting counts the pages SQLite reads for each statement on one
// database file. The upgrade guardrail test uses it to show that what an
// open does before the server listens does not follow the size of the data.
// Pages read are the same on every run of the same statements against the
// same file, which wall time never is. Nothing is counted, and nothing
// changes, unless a test asks.

// SQLiteStatementWork is what one statement text cost while accounting ran.
type SQLiteStatementWork struct {
	// Runs is how often the statement finished.
	Runs int
	// Pages is how many database pages those runs asked the page cache for,
	// whether or not they were cached.
	Pages int64
}

type sqliteWork struct {
	mu         sync.Mutex
	statements map[string]SQLiteStatementWork
	// step names what the open is doing now (a migration, "statistics"),
	// and steps sums the statements of each.
	step  string
	steps map[string]map[string]SQLiteStatementWork
}

// sqliteWorkOpen is the step of work done outside any named step.
const sqliteWorkOpen = "open"

var sqliteWorkAccounts atomic.Int32

// AccountSQLiteWork starts counting for the database file at path. Call it
// before the file is opened: memory mapping is off for databases opened
// while any accounting runs, because mapped pages bypass the page cache.
// stop ends the accounting; SQLiteWork still answers afterwards.
func AccountSQLiteWork(path string) (stop func()) {
	gate := gateFor(sqliteFileURI(path))
	if gate == nil {
		return func() {}
	}
	gate.work.Store(&sqliteWork{statements: map[string]SQLiteStatementWork{}, steps: map[string]map[string]SQLiteStatementWork{}, step: sqliteWorkOpen})
	sqliteWorkAccounts.Add(1)
	var once sync.Once
	return func() { once.Do(func() { sqliteWorkAccounts.Add(-1) }) }
}

// SQLiteWork returns what each statement has cost on the database file at
// path since AccountSQLiteWork, keyed by its text.
func SQLiteWork(path string) map[string]SQLiteStatementWork {
	gate := gateFor(sqliteFileURI(path))
	if gate == nil {
		return nil
	}
	work := gate.work.Load()
	if work == nil {
		return nil
	}
	work.mu.Lock()
	defer work.mu.Unlock()
	out := make(map[string]SQLiteStatementWork, len(work.statements))
	for query, cost := range work.statements {
		out[query] = cost
	}
	return out
}

// settleWork leaves a new connection's schema out of the work of its first
// statement while any accounting runs: every connection reads the whole
// schema once, which says nothing about the statement that happens to come
// first.
func (c *sqliteConn) settleWork() {
	if c.gate == nil || sqliteWorkAccounts.Load() == 0 || c.gate.work.Load() == nil {
		return
	}
	status, ok := c.inner.(sqlite.DBStatus)
	q, qok := c.inner.(driver.QueryerContext)
	if !ok || !qok {
		return
	}
	if rows, err := q.QueryContext(context.Background(), "SELECT 1 FROM main.sqlite_schema LIMIT 1", nil); err == nil {
		_ = rows.Close()
	}
	_, _, _ = status.Status(sqlite.DBStatusCacheHit, true)
	_, _, _ = status.Status(sqlite.DBStatusCacheMiss, true)
	c.carried = 0
}

// accounting reports whether pages read on this connection are counted.
func (c *sqliteConn) accounting() bool {
	return c.gate != nil && sqliteWorkAccounts.Load() != 0 && c.gate.work.Load() != nil
}

// readWork returns the pages this connection has read since the counters
// were last read, and clears them.
func (c *sqliteConn) readWork() (int64, bool) {
	status, ok := c.inner.(sqlite.DBStatus)
	if !ok {
		return 0, false
	}
	hit, _, hitErr := status.Status(sqlite.DBStatusCacheHit, true)
	miss, _, missErr := status.Status(sqlite.DBStatusCacheMiss, true)
	if hitErr != nil || missErr != nil {
		return 0, false
	}
	return int64(hit) + int64(miss), true
}

// uncounted runs fn with what it reads left out of the accounting. What the
// connection read before fn, and has not been counted yet, stays with the
// next statement to finish, as it would without fn.
func (c *sqliteConn) uncounted(fn func()) {
	if !c.accounting() {
		fn()
		return
	}
	before, ok := c.readWork()
	fn()
	if !ok {
		return
	}
	_, _ = c.readWork()
	c.carried += before
}

// loadSchema brings the connection's copy of the schema up to date before a
// statement while accounting runs, and leaves that out of the count. A
// schema change on another connection (a table or index created, or an
// online upgrade's build) makes every other connection read the whole
// schema again, a few hundred pages however large the library is, and
// otherwise whichever statement next ran on each connection was charged for
// it: which one that is depends on timing.
func (c *sqliteConn) loadSchema() {
	if !c.accounting() {
		return
	}
	q, ok := c.inner.(driver.QueryerContext)
	if !ok {
		return
	}
	c.uncounted(func() {
		if rows, err := q.QueryContext(context.Background(), "SELECT 1 FROM main.sqlite_schema LIMIT 1", nil); err == nil {
			_ = rows.Close()
		}
	})
}

// SQLiteStepWork returns what each statement has cost on the database file
// at path since AccountSQLiteWork, by the step of opening it that ran it:
// each migration by its name (component/version), "statistics" for planner
// statistics, and "open" for everything else.
func SQLiteStepWork(path string) map[string]map[string]SQLiteStatementWork {
	gate := gateFor(sqliteFileURI(path))
	if gate == nil {
		return nil
	}
	work := gate.work.Load()
	if work == nil {
		return nil
	}
	work.mu.Lock()
	defer work.mu.Unlock()
	out := make(map[string]map[string]SQLiteStatementWork, len(work.steps))
	for step, statements := range work.steps {
		out[step] = make(map[string]SQLiteStatementWork, len(statements))
		for query, cost := range statements {
			out[step][query] = cost
		}
	}
	return out
}

type sqliteWorkKey struct{}

// accountStep names the step the statements that follow belong to, until
// the returned function restores the one before. The returned context lets
// the step name a part of itself (accountPart).
func accountStep(ctx context.Context, db *sql.DB, step string) (context.Context, func()) {
	gate := gateOfDB(ctx, db)
	if gate == nil {
		return ctx, func() {}
	}
	work := gate.work.Load()
	if work == nil {
		return ctx, func() {}
	}
	return context.WithValue(ctx, sqliteWorkKey{}, work), work.name(step)
}

// accountPart names a part of the step ctx accounts for: "resolver/23
// statistics".
func accountPart(ctx context.Context, part string) func() {
	work, _ := ctx.Value(sqliteWorkKey{}).(*sqliteWork)
	if work == nil {
		return func() {}
	}
	work.mu.Lock()
	step := work.step
	work.mu.Unlock()
	return work.name(step + " " + part)
}

func (w *sqliteWork) name(step string) func() {
	w.mu.Lock()
	before := w.step
	w.step = step
	w.mu.Unlock()
	return func() {
		w.mu.Lock()
		w.step = before
		w.mu.Unlock()
	}
}

// accountWork adds the pages this connection read since its last statement
// finished. database/sql serialises a connection, so the counters are read
// between statements.
func (c *sqliteConn) accountWork(query string) {
	if c.gate == nil {
		return
	}
	work := c.gate.work.Load()
	if work == nil {
		return
	}
	pages, ok := c.readWork()
	if !ok {
		return
	}
	pages += c.carried
	c.carried = 0
	work.mu.Lock()
	cost := work.statements[query]
	cost.Runs++
	cost.Pages += pages
	work.statements[query] = cost
	step := work.steps[work.step]
	if step == nil {
		step = map[string]SQLiteStatementWork{}
		work.steps[work.step] = step
	}
	cost = step[query]
	cost.Runs++
	cost.Pages += pages
	step[query] = cost
	work.mu.Unlock()
}
