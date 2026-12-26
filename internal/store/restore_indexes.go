package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"sync"
	"time"
)

// A PostgreSQL restore builds a table's secondary indexes after its rows,
// on a few extra sessions while the restore session loads the next tables.
// On one session the builds were most of the load: catalog_titles alone has
// two hundred indexes, one of them a GIN index over a computed expression,
// and each build kept the restore waiting on a single server process.
//
// The step that loads a table drops its secondary indexes and records them
// in logical_restore_indexes; a builder deletes an index's record in the
// transaction that creates it. A reset (restore_steps.go) builds whatever
// an interrupted restore left recorded. The restore waits for every build
// before it replays triggers and runs the restore hooks.

const (
	logicalRestoreIndexes = "logical_restore_indexes"
	// restoreIndexBuilders is the number of extra sessions that build
	// indexes during a restore.
	restoreIndexBuilders = 3
)

func init() {
	RegisterLocalTable(logicalRestoreIndexes)
}

type deferredIndex struct{ table, name, definition string }

// secondaryIndexes lists the tables' indexes that no constraint, partition
// or replica identity needs, which can be dropped and built after a load.
func secondaryIndexes(ctx context.Context, tx *sql.Tx, tables []string) ([]deferredIndex, error) {
	if len(tables) == 0 {
		return nil, nil
	}
	args := make([]any, len(tables))
	for i, table := range tables {
		args[i] = table
	}
	rows, err := tx.QueryContext(ctx, `SELECT t.relname, x.relname, pg_get_indexdef(x.oid)
		FROM pg_index i
		JOIN pg_class x ON x.oid=i.indexrelid
		JOIN pg_class t ON t.oid=i.indrelid
		JOIN pg_namespace n ON n.oid=t.relnamespace
		WHERE n.nspname=current_schema() AND t.relkind='r' AND x.relkind='i'
		  AND i.indisvalid AND NOT (i.indisunique OR i.indisexclusion OR i.indisreplident OR i.indisclustered)
		  AND NOT EXISTS (SELECT 1 FROM pg_constraint c WHERE c.conindid=x.oid)
		  AND NOT EXISTS (SELECT 1 FROM pg_inherits p WHERE p.inhrelid=x.oid)
		  AND t.relname IN (`+Placeholders(len(tables))+`)
		ORDER BY t.relname, x.relname`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []deferredIndex
	for rows.Next() {
		var ix deferredIndex
		if err := rows.Scan(&ix.table, &ix.name, &ix.definition); err != nil {
			return nil, err
		}
		out = append(out, ix)
	}
	return out, rows.Err()
}

// setAsideIndexes drops the table's secondary indexes and records them in
// the same transaction.
func setAsideIndexes(ctx context.Context, tx *sql.Tx, table string) ([]deferredIndex, error) {
	indexes, err := secondaryIndexes(ctx, tx, []string{table})
	if err != nil {
		return nil, err
	}
	for _, ix := range indexes {
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+logicalRestoreIndexes+`(name,definition) VALUES (?,?)`, ix.name, ix.definition); err != nil {
			return nil, fmt.Errorf("record index %s: %w", ix.name, err)
		}
		if _, err := tx.ExecContext(ctx, "DROP INDEX "+quoteIdent(ix.name)); err != nil {
			return nil, fmt.Errorf("set aside index %s: %w", ix.name, err)
		}
	}
	return indexes, nil
}

// buildRecordedIndex creates a set-aside index and drops its record. A
// restore hook may have created the index itself in the meantime.
func buildRecordedIndex(ctx context.Context, tx *sql.Tx, ix deferredIndex) error {
	start := time.Now()
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass(quote_ident(current_schema())||'.'||quote_ident(?)) IS NOT NULL`, ix.name).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		if _, err := tx.ExecContext(ctx, ix.definition); err != nil {
			return fmt.Errorf("build index %s: %w", ix.name, err)
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+logicalRestoreIndexes+` WHERE name=?`, ix.name); err != nil {
		return err
	}
	restorePhase(ctx, "index", ix.name, start)
	return nil
}

// rebuildRecordedIndexes builds every index an unfinished restore recorded.
func rebuildRecordedIndexes(ctx context.Context, tx *sql.Tx) error {
	var present bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass(quote_ident(current_schema())||'.`+logicalRestoreIndexes+`') IS NOT NULL`).Scan(&present); err != nil || !present {
		return err
	}
	rows, err := tx.QueryContext(ctx, `SELECT name, definition FROM `+logicalRestoreIndexes+` ORDER BY name`)
	if err != nil {
		return err
	}
	var indexes []deferredIndex
	for rows.Next() {
		var ix deferredIndex
		if err := rows.Scan(&ix.name, &ix.definition); err != nil {
			rows.Close()
			return err
		}
		indexes = append(indexes, ix)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, ix := range indexes {
		if err := buildRecordedIndex(ctx, tx, ix); err != nil {
			return fmt.Errorf("put back index: %w", err)
		}
	}
	return nil
}

// indexBuilders builds recorded indexes on extra sessions, and analyzes
// each table once its last index exists.
type indexBuilders struct {
	ctx    context.Context
	cancel context.CancelFunc
	jobs   chan deferredIndex
	done   sync.WaitGroup // builder sessions
	queued sync.WaitGroup // indexes not yet built

	mu        sync.Mutex
	err       error
	remaining map[string]int
}

// startIndexBuilders opens up to restoreIndexBuilders sessions. It returns
// nil when the pool has none to spare; the restore session then builds the
// indexes itself.
func startIndexBuilders(ctx context.Context, db *sql.DB) *indexBuilders {
	pool := BackgroundDB(db)
	n := restoreIndexBuilders
	if limit := pool.Stats().MaxOpenConnections; limit > 0 {
		if pool == db {
			// Leave the restore session and one more for the server.
			limit -= 2
		}
		n = min(n, limit)
	}
	var conns []*sql.Conn
	for range n {
		conn, err := pool.Conn(ctx)
		if err != nil {
			break
		}
		if _, err := conn.ExecContext(ctx, "SET synchronous_commit = off; SET maintenance_work_mem = '256MB'"); err != nil {
			discardConn(conn)
			break
		}
		conns = append(conns, conn)
	}
	if len(conns) == 0 {
		return nil
	}
	bctx, cancel := context.WithCancel(ctx)
	b := &indexBuilders{ctx: bctx, cancel: cancel, jobs: make(chan deferredIndex), remaining: map[string]int{}}
	for _, conn := range conns {
		b.done.Add(1)
		go b.work(conn)
	}
	return b
}

// discardConn closes a session without returning its settings to the pool.
func discardConn(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
	_ = conn.Close()
}

func (b *indexBuilders) work(conn *sql.Conn) {
	defer b.done.Done()
	defer discardConn(conn)
	for ix := range b.jobs {
		if b.failed() == nil {
			if err := b.build(conn, ix); err != nil {
				b.fail(fmt.Errorf("restore %s: %w", ix.table, err))
			}
		}
		b.queued.Done()
	}
}

func (b *indexBuilders) build(conn *sql.Conn, ix deferredIndex) error {
	tx, err := conn.BeginTx(b.ctx, nil)
	if err != nil {
		return err
	}
	if err := buildRecordedIndex(b.ctx, tx, ix); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	b.mu.Lock()
	b.remaining[ix.table]--
	last := b.remaining[ix.table] == 0
	b.mu.Unlock()
	if !last {
		return nil
	}
	// Expression indexes get statistics only once they exist.
	start := time.Now()
	if _, err := conn.ExecContext(b.ctx, "ANALYZE "+quoteIdent(ix.table)); err != nil {
		return fmt.Errorf("analyze: %w", err)
	}
	restorePhase(b.ctx, "analyze", ix.table, start)
	return nil
}

func (b *indexBuilders) fail(err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err == nil {
		b.err = err
		b.cancel()
	}
}

func (b *indexBuilders) failed() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.err
}

// add queues a table's committed, set-aside indexes.
func (b *indexBuilders) add(table string, indexes []deferredIndex) error {
	b.mu.Lock()
	b.remaining[table] += len(indexes)
	b.mu.Unlock()
	for _, ix := range indexes {
		b.queued.Add(1)
		select {
		case b.jobs <- ix:
		case <-b.ctx.Done():
			b.queued.Done()
			if err := b.failed(); err != nil {
				return err
			}
			return b.ctx.Err()
		}
	}
	return nil
}

// wait returns once every queued index is built, with the first failure.
func (b *indexBuilders) wait() error {
	start := time.Now()
	b.queued.Wait()
	restorePhase(b.ctx, "index_wait", "", start)
	if err := b.failed(); err != nil {
		return err
	}
	return b.ctx.Err()
}

// close stops the builders; an unfinished build rolls back and stays
// recorded for a reset.
func (b *indexBuilders) close() {
	b.cancel()
	close(b.jobs)
	b.done.Wait()
}

type restoreRunKey struct{}

// deferHookIndexes sets the tables' secondary indexes aside for a restore
// hook's rewrite and returns the function the hook calls when the rows are
// written. With builders the indexes are built after the hook's step
// commits, before the next hook runs; without them, in the hook's own
// transaction.
func deferHookIndexes(ctx context.Context, tx *sql.Tx, tables []string) (func() error, error) {
	run, _ := ctx.Value(restoreRunKey{}).(*restoreRun)
	if run == nil || run.builders == nil {
		return deferSecondaryIndexes(ctx, tx, tables)
	}
	var indexes []deferredIndex
	for _, table := range tables {
		set, err := setAsideIndexes(ctx, tx, table)
		if err != nil {
			return nil, err
		}
		indexes = append(indexes, set...)
	}
	return func() error {
		run.pendingIndexes = append(run.pendingIndexes, indexes...)
		return nil
	}, nil
}

// buildHookIndexes builds the indexes the committed hook set aside.
func (r *restoreRun) buildHookIndexes() error {
	if len(r.pendingIndexes) == 0 {
		return nil
	}
	pending := r.pendingIndexes
	r.pendingIndexes = nil
	for start := 0; start < len(pending); {
		end := start
		for end < len(pending) && pending[end].table == pending[start].table {
			end++
		}
		if err := r.builders.add(pending[start].table, pending[start:end]); err != nil {
			return err
		}
		start = end
	}
	return r.builders.wait()
}
