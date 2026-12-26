package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"sync"
)

// SQLiteSession is one physical SQLite connection while it is being set
// up. Setup runs outside any transaction, before the connection serves
// a caller.
type SQLiteSession interface {
	ExecContext(ctx context.Context, query string) error
	QueryBoolContext(ctx context.Context, query string) (bool, error)
}

// SQLiteSessionSetup installs connection-local SQLite state (for example
// TEMP triggers that may call functions only this process registers, so
// they must never be persisted in the file schema). It reports false
// when the schema it needs does not exist yet; setup is then retried on
// a later checkout of the same connection.
type SQLiteSessionSetup func(ctx context.Context, session SQLiteSession) (bool, error)

var sqliteSessionSetups struct {
	sync.Mutex
	fns []SQLiteSessionSetup
}

func RegisterSQLiteSessionSetup(setup SQLiteSessionSetup) {
	if setup == nil {
		panic("store: RegisterSQLiteSessionSetup requires a function")
	}
	sqliteSessionSetups.Lock()
	defer sqliteSessionSetups.Unlock()
	sqliteSessionSetups.fns = append(sqliteSessionSetups.fns, setup)
}

type sqliteDriverSession struct{ conn driver.Conn }

func (s sqliteDriverSession) ExecContext(ctx context.Context, query string) error {
	exec, ok := s.conn.(driver.ExecerContext)
	if !ok {
		return errors.New("store: SQLite connection cannot exec")
	}
	_, err := exec.ExecContext(ctx, query, nil)
	return err
}

func (s sqliteDriverSession) QueryBoolContext(ctx context.Context, query string) (bool, error) {
	queryer, ok := s.conn.(driver.QueryerContext)
	if !ok {
		return false, errors.New("store: SQLite connection cannot query")
	}
	rows, err := queryer.QueryContext(ctx, query, nil)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	values := make([]driver.Value, 1)
	if err := rows.Next(values); err != nil {
		return false, err
	}
	switch value := values[0].(type) {
	case int64:
		return value != 0, nil
	case bool:
		return value, nil
	default:
		return false, errors.New("store: SQLite session probe did not return a boolean")
	}
}

// runSQLiteSessionSetups attempts every registered setup on one physical
// connection. A setup error leaves the connection usable and unready, so
// a later checkout retries. Commit work (SQLiteCommitWork) is the one
// thing that depends on its setup: a connection without it leaves its keys
// in the work's durable queue, and a connection that has it hands them to
// the work's repair.
func runSQLiteSessionSetups(ctx context.Context, conn driver.Conn) bool {
	sqliteSessionSetups.Lock()
	fns := append([]SQLiteSessionSetup(nil), sqliteSessionSetups.fns...)
	sqliteSessionSetups.Unlock()
	session := sqliteDriverSession{conn: conn}
	allReady := true
	for _, setup := range fns {
		ready, err := setup(ctx, session)
		if err != nil || !ready {
			allReady = false
		}
	}
	return allReady
}
