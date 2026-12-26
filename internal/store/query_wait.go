package store

import (
	"context"
	"database/sql"
	"time"
)

type queryWaitKind uint8

const (
	poolAcquire queryWaitKind = iota
	writerGate
	backgroundAdmission
	statementPrepare
	queryWaitKinds
)

type queryWait struct {
	kind    queryWaitKind
	started time.Time
}

// Track active waits as well as completed ones. A timeout response can be
// observed before database/sql or a gate waiter has returned to the handler.
func trackQueryWait(ctx context.Context, kind queryWaitKind) func() {
	var stats []*QueryStats
	rec := recorderFrom(ctx)
	if rec == nil {
		return nil
	}
	for rec != nil {
		switch r := rec.(type) {
		case *chainedStats:
			stats = append(stats, r.inner)
			rec = r.outer
			continue
		case *detachedRecorder:
			rec = r.binding.rec
			continue
		case *QueryStats:
			stats = append(stats, r)
		}
		break
	}
	if len(stats) == 0 {
		return nil
	}
	wait := &queryWait{kind: kind, started: time.Now()}
	for _, s := range stats {
		s.mu.Lock()
		if s.activeWaits == nil {
			s.activeWaits = make(map[*queryWait]struct{})
		}
		s.activeWaits[wait] = struct{}{}
		s.mu.Unlock()
	}
	return func() {
		elapsed := time.Since(wait.started)
		for _, s := range stats {
			s.mu.Lock()
			delete(s.activeWaits, wait)
			s.waitTotals[kind] += elapsed
			s.mu.Unlock()
		}
	}
}

// QueryWaitTimes measures request-local waits and preparation. PoolAcquire
// includes opening or resetting a connection as well as waiting for one.
type QueryWaitTimes struct {
	PoolAcquire, WriterGate, BackgroundAdmission, StatementPrepare time.Duration
}

func (s *QueryStats) WaitTimes() QueryWaitTimes {
	s.mu.Lock()
	defer s.mu.Unlock()
	totals := s.waitTotals
	now := time.Now()
	for wait := range s.activeWaits {
		totals[wait.kind] += now.Sub(wait.started)
	}
	return QueryWaitTimes{totals[poolAcquire], totals[writerGate], totals[backgroundAdmission], totals[statementPrepare]}
}

// ReadRows holds a checked-out connection until the caller closes the rows.
type ReadRows struct {
	*sql.Rows
	conn    *sql.Conn
	release func()
}

func (r *ReadRows) Close() error {
	err := r.Rows.Close()
	if r.conn != nil {
		_ = r.conn.Close()
		r.conn = nil
	}
	if r.release != nil {
		r.release()
		r.release = nil
	}
	return err
}

// Next returns the connection at EOF, before the caller starts another read.
func (r *ReadRows) Next() bool {
	if r.Rows.Next() {
		return true
	}
	if r.conn != nil {
		_ = r.Close()
	}
	return false
}

// QueryRead measures pool checkout for an interactive query. The caller
// must Close the returned rows, even after consuming them through EOF.
func QueryRead(ctx context.Context, db Querier, query string, args ...any) (*ReadRows, error) {
	pool, pooled := db.(*sql.DB)
	gate := catalogueReadGate(ctx, pool)
	if !pooled || gate == nil && recorderFrom(ctx) == nil {
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		return &ReadRows{Rows: rows}, nil
	}
	conn, release, err := scheduledReadConn(ctx, pool, gate)
	if err != nil {
		return nil, err
	}
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		_ = conn.Close()
		if release != nil {
			release()
		}
		return nil, err
	}
	return &ReadRows{Rows: rows, conn: conn, release: release}, nil
}

// ScanRead measures checkout for a single-row query, like QueryRead does for rows.
func ScanRead(ctx context.Context, db Querier, query string, args []any, dest ...any) error {
	pool, pooled := db.(*sql.DB)
	gate := catalogueReadGate(ctx, pool)
	if !pooled || gate == nil && recorderFrom(ctx) == nil {
		return db.QueryRowContext(ctx, query, args...).Scan(dest...)
	}
	conn, release, err := scheduledReadConn(ctx, pool, gate)
	if err != nil {
		return err
	}
	if release != nil {
		defer release()
	}
	defer conn.Close()
	return conn.QueryRowContext(ctx, query, args...).Scan(dest...)
}

// QueryReadWithoutJIT reads a ranked result set whose estimated cost can
// cause PostgreSQL to spend more time compiling than executing. Close the
// rows before any other reads to return the transaction's connection.
func QueryReadWithoutJIT(ctx context.Context, db *sql.DB, query string, args ...any) (*ReadRows, error) {
	if DialectOf(db) != Postgres {
		return QueryRead(ctx, db, query, args...)
	}
	reader, finish, err := localPostgresRead(ctx, db, postgresReadWithoutJIT)
	if err != nil {
		return nil, err
	}
	rows, err := reader.QueryContext(ctx, query, args...)
	if err != nil {
		finish()
		return nil, err
	}
	return &ReadRows{Rows: rows, release: finish}, nil
}

// ScanReadWithoutJIT applies the same PostgreSQL setting to a single ranked
// aggregate. The read-only transaction resets it before the next checkout.
func ScanReadWithoutJIT(ctx context.Context, db *sql.DB, query string, args []any, dest ...any) error {
	reader, finish, err := localPostgresRead(ctx, db, postgresReadWithoutJIT)
	if err != nil {
		return err
	}
	defer finish()
	return reader.QueryRowContext(ctx, query, args...).Scan(dest...)
}

func scheduledReadConn(ctx context.Context, db *sql.DB, gate *CatalogueReadGate) (*sql.Conn, func(), error) {
	if finish := trackQueryWait(ctx, poolAcquire); finish != nil {
		defer finish()
	}
	var release func()
	if gate != nil {
		var err error
		release, err = gate.acquireRead(ctx)
		if err != nil {
			return nil, nil, err
		}
	}
	conn, err := db.Conn(ctx)
	if err != nil && release != nil {
		release()
		return nil, nil, err
	}
	return conn, release, err
}
