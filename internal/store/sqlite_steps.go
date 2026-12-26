package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"reflect"
	"time"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

// SQLiteStatementSteps runs query once with args on a connection of db, a
// reader from OpenSQLitePlanReader, and returns how many virtual machine
// instructions it executed (sqlite3_stmt_status SQLITE_STMTSTATUS_VM_STEP).
// Every row a loop of the statement visits and every row a sorter takes
// costs at least one instruction, and the count does not depend on B-tree
// depth, so it bounds and tracks the rows the statement read with those
// arguments. The performance harness compares it across library sizes.
func SQLiteStatementSteps(ctx context.Context, db *sql.DB, query string, args []any) (int64, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	var steps int64
	err = conn.Raw(func(driverConn any) error {
		handle, err := sqliteNativeHandle(driverConn)
		if err != nil {
			return err
		}
		steps, err = sqliteStatementSteps(handle, query, args)
		return err
	})
	return steps, err
}

// sqliteNativeHandle returns the sqlite3* behind a plan reader's connection.
// The pinned modernc driver keeps it in an unexported field and has no
// statement status API of its own.
func sqliteNativeHandle(driverConn any) (uintptr, error) {
	c, ok := driverConn.(*stmtConn)
	if !ok || c.sqliteConn == nil {
		return 0, fmt.Errorf("store: %T is not a SQLite plan reader connection", driverConn)
	}
	return rawSQLiteHandle(c.inner)
}

func rawSQLiteHandle(driverConn any) (uintptr, error) {
	v := reflect.ValueOf(driverConn)
	if v.Kind() != reflect.Pointer || v.Elem().Kind() != reflect.Struct {
		return 0, fmt.Errorf("store: unexpected SQLite connection %T", driverConn)
	}
	field := v.Elem().FieldByName("db")
	if !field.IsValid() || field.Kind() != reflect.Uintptr || field.Uint() == 0 {
		return 0, fmt.Errorf("store: SQLite connection %T has no native handle", driverConn)
	}
	return uintptr(field.Uint()), nil
}

func sqliteStatementSteps(handle uintptr, query string, args []any) (steps int64, err error) {
	tls := libc.NewTLS()
	defer tls.Close()
	text, err := libc.CString(query)
	if err != nil {
		return 0, err
	}
	defer libc.Xfree(tls, text)
	out := libc.Xmalloc(tls, 8)
	if out == 0 {
		return 0, errors.New("store: out of memory")
	}
	defer libc.Xfree(tls, out)
	failed := func(rc int32) error {
		return fmt.Errorf("store: SQLite %d: %s", rc, libc.GoString(sqlite3.Xsqlite3_errmsg(tls, handle)))
	}
	if rc := sqlite3.Xsqlite3_prepare_v2(tls, handle, text, -1, out, 0); rc != sqlite3.SQLITE_OK {
		return 0, failed(rc)
	}
	stmt := libc.AtomicLoadPUintptr(out)
	if stmt == 0 {
		return 0, nil
	}
	defer sqlite3.Xsqlite3_finalize(tls, stmt)
	if n := int(sqlite3.Xsqlite3_bind_parameter_count(tls, stmt)); n != len(args) {
		return 0, fmt.Errorf("store: statement takes %d arguments, %d captured", n, len(args))
	}
	var buffers []uintptr
	defer func() {
		sqlite3.Xsqlite3_clear_bindings(tls, stmt)
		for _, p := range buffers {
			libc.Xfree(tls, p)
		}
	}()
	bytes := func(i int32, b []byte, text bool) int32 {
		p, err := libc.CString(string(b))
		if err != nil {
			return sqlite3.SQLITE_NOMEM
		}
		buffers = append(buffers, p)
		if text {
			return sqlite3.Xsqlite3_bind_text(tls, stmt, i, p, int32(len(b)), 0)
		}
		return sqlite3.Xsqlite3_bind_blob(tls, stmt, i, p, int32(len(b)), 0)
	}
	for n, arg := range args {
		i := int32(n + 1)
		var rc int32
		// The same conversions as the driver's own bind.
		switch v := arg.(type) {
		case nil:
			rc = sqlite3.Xsqlite3_bind_null(tls, stmt, i)
		case int64:
			rc = sqlite3.Xsqlite3_bind_int64(tls, stmt, i, v)
		case float64:
			rc = sqlite3.Xsqlite3_bind_double(tls, stmt, i, v)
		case bool:
			b := int32(0)
			if v {
				b = 1
			}
			rc = sqlite3.Xsqlite3_bind_int(tls, stmt, i, b)
		case string:
			rc = bytes(i, []byte(v), true)
		case []byte:
			if v == nil {
				rc = sqlite3.Xsqlite3_bind_null(tls, stmt, i)
			} else {
				rc = bytes(i, v, false)
			}
		case time.Time:
			rc = bytes(i, []byte(v.String()), true)
		default:
			return 0, fmt.Errorf("store: cannot bind captured %T", arg)
		}
		if rc != sqlite3.SQLITE_OK {
			return 0, failed(rc)
		}
	}
	for {
		switch rc := sqlite3.Xsqlite3_step(tls, stmt); rc {
		case sqlite3.SQLITE_ROW:
			continue
		case sqlite3.SQLITE_DONE:
			return int64(sqlite3.Xsqlite3_stmt_status(tls, stmt, sqlite3.SQLITE_STMTSTATUS_VM_STEP, 0)), nil
		default:
			return 0, failed(rc)
		}
	}
}
