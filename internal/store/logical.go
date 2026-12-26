package store

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Logical dumps are engine-neutral JSON lines, used to back up PostgreSQL
// (where VACUUM INTO and file copies do not apply) and usable to move data
// between SQLite and PostgreSQL. The stream is:
//
//	{"format":"ether-logical","version":1,"dialect":"postgres","created":"...","migrations":{"auth":1,...}}
//	{"table":"auth_users","columns":["id",...],"types":["integer",...]}
//	[1,"alice",...]                          one JSON array per row
//	...
//	{"end":true,"tables":42,"rows":1234}
//
// Tables appear parents-first (foreign keys), so a restore can insert in
// file order. Blob values are base64 strings. schema_migrations is carried
// in the header rather than as a table.
const logicalFormat = "ether-logical"

// LogicalHeader is the first line of a logical dump.
type LogicalHeader struct {
	Format     string         `json:"format"`
	Version    int            `json:"version"`
	Dialect    Dialect        `json:"dialect"`
	Created    time.Time      `json:"created"`
	Migrations map[string]int `json:"migrations"`
}

type logicalTable struct {
	Table   string   `json:"table"`
	Columns []string `json:"columns"`
	Types   []string `json:"types"`
}

type logicalEnd struct {
	End    bool  `json:"end"`
	Tables int   `json:"tables"`
	Rows   int64 `json:"rows"`
}

// Column kinds in a dump.
const (
	kindInteger = "integer"
	kindReal    = "real"
	kindText    = "text"
	kindBlob    = "blob"
)

func columnKind(dbType string) string {
	t := strings.ToUpper(dbType)
	switch {
	case strings.Contains(t, "INT"):
		return kindInteger
	case strings.Contains(t, "REAL"), strings.Contains(t, "FLOA"), strings.Contains(t, "DOUB"), strings.Contains(t, "NUMERIC"):
		return kindReal
	case strings.Contains(t, "BLOB"), strings.Contains(t, "BYTEA"):
		return kindBlob
	}
	return kindText
}

// queryer is satisfied by *sql.DB and *sql.Tx.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func listTables(ctx context.Context, q queryer, d Dialect) ([]string, error) {
	return listLogicalTables(ctx, q, d, false)
}

func listLogicalTables(ctx context.Context, q queryer, d Dialect, liveCopy bool) ([]string, error) {
	// Ordinary tables only: a virtual table (a full-text index) and its
	// shadow tables are derived from the tables they index; a restore
	// rebuilds them by replaying their triggers (restore.go).
	if d == Postgres {
		tables, err := schemaTables(ctx, q)
		return slices.DeleteFunc(tables, func(name string) bool { return omitLogicalTable(name, liveCopy) }), err
	}
	rows, err := q.QueryContext(ctx, `SELECT name FROM pragma_table_list WHERE schema='main' AND type='table' AND name NOT LIKE 'sqlite\_%' ESCAPE '\' ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		if name != "schema_migrations" && !omitLogicalTable(name, liveCopy) {
			out = append(out, name)
		}
	}
	return out, rows.Err()
}

// parentTables lists the tables table references through foreign keys.
func parentTables(ctx context.Context, q queryer, d Dialect, table string) ([]string, error) {
	query := `SELECT DISTINCT "table" FROM pragma_foreign_key_list(?)`
	if d == Postgres {
		query = `SELECT DISTINCT cl.relname FROM pg_constraint c JOIN pg_class cl ON cl.oid=c.confrelid
			WHERE c.contype='f' AND c.conrelid=(SELECT oid FROM pg_class WHERE relname=? AND relnamespace=current_schema()::regnamespace)`
	}
	rows, err := q.QueryContext(ctx, query, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out = append(out, name)
	}
	return out, rows.Err()
}

// orderedTables returns tables sorted so referenced tables come first.
func orderedTables(ctx context.Context, q queryer, d Dialect, tables []string) ([]string, error) {
	deps := map[string][]string{}
	for _, t := range tables {
		parents, err := parentTables(ctx, q, d, t)
		if err != nil {
			return nil, fmt.Errorf("foreign keys of %s: %w", t, err)
		}
		deps[t] = parents
	}
	var out []string
	state := map[string]int{} // 1 visiting, 2 done
	var visit func(string)
	visit = func(t string) {
		if state[t] != 0 {
			return
		}
		state[t] = 1
		for _, p := range deps[t] {
			if _, inDump := deps[p]; p != t && inDump {
				visit(p)
			}
		}
		state[t] = 2
		out = append(out, t)
	}
	for _, t := range tables {
		visit(t)
	}
	return out, nil
}

func quoteIdent(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

// ExportLogical writes a consistent logical dump of every table in db to w.
func ExportLogical(ctx context.Context, db *sql.DB, w io.Writer) error {
	write, closeSnapshot, err := PrepareLogicalExport(ctx, db)
	if err != nil {
		return err
	}
	defer closeSnapshot()
	return write(ctx, w)
}

// PrepareLogicalExport opens a database snapshot before a backup captures
// files referenced by the database. The caller closes it after writing the
// dump, or if backup creation fails first.
func PrepareLogicalExport(ctx context.Context, db *sql.DB) (write func(context.Context, io.Writer) error, closeSnapshot func(), err error) {
	d := DialectOf(db)
	endRead := BeginLongRead(db, "a database export")
	tx, err := beginLogicalSnapshot(ctx, db, d)
	if err != nil {
		endRead()
		return nil, nil, err
	}
	tables, err := listTables(ctx, tx, d)
	if err != nil {
		tx.Rollback()
		endRead()
		return nil, nil, err
	}
	return func(ctx context.Context, w io.Writer) error {
			return writeLogicalSnapshot(ctx, tx, d, tables, w, nil)
		}, func() {
			_ = tx.Rollback()
			endRead()
		}, nil
}

// ExportSelectedLogical writes only the requested tables. prepare runs in
// the same read snapshot and can collect data needed to interpret the rows.
func ExportSelectedLogical(ctx context.Context, db *sql.DB, w io.Writer, keep map[string]bool, prepare func(*sql.Tx) error) error {
	d := DialectOf(db)
	defer BeginLongRead(db, "a database export")()
	tx, err := beginLogicalSnapshot(ctx, db, d)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	tables, err := listTables(ctx, tx, d)
	if err != nil {
		return err
	}
	tables = slices.DeleteFunc(tables, func(table string) bool { return !keep[table] })
	if err := prepare(tx); err != nil {
		return err
	}
	return writeLogicalSnapshot(ctx, tx, d, tables, w, nil)
}

func beginLogicalSnapshot(ctx context.Context, db *sql.DB, d Dialect) (*sql.Tx, error) {
	opts := &sql.TxOptions{ReadOnly: true}
	if d == Postgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	return db.BeginTx(ctx, opts)
}

// writeLogicalSnapshot writes the dump. Text values are cleaned on the way
// (exportValue); a copy passes its own repairs so the import side learns
// which rows changed, otherwise the changes are logged here.
func writeLogicalSnapshot(ctx context.Context, tx *sql.Tx, d Dialect, tables []string, w io.Writer, repairs *moveRepairs) error {
	if repairs == nil {
		repairs = newMoveRepairs(false)
		defer repairs.log("export")
	}
	ordered, err := orderedTables(ctx, tx, d, tables)
	if err != nil {
		return err
	}
	bw := bufio.NewWriterSize(w, 256<<10)
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false)

	h := LogicalHeader{Format: logicalFormat, Version: 1, Dialect: d, Created: time.Now().UTC(), Migrations: map[string]int{}}
	mrows, err := tx.QueryContext(ctx, `SELECT component, MAX(version) FROM schema_migrations GROUP BY component`)
	if err != nil {
		return err
	}
	for mrows.Next() {
		var c string
		var v int
		if err := mrows.Scan(&c, &v); err != nil {
			mrows.Close()
			return err
		}
		h.Migrations[c] = v
	}
	if err := mrows.Err(); err != nil {
		mrows.Close()
		return err
	}
	mrows.Close()
	if err := enc.Encode(h); err != nil {
		return err
	}
	var total int64
	for _, t := range ordered {
		source := t
		if d == Postgres && t == "viewer_policy_epoch" && h.Migrations["viewer_policy"] >= 14 {
			// Export the visible epoch with its committed markers folded in.
			source = "viewer_policy_generation"
		}
		n, err := exportTable(ctx, tx, enc, d, t, source, repairs)
		if err != nil {
			return fmt.Errorf("export %s: %w", t, err)
		}
		total += n
	}
	if err := enc.Encode(logicalEnd{End: true, Tables: len(tables), Rows: total}); err != nil {
		return err
	}
	return bw.Flush()
}

func generatedColumns(ctx context.Context, q queryer, d Dialect, table string) (map[string]bool, error) {
	query := `SELECT name FROM pragma_table_xinfo(?) WHERE hidden IN (2, 3)`
	if d == Postgres {
		query = `SELECT a.attname FROM pg_attribute a
			JOIN pg_class c ON c.oid=a.attrelid
			JOIN pg_namespace n ON n.oid=c.relnamespace
			WHERE n.nspname=current_schema() AND c.relname=? AND a.attgenerated<>'' AND a.attnum>0 AND NOT a.attisdropped`
	}
	rows, err := q.QueryContext(ctx, query, table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		out[name] = true
	}
	return out, rows.Err()
}

func exportTable(ctx context.Context, tx *sql.Tx, enc *json.Encoder, d Dialect, table, source string, repairs *moveRepairs) (int64, error) {
	generated, err := generatedColumns(ctx, tx, d, table)
	if err != nil {
		return 0, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT * FROM `+quoteIdent(source))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return 0, err
	}
	cts, err := rows.ColumnTypes()
	if err != nil {
		return 0, err
	}
	keep := make([]int, 0, len(cols))
	head := logicalTable{Table: table}
	for i, name := range cols {
		if generated[name] {
			continue
		}
		keep = append(keep, i)
		head.Columns = append(head.Columns, name)
		head.Types = append(head.Types, columnKind(cts[i].DatabaseTypeName()))
	}
	if err := enc.Encode(head); err != nil {
		return 0, err
	}
	vals := make([]any, len(cols))
	ptrs := make([]any, len(cols))
	for i := range vals {
		ptrs[i] = &vals[i]
	}
	out := make([]any, len(head.Columns))
	var n int64
	for rows.Next() {
		if err := rows.Scan(ptrs...); err != nil {
			return n, err
		}
		for i, src := range keep {
			var r valueRepair
			out[i], r = exportValue(vals[src], head.Types[i])
			if r != 0 {
				repairs.note(table, head.Columns[i], r)
				repairs.mark(table, n, head.Columns[i])
			}
		}
		if err := enc.Encode(out); err != nil {
			return n, err
		}
		n++
	}
	return n, rows.Err()
}

func encodeValue(v any, kind string) any {
	switch x := v.(type) {
	case nil:
		return nil
	case []byte:
		if kind == kindBlob {
			return base64.StdEncoding.EncodeToString(x)
		}
		return string(x)
	case bool:
		if x {
			return 1
		}
		return 0
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return strconv.FormatFloat(x, 'g', -1, 64)
		}
		return x
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	default:
		return x
	}
}

// checkBackupMigrations refuses a backup whose schema this server cannot
// hold: one updated past this server, or by a build of Ether that ran
// database updates this one never had. A component the code retired is
// skipped; its successors carry its work.
func checkBackupMigrations(backup, have map[string]int) error {
	known := KnownMigrations()
	components := make([]string, 0, len(backup))
	for c := range backup {
		components = append(components, c)
	}
	slices.Sort(components)
	for _, c := range components {
		v := backup[c]
		if have[c] >= v || retiredComponent(c, known) {
			continue
		}
		if known[c] == 0 {
			return fmt.Errorf("store: the backup comes from a different build of Ether: it has database updates (%s version %d) that this build doesn't have; restore it with the build that made it, or with a release that includes them", c, v)
		}
		return fmt.Errorf("store: backup has %s schema version %d but this server has %d; restore with a newer Ether", c, v, have[c])
	}
	return nil
}

// ErrNotEmpty means a logical restore target already holds data.
var ErrNotEmpty = errors.New("store: restore target database is not empty")

// ImportLogical loads a logical dump into db, which must be migrated and
// hold no rows in any table the dump contains. On SQLite it runs in one
// transaction; on PostgreSQL it commits in steps behind a record that keeps
// the server off the database until the last step, and an error resets the
// target to its state before the restore (restore_steps.go). The target's
// triggers are suspended while rows are written; see restore.go.
func ImportLogical(ctx context.Context, db *sql.DB, r io.Reader) error {
	return importLogical(ctx, db, r, "", nil)
}

// ImportLogicalOnce records a pending dump's SHA-256 in the transaction that
// finishes the restore: the only one on SQLite, the last step on
// PostgreSQL. A retry with that digest succeeds without importing again.
func ImportLogicalOnce(ctx context.Context, db *sql.DB, r io.Reader, digest string) error {
	return importLogical(ctx, db, r, digest, nil)
}

const logicalImportReceipts = "logical_import_receipts"

func init() {
	RegisterLocalTable(logicalImportReceipts)
}

// CopyProgress reports rows inserted in the current table and completed
// tables. From the first Verifying report it also carries the totals of
// text values cleaned because the destination cannot hold them, and of rows
// merged into an equal row after cleaning (move_values.go).
type CopyProgress struct {
	Tables, Total   int
	Rows            int64
	Verifying       bool
	Cleaned, Merged int64
}

type logicalCopy struct {
	tables  []string
	report  func(CopyProgress)
	fixture *sqliteFixtureCopy
	// repairs is shared by both sides of the copy (move_values.go).
	repairs *moveRepairs
}

func (c logicalCopy) emit(tables int, rows int64, verifying bool) {
	if c.report != nil {
		p := CopyProgress{Tables: tables, Total: len(c.tables), Rows: rows, Verifying: verifying}
		if verifying {
			p.Cleaned, p.Merged = c.repairs.totals()
		}
		c.report(p)
	}
}

// CopyLogical moves a consistent logical snapshot and verifies each copied
// table inside the destination transaction before rebuilding derived data.
func CopyLogical(ctx context.Context, src, dst *sql.DB, report func(CopyProgress)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	d := DialectOf(src)
	tx, err := beginLogicalSnapshot(ctx, src, d)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	tables, err := listLogicalTables(ctx, tx, d, true)
	if err != nil {
		return err
	}
	move := logicalCopy{tables: tables, report: report, repairs: newMoveRepairs(true)}
	move.emit(0, 0, false)
	if d == SQLite && DialectOf(dst) == Postgres && ctx.Value(disposablePostgresCopyKey{}) == true {
		ordered, err := orderedTables(ctx, tx, d, tables)
		if err != nil {
			return err
		}
		move.fixture = &sqliteFixtureCopy{tx: tx, tables: ordered}
		return importLogical(ctx, dst, nil, "", &move)
	}
	pr, pw := io.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = pw.CloseWithError(writeLogicalSnapshot(ctx, tx, d, tables, pw, move.repairs))
	}()
	defer func() {
		cancel()
		_ = pr.Close()
		<-done
	}()
	return importLogical(ctx, dst, pr, "", &move)
}

// ErrCopyTableMismatch means the source and destination have different sets
// of transferable tables. Backup restores still allow older schemas.
var ErrCopyTableMismatch = errors.New("store: live copy table sets differ")

func verifyCopyTables(source, target []string) error {
	var missing, extra []string
	for _, table := range source {
		if !slices.Contains(target, table) {
			missing = append(missing, table)
		}
	}
	for _, table := range target {
		if !slices.Contains(source, table) {
			extra = append(extra, table)
		}
	}
	if len(missing)+len(extra) != 0 {
		return fmt.Errorf("%w (missing on destination: %v; only on destination: %v)", ErrCopyTableMismatch, missing, extra)
	}
	return nil
}

type disposablePostgresCopyKey struct{}

// WithDisposablePostgresCopy streams a SQLite snapshot into a disposable
// PostgreSQL fixture with COPY and skips the commit WAL flush.
func WithDisposablePostgresCopy(ctx context.Context) context.Context {
	return context.WithValue(ctx, disposablePostgresCopyKey{}, true)
}

func importLogical(ctx context.Context, db *sql.DB, r io.Reader, digest string, move *logicalCopy) (result error) {
	d := DialectOf(db)
	var dec *logicalDecoder
	var fixture *sqliteFixtureCopy
	repairs, op := newMoveRepairs(false), "restore"
	if move != nil {
		fixture = move.fixture
		repairs, op = move.repairs, "move"
	}
	var versions map[string]int
	var err error
	sourceDialect := SQLite
	if fixture != nil {
		versions, err = appliedMigrations(ctx, fixture.tx)
	} else {
		dec = newLogicalDecoder(r)
		var header LogicalHeader
		header, err = dec.header()
		sourceDialect, versions = header.Dialect, header.Migrations
	}
	if err != nil {
		return err
	}
	if d == Postgres {
		if _, err := checkPostgresTransferTarget(ctx, db); err != nil {
			return err
		}
	}
	have, err := AppliedMigrations(ctx, db)
	if err != nil {
		return err
	}
	if err := checkBackupMigrations(versions, have); err != nil {
		return err
	}
	// PostgreSQL restores commit in steps on one session; see
	// restore_steps.go. SQLite restores in one transaction.
	run := &restoreRun{db: db, split: d == Postgres}
	if d == Postgres {
		conn, err := db.Conn(ctx)
		if err != nil {
			return err
		}
		defer conn.Close()
		run.conn = conn
		unlock, err := run.lockRestore(ctx)
		if err != nil {
			return err
		}
		defer unlock()
		// The last step commits durably; a crash before it loses at most
		// steps of a restore that is still marked unfinished. work_mem stays
		// as the server has it: set-returning SQL functions in the rebuilds
		// size a hash table from it on every call.
		if _, err := conn.ExecContext(ctx, "SET synchronous_commit = off; SET maintenance_work_mem = '256MB'"); err != nil {
			return err
		}
		defer conn.ExecContext(context.WithoutCancel(ctx), "RESET synchronous_commit; RESET maintenance_work_mem")
	}
	bulkConn := run.conn
	if fixture == nil {
		bulkConn = nil
	}
	tx, err := run.begin(ctx)
	if err != nil {
		return err
	}
	defer run.rollback()
	if run.split {
		if _, err := checkPostgresTransferTarget(ctx, tx); err != nil {
			return err
		}
		marked, err := restoreMarked(ctx, tx)
		if err != nil {
			return err
		}
		if marked {
			if err := resetRestore(ctx, run); err != nil {
				return fmt.Errorf("store: undo the unfinished restore: %w", err)
			}
			tx = run.tx
		}
	}
	if digest != "" {
		if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+logicalImportReceipts+` (digest TEXT PRIMARY KEY)`); err != nil {
			return err
		}
		if run.split {
			// The last step writes the receipt.
			var done bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+logicalImportReceipts+` WHERE digest=?)`, digest).Scan(&done); err != nil {
				return err
			}
			if done {
				return nil
			}
		} else {
			receipt, err := tx.ExecContext(ctx, `INSERT INTO `+logicalImportReceipts+`(digest) VALUES (?) ON CONFLICT(digest) DO NOTHING`, digest)
			if err != nil {
				return err
			}
			n, err := receipt.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				return nil
			}
		}
	}
	targetTables, err := listLogicalTables(ctx, tx, d, move != nil)
	if err != nil {
		return err
	}
	if move != nil {
		if err := verifyCopyTables(move.tables, targetTables); err != nil {
			move.emit(0, 0, true)
			return err
		}
	}
	history := migrationHistory()
	known := map[string]bool{}
	for _, t := range targetTables {
		known[t] = true
	}
	seeded := seededTables()
	var occupied []string
	if run.split {
		all, err := schemaTables(ctx, tx)
		if err != nil {
			return err
		}
		if occupied, err = occupiedTables(ctx, run, all); err != nil {
			return err
		}
		tx = run.tx
		for _, t := range occupied {
			if known[t] && !seeded[t] {
				return fmt.Errorf("%w (table %s has rows)", ErrNotEmpty, t)
			}
		}
	} else {
		for _, t := range targetTables {
			var any int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (SELECT 1 FROM `+quoteIdent(t)+` LIMIT 1) x`).Scan(&any); err != nil {
				return err
			}
			if any > 0 && !seeded[t] {
				return fmt.Errorf("%w (table %s has rows)", ErrNotEmpty, t)
			}
		}
	}
	var seeds []restoreSeed
	if run.split {
		// Record the target's rows before a hook or the restore writes.
		if seeds, err = snapshotRows(ctx, tx, occupied); err != nil {
			return err
		}
	}
	rctx := context.WithValue(withRestoreDialect(ctx, d), restoreMigrationsKey{}, versions)
	rctx = context.WithValue(rctx, restoreSourceDialectKey{}, sourceDialect)
	if run.split {
		rctx = context.WithValue(rctx, restoreSessionKey{}, run)
	}
	start := time.Now()
	finish, err := beginRestoreHooks(rctx, tx, move == nil)
	if err != nil {
		return err
	}
	restorePhase(ctx, "hooks_before", "", start)
	// See restore.go: the dump already holds what triggers derive.
	start = time.Now()
	var suspended []suspendedTrigger
	if run.split {
		// Mark the restore with everything a reset needs, then turn the
		// triggers off a few tables per step.
		if suspended, err = postgresTriggers(ctx, tx); err != nil {
			return err
		}
		if err := markRestore(ctx, tx, seeds, suspended); err != nil {
			return err
		}
		if _, err := run.step(ctx); err != nil {
			return err
		}
		// From here an error resets the target before the restore lock is
		// released (deferred earlier, so it runs later) and after the index
		// builders stop (deferred below, so they stop first).
		defer func() {
			if result != nil {
				result = undoFailedRestore(ctx, run, result)
			}
		}()
		if err := disableEach(ctx, run, suspended); err != nil {
			return err
		}
		tx = run.tx
		if run.builders = startIndexBuilders(ctx, db); run.builders != nil {
			defer run.builders.close()
		}
	} else if suspended, err = suspendTriggers(ctx, tx, d); err != nil {
		return err
	}
	restorePhase(ctx, "suspend_triggers", "", start)
	restored := map[string]bool{}
	var tables int
	var total int64
	for {
		var head *logicalTable
		var end *logicalEnd
		var err error
		if fixture != nil {
			head, err = fixture.next(ctx)
		} else {
			head, end, err = dec.next()
		}
		if err != nil {
			return err
		}
		if end != nil {
			if end.Tables != tables || end.Rows != total {
				return fmt.Errorf("store: dump trailer mismatch (tables %d/%d, rows %d/%d)", tables, end.Tables, total, end.Rows)
			}
			break
		}
		if head == nil {
			break // all fixture snapshot tables have been read
		}
		if move == nil && !known[head.Table] && history.tables[strings.ToLower(head.Table)] {
			// Dropped by a later migration: a backup from before it
			// still restores, without the table.
			n, err := skipRows(dec)
			if err != nil {
				return fmt.Errorf("restore %s: %w", head.Table, err)
			}
			tables++
			total += n
			continue
		}
		if !known[head.Table] {
			return fmt.Errorf("store: backup table %s does not exist on this server", head.Table)
		}
		if restored[head.Table] {
			return fmt.Errorf("store: backup holds table %s twice", head.Table)
		}
		restored[head.Table] = true
		n, merged, err := restoreTable(ctx, run, d, head, dec, fixture, bulkConn, move, tables, history, repairs)
		if err != nil {
			return fmt.Errorf("restore %s: %w", head.Table, err)
		}
		repairs.mergedRows(head.Table, merged)
		tx = run.tx
		tables++
		total += n
		if move != nil {
			move.emit(tables, 0, false)
		}
	}
	if run.builders != nil {
		// Trigger replays and restore hooks read the tables through their
		// indexes, and resuming a trigger waits for a build on its table.
		if err := run.builders.wait(); err != nil {
			return err
		}
	}
	if move != nil {
		if fixture == nil {
			if _, err := io.Copy(io.Discard, r); err != nil {
				return err
			}
		}
		move.emit(tables, 0, true)
		verifiedTables, err := listLogicalTables(ctx, tx, d, true)
		if err != nil {
			return err
		}
		if err := verifyCopyTables(move.tables, verifiedTables); err != nil {
			return err
		}
		if len(restored) != len(verifiedTables) {
			return fmt.Errorf("%w (copied %d of %d tables)", ErrCopyTableMismatch, len(restored), len(verifiedTables))
		}
	}
	if move == nil {
		WorkProgress(ctx, "restore_indexes", 0, 0)
	}
	start = time.Now()
	if err := resumeTriggers(ctx, run, d, suspended, restored); err != nil {
		return err
	}
	tx = run.tx
	restorePhase(ctx, "resume_triggers", "", start)
	if d == Postgres {
		start = time.Now()
		if err := resetIdentities(ctx, tx); err != nil {
			return err
		}
		if _, err := run.step(ctx); err != nil {
			return err
		}
		restorePhase(ctx, "identities", "", start)
		rctx = context.WithValue(rctx, restoreTriggersKey{}, suspended)
		rctx = context.WithValue(rctx, restoreRunKey{}, run)
	}
	rctx = context.WithValue(rctx, restoreTablesKey{}, restored)
	start = time.Now()
	if err := finish(rctx, run); err != nil {
		return err
	}
	tx = run.tx
	restorePhase(ctx, "hooks_after", "", start)
	if run.split {
		if digest != "" {
			if _, err := tx.ExecContext(ctx, `INSERT INTO `+logicalImportReceipts+`(digest) VALUES (?) ON CONFLICT(digest) DO NOTHING`, digest); err != nil {
				return err
			}
		}
		if err := finishRestore(ctx, tx); err != nil {
			return err
		}
		if ctx.Value(disposablePostgresCopyKey{}) != true {
			if _, err := tx.ExecContext(ctx, "SET LOCAL synchronous_commit = on"); err != nil {
				return err
			}
		}
	}
	start = time.Now()
	run.tx = nil
	err = tx.Commit()
	restorePhase(ctx, "commit", "", start)
	if err != nil {
		return err
	}
	// Only a restore that committed reports what it repaired.
	repairs.log(op)
	return nil
}

// restoreTable writes one table's rows, converting values PostgreSQL
// cannot store as repairs records (move_values.go). It returns the rows
// read and how many of them merged into an equal row. On PostgreSQL the
// table's secondary indexes are built after its rows, its row count is
// checked and its statistics collected, and the step commits.
func restoreTable(ctx context.Context, run *restoreRun, d Dialect, head *logicalTable, dec *logicalDecoder, fixture *sqliteFixtureCopy,
	bulkConn *sql.Conn, move *logicalCopy, done int, history schemaHistory, repairs *moveRepairs) (n, merged int64, err error) {
	tx := run.tx
	server, err := serverColumns(ctx, tx, head.Table)
	if err != nil {
		return 0, 0, err
	}
	// Columns a later migration dropped are skipped; renamed ones
	// load under their new name.
	mapped := make([]int, 0, len(head.Columns))
	mappedCols := make([]string, 0, len(head.Columns))
	for i, name := range head.Columns {
		to, ok := history.column(head.Table, name, server)
		if !ok {
			return 0, 0, fmt.Errorf("store: backup column %s.%s does not exist on this server", head.Table, name)
		}
		if to != "" {
			mapped = append(mapped, i)
			mappedCols = append(mappedCols, to)
		}
	}
	columns, err := targetColumns(ctx, tx, d, head.Table, mappedCols)
	if err != nil {
		return 0, 0, err
	}
	generated, err := generatedColumns(ctx, tx, d, head.Table)
	if err != nil {
		return 0, 0, err
	}
	keep := make([]int, 0, len(mapped))
	keptCols := make([]string, 0, len(mapped))
	keptColumns := make([]restoreColumn, 0, len(columns))
	for j, name := range mappedCols {
		if generated[name] {
			continue
		}
		keep = append(keep, mapped[j])
		keptCols = append(keptCols, name)
		keptColumns = append(keptColumns, columns[j])
	}
	width := len(head.Columns)
	sourceCols := head.Columns
	head.Columns = keptCols
	// Seed rows written by migrations (singleton settings) are replaced.
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+quoteIdent(head.Table)); err != nil {
		return 0, 0, err
	}
	var indexes []deferredIndex
	if run.split {
		// Build the secondary indexes once over the loaded rows.
		if indexes, err = setAsideIndexes(ctx, tx, head.Table); err != nil {
			return 0, 0, err
		}
	}
	var onRows func(int64)
	if move != nil && move.report != nil {
		onRows = func(rows int64) { move.emit(done, rows, false) }
	}
	start := time.Now()
	load := tableLoad{tx: tx, d: d, head: head, columns: keptColumns, sourceCols: sourceCols, keep: keep, repairs: repairs, onRows: onRows}
	if bulkConn != nil {
		n, merged, err = fixture.copyRows(ctx, bulkConn, load)
	} else {
		n, merged, err = importRows(ctx, dec, load, width)
	}
	if err != nil {
		return n, merged, err
	}
	restorePhase(ctx, "rows", head.Table, start)
	if run.builders == nil {
		for _, ix := range indexes {
			if err := buildRecordedIndex(ctx, tx, ix); err != nil {
				return n, merged, err
			}
		}
	}
	if move != nil {
		var actual int64
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+quoteIdent(head.Table)).Scan(&actual); err != nil {
			return n, merged, fmt.Errorf("verify: %w", err)
		}
		// Rows the conversion made equal to another row merged into it.
		if actual != n-merged {
			return n, merged, fmt.Errorf("verify: got %d rows, expected %d", actual, n-merged)
		}
	}
	if !run.split {
		return n, merged, nil
	}
	if run.builders != nil && len(indexes) > 0 {
		// The builders see the rows once they commit, and analyze the
		// table after its last index.
		if _, err := run.step(ctx); err != nil {
			return n, merged, err
		}
		return n, merged, run.builders.add(head.Table, indexes)
	}
	// The target was empty. Collect stats now so trigger replays and
	// restore hooks plan against the load.
	start = time.Now()
	if _, err := tx.ExecContext(ctx, "ANALYZE "+quoteIdent(head.Table)); err != nil {
		return n, merged, fmt.Errorf("analyze: %w", err)
	}
	restorePhase(ctx, "analyze", head.Table, start)
	_, err = run.step(ctx)
	return n, merged, err
}

var reSeedInsert = regexp.MustCompile(`(?i)\bINSERT\s+INTO\s+"?([A-Za-z_][A-Za-z0-9_]*)`)

// seededTables lists tables that migrations themselves insert rows into
// (singleton settings); a fresh database already holds those rows, so they
// do not make it "not empty" and the restore replaces them.
func seededTables() map[string]bool {
	out := map[string]bool{}
	for _, m := range registered() {
		for _, sql := range append([]string{m.sql}, mapValues(m.overrides)...) {
			for _, sm := range reSeedInsert.FindAllStringSubmatch(sql, -1) {
				out[sm[1]] = true
			}
		}
	}
	return out
}

func mapValues(m map[Dialect]string) []string {
	out := make([]string, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	return out
}

// serverColumns is the set of table's column names on the server, lower case.
func serverColumns(ctx context.Context, tx *sql.Tx, table string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT * FROM `+quoteIdent(table)+` WHERE 1=0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	names, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(names))
	for _, n := range names {
		out[strings.ToLower(n)] = true
	}
	return out, nil
}

// restoreBatchParams bounds one multi-row INSERT: below SQLite's 32766
// variable limit and PostgreSQL's 65535 parameters, and small enough that a
// batch's arguments stay a few hundred kilobytes.
const (
	restoreBatchParams = 30000
	restoreBatchRows   = 500
)

// tableLoad is one table being restored.
type tableLoad struct {
	tx         *sql.Tx
	d          Dialect
	head       *logicalTable // destination columns (head.Columns) in load order
	columns    []restoreColumn
	sourceCols []string // the dump's columns; keep indexes into them
	keep       []int
	repairs    *moveRepairs
	onRows     func(int64)
}

// fitRow converts one row's values in place and reports whether cleaning
// touched a primary key or unique column. row is the 0-based position of
// the row in the dump. A value that cannot be stored unchanged stops the
// load with an error naming it.
func (l tableLoad) fitRow(values []any, row int64) (bool, error) {
	collides := false
	for _, column := range l.repairs.marked(l.head.Table, row) {
		for i, src := range l.keep {
			if l.sourceCols[src] == column && l.columns[i].unique {
				collides = true
			}
		}
	}
	for i, c := range l.columns {
		v, r, err := fitValue(values[i], c)
		if err != nil {
			return false, &CopyValueError{Table: l.head.Table, Column: c.name, Row: rowKey(l.columns, values, row+1), Err: err}
		}
		if r != 0 {
			l.repairs.note(l.head.Table, c.name, r)
			collides = collides || c.unique
		}
		if b, ok := v.(bool); ok && l.d == Postgres {
			// A Go bool binds as 0/1 (pgdriver.go); a boolean column takes text.
			v = strconv.FormatBool(b)
		}
		values[i] = v
	}
	return collides, nil
}

// insertStatement builds a multi-row INSERT for the load's columns.
func (l tableLoad) insertStatement(rows int, merge bool) string {
	quoted := make([]string, len(l.head.Columns))
	for i, c := range l.head.Columns {
		quoted[i] = quoteIdent(c)
	}
	tuple := "(" + strings.TrimSuffix(strings.Repeat("?,", len(quoted)), ",") + ")"
	// A GENERATED ALWAYS identity column rejects an explicit id (428C9).
	// The dump carries the ids the rest of the backup points at, so the
	// restore supplies them. OVERRIDING SYSTEM VALUE is a no-op for columns
	// that are not generated that way.
	q := `INSERT INTO ` + quoteIdent(l.head.Table) + `(` + strings.Join(quoted, ",") + `) `
	if l.d == Postgres {
		q += `OVERRIDING SYSTEM VALUE `
	}
	q += `VALUES` + strings.TrimSuffix(strings.Repeat(tuple+",", rows), ",")
	if merge {
		q += ` ON CONFLICT DO NOTHING`
	}
	return q
}

// insertCollisions inserts rows whose key or unique values were converted,
// after every unconverted row of the table. A row that now equals one
// already stored is merged into it (the stored row wins, then the earlier
// row). Rows are flattened, with their 1-based dump positions in ordinals.
func (l tableLoad) insertCollisions(ctx context.Context, args []any, ordinals []int64) (int64, error) {
	cols := len(l.columns)
	batch := min(restoreBatchRows, max(1, restoreBatchParams/cols))
	var merged int64
	for start := 0; start < len(ordinals); start += batch {
		end := min(start+batch, len(ordinals))
		part := args[start*cols : end*cols]
		res, err := l.tx.ExecContext(ctx, l.insertStatement(end-start, true), part...)
		if err != nil {
			return merged, attributeBatchError(err, l.head.Table, l.columns, part, ordinals[start])
		}
		n, err := res.RowsAffected()
		if err != nil {
			return merged, err
		}
		merged += int64(end-start) - n
	}
	return merged, nil
}

// importRows inserts a table's rows in multi-row batches. One statement per
// row costs a round trip and an executor start per row, which dominates a
// restore of a large library. It returns the rows read and how many of them
// were merged into an equal row.
func importRows(ctx context.Context, dec *logicalDecoder, l tableLoad, width int) (int64, int64, error) {
	cols := len(l.head.Columns)
	if cols == 0 {
		return 0, 0, errors.New("no restorable columns")
	}
	tx := l.tx
	batch := min(restoreBatchRows, max(1, restoreBatchParams/cols))
	var full *sql.Stmt
	defer func() {
		if full != nil {
			full.Close()
		}
	}()
	args := make([]any, 0, batch*cols)
	var first int64 // 1-based dump position of the batch's first row
	var held []any
	var heldOrdinals []int64
	flush := func() error {
		rows := len(args) / cols
		if rows == 0 {
			return nil
		}
		var err error
		if rows == batch {
			if full == nil {
				if full, err = tx.PrepareContext(ctx, l.insertStatement(batch, false)); err != nil {
					return err
				}
			}
			_, err = full.ExecContext(ctx, args...)
		} else {
			_, err = tx.ExecContext(ctx, l.insertStatement(rows, false), args...)
		}
		if err != nil {
			err = attributeBatchError(err, l.head.Table, l.columns, args, first)
		}
		args = args[:0]
		return err
	}
	var n int64
	values := make([]any, cols)
	for {
		row, ok, err := dec.row()
		if err != nil {
			return n, 0, err
		}
		if !ok {
			if err := flush(); err != nil {
				return n, 0, err
			}
			merged, err := l.insertCollisions(ctx, held, heldOrdinals)
			return n, merged, err
		}
		if len(row) != width {
			return n, 0, fmt.Errorf("row %d has %d values, want %d", n+1, len(row), width)
		}
		for i, src := range l.keep {
			v, err := decodeValue(row[src], l.columns[i].kind)
			if err != nil {
				return n, 0, &CopyValueError{Table: l.head.Table, Column: l.head.Columns[i], Row: fmt.Sprintf("row %d", n+1), Err: err}
			}
			values[i] = v
		}
		collides, err := l.fitRow(values, n)
		if err != nil {
			return n, 0, err
		}
		if collides {
			held = append(held, values...)
			heldOrdinals = append(heldOrdinals, n+1)
			n++
			continue
		}
		if len(args) == 0 {
			first = n + 1
		}
		args = append(args, values...)
		n++
		if len(args) == batch*cols {
			if err := flush(); err != nil {
				return n, 0, err
			}
			if l.onRows != nil {
				l.onRows(n)
			}
		}
	}
}

// deferSecondaryIndexes drops the tables' secondary indexes and returns the
// function that builds them again, once, over the bulk-loaded rows, inside
// the same transaction. Constraint, unique and replica identity indexes stay
// in place.
func deferSecondaryIndexes(ctx context.Context, tx *sql.Tx, tables []string) (func() error, error) {
	indexes, err := secondaryIndexes(ctx, tx, tables)
	if err != nil {
		return nil, err
	}
	for _, ix := range indexes {
		if _, err := tx.ExecContext(ctx, "DROP INDEX "+quoteIdent(ix.name)); err != nil {
			return nil, fmt.Errorf("set aside index %s: %w", ix.name, err)
		}
	}
	return func() error {
		for _, ix := range indexes {
			start := time.Now()
			if _, err := tx.ExecContext(ctx, ix.definition); err != nil {
				return fmt.Errorf("rebuild index %s: %w", ix.name, err)
			}
			restorePhase(ctx, "index", ix.name, start)
		}
		return nil
	}, nil
}

func decodeValue(raw json.RawMessage, kind string) (any, error) {
	if string(raw) == "null" {
		return nil, nil
	}
	if len(raw) > 0 && raw[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		switch kind {
		case kindBlob:
			if b, err := base64.StdEncoding.DecodeString(s); err == nil {
				return b, nil
			}
			// An older dump wrote text stored in a BLOB column as text.
			return []byte(s), nil
		case kindInteger:
			if v, err := strconv.ParseInt(s, 10, 64); err == nil {
				return v, nil
			}
		case kindReal:
			if v, err := strconv.ParseFloat(s, 64); err == nil {
				return v, nil
			}
		}
		return s, nil
	}
	num := json.Number(raw)
	switch kind {
	case kindInteger:
		if v, err := num.Int64(); err == nil {
			return v, nil
		}
		f, err := num.Float64()
		if err != nil {
			return nil, err
		}
		if f == math.Trunc(f) && math.Abs(f) < 1<<53 {
			return int64(f), nil
		}
		return f, nil
	case kindReal:
		return num.Float64()
	default:
		return num.String(), nil
	}
}

// resetIdentities moves identity sequences past restored IDs without ever
// rewinding a sequence whose higher values have already been issued.
func resetIdentities(ctx context.Context, tx *sql.Tx) error {
	return advanceIdentities(ctx, tx, nil)
}

// advanceIdentities handles every identity column, or only the named tables
// when selected is non-nil. Table locks serialize ordinary inserts with the
// MAX/MIN check; sequences themselves are only moved forward. This matters
// because setval is not rolled back with the surrounding transaction.
func advanceIdentities(ctx context.Context, tx queryer, selected map[string]bool) error {
	rows, err := tx.QueryContext(ctx, `SELECT table_name, column_name FROM information_schema.columns
		WHERE table_schema=current_schema() AND is_identity='YES' ORDER BY table_name, column_name`)
	if err != nil {
		return err
	}
	type col struct{ table, column string }
	var cols []col
	for rows.Next() {
		var c col
		if err := rows.Scan(&c.table, &c.column); err != nil {
			rows.Close()
			return err
		}
		if selected == nil || selected[c.table] {
			cols = append(cols, c)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, c := range cols {
		if _, err := tx.ExecContext(ctx, `LOCK TABLE `+quoteIdent(c.table)+` IN SHARE ROW EXCLUSIVE MODE`); err != nil {
			return fmt.Errorf("lock identity table %s: %w", c.table, err)
		}
		var schema, sequence string
		var increment int64
		err := tx.QueryRowContext(ctx, `SELECT n.nspname,c.relname,s.seqincrement FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace JOIN pg_sequence s ON s.seqrelid=c.oid WHERE c.oid=CAST(pg_get_serial_sequence(?, ?) AS regclass)`, quoteIdent(c.table), c.column).Scan(&schema, &sequence, &increment)
		if err != nil {
			return fmt.Errorf("find identity %s.%s: %w", c.table, c.column, err)
		}
		if increment == 0 {
			return fmt.Errorf("invalid identity increment %s.%s", c.table, c.column)
		}
		sequenceName := quoteIdent(schema) + "." + quoteIdent(sequence)
		var last int64
		var called bool
		if err := tx.QueryRowContext(ctx, `SELECT last_value,is_called FROM `+sequenceName).Scan(&last, &called); err != nil {
			return fmt.Errorf("read identity %s.%s: %w", c.table, c.column, err)
		}
		aggregate := "MAX"
		if increment < 0 {
			aggregate = "MIN"
		}
		var extreme sql.NullInt64
		if err := tx.QueryRowContext(ctx, `SELECT `+aggregate+`(`+quoteIdent(c.column)+`) FROM `+quoteIdent(c.table)).Scan(&extreme); err != nil {
			return fmt.Errorf("read identity values %s.%s: %w", c.table, c.column, err)
		}
		if !extreme.Valid {
			continue
		}
		needsAdvance := increment > 0 && (extreme.Int64 > last || extreme.Int64 == last && !called) || increment < 0 && (extreme.Int64 < last || extreme.Int64 == last && !called)
		if needsAdvance {
			if _, err := tx.ExecContext(ctx, `SELECT setval(CAST(? AS regclass), ?, true)`, sequenceName, extreme.Int64); err != nil {
				return fmt.Errorf("advance identity %s.%s: %w", c.table, c.column, err)
			}
		}
	}
	return nil
}

// ReadLogicalHeader reads the format and migration inventory of a logical dump.
func ReadLogicalHeader(r io.Reader) (LogicalHeader, error) {
	return newLogicalDecoder(r).header()
}

// ValidateLogical reads a whole dump and checks its structure and trailer
// without touching a database. It returns the header.
func ValidateLogical(r io.Reader) (LogicalHeader, error) {
	dec := newLogicalDecoder(r)
	h, err := dec.header()
	if err != nil {
		return LogicalHeader{}, err
	}
	seen := map[string]bool{}
	var tables int
	var total int64
	for {
		head, end, err := dec.next()
		if err != nil {
			return h, err
		}
		if end != nil {
			if end.Tables != tables || end.Rows != total {
				return h, errors.New("store: logical dump is truncated or inconsistent")
			}
			return h, nil
		}
		if seen[head.Table] || len(head.Columns) != len(head.Types) || len(head.Columns) == 0 {
			return h, fmt.Errorf("store: malformed table header for %q", head.Table)
		}
		seen[head.Table] = true
		tables++
		for {
			row, ok, err := dec.row()
			if err != nil {
				return h, err
			}
			if !ok {
				break
			}
			if len(row) != len(head.Columns) {
				return h, fmt.Errorf("store: %s row has %d values, want %d", head.Table, len(row), len(head.Columns))
			}
			total++
		}
	}
}

// logicalDecoder reads the line-oriented dump.
type logicalDecoder struct {
	sc      *bufio.Scanner
	pending []byte // a line read by row() that starts the next section
}

func newLogicalDecoder(r io.Reader) *logicalDecoder {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 1<<20), 256<<20)
	return &logicalDecoder{sc: sc}
}

func (d *logicalDecoder) line() ([]byte, error) {
	if d.pending != nil {
		l := d.pending
		d.pending = nil
		return l, nil
	}
	for d.sc.Scan() {
		if l := d.sc.Bytes(); len(strings.TrimSpace(string(l))) > 0 {
			return append([]byte(nil), l...), nil
		}
	}
	if err := d.sc.Err(); err != nil {
		return nil, err
	}
	return nil, io.ErrUnexpectedEOF
}

func (d *logicalDecoder) header() (LogicalHeader, error) {
	var h LogicalHeader
	l, err := d.line()
	if err != nil {
		return h, fmt.Errorf("store: empty logical dump: %w", err)
	}
	if err := json.Unmarshal(l, &h); err != nil || h.Format != logicalFormat {
		return h, errors.New("store: not an Ether logical dump")
	}
	if h.Version != 1 {
		return h, fmt.Errorf("store: unsupported logical dump version %d", h.Version)
	}
	return h, nil
}

// skipRows reads past the current table's rows and counts them.
func skipRows(dec *logicalDecoder) (int64, error) {
	var n int64
	for {
		_, ok, err := dec.row()
		if err != nil || !ok {
			return n, err
		}
		n++
	}
}

// next returns the next table header, or the trailer.
func (d *logicalDecoder) next() (*logicalTable, *logicalEnd, error) {
	l, err := d.line()
	if err != nil {
		return nil, nil, fmt.Errorf("store: logical dump is truncated: %w", err)
	}
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(l, &probe); err != nil {
		return nil, nil, fmt.Errorf("store: malformed logical dump line: %w", err)
	}
	if _, ok := probe["end"]; ok {
		var e logicalEnd
		if err := json.Unmarshal(l, &e); err != nil {
			return nil, nil, err
		}
		return nil, &e, nil
	}
	var t logicalTable
	if err := json.Unmarshal(l, &t); err != nil || t.Table == "" {
		return nil, nil, errors.New("store: malformed logical dump table header")
	}
	return &t, nil, nil
}

// row returns the next row of the current table; ok is false at the end of
// the table (the following header is kept for next).
func (d *logicalDecoder) row() ([]json.RawMessage, bool, error) {
	l, err := d.line()
	if err != nil {
		return nil, false, fmt.Errorf("store: logical dump is truncated: %w", err)
	}
	if len(l) == 0 || l[0] != '[' {
		d.pending = l
		return nil, false, nil
	}
	var row []json.RawMessage
	if err := json.Unmarshal(l, &row); err != nil {
		return nil, false, fmt.Errorf("store: malformed row: %w", err)
	}
	return row, true, nil
}
