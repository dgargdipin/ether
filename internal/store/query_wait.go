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
	for {
		if chain, ok := rec.(*chainedStats); ok {
			stats = append(stats, chain.inner)
			rec = chain.outer
			continue
		}
		stats = append(stats, rec.(*QueryStats))
		break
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

// ReadConn measures the checkout separately from the statement run on it.
func ReadConn(ctx context.Context, db *sql.DB) (*sql.Conn, error) {
	if finish := trackQueryWait(ctx, poolAcquire); finish != nil {
		defer finish()
	}
	return db.Conn(ctx)
}

// ReadRows holds a checked-out connection until the caller closes the rows.
type ReadRows struct {
	*sql.Rows
	conn *sql.Conn
}

func (r *ReadRows) Close() error {
	err := r.Rows.Close()
	if r.conn != nil {
		_ = r.conn.Close()
		r.conn = nil
	}
	return err
}

// QueryRead measures pool checkout for an interactive query. The caller
// must Close the returned rows, even after consuming them through EOF.
func QueryRead(ctx context.Context, db *sql.DB, query string, args ...any) (*ReadRows, error) {
	if recorderFrom(ctx) == nil {
		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		return &ReadRows{Rows: rows}, nil
	}
	conn, err := ReadConn(ctx, db)
	if err != nil {
		return nil, err
	}
	rows, err := conn.QueryContext(ctx, query, args...)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &ReadRows{Rows: rows, conn: conn}, nil
}
