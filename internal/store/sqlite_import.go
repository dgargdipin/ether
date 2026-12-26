package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"modernc.org/libc"
	sqlite3 "modernc.org/sqlite/lib"
)

const (
	sqliteImportProgressInterval = 100
	sqliteImportCancelledOffset  = 4
	sqliteImportTickBudgetOffset = 8
	sqliteImportMaxStatementSQL  = 256 << 10
	sqliteImportMaxExprDepth     = 100
	sqliteImportMaxListItems     = 128
)

var (
	errSQLiteImportBudget = errors.New("store: SQLite data import exceeded its execution budget")
	errSQLiteImportRows   = errors.New("store: SQLite data operations cannot return rows")
	errSQLiteImportShape  = errors.New("store: SQLite data operation exceeds its allowed query shape")
)

// WithSQLiteDataImport initializes a private in-memory database from a trusted
// schema, applies data operations, then reads the result on the same connection.
// The read callback must finish its queries before returning.
func WithSQLiteDataImport(ctx context.Context, schema string, operations []string, read func(*sql.Conn) error) error {
	const vmBudget = 50_000_000
	return withSQLiteDataImport(ctx, schema, operations, vmBudget, read)
}

func withSQLiteDataImport(ctx context.Context, schema string, operations []string, steps int32, read func(*sql.Conn) error) error {
	tls := libc.NewTLS()
	defer tls.Close()
	state := tls.Alloc(32)
	defer tls.Free(32)
	libc.AtomicStorePInt32(state, steps)
	cancelled := state + sqliteImportCancelledOffset
	libc.AtomicStorePInt32(cancelled, 0)
	watched := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		libc.AtomicStorePInt32(cancelled, 1)
		close(watched)
	})
	defer func() {
		if !stop() {
			<-watched
		}
	}()
	args := state + 16

	// The connection closes before its progress-handler state is released.
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return err
	}
	defer db.Close()
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, `
		PRAGMA trusted_schema = OFF;
		PRAGMA foreign_keys = ON;
		PRAGMA temp_store = MEMORY;
		PRAGMA automatic_index = OFF;
		PRAGMA journal_mode = MEMORY;
		PRAGMA page_size = 4096;
		PRAGMA max_page_count = 16384;
	`); err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, schema); err != nil {
		return err
	}

	if err := conn.Raw(func(driverConn any) error {
		handle, err := rawSQLiteHandle(driverConn)
		if err != nil {
			return err
		}
		// Forbid new attachments, even if SQLite adds another operation that
		// uses an attachment internally.
		for _, option := range []struct{ name, value int32 }{
			{sqlite3.SQLITE_DBCONFIG_DEFENSIVE, 1},
			{sqlite3.SQLITE_DBCONFIG_ENABLE_LOAD_EXTENSION, 0},
			{sqlite3.SQLITE_DBCONFIG_ENABLE_ATTACH_CREATE, 0},
			{sqlite3.SQLITE_DBCONFIG_ENABLE_ATTACH_WRITE, 0},
		} {
			values := libc.VaList(args, option.value, uintptr(0))
			if rc := sqlite3.Xsqlite3_db_config(tls, handle, option.name, values); rc != sqlite3.SQLITE_OK {
				return fmt.Errorf("store: configure SQLite import option %d: result %d", option.name, rc)
			}
		}
		for _, limit := range []struct{ name, value int32 }{
			{sqlite3.SQLITE_LIMIT_ATTACHED, 0},
			{sqlite3.SQLITE_LIMIT_COLUMN, 128},
			{sqlite3.SQLITE_LIMIT_LENGTH, 64 << 10},
			{sqlite3.SQLITE_LIMIT_SQL_LENGTH, sqliteImportMaxStatementSQL},
			{sqlite3.SQLITE_LIMIT_EXPR_DEPTH, sqliteImportMaxExprDepth},
			{sqlite3.SQLITE_LIMIT_COMPOUND_SELECT, 16},
			{sqlite3.SQLITE_LIMIT_LIKE_PATTERN_LENGTH, 4096},
			{sqlite3.SQLITE_LIMIT_TRIGGER_DEPTH, 16},
			{sqlite3.SQLITE_LIMIT_VDBE_OP, 100_000},
			{sqlite3.SQLITE_LIMIT_VARIABLE_NUMBER, 128},
		} {
			sqlite3.Xsqlite3_limit(tls, handle, limit.name, limit.value)
		}
		if rc := sqlite3.Xsqlite3_set_authorizer(tls, handle, sqliteCallback(sqliteImportAuthorize), 0); rc != sqlite3.SQLITE_OK {
			return fmt.Errorf("store: authorize SQLite data import: result %d", rc)
		}
		// Use the native connection while executing scripts. The driver
		// installs its own progress callback for context-aware calls.
		for i, query := range operations {
			if err := runSQLiteImportOperation(ctx, tls, handle, state, query); err != nil {
				return fmt.Errorf("store: SQLite data operation %d: %w", i+1, err)
			}
		}
		if sqlite3.Xsqlite3_get_autocommit(tls, handle) == 0 {
			return errors.New("store: SQLite data import ended inside a transaction")
		}
		// Switch to the fixed catalog queries. Those can SELECT from the
		// main schema and still use the driver's context cancellation.
		if rc := sqlite3.Xsqlite3_set_authorizer(tls, handle, sqliteCallback(sqliteImportReadAuthorize), 0); rc != sqlite3.SQLITE_OK {
			return fmt.Errorf("store: authorize SQLite import read: result %d", rc)
		}
		return nil
	}); err != nil {
		return err
	}
	return errors.Join(read(conn), ctx.Err())
}

func runSQLiteImportOperation(ctx context.Context, tls *libc.TLS, handle, state uintptr, query string) error {
	if strings.IndexByte(query, 0) >= 0 {
		return errors.New("SQL contains a zero byte")
	}
	text, err := libc.CString(query)
	if err != nil {
		return err
	}
	defer libc.Xfree(tls, text)
	pointers := tls.Alloc(16)
	defer tls.Free(16)
	out, tail := pointers, pointers+8
	end := text + uintptr(len(query))
	defer sqlite3.Xsqlite3_progress_handler(tls, handle, 0, 0, 0)

	for at := text; at < end; at = libc.AtomicLoadPUintptr(tail) {
		if err := ctx.Err(); err != nil {
			return err
		}
		left := libc.AtomicLoadPInt32(state)
		if left <= 0 {
			return errSQLiteImportBudget
		}
		interval := min(int32(sqliteImportProgressInterval), left)
		ticks := state + sqliteImportTickBudgetOffset
		libc.AtomicStorePInt32(ticks, left/interval)
		sqlite3.Xsqlite3_progress_handler(tls, handle, interval, sqliteCallback(sqliteImportProgress), state)
		// The buffer already ends in NUL. SQLite can prepare the next
		// statement in place without copying the rest of the operation.
		rc := sqlite3.Xsqlite3_prepare_v2(tls, handle, at, -1, out, tail)
		if rc == sqlite3.SQLITE_OK {
			until := libc.AtomicLoadPUintptr(tail)
			stmt := libc.AtomicLoadPUintptr(out)
			if until <= at || until > end {
				if stmt != 0 {
					sqlite3.Xsqlite3_finalize(tls, stmt)
				}
				return errors.New("SQLite did not consume the statement")
			}
			if stmt != 0 {
				if sqlite3.Xsqlite3_column_count(tls, stmt) != 0 {
					sqlite3.Xsqlite3_finalize(tls, stmt)
					return errSQLiteImportRows
				}
				if !sqliteImportDataShape(query[at-text : until-text]) {
					sqlite3.Xsqlite3_finalize(tls, stmt)
					return errSQLiteImportShape
				}
				if err := ctx.Err(); err != nil {
					sqlite3.Xsqlite3_finalize(tls, stmt)
					return err
				}
				rc = sqlite3.Xsqlite3_step(tls, stmt)
				// The final partial progress interval still counts against
				// the shared budget, including for short statements.
				used := sqlite3.Xsqlite3_stmt_status(tls, stmt, sqlite3.SQLITE_STMTSTATUS_VM_STEP, 0)
				libc.AtomicStorePInt32(state, left-used)
				sqlite3.Xsqlite3_finalize(tls, stmt)
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if libc.AtomicLoadPInt32(ticks) == 0 || libc.AtomicLoadPInt32(state) < 0 {
			return errSQLiteImportBudget
		}
		if rc != sqlite3.SQLITE_OK && rc != sqlite3.SQLITE_DONE {
			return fmt.Errorf("SQLite result %d", rc)
		}
	}
	return nil
}

func sqliteImportProgress(_ *libc.TLS, state uintptr) int32 {
	ticks := state + sqliteImportTickBudgetOffset
	left := libc.AtomicLoadPInt32(ticks) - 1
	libc.AtomicStorePInt32(ticks, left)
	if left <= 0 || libc.AtomicLoadPInt32(state+sqliteImportCancelledOffset) != 0 {
		return 1
	}
	return 0
}

func sqliteImportAuthorize(_ *libc.TLS, _ uintptr, action int32, arg1, arg2, database, _ uintptr) int32 {
	return sqliteImportPolicy(action, libc.GoString(arg1), libc.GoString(arg2), libc.GoString(database))
}

func sqliteImportReadAuthorize(_ *libc.TLS, _ uintptr, action int32, arg1, arg2, database, _ uintptr) int32 {
	switch action {
	case sqlite3.SQLITE_SELECT:
		return sqlite3.SQLITE_OK
	case sqlite3.SQLITE_READ, sqlite3.SQLITE_FUNCTION:
		return sqliteImportPolicy(action, libc.GoString(arg1), libc.GoString(arg2), libc.GoString(database))
	default:
		return sqlite3.SQLITE_DENY
	}
}

func sqliteImportPolicy(action int32, object, argument, database string) int32 {
	switch action {
	case sqlite3.SQLITE_SELECT, sqlite3.SQLITE_TRANSACTION:
		return sqlite3.SQLITE_OK
	case sqlite3.SQLITE_READ, sqlite3.SQLITE_INSERT, sqlite3.SQLITE_UPDATE, sqlite3.SQLITE_DELETE:
		if database == "main" && !strings.HasPrefix(strings.ToLower(object), "sqlite_") {
			return sqlite3.SQLITE_OK
		}
	case sqlite3.SQLITE_FUNCTION:
		switch strings.ToLower(argument) {
		case "abs", "coalesce", "count", "current_timestamp", "glob", "ifnull", "length", "like", "lower", "ltrim",
			"max", "min", "nullif", "replace", "round", "rtrim", "substr", "sum", "trim", "upper":
			return sqlite3.SQLITE_OK
		}
	}
	return sqlite3.SQLITE_DENY
}

// Some profile archives use INSERT ... SELECT with a lookup in one or
// two base tables. Stream those rows into a different table and keep sorts,
// recursive queries and materialized intermediates out of data operations.
// Filesystem, schema and function permissions come from the authorizer.
func sqliteImportDataShape(sqlText string) bool {
	tokens := sqliteImportTokens{text: sqlText}
	first := tokens.next()
	for first == ";" {
		first = tokens.next()
	}
	first = strings.ToUpper(first)
	insert := first == "INSERT" || first == "REPLACE"
	var target string
	var selected, values, from, fromTables, topLevelList bool
	var relations, depth, listItems int
	readSource := func() bool {
		relations++
		table := tokens.table()
		return table != "" && table != target && relations <= 2
	}
	for tok := tokens.next(); tok != ""; tok = tokens.next() {
		switch strings.ToUpper(tok) {
		case "(":
			if fromTables || depth == sqliteImportMaxExprDepth {
				return false
			}
			depth++
			// Count the first item, even in a single-item list. This also
			// conservatively counts parentheses used to group expressions.
			listItems++
		case ")":
			depth--
		case "INTO":
			if !insert || target != "" || depth != 0 {
				return false
			}
			target = tokens.table()
			if target == "" {
				return false
			}
		case "SELECT":
			if !insert || target == "" || selected || values || depth != 0 {
				return false
			}
			selected = true
		case "VALUES":
			if !insert || selected || values || depth != 0 {
				return false
			}
			values = true
		case "FROM":
			if from || depth != 0 {
				return false
			}
			from = true
			if first == "DELETE" {
				if tokens.table() == "" {
					return false
				}
			} else if selected {
				fromTables = true
				if !readSource() {
					return false
				}
			} else {
				return false
			}
		case ",":
			if fromTables {
				if !readSource() {
					return false
				}
			} else {
				if depth == 0 && !topLevelList {
					topLevelList = true
					listItems++ // The first item of an unparenthesized list.
				}
				listItems++
			}
		case "WHERE", "LIMIT":
			if depth == 0 {
				fromTables = false
			}
		case "IN":
			// Keep expression lists. SQLite also accepts a table name
			// after IN, which can materialize an unbounded set.
			if tokens.peek() != "(" {
				return false
			}
		case "WITH", "RETURNING", "ORDER", "GROUP", "WINDOW", "OVER",
			"UNION", "INTERSECT", "EXCEPT", "JOIN", "DISTINCT", "HAVING":
			return false
		}
		if listItems > sqliteImportMaxListItems {
			return false
		}
	}
	return true
}

type sqliteImportTokens struct{ text string }

func (t *sqliteImportTokens) peek() string {
	copy := *t
	return copy.next()
}

func (t *sqliteImportTokens) table() string {
	token := t.next()
	if t.peek() == "." {
		t.next()
		if !strings.EqualFold(sqliteImportTableName(token), "main") {
			return ""
		}
		token = t.next()
	}
	return strings.ToLower(sqliteImportTableName(token))
}

func sqliteImportTableName(token string) string {
	if token == "" {
		return ""
	}
	switch token[0] {
	case '\'', '"', '\x60', '[':
		if len(token) < 2 {
			return ""
		}
		name := token[1 : len(token)-1]
		if token[0] != '[' {
			quote := token[:1]
			name = strings.ReplaceAll(name, quote+quote, quote)
		}
		return name
	}
	if !sqliteImportIdentifierByte(token[0]) {
		return ""
	}
	return token
}

func sqliteImportIdentifierByte(b byte) bool {
	return 'a' <= b && b <= 'z' || 'A' <= b && b <= 'Z' ||
		'0' <= b && b <= '9' || b == '_' || b == '$' || b >= 0x80
}

func (t *sqliteImportTokens) next() string {
	for len(t.text) != 0 {
		s := t.text
		switch {
		case s[0] == ' ' || s[0] >= '\t' && s[0] <= '\r':
			t.text = s[1:]
		case strings.HasPrefix(s, "--"):
			if end := strings.IndexByte(s, '\n'); end >= 0 {
				t.text = s[end+1:]
			} else {
				t.text = ""
			}
		case strings.HasPrefix(s, "/*"):
			if end := strings.Index(s[2:], "*/"); end >= 0 {
				t.text = s[end+4:]
			} else {
				t.text = ""
			}
		default:
			n := 1
			switch s[0] {
			case '\'', '"', '\x60', '[':
				end := s[0]
				if end == '[' {
					end = ']'
				}
				for n < len(s) {
					ch := s[n]
					n++
					if ch != end {
						continue
					}
					if end == ']' || n == len(s) || s[n] != end {
						break
					}
					n++ // doubled quote in an identifier or string
				}
			default:
				if sqliteImportIdentifierByte(s[0]) {
					for n < len(s) && sqliteImportIdentifierByte(s[n]) {
						n++
					}
				}
			}
			t.text = s[n:]
			return s[:n]
		}
	}
	return ""
}
