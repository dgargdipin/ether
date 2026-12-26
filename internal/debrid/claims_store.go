package debrid

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"log/slog"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

// Debrid claims.
//
// A claim is one row per attempt to add something to a provider account:
// what was asked, by whom, and what the provider's answer proved about who
// made the item. The rows are shared by every node and travel in backups.
//
// The contract. The record is a record only: an add is never delayed or
// refused by it. Each add queues its row on one ordered writer per node
// and goes out at once, whatever the lane, whether the database is
// working, stuck or failing, and whether the queue has room (a full queue
// drops the statement and counts it). The writer shares the store's write
// gate with every other writer of the process but never queues for it: it
// takes the gate only when it is free and otherwise tries again after a
// pause, and once it holds it a statement has claimWriteTimeout: another
// writer of the process that queues behind it waits that long plus the
// time SQLite takes to notice the cancellation (a few milliseconds when
// measured). That is not a wall-clock bound when the filesystem itself
// stalls, or when another process holds the database's lock, where the
// claim statement waits in SQLite's busy handler until its deadline (any
// base writer waits there too). The removal rule reads the rows: it
// removes on the strength of a claim only when its row committed; a row
// that was lost (dropped, refused by the database, out of time, abandoned
// at shutdown) means its item is never removed by the rule: a leftover,
// never a wrongful removal.
//
// What the rule relies on. It requires a committed, explicit
// outcome that makes the item eligible, never an acknowledgement alone:
// an ack that committed can stay without its settlement when the queue
// later drops both the settlement and the "unclear" update that marks a
// lost statement. Plugin rows carry no account identity (their account
// fingerprint is the plugin's id, the same across credential changes), so
// they are never a basis for removal; removals of plugin items are
// recorded for the record only.
//
// The answer completes the row ("acked" with the item id, "refused", or
// "unclear" when no answer arrived). Once a statement of a row is lost,
// later statements may only mark it unclear. Rows still "sent" from an
// earlier run are marked "unclear" at start: the provider may have made
// the item, and nobody knows its id. Debridge link refreshes have no row
// and are counted as untracked.
//
// Times are Unix milliseconds.

func init() {
	store.Register("debrid", 8, claimsTableSQL)
}

const claimsTableSQL = `
CREATE TABLE debrid_claims (
  claim_id TEXT PRIMARY KEY,
  provider_id TEXT NOT NULL,
  provider_kind TEXT NOT NULL,
  account_fp TEXT NOT NULL,
  info_hash TEXT NOT NULL,
  node_id TEXT NOT NULL DEFAULT '',
  install_id TEXT NOT NULL DEFAULT '',
  lane TEXT NOT NULL DEFAULT '',
  site TEXT NOT NULL DEFAULT '',
  purpose TEXT NOT NULL,
  cached_only INTEGER NOT NULL DEFAULT 0,
  state TEXT NOT NULL,
  sent_at INTEGER NOT NULL,
  acked_at INTEGER NOT NULL DEFAULT 0,
  item_id TEXT NOT NULL DEFAULT '',
  item_kind TEXT NOT NULL DEFAULT '',
  alt_id TEXT NOT NULL DEFAULT '',
  origin TEXT NOT NULL DEFAULT 'unknown',
  proof TEXT NOT NULL DEFAULT 'none',
  evidence TEXT NOT NULL DEFAULT '',
  baseline_at INTEGER NOT NULL DEFAULT 0,
  baseline_complete INTEGER NOT NULL DEFAULT 0,
  selection TEXT NOT NULL DEFAULT '',
  outcome TEXT NOT NULL DEFAULT '',
  cleanup_due INTEGER NOT NULL DEFAULT 0,
  remove_state TEXT NOT NULL DEFAULT '',
  remove_started_at INTEGER NOT NULL DEFAULT 0,
  removed_at INTEGER NOT NULL DEFAULT 0,
  removed_by TEXT NOT NULL DEFAULT '',
  remove_confirmed INTEGER NOT NULL DEFAULT 0,
  revision INTEGER NOT NULL DEFAULT 1
);
CREATE INDEX debrid_claims_item ON debrid_claims(account_fp, item_kind, item_id);
CREATE INDEX debrid_claims_hash ON debrid_claims(account_fp, info_hash, sent_at);
CREATE INDEX debrid_claims_state ON debrid_claims(state, sent_at);
CREATE INDEX debrid_claims_prunable ON debrid_claims(sent_at) WHERE ` + claimPrunable + `;`

// claimPrunable is the claims retention may delete once they are old: the
// index and the delete must use this same text for the index to serve it.
const claimPrunable = `(state IN ('refused', 'not-added') OR removed_at>0 OR (state='acked' AND item_kind IN ('stream', 'transfer')))`

// claimPruneQuery deletes one batch of old prunable claims (see prune).
const claimPruneQuery = `DELETE FROM debrid_claims WHERE claim_id IN (SELECT claim_id FROM debrid_claims WHERE ` + claimPrunable + ` AND sent_at<? ORDER BY sent_at LIMIT ?)`

// Claim states.
const (
	claimSent    = "sent"
	claimAcked   = "acked"
	claimRefused = "refused"
	claimUnclear = "unclear"
	// claimNotAdded is an answer that says the call added nothing.
	claimNotAdded = "not-added"
)

// What an answer proved about who made the item (origin) and how strongly
// (proof).
const (
	originCreated    = "created"
	originReused     = "reused"
	originReconciled = "reconciled"
	originUnknown    = "unknown"

	proofStrong  = "strong"
	proofADFresh = "ad-fresh-absence"
	proofPartial = "partial"
	proofWeak    = "weak"
	proofNone    = "none"
)

// Purposes. Only trial and download have producers today; the others are
// named so the column needs no second migration.
const (
	purposeTrial    = "trial"    // a cached-only look that adds to the account
	purposeDownload = "download" // a download left on the account
	purposeAddNow   = "add-now"
	purposeRestore  = "restore"
	purposeKeepNew  = "keep-new"
	purposeReplace  = "replace"
)

// Item kinds.
const (
	itemTorrent  = "torrent"
	itemQueued   = "queued"   // TorBox: a queued entry, not yet a torrent
	itemTransfer = "transfer" // Premiumize: a cloud transfer
	itemStream   = "stream"   // Debridge: a provisioned stream
	itemPlugin   = "plugin"
)

const (
	// claimQueueLimit bounds the writer's queue. Past it a statement is
	// dropped and counted; the add it belongs to goes out all the same.
	claimQueueLimit = 4096
	// claimExtraLimit bounds, apart from claimQueueLimit, the statements of
	// creation records added later (claimScope.beginExtra): they never take
	// a place the claims and removals counted in claimQueueLimit could use.
	claimExtraLimit = 512
	// claimWriteTimeout bounds one statement once it holds the store's
	// write gate (it never waits for the gate: see run), so a claim
	// statement keeps any other writer, Play's Real-Debrid add pacing
	// included, waiting about this long: SQLite notices the cancellation
	// between steps of the statement, so one blocked in the kernel (a
	// write or fsync that stalls) holds the gate until it returns, as any
	// writer would. Under WAL with synchronous=NORMAL
	// and no automatic checkpoint a commit appends to the WAL without an
	// fsync: a claim insert commits in about 0.2 ms at p99 (measured on a
	// test store), and 25 ms leaves a hundred times that for a slow disk or
	// a busy machine. A statement that runs out of time is lost like a
	// dropped one: counted, and its row is at best unclear. A race-detector
	// build runs SQLite about ten times slower and scales it to match.
	claimWriteTimeout = 25 * time.Millisecond * raceSlowdown
	// claimPostgresWriteTimeout bounds one statement on PostgreSQL, where
	// there is no process-wide single-writer gate to hold open and a
	// networked round-trip, cold connection, or prune batch can take longer
	// than claimWriteTimeout.
	claimPostgresWriteTimeout = 2 * time.Second
	// claimGateBackoff and claimGateBackoffMax pace the retries of a
	// statement that found the write gate held: the gate's holders keep it
	// for milliseconds, so the first retry is soon and the pause doubles up
	// to the cap while it stays held.
	claimGateBackoff    = time.Millisecond
	claimGateBackoffMax = 50 * time.Millisecond
	// claimPruneBatch is how many old claims one retention statement
	// deletes: small enough to finish well inside claimWriteTimeout.
	claimPruneBatch = 100
	// claimCleanupWindow is how long after the answer a trial the add made
	// may still be finished.
	claimCleanupWindow = 30 * time.Second
	// claimRetention is how long finished claims are kept.
	claimRetention = 90 * 24 * time.Hour
)

// claimDrainWait bounds the whole drain at shutdown; a test may shorten it.
var claimDrainWait = 5 * time.Second

func newClaimID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// errClaimAbandoned is a statement still queued when the shutdown drain
// ran out of time.
var errClaimAbandoned = errors.New("debrid: add claim abandoned at shutdown")

// errClaimDropped is a statement the full queue had no room for.
var errClaimDropped = errors.New("debrid: add claim queue full")

// claimWriter is one ordered queue per node. Statements run one at a time
// in the order they were queued, so a row's completion never overtakes its
// insert. The goroutine starts with the first statement and ends when the
// queue is empty.
type claimWriter struct {
	db  *sql.DB
	log *slog.Logger

	// ctx ends when the shutdown drain runs out of time: the statement in
	// flight is cancelled and the rest are abandoned.
	ctx  context.Context
	stop context.CancelFunc

	mu      sync.Mutex
	queue   []claimOp
	extra   int // statements in queue with extra set
	running bool
	closed  bool
	wg      sync.WaitGroup

	// beforeWrite, when set by a test, runs before each statement: an
	// explicit point to stall the writer (until ctx ends, at the latest).
	// False drops the statement, as a crash would lose it. ctx carries the
	// statement's kind (claimOpKindKey).
	beforeWrite func(ctx context.Context) bool
	// onEnqueue, when set by a test, runs after a statement is queued.
	onEnqueue func()
	// timeout bounds one statement: claimStatementTimeout on SQLite, or at
	// least claimPostgresWriteTimeout on PostgreSQL.
	timeout time.Duration
}

// claimOpKindKey carries a statement's kind to beforeWrite.
type claimOpKindKey struct{}

// claimStatementTimeout is the SQLite statement deadline newClaimWriter gives
// a writer: claimWriteTimeout. Tests that count rows raise it, so that a slow
// test machine loses no statement to the deadline.
var claimStatementTimeout = claimWriteTimeout

func claimWriterTimeout(db *sql.DB, base time.Duration) time.Duration {
	if store.DialectOf(db) == store.Postgres && base < claimPostgresWriteTimeout {
		return claimPostgresWriteTimeout
	}
	return base
}

type claimOp struct {
	kind  string // what the statement does, for the drop counters
	query string
	args  []any
	// exec optionally runs the statement with a fence.
	exec func(context.Context, string, ...any) (sql.Result, error)
	// notifyTx optionally publishes when the statement changes rows, in the
	// same transaction on the writer's goroutine.
	notifyTx func(context.Context, *sql.Tx) error
	// withTimeout lets tests expire the statement context on demand.
	withTimeout func(context.Context, time.Duration) (context.Context, context.CancelFunc)
	// after hears the statement's result, on the writer's goroutine (or
	// the caller's when the queue does not take it). It must not block.
	after func(error)
	// gate, when set, may rewrite the statement right before it runs (an
	// attempt whose earlier statement was lost writes only "unclear").
	gate func(*claimOp)
	// existsQuery checks for rows to update using args[1:]. Only the writer
	// runs it, and only a successful check finding no rows skips the update.
	existsQuery string
	// rows, when set, hears how many rows a statement that succeeded
	// changed, on the writer's goroutine. It must not block.
	rows func(int64)
	// extra: a creation record's statement, counted in claimExtraLimit.
	extra bool
}

func newClaimWriter(db *sql.DB, log *slog.Logger) *claimWriter {
	if db == nil {
		return nil
	}
	ctx, stop := context.WithCancel(context.Background())
	return &claimWriter{db: db, log: log, ctx: ctx, stop: stop, timeout: claimWriterTimeout(db, claimStatementTimeout)}
}

// enqueue adds op to the queue and returns at once; it never waits for
// the writer. A full or closed queue does not take it: op's after sees
// the error, and the drop is counted by kind.
func (w *claimWriter) enqueue(op claimOp) bool {
	w.mu.Lock()
	full := len(w.queue)-w.extra >= claimQueueLimit
	if op.extra {
		full = w.extra >= claimExtraLimit
	}
	if w.closed || full {
		err := errClaimDropped
		if w.closed {
			err = errClaimAbandoned
			claimsAbandoned.Add(1)
		} else {
			claimDrops.add(op.kind)
		}
		w.mu.Unlock()
		if op.after != nil {
			op.after(err)
		}
		return false
	}
	w.queue = append(w.queue, op)
	if op.extra {
		w.extra++
	}
	if !w.running {
		w.running = true
		w.wg.Add(1)
		go w.run()
	}
	hook := w.onEnqueue
	w.mu.Unlock()
	if hook != nil {
		hook()
	}
	return true
}

// next puts op at the head of the queue, past its limit and while it
// closes: only the writer's goroutine calls it, for a statement that
// completes the one it just ran.
func (w *claimWriter) next(op claimOp) {
	w.mu.Lock()
	w.queue = slices.Insert(w.queue, 0, op)
	w.mu.Unlock()
}

func (w *claimWriter) run() {
	defer w.wg.Done()
	for {
		w.mu.Lock()
		if len(w.queue) == 0 {
			w.running = false
			w.mu.Unlock()
			return
		}
		op := w.queue[0]
		w.queue[0] = claimOp{}
		w.queue = w.queue[1:]
		if op.extra {
			w.extra--
		}
		hook := w.beforeWrite
		w.mu.Unlock()
		if w.ctx.Err() != nil {
			claimsAbandoned.Add(1)
			if op.after != nil {
				op.after(errClaimAbandoned)
			}
			continue
		}
		if op.gate != nil {
			op.gate(&op)
		}
		if op.existsQuery != "" {
			var found bool
			if err := w.db.QueryRowContext(w.ctx, op.existsQuery, op.args[1:]...).Scan(&found); err == nil && !found {
				op.query = ""
			}
		}
		write := hook == nil || hook(context.WithValue(w.ctx, claimOpKindKey{}, op.kind))
		var err error
		if !write {
			err = errClaimDropped
		} else if op.query != "" {
			var res sql.Result
			res, err = w.exec(op)
			switch {
			case errors.Is(err, errClaimAbandoned):
				claimsAbandoned.Add(1)
			case err != nil:
				claimsFailed.Add(1)
				if w.log != nil {
					w.log.Debug("debrid: record add claim", "err", err)
				}
			case op.rows != nil:
				if n, rerr := res.RowsAffected(); rerr == nil {
					op.rows(n)
				}
			}
		}
		if op.after != nil {
			op.after(err)
		}
	}
}

// exec runs a claim operation without ever queueing at the store's write
// gate: when another writer holds it, the statement stays at the head of
// this queue and is tried again after a pause, so the claims record never
// waits ahead of anyone. Once it holds the gate the statement has the
// writer's timeout (claimWriteTimeout on SQLite, claimPostgresWriteTimeout
// on PostgreSQL, outside tests). Shutdown ends the retries (errClaimAbandoned).
func (w *claimWriter) exec(op claimOp) (sql.Result, error) {
	pause := claimGateBackoff
	withTimeout := op.withTimeout
	if withTimeout == nil {
		withTimeout = context.WithTimeout
	}
	exec := op.exec
	switch {
	case op.notifyTx != nil:
		exec = func(ctx context.Context, query string, args ...any) (sql.Result, error) {
			tx, err := w.db.BeginTx(ctx, nil)
			if err != nil {
				return nil, err
			}
			defer tx.Rollback()
			res, err := tx.ExecContext(ctx, query, args...)
			if err != nil {
				return nil, err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return nil, err
			}
			if n != 0 {
				if err := op.notifyTx(ctx, tx); err != nil {
					return nil, err
				}
			}
			return res, tx.Commit()
		}
	case exec == nil:
		exec = w.db.ExecContext
	}
	for {
		ctx, cancel := withTimeout(store.WithoutSQLiteWriterWait(w.ctx), w.timeout)
		res, err := exec(ctx, op.query, op.args...)
		cancel()
		// The gate refused at once. A write that waited at the gate until
		// its deadline also reports a writer wait, with the deadline: that
		// one queued, so it is a failure, never a retry.
		if !errors.Is(err, store.ErrWriteGateBusy) || errors.Is(err, context.DeadlineExceeded) {
			return res, err
		}
		claimsGateBusy.Add(1)
		t := time.NewTimer(pause)
		select {
		case <-t.C:
		case <-w.ctx.Done():
			t.Stop()
			return nil, errClaimAbandoned
		}
		pause = min(2*pause, claimGateBackoffMax)
	}
}

// prune queues the retention delete of claims older than cutoff on the
// writer, claimPruneBatch rows per statement, so it takes the write gate
// the same way as every claim statement: never waiting for it and holding
// it at most the writer's timeout. A full batch queues the next one; a lost
// batch ends this run, and the next prune starts again. The rows deleted
// are counted in claimsPruned, not in the prune job's total.
func (w *claimWriter) prune(cutoff time.Time) {
	if w == nil {
		return
	}
	var next func()
	next = func() {
		w.enqueue(claimOp{kind: "prune", query: claimPruneQuery, args: []any{cutoff.UnixMilli(), claimPruneBatch},
			rows: func(n int64) {
				claimsPruned.Add(uint64(n))
				if n >= claimPruneBatch {
					next()
				}
			}})
	}
	next()
}

// write queues one statement without waiting for it.
func (w *claimWriter) write(kind, query string, args ...any) {
	if w != nil {
		w.enqueue(claimOp{kind: kind, query: query, args: args})
	}
}

// close refuses later statements and drains the queue until ctx ends. It
// is the only call that waits for the writer (Service.Close). When ctx
// ends, whatever is still queued is abandoned and counted, each caller
// hearing errClaimAbandoned; the statement in flight is cancelled, and
// close returns at most claimWriteTimeout later whether or not it did.
func (w *claimWriter) close(ctx context.Context) {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	drained := make(chan struct{})
	go func() {
		w.wg.Wait()
		close(drained)
	}()
	select {
	case <-drained:
	case <-ctx.Done():
		w.stop()
		// Whatever is still queued is abandoned now; the statement in flight
		// is cancelled and gets one statement's time to return. Close
		// returns then, even if it has not.
		w.mu.Lock()
		left := w.queue
		w.queue, w.extra = nil, 0
		w.mu.Unlock()
		for _, op := range left {
			claimsAbandoned.Add(1)
			if op.after != nil {
				op.after(errClaimAbandoned)
			}
		}
		t := time.NewTimer(claimWriteTimeout)
		defer t.Stop()
		select {
		case <-drained:
		case <-t.C:
		}
	}
	w.stop()
}

// markStale marks rows still "sent" from before start as unclear: an
// earlier run sent the add and never learned the answer. With an
// installation id only this installation's rows; without one the rows
// that name no installation and this cluster node; with neither, none.
func (w *claimWriter) markStale(installID, nodeID string, start time.Time) {
	if w == nil || installID == "" && nodeID == "" {
		return // nothing tells this run's rows from another's
	}
	if installID != "" {
		w.writeIfAny("stale", `SELECT EXISTS(SELECT 1 FROM debrid_claims WHERE state=? AND install_id=? AND sent_at<?)`,
			`UPDATE debrid_claims SET state=?, revision=revision+1 WHERE state=? AND install_id=? AND sent_at<?`,
			claimUnclear, claimSent, installID, start.UnixMilli())
		return
	}
	w.writeIfAny("stale", `SELECT EXISTS(SELECT 1 FROM debrid_claims WHERE state=? AND install_id='' AND node_id=? AND sent_at<?)`,
		`UPDATE debrid_claims SET state=?, revision=revision+1 WHERE state=? AND install_id='' AND node_id=? AND sent_at<?`,
		claimUnclear, claimSent, nodeID, start.UnixMilli())
}

// writeIfAny queues an update whose first argument is the value it sets;
// right before it runs, exists (taking the remaining arguments) decides
// whether any row would change, so a start with nothing stale writes
// nothing. A failed check runs the update.
func (w *claimWriter) writeIfAny(kind, exists, query string, args ...any) {
	if w == nil {
		return
	}
	w.enqueue(claimOp{kind: kind, query: query, args: args, existsQuery: exists})
}

// Writer counters, logged with the removal shadow's summary.
var (
	claimsFailed    atomic.Uint64                           // statements the database refused
	claimsAbandoned atomic.Uint64                           // statements left at shutdown
	claimsGateBusy  atomic.Uint64                           // tries that found the write gate held (retried)
	claimsPruned    atomic.Uint64                           // old claims deleted by retention
	claimDrops      = &keyedCounter{n: map[string]uint64{}} // by statement kind
)

// keyedCounter counts events by key.
type keyedCounter struct {
	mu sync.Mutex
	n  map[string]uint64
}

func (d *keyedCounter) add(key string) {
	d.mu.Lock()
	d.n[key]++
	d.mu.Unlock()
}

// String is "key=n" pairs, sorted; "" when nothing was counted.
func (d *keyedCounter) String() string {
	d.mu.Lock()
	parts := make([]string, 0, len(d.n))
	for k, n := range d.n {
		parts = append(parts, k+"="+strconv.FormatUint(n, 10))
	}
	d.mu.Unlock()
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

func (d *keyedCounter) get(key string) uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.n[key]
}
