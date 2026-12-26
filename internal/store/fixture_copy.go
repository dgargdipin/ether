package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// sqliteFixtureCopy feeds typed SQLite rows straight into COPY. The shared
// restore still checks migrations, maps columns, rebuilds derived state and
// verifies counts. Backup and durable cluster copies use the logical stream.
type sqliteFixtureCopy struct {
	tx     *sql.Tx
	tables []string
}

func (f *sqliteFixtureCopy) next(ctx context.Context) (*logicalTable, error) {
	if len(f.tables) == 0 {
		return nil, nil
	}
	table := f.tables[0]
	f.tables = f.tables[1:]
	rows, err := f.tx.QueryContext(ctx, `SELECT name FROM pragma_table_xinfo(?) WHERE hidden=0 ORDER BY cid`, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	head := &logicalTable{Table: table}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		head.Columns = append(head.Columns, name)
	}
	return head, rows.Err()
}

func (f *sqliteFixtureCopy) copyRows(ctx context.Context, conn *sql.Conn, l tableLoad) (int64, int64, error) {
	head := l.head
	cols := make([]string, len(l.keep))
	values := make([]any, len(l.keep))
	ptrs := make([]any, len(l.keep))
	for i, src := range l.keep {
		cols[i] = quoteIdent(l.sourceCols[src])
		ptrs[i] = &values[i]
	}
	rows, err := f.tx.QueryContext(ctx, "SELECT "+strings.Join(cols, ",")+" FROM "+quoteIdent(head.Table))
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	var n int64
	var held []any
	var heldOrdinals []int64
	next := func() ([]any, error) {
		for {
			if !rows.Next() {
				return nil, rows.Err()
			}
			if err := rows.Scan(ptrs...); err != nil {
				return nil, err
			}
			for i, value := range values {
				converted, err := fixtureCopyValue(value, l.columns[i].kind)
				if err != nil {
					return nil, &CopyValueError{Table: head.Table, Column: head.Columns[i], Row: fmt.Sprintf("row %d", n+1), Err: err}
				}
				values[i] = converted
			}
			collides, err := l.fitRow(values, n)
			if err != nil {
				return nil, err
			}
			n++
			if l.onRows != nil && n%restoreBatchRows == 0 {
				l.onRows(n)
			}
			if collides {
				held = append(held, values...)
				heldOrdinals = append(heldOrdinals, n)
				continue
			}
			for i, v := range values {
				if s, ok := v.(string); ok && l.columns[i].boolean {
					values[i] = s == "true" // COPY encodes a Go bool
				}
			}
			return values, nil
		}
	}
	// pgx reports a source error to the server as text; keep the original.
	var sourceErr error
	source := pgx.CopyFromFunc(func() ([]any, error) {
		values, err := next()
		sourceErr = err
		return values, err
	})
	var copied int64
	err = conn.Raw(func(driverConn any) error {
		pg, ok := driverConn.(interface{ PgxConn() *pgx.Conn })
		if !ok {
			return errors.New("store: COPY requires the Ether PostgreSQL driver")
		}
		var err error
		// Use the physical connection that owns the restore transaction.
		copied, err = pg.PgxConn().CopyFrom(ctx, pgx.Identifier{head.Table}, head.Columns, source)
		return err
	})
	if err != nil && sourceErr != nil {
		err = sourceErr
	}
	if err == nil && copied != n-int64(len(heldOrdinals)) {
		err = fmt.Errorf("COPY wrote %d of %d source rows", copied, n-int64(len(heldOrdinals)))
	}
	if err != nil {
		var already *CopyValueError
		if !errors.As(err, &already) {
			err = &CopyValueError{Table: head.Table, Err: err}
		}
		return n, 0, err
	}
	merged, err := l.insertCollisions(ctx, held, heldOrdinals)
	return n, merged, err
}

// SQLite reports the storage type of each value, which may differ from the
// declaration. Match the logical stream's conversions for scalar values.
func fixtureCopyValue(value any, kind string) (any, error) {
	if v, ok := value.([]byte); ok && kind != kindBlob {
		value = string(v)
	}
	switch v := value.(type) {
	case bool:
		if v {
			return fixtureCopyValue(int64(1), kind)
		}
		return fixtureCopyValue(int64(0), kind)
	case int64:
		switch kind {
		case kindText:
			return strconv.FormatInt(v, 10), nil
		case kindReal:
			return float64(v), nil
		}
	case float64:
		switch kind {
		case kindText:
			return strconv.FormatFloat(v, 'g', -1, 64), nil
		case kindInteger:
			if v == math.Trunc(v) && math.Abs(v) < 1<<53 {
				return int64(v), nil
			}
		}
	case time.Time:
		return v.UTC().Format(time.RFC3339Nano), nil
	case string:
		switch kind {
		case kindBlob:
			// SQLite keeps text stored in a BLOB column as text.
			return []byte(v), nil
		case kindInteger:
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				return n, nil
			}
		case kindReal:
			if n, err := strconv.ParseFloat(v, 64); err == nil {
				return n, nil
			}
		}
	}
	return value, nil
}
