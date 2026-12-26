// Package auditlog keeps Ether's audit log: every change made through the
// owner console and every event that matters, stored so the owner can search
// and filter what happened.
//
// It never stores request bodies. Console entries carry the route, the path
// pattern and the result; event entries carry approved fields after the
// event schema has masked its secret fields.
package auditlog

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
	"modernc.org/sqlite/lib"
)

func init() {
	store.Register("auditlog", 1, `
CREATE TABLE audit_log (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	at_ms INTEGER NOT NULL,
	category TEXT NOT NULL,
	action TEXT NOT NULL,
	label TEXT NOT NULL,
	actor TEXT NOT NULL DEFAULT '',
	actor_id INTEGER NOT NULL DEFAULT 0,
	target TEXT NOT NULL DEFAULT '',
	status INTEGER NOT NULL DEFAULT 0,
	details TEXT NOT NULL DEFAULT ''
);
CREATE INDEX audit_log_at ON audit_log(at_ms);
CREATE INDEX audit_log_category ON audit_log(category, id);
`)
	store.Register("auditlog", 2, `
CREATE INDEX audit_log_time_id ON audit_log(at_ms DESC, id DESC);
DROP INDEX audit_log_at;
`)
}

// Categories group entries for filtering. Events use their domain (the first
// part of the event type); console changes use CategoryConsole.
const (
	CategoryConsole = "console"
	CategoryPlugin  = "plugin"
)

// Bounds keep one entry and the whole log small.
const (
	MaxDetailsBytes = 8 << 10
	maxText         = 300
	DefaultLimit    = 50
	MaxLimit        = 200
	// DefaultRetention is how long entries are kept.
	DefaultRetention = 90 * 24 * time.Hour
	// MaxEntries caps the log; the oldest entries go first.
	MaxEntries = 200_000
	pruneEvery = time.Hour
)

// Entry is one line of the log.
type Entry struct {
	ID       int64           `json:"id"`
	At       time.Time       `json:"at"`
	Category string          `json:"category"`
	Action   string          `json:"action"`
	Label    string          `json:"label"`
	Actor    string          `json:"actor,omitempty"`
	ActorID  int64           `json:"actorId,omitempty"`
	Target   string          `json:"target,omitempty"`
	Status   int             `json:"status,omitempty"`
	Details  json.RawMessage `json:"details,omitempty"`
}

// Query selects a page of entries, newest first.
type Query struct {
	// Q matches label, action, actor, target and details, ignoring case.
	Q string
	// Categories keeps entries in any of these categories; empty keeps all.
	Categories []string
	// Cursor resumes before the (event time, ID) pair in the previous page's NextCursor.
	Cursor string
	// Before accepts the previous page's numeric Next for older clients.
	Before int64
	Limit  int
}

// CategoryCount is how many entries one category holds.
type CategoryCount struct {
	Category string `json:"category"`
	Count    int64  `json:"count"`
}

// Page is one page of results.
type Page struct {
	Entries    []Entry         `json:"entries"`
	Next       int64           `json:"next,omitempty"`
	NextCursor string          `json:"nextCursor,omitempty"`
	Categories []CategoryCount `json:"categories"`
}

// Store reads and writes the log.
type Store struct {
	db        *sql.DB
	now       func() time.Time
	retention time.Duration

	mu      sync.Mutex
	queue   chan Entry
	done    chan struct{}
	stop    context.CancelFunc
	closed  bool
	settled <-chan struct{} // read by the writer once it runs
	dropped atomic.Uint64
}

// NewStore returns a Store on db.
func NewStore(db *sql.DB) *Store {
	return &Store{db: db, now: time.Now, retention: DefaultRetention}
}

// Add stores one entry. Console and bus producers use Record.
func (s *Store) Add(ctx context.Context, e Entry) error {
	_, err := s.addBatch(ctx, []Entry{e}, s.now())
	return err
}

type batchFailure int

const (
	batchStop batchFailure = iota
	batchRetry
	batchSplit
)

// addBatch permits replay only before a commit attempt and after rollback
// succeeds. Begin failures are safe to retry because no writes have run.
func (s *Store) addBatch(ctx context.Context, batch []Entry, now time.Time) (failure batchFailure, err error) {
	tx, finish, err := store.BeginJoinedTx(ctx, store.WorkDB(ctx, s.db))
	if err != nil {
		return batchError(err, false), err
	}
	defer finish()
	if err := store.LockKey(ctx, store.DialectOf(s.db), tx, "audit-log"); err != nil {
		return batchError(err, false), err
	}
	cutoff := now.Add(-s.retention).UnixMilli()
	for _, e := range batch {
		if e.At.IsZero() {
			e.At = now
		}
		if e.At.UnixMilli() < cutoff {
			continue
		}
		details := ""
		if len(e.Details) > 0 && len(e.Details) <= MaxDetailsBytes && json.Valid(e.Details) {
			details = string(e.Details)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO audit_log(at_ms, category, action, label, actor, actor_id, target, status, details)
			 VALUES(?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			e.At.UnixMilli(), clip(e.Category, 40), clip(e.Action, maxText), clip(e.Label, maxText),
			clip(e.Actor, 80), e.ActorID, clip(e.Target, maxText), e.Status, details); err != nil {
			return batchError(err, true), err
		}
	}
	if err := trimAge(ctx, tx, cutoff); err != nil {
		return batchError(err, false), err
	}
	return batchStop, tx.Commit()
}

func batchError(err error, inserting bool) batchFailure {
	if store.IsRetryableWrite(err) || errors.Is(err, sql.ErrTxDone) {
		return batchRetry
	}
	var sqliteErr interface{ Code() int }
	if errors.As(err, &sqliteErr) {
		switch sqliteErr.Code() & 0xff {
		case sqlite3.SQLITE_BUSY, sqlite3.SQLITE_LOCKED:
			return batchRetry
		case sqlite3.SQLITE_CONSTRAINT, sqlite3.SQLITE_TOOBIG:
			if inserting {
				return batchSplit
			}
		}
	}
	var pgErr interface{ SQLState() string }
	if errors.As(err, &pgErr) {
		state := pgErr.SQLState()
		switch state {
		case "40001", "40P01", "55P03": // serialization, deadlock, lock unavailable
			return batchRetry
		}
		if inserting && (strings.HasPrefix(state, "22") || strings.HasPrefix(state, "23") || state == "P0001") {
			return batchSplit
		}
	}
	return batchStop
}

func (s *Store) writeBatch(ctx context.Context, batch []Entry, now time.Time) {
	var failure batchFailure
	var err error
	retryErr := store.RetryWrite(ctx, time.Second, func(attempt context.Context) error {
		failure, err = s.addBatch(attempt, batch, now)
		if failure == batchRetry {
			// addBatch reached no commit and returned its connection.
			return errors.Join(context.DeadlineExceeded, err)
		}
		return nil
	})
	if retryErr != nil {
		err = errors.Join(err, retryErr)
	}
	if failure == batchSplit && len(batch) > 1 && ctx.Err() == nil {
		mid := len(batch) / 2
		s.writeBatch(ctx, batch[:mid], now)
		s.writeBatch(ctx, batch[mid:], now)
		return
	}
	if err != nil {
		slog.Warn("Audit log write failed", "entries", len(batch), "error", err)
	}
}

// Record enqueues an entry for the background writer. A full queue sheds
// entries and reports how many were lost without blocking either producer.
func (s *Store) Record(e Entry) {
	if e.At.IsZero() {
		e.At = s.now()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	if len(e.Details) > MaxDetailsBytes {
		e.Details = nil
	} else {
		e.Details = bytes.Clone(e.Details)
	}
	s.startLocked()
	select {
	case s.queue <- e:
	default:
		select {
		case <-s.queue:
			n := s.dropped.Add(1)
			if n == 1 || n%1024 == 0 {
				slog.Warn("Audit log queue was full; replaced an older entry", "dropped", n)
			}
		default:
		}
		s.queue <- e
	}
}

func (s *Store) startLocked() {
	if s.queue == nil {
		s.queue = make(chan Entry, 2048)
		s.done = make(chan struct{})
		ctx, stop := context.WithCancel(perftrace.WithOrigin(context.Background(), "audit log"))
		s.stop = stop
		go s.writeLoop(ctx, s.queue, s.done)
	}
}

// Start runs retention even while no events arrive.
func (s *Store) Start() { s.StartSettling(nil) }

// StartSettling is Start for a server that has just started: the first cleaning
// waits for settled, when that is not nil.
func (s *Store) StartSettling(settled <-chan struct{}) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.settled = settled
	if !s.closed {
		s.startLocked()
	}
}

// Close flushes pending entries before the database closes.
func (s *Store) Close() {
	s.mu.Lock()
	if !s.closed && s.queue != nil {
		close(s.queue)
	}
	s.closed = true
	done, stop := s.done, s.stop
	s.mu.Unlock()
	if done != nil {
		timer := time.NewTimer(5 * time.Second)
		defer timer.Stop()
		select {
		case <-done:
		case <-timer.C:
			stop()
			<-done
		}
		stop()
	}
}

func (s *Store) writeLoop(ctx context.Context, queue <-chan Entry, done chan<- struct{}) {
	defer close(done)
	// One short write at a time: it yields to requests on SQLite, but does not
	// queue behind the long statements of PostgreSQL's background pool.
	ctx = store.WithSQLiteBackgroundWriter(ctx)
	ticker := time.NewTicker(pruneEvery)
	defer ticker.Stop()
	prune := func() {
		ctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		if err := s.Prune(ctx); err != nil {
			slog.Warn("Audit log retention failed", "error", err)
		}
	}
	settled := s.settled
	if settled == nil {
		prune()
	}
	batch := make([]Entry, 0, 64)
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-ticker.C:
			prune()
		case <-settled:
			settled = nil
			prune()
		case e, ok := <-queue:
			if !ok {
				return
			}
			batch = append(batch[:0], e)
		drain:
			for len(batch) < cap(batch) {
				select {
				case e, ok := <-queue:
					if !ok {
						break drain
					}
					batch = append(batch, e)
				default:
					break drain
				}
			}
			s.writeBatch(ctx, batch, s.now())
		}
	}
	if n := len(queue); n != 0 {
		slog.Warn("Audit log closed with pending entries", "entries", n)
	}
}

// List returns one page of entries, newest first, plus the size of every
// category so the console can show its filters.
func (s *Store) List(ctx context.Context, q Query) (Page, error) {
	page := Page{Entries: []Entry{}, Categories: []CategoryCount{}}
	if s == nil || s.db == nil {
		return page, nil
	}
	limit := q.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	if limit > MaxLimit {
		limit = MaxLimit
	}
	cutoff := s.now().Add(-s.retention).UnixMilli()
	dialect := store.DialectOf(s.db)
	opts := &sql.TxOptions{ReadOnly: true}
	if dialect == store.Postgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := s.db.BeginTx(ctx, opts)
	if err != nil {
		return page, err
	}
	defer tx.Rollback()

	where := []string{"at_ms >= ?"}
	args := []any{cutoff}
	var cats []string
	for _, c := range q.Categories {
		if c = strings.TrimSpace(c); c != "" {
			cats = append(cats, c)
		}
	}
	if len(cats) > 0 {
		// One bind parameter keeps large category selections within the
		// database parameter limit. IN ignores repeated category names.
		values, err := json.Marshal(cats)
		if err != nil {
			return page, err
		}
		predicate := "category IN (SELECT value FROM json_each(?))"
		if dialect == store.Postgres {
			predicate = "category IN (SELECT jsonb_array_elements_text(CAST(? AS jsonb)))"
		}
		where = append(where, predicate)
		args = append(args, string(values))
	}
	if atMS, id, ok := parseCursor(q.Cursor); ok {
		where = append(where, "(at_ms, id) < (?, ?)")
		args = append(args, atMS, id)
	} else if q.Before > 0 {
		// Resolve older numeric cursors while the anchor still exists.
		// If it aged out, preserve the original ID boundary.
		var atMS int64
		err := tx.QueryRowContext(ctx, "SELECT at_ms FROM audit_log WHERE id = ?", q.Before).Scan(&atMS)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			where = append(where, "id < ?")
			args = append(args, q.Before)
		case err != nil:
			return page, err
		default:
			where = append(where, "(at_ms, id) < (?, ?)")
			args = append(args, atMS, q.Before)
		}
	}
	if text := strings.TrimSpace(q.Q); text != "" {
		fold := "unicode_lower"
		if dialect == store.Postgres {
			fold = "lower"
		}
		var ors []string
		for _, col := range []string{"label", "action", "actor", "target", "details"} {
			ors = append(ors, store.Contains(dialect, fold+"("+col+")", fold+"(?)"))
			args = append(args, text)
		}
		where = append(where, "("+strings.Join(ors, " OR ")+")")
	}
	query := `SELECT id, at_ms, category, action, label, actor, actor_id, target, status, details FROM audit_log
		WHERE ` + strings.Join(where, " AND ") + " ORDER BY at_ms DESC, id DESC LIMIT ?"

	args = append(args, limit+1)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return page, err
	}
	defer rows.Close()
	for rows.Next() {
		var e Entry
		var atMS int64
		var details string
		if err := rows.Scan(&e.ID, &atMS, &e.Category, &e.Action, &e.Label, &e.Actor, &e.ActorID, &e.Target, &e.Status, &details); err != nil {
			return page, err
		}
		e.At = time.UnixMilli(atMS).UTC()
		if details != "" {
			e.Details = json.RawMessage(details)
		}
		page.Entries = append(page.Entries, e)
	}
	if err := rows.Err(); err != nil {
		return page, err
	}
	if len(page.Entries) > limit {
		page.Entries = page.Entries[:limit]
		last := page.Entries[limit-1]
		page.Next = last.ID
		page.NextCursor = strconv.FormatInt(last.At.UnixMilli(), 10) + "," + strconv.FormatInt(last.ID, 10)
	}
	counts, err := tx.QueryContext(ctx, `SELECT category, COUNT(*) FROM audit_log WHERE at_ms >= ? GROUP BY category ORDER BY category`, cutoff)
	if err != nil {
		return page, err
	}
	defer counts.Close()
	for counts.Next() {
		var c CategoryCount
		if err := counts.Scan(&c.Category, &c.Count); err != nil {
			return page, err
		}
		page.Categories = append(page.Categories, c)
	}
	return page, counts.Err()
}

// Prune removes entries older than the retention and beyond MaxEntries.
func (s *Store) Prune(ctx context.Context) error {
	if s == nil || s.db == nil {
		return nil
	}
	cutoff := s.now().Add(-s.retention).UnixMilli()
	db := store.WorkDB(ctx, s.db)
	// With nothing past retention or the cap, the usual case, prune takes
	// no writer turn.
	expired, err := hasExpired(ctx, db, cutoff)
	if err != nil {
		return err
	}
	if _, _, over, err := capBoundary(ctx, db); err != nil || (!expired && !over) {
		return err
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := store.LockKey(ctx, store.DialectOf(s.db), tx, "audit-log"); err != nil {
		return err
	}
	if err := trimAge(ctx, tx, cutoff); err != nil {
		return err
	}
	// The first row beyond the cap is an inclusive deletion boundary.
	if atMS, id, over, err := capBoundary(ctx, tx); err != nil {
		return err
	} else if over {
		if _, err := tx.ExecContext(ctx, `DELETE FROM audit_log WHERE (at_ms, id) <= (?, ?)`, atMS, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

type auditQuerier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func hasExpired(ctx context.Context, q auditQuerier, cutoff int64) (bool, error) {
	var found bool
	err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM audit_log WHERE at_ms < ?)`, cutoff).Scan(&found)
	return found, err
}

// trimAge deletes entries past retention, when there are any. Every batch
// runs it; the entry cap is Prune's.
func trimAge(ctx context.Context, tx *sql.Tx, cutoff int64) error {
	if expired, err := hasExpired(ctx, tx, cutoff); err != nil || !expired {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM audit_log WHERE at_ms < ?`, cutoff)
	return err
}

// capBoundary is the newest entry beyond MaxEntries, when the log holds
// more. One indexed walk finds it even if the IDs are sparse.
func capBoundary(ctx context.Context, q auditQuerier) (atMS, id int64, over bool, err error) {
	err = q.QueryRowContext(ctx, `SELECT at_ms, id FROM audit_log
		ORDER BY at_ms DESC, id DESC LIMIT 1 OFFSET ?`, MaxEntries).Scan(&atMS, &id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, false, nil
	}
	return atMS, id, err == nil, err
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func parseCursor(cursor string) (atMS, id int64, ok bool) {
	at, after, found := strings.Cut(cursor, ",")
	if !found {
		return 0, 0, false
	}
	atMS, atErr := strconv.ParseInt(at, 10, 64)
	id, idErr := strconv.ParseInt(after, 10, 64)
	return atMS, id, atErr == nil && idErr == nil && id > 0
}
