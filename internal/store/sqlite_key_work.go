package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// SQLiteKeyWork is SQLiteCommitWork whose triggers queue integer keys: a
// title whose derived rows must be rebuilt, a season whose dates must be
// recomputed. The work is a function of the keys alone. It reads the rows
// as they stand at commit, so a key queued twice in a transaction is
// worked once, and a key whose row was deleted is worked as gone.
//
// Each work has a durable queue in the database file, which the persistent
// triggers write (Enqueue), and each writer connection a TEMP copy of the
// keys its own writes queued, which Apply reads. Keys that a connection
// without the copy left in the durable queue (the sqlite3 shell, another
// program) are worked by Repair.
type SQLiteKeyWork struct {
	// Name identifies the work in errors and logs.
	Name string
	// Queue is the durable queue table. Its columns are Columns, its
	// primary key all of them (Schema).
	Queue   string
	Columns []string
	// Tables are the tables whose triggers queue keys (SQLiteCommitWork).
	Tables []string
	// Apply performs the work for the keys in Queued() with an id up to
	// ?1. It may queue more keys, of this work or another.
	Apply func(ctx context.Context, conn SQLiteWorkConn, high int64) error
}

// sqliteKeyWorkPasses bounds how often a work's Apply may queue keys of the
// same work for one commit.
const sqliteKeyWorkPasses = 8

// SQLiteKeyWorkBatch is how many orphaned keys one repair step takes.
const SQLiteKeyWorkBatch = 500

// Schema is the DDL of the durable queue.
func (w SQLiteKeyWork) Schema() string {
	cols := make([]string, len(w.Columns))
	for i, c := range w.Columns {
		cols[i] = c + " INTEGER NOT NULL"
	}
	return "CREATE TABLE IF NOT EXISTS " + w.Queue + " (" + strings.Join(cols, ",") +
		",PRIMARY KEY(" + strings.Join(w.Columns, ",") + ")) WITHOUT ROWID;\n"
}

// Enqueue is the trigger step that queues one key, given as one SQL
// expression per column. A key already queued is rewritten in place, so
// the connection's TEMP copy sees it again.
func (w SQLiteKeyWork) Enqueue(values ...string) string {
	if len(values) != len(w.Columns) {
		panic("store: " + w.Name + ": Enqueue takes one value per column")
	}
	first := w.Columns[0]
	return "INSERT INTO " + w.Queue + "(" + strings.Join(w.Columns, ",") + ") VALUES(" + strings.Join(values, ",") +
		") ON CONFLICT(" + strings.Join(w.Columns, ",") + ") DO UPDATE SET " + first + "=excluded." + first + ";"
}

// EnqueueWhen is Enqueue as a step that queues the key only where cond
// holds. The WHERE also keeps the upsert's ON from reading as a join
// constraint.
func (w SQLiteKeyWork) EnqueueWhen(cond string, values ...string) string {
	if len(values) != len(w.Columns) {
		panic("store: " + w.Name + ": EnqueueWhen takes one value per column")
	}
	first := w.Columns[0]
	return "INSERT INTO " + w.Queue + "(" + strings.Join(w.Columns, ",") + ") SELECT " + strings.Join(values, ",") + " WHERE " + cond +
		" ON CONFLICT(" + strings.Join(w.Columns, ",") + ") DO UPDATE SET " + first + "=excluded." + first + ";"
}

// Queued is the connection's TEMP copy of the keys it queued: an id, in
// queueing order, and Columns.
func (w SQLiteKeyWork) Queued() string { return SQLiteKeyQueued(w.Queue) }

// SQLiteKeyQueued is Queued for the work whose durable queue is queue.
func SQLiteKeyQueued(queue string) string { return "temp." + queue + "_queued" }

// PendingAny asks whether the durable queue holds anything.
func (w SQLiteKeyWork) PendingAny() string {
	return "SELECT EXISTS(SELECT 1 FROM main." + w.Queue + ")"
}

func (w SQLiteKeyWork) cols(prefix string) string {
	out := make([]string, len(w.Columns))
	for i, c := range w.Columns {
		out[i] = prefix + c
	}
	return strings.Join(out, ",")
}

// session installs the TEMP copy. A key queued again while the commit work
// runs moves to the end, past the ids it is working, so that it is worked
// again and stays queued until it is.
func (w SQLiteKeyWork) session() string {
	cols := make([]string, len(w.Columns))
	for i, c := range w.Columns {
		cols[i] = c + " INTEGER NOT NULL"
	}
	queued := w.Queued()
	copy := " INSERT INTO " + queued + "(" + w.cols("") + ") VALUES(" + w.cols("NEW.") + ")" +
		" ON CONFLICT(" + w.cols("") + ") DO UPDATE SET id=(SELECT MAX(id)+1 FROM " + queued + ");"
	return "CREATE TEMP TABLE IF NOT EXISTS " + w.Queue + "_queued (id INTEGER PRIMARY KEY," + strings.Join(cols, ",") +
		",UNIQUE(" + w.cols("") + "));\n" +
		"CREATE TEMP TRIGGER IF NOT EXISTS " + w.Queue + "_queue_insert AFTER INSERT ON main." + w.Queue + " BEGIN" + copy + " END;\n" +
		"CREATE TEMP TRIGGER IF NOT EXISTS " + w.Queue + "_queue_update AFTER UPDATE ON main." + w.Queue + " BEGIN" + copy + " END;\n"
}

func (w SQLiteKeyWork) setup(ctx context.Context, session SQLiteSession) (bool, error) {
	ready, err := session.QueryBoolContext(ctx, "SELECT EXISTS(SELECT 1 FROM main.sqlite_schema WHERE type='table' AND name='"+w.Queue+"')")
	if err != nil || !ready {
		return ready, err
	}
	err = session.ExecContext(ctx, w.session())
	return err == nil, err
}

// Run works the keys queued on conn and takes them off both queues.
func (w SQLiteKeyWork) Run(ctx context.Context, conn SQLiteWorkConn) error {
	queued := w.Queued()
	claim := "SELECT COALESCE(MAX(id),0) FROM " + queued
	keys := w.cols("")
	done := "DELETE FROM main." + w.Queue + " WHERE (" + keys + ") IN (SELECT " + keys + " FROM " + queued + " WHERE id<=?1)"
	if len(w.Columns) == 1 {
		done = "DELETE FROM main." + w.Queue + " WHERE " + keys + " IN (SELECT " + keys + " FROM " + queued + " WHERE id<=?1)"
	}
	queuedDone := "DELETE FROM " + queued + " WHERE id<=?1"
	var high [1]int64
	for pass := 0; ; pass++ {
		if _, err := conn.Ints(ctx, claim, high[:]); err != nil {
			return err
		}
		if high[0] == 0 {
			return nil
		}
		if pass == sqliteKeyWorkPasses {
			return fmt.Errorf("%s keeps queueing more", w.Name)
		}
		if err := w.Apply(ctx, conn, high[0]); err != nil {
			return err
		}
		for _, statement := range []string{done, queuedDone} {
			if _, err := conn.Exec(ctx, statement, high[0]); err != nil {
				return err
			}
		}
	}
}

// Repair works one batch of keys that a connection without the TEMP copy
// left in the durable queue, on a transaction of a connection with it, and
// reports whether the durable queue is now empty.
func (w SQLiteKeyWork) Repair(ctx context.Context, tx *sql.Tx) (bool, error) {
	var ready bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM temp.sqlite_schema WHERE type='table' AND name='"+w.Queue+"_queued')").Scan(&ready); err != nil {
		return false, err
	}
	if !ready {
		return false, errors.New("store: " + w.Name + " is not installed on this SQLite connection")
	}
	result, err := tx.ExecContext(ctx, "INSERT INTO "+w.Queued()+"("+w.cols("")+") SELECT "+w.cols("")+" FROM main."+w.Queue+
		" WHERE 1 ORDER BY "+w.cols("")+" LIMIT ? ON CONFLICT DO NOTHING", SQLiteKeyWorkBatch)
	if err != nil {
		return false, err
	}
	taken, err := result.RowsAffected()
	if err != nil {
		return false, err
	}
	return taken < SQLiteKeyWorkBatch, w.Run(ctx, SQLiteTxWork(tx))
}

// sqliteKeyWorkQueues are the durable queues of every registered key work.
var sqliteKeyWorkQueues []string

// SQLiteKeyWorkQueues returns the durable queue table of every registered
// SQLiteKeyWork. Each must be maintained by exactly one restore hook
// (RegisterRestore): a queue is a local table no dump carries, so a restore
// would otherwise replay the triggers that fill it and redo, at commit, work
// for every restored row that the dump or a restore hook already did.
func SQLiteKeyWorkQueues() []string {
	regMu.Lock()
	defer regMu.Unlock()
	return slices.Clone(sqliteKeyWorkQueues)
}

// Register adds the work to every SQLite writer connection.
func (w SQLiteKeyWork) Register() {
	if w.Name == "" || w.Queue == "" || len(w.Columns) == 0 || len(w.Tables) == 0 || w.Apply == nil {
		panic("store: SQLiteKeyWork requires a name, queue, columns, tables and apply function")
	}
	regMu.Lock()
	sqliteKeyWorkQueues = append(sqliteKeyWorkQueues, w.Queue)
	regMu.Unlock()
	RegisterSQLiteCommitWork(SQLiteCommitWork{
		Name:    w.Name,
		Setup:   w.setup,
		Tables:  w.Tables,
		Pending: "SELECT EXISTS(SELECT 1 FROM " + w.Queued() + ")",
		Run:     w.Run,
		Orphans: w.PendingAny(),
		Repair:  w.Repair,
	})
}

// SQLiteTxWork runs queued work on a transaction the caller commits.
func SQLiteTxWork(tx *sql.Tx) SQLiteWorkConn { return sqliteTxWork{tx} }

type sqliteTxWork struct{ tx *sql.Tx }

func sqliteTxArgs(args []int64) []any {
	out := make([]any, len(args))
	for i, arg := range args {
		out[i] = arg
	}
	return out
}

func (w sqliteTxWork) Exec(ctx context.Context, query string, args ...int64) (int64, error) {
	result, err := w.tx.ExecContext(ctx, query, sqliteTxArgs(args)...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (w sqliteTxWork) Ints(ctx context.Context, query string, dest []int64, args ...int64) (bool, error) {
	columns := make([]any, len(dest))
	for i := range dest {
		columns[i] = &dest[i]
	}
	err := w.tx.QueryRowContext(ctx, query, sqliteTxArgs(args)...).Scan(columns...)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// SQLiteKeyWorkRepair is a migration's startup repair (RegisterSQLiteRepair)
// for keys left in the durable queues of works: whether any holds keys, and
// a step that works one batch of the first that does.
func SQLiteKeyWorkRepair(works ...SQLiteKeyWork) (pending string, batch func(context.Context, *sql.Tx) (bool, error)) {
	any := make([]string, len(works))
	for i, w := range works {
		any[i] = "EXISTS(SELECT 1 FROM main." + w.Queue + ")"
	}
	pending = "SELECT " + strings.Join(any, " OR ")
	return pending, func(ctx context.Context, tx *sql.Tx) (bool, error) {
		for _, w := range works {
			var queued bool
			if err := tx.QueryRowContext(ctx, w.PendingAny()).Scan(&queued); err != nil {
				return false, err
			}
			if !queued {
				continue
			}
			if done, err := w.Repair(ctx, tx); err != nil || !done {
				return false, err
			}
		}
		var left bool
		err := tx.QueryRowContext(ctx, pending).Scan(&left)
		return !left, err
	}
}
