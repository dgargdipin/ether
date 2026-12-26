package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// PostgresDriverName is the database/sql driver registered by this package:
// pgx's stdlib driver with `?` placeholders rebound to $n at execute time,
// so components keep one SQL text for both engines.
const PostgresDriverName = "ether-pgx"

func init() { sql.Register(PostgresDriverName, &pgDriver{}) }

var sharedRebind rebindCache

// pgDriver is the registered driver; Open takes a pgx connection string.
type pgDriver struct{}

func (d *pgDriver) Open(name string) (driver.Conn, error) {
	c, err := d.OpenConnector(name)
	if err != nil {
		return nil, err
	}
	return c.Connect(context.Background())
}

func (d *pgDriver) OpenConnector(name string) (driver.Connector, error) {
	cfg, err := parsePostgresConfig(name)
	if err != nil {
		return nil, err
	}
	return newPGConnector(cfg, nil), nil
}

// pgConnector wraps pgx's connector. onClose, when set, runs once from
// sql.DB.Close (database/sql calls Close on connectors that implement
// io.Closer) — the test harness drops its throwaway schema there.
type pgConnector struct {
	inner   driver.Connector
	onClose func() error
	// domain names the database for request lineage (lineage.go).
	domain string
}

func newPGConnector(cfg *pgx.ConnConfig, onClose func() error, opts ...stdlib.OptionOpenDB) *pgConnector {
	domain := fmt.Sprintf("postgres:%s:%d/%s", cfg.Host, cfg.Port, cfg.Database)
	return &pgConnector{inner: stdlib.GetConnector(*cfg, opts...), onClose: onClose, domain: domain}
}

var _ io.Closer = (*pgConnector)(nil)

func (c *pgConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &pgConn{inner: conn.(*stdlib.Conn), domain: c.domain}, nil
}

func (c *pgConnector) Driver() driver.Driver { return &pgDriver{} }

func (c *pgConnector) Close() error {
	if c.onClose == nil {
		return nil
	}
	f := c.onClose
	c.onClose = nil
	return f()
}

// pgConn forwards to the pgx stdlib connection, rebinding every query.
type pgConn struct {
	inner  *stdlib.Conn
	domain string
}

var (
	_ driver.Conn               = (*pgConn)(nil)
	_ driver.ConnPrepareContext = (*pgConn)(nil)
	_ driver.ConnBeginTx        = (*pgConn)(nil)
	_ driver.ExecerContext      = (*pgConn)(nil)
	_ driver.QueryerContext     = (*pgConn)(nil)
	_ driver.Pinger             = (*pgConn)(nil)
	_ driver.SessionResetter    = (*pgConn)(nil)
	_ driver.NamedValueChecker  = (*pgConn)(nil)
)

// PgxConn exposes the underlying pgx connection (for use via sql.Conn.Raw).
func (c *pgConn) PgxConn() *pgx.Conn { return c.inner.Conn() }

func (c *pgConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *pgConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	stmt, err := c.inner.PrepareContext(ctx, sharedRebind.get(query))
	if err != nil {
		return nil, err
	}
	return pgStmt{stmt.(*stdlib.Stmt), query, c.domain}, nil
}

type pgStmt struct {
	*stdlib.Stmt
	query  string
	domain string
}

func (s pgStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	return measurePGExec(ctx, s.domain, s.query, args, func() (driver.Result, error) {
		return s.Stmt.ExecContext(ctx, args)
	})
}

func (s pgStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	return measurePGQuery(ctx, s.domain, s.query, args, func() (driver.Rows, error) {
		return s.Stmt.QueryContext(ctx, args)
	})
}

func (c *pgConn) Close() error { return c.inner.Close() }

func (c *pgConn) Begin() (driver.Tx, error) {
	return c.inner.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *pgConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	rec := recorderFrom(ctx)
	signal := slowSignalsEnabled(ctx)
	if rec != nil || signal {
		start := time.Now()
		defer func() {
			d := time.Since(start)
			if rec != nil {
				rec.waited(d)
			}
			if signal {
				logSlowTxBegin(ctx, d)
			}
		}()
	}
	tx, err := c.inner.BeginTx(ctx, opts)
	if err == nil && !opts.ReadOnly {
		if rec := withCensus(ctx, rec); rec != nil {
			rec.beganWrite()
		}
	} else if err == nil {
		censusBeganRead(ctx)
	}
	return tx, err
}

func (c *pgConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	res, err := measurePGExec(ctx, c.domain, query, args, func() (driver.Result, error) {
		return c.inner.ExecContext(ctx, sharedRebind.get(query), args)
	})
	if err != nil {
		return nil, err
	}
	return pgResult{res}, nil
}

func measurePGExec(ctx context.Context, domain, query string, args []driver.NamedValue, exec func() (driver.Result, error)) (driver.Result, error) {
	rec := withCensus(ctx, statementRecorder(ctx, domain))
	signal := slowSignalsEnabled(ctx)
	if rec != nil || signal {
		site := statementSite(rec)
		noteStatementArgs(rec, query, site, args)
		start := time.Now()
		open := trackStatement(rec, query, site, start)
		defer func() {
			d := time.Since(start)
			if rec != nil {
				finishStatement(rec, open, query, site, 0, d)
				rec.addSQLCounts(statementCounts(query, true))
			}
			if signal {
				logSlowQuery(ctx, "exec", query, d)
			}
		}()
	}
	return exec()
}

func (c *pgConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return measurePGQuery(ctx, c.domain, query, args, func() (driver.Rows, error) {
		return c.inner.QueryContext(ctx, sharedRebind.get(query), args)
	})
}

func measurePGQuery(ctx context.Context, domain, query string, args []driver.NamedValue, run func() (driver.Rows, error)) (driver.Rows, error) {
	rec := withCensus(ctx, statementRecorder(ctx, domain))
	signal := slowSignalsEnabled(ctx)
	if rec == nil && !signal {
		return run()
	}
	site := statementSite(rec)
	noteStatementArgs(rec, query, site, args)
	start := time.Now()
	open := trackStatement(rec, query, site, start)
	rows, err := run()
	d := time.Since(start)
	if signal {
		logSlowQuery(ctx, "query", query, d)
	}
	if rec == nil {
		return rows, err
	}
	rec.addSQLCounts(statementCounts(query, true))
	if err != nil {
		finishStatement(rec, open, query, site, 0, d)
		return nil, err
	}
	return countRows(rows, rec, query, site, d, open), nil
}

func (c *pgConn) Ping(ctx context.Context) error { return c.inner.Ping(ctx) }

func (c *pgConn) ResetSession(ctx context.Context) error { return c.inner.ResetSession(ctx) }

// CheckNamedValue passes values straight to pgx, except bool and text. The
// schema stores flags in BIGINT columns (as SQLite stores them in INTEGER),
// so a Go bool binds as 0/1 the way it does on SQLite. Text loses what
// PostgreSQL cannot store (text_values.go).
func (c *pgConn) CheckNamedValue(nv *driver.NamedValue) error {
	if b, ok := nv.Value.(bool); ok {
		if b {
			nv.Value = int64(1)
		} else {
			nv.Value = int64(0)
		}
		return nil
	}
	guardPostgresArg(nv)
	return nil
}

// ErrNoLastInsertID is returned by Result.LastInsertId on PostgreSQL; use
// INSERT ... RETURNING instead.
var ErrNoLastInsertID = errors.New("store: LastInsertId is not supported on PostgreSQL; use RETURNING")

type pgResult struct{ driver.Result }

func (r pgResult) LastInsertId() (int64, error) { return 0, ErrNoLastInsertID }
