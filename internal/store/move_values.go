package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// A logical copy moves values one engine accepted into another that may
// not. SQLite stores any value in any column; PostgreSQL types are strict.
//
// A value whose meaning survives is converted: 0/1 into a boolean column, a
// Unix time into a timestamp column, text SQLite kept in a BLOB column into
// its bytes, a whole number SQLite stored as REAL or text into an integer
// column.
//
// Text PostgreSQL cannot hold at all (U+0000, \u0000 in JSON, invalid
// UTF-8) is cleaned, counted per table and column, logged, and summed into
// the copy's final progress (moveRepairs). A cleaned value in a primary key
// or unique column can collide with another row; the copy inserts those
// rows last and keeps the row already present (importRows).
//
// Anything else would change a value PostgreSQL could otherwise store or
// refuse to store: a fraction or an out-of-range number in an integer
// column, text that is not a number in a numeric column, a finite number
// too large for a real column, an unreadable timestamp. The copy stops
// with a CopyValueError naming the table, column and row.

// restoreColumn is one destination column and what it accepts.
type restoreColumn struct {
	name      string
	kind      string
	intBits   int  // 16 or 32 for smaller PostgreSQL integer columns
	single    bool // PostgreSQL real (float4)
	boolean   bool
	timestamp bool
	nullable  bool
	unique    bool // in the primary key or a unique index
	key       bool // in the primary key
	// postgres columns take only values of their type. SQLite keeps any
	// value in any column, so a restore into SQLite converts nothing but
	// text neither engine should hold.
	postgres bool
}

// targetColumns describes cols of table on the destination.
func targetColumns(ctx context.Context, tx *sql.Tx, d Dialect, table string, cols []string) ([]restoreColumn, error) {
	rows, err := tx.QueryContext(ctx, `SELECT * FROM `+quoteIdent(table)+` WHERE 1=0`)
	if err != nil {
		return nil, err
	}
	names, err := rows.Columns()
	if err != nil {
		rows.Close()
		return nil, err
	}
	cts, err := rows.ColumnTypes()
	rows.Close()
	if err != nil {
		return nil, err
	}
	byName := map[string]restoreColumn{}
	for i, n := range names {
		typ := strings.ToUpper(cts[i].DatabaseTypeName())
		c := restoreColumn{name: n, kind: columnKind(typ), postgres: d == Postgres}
		if d == Postgres {
			switch typ {
			case "INT2":
				c.intBits = 16
			case "INT4":
				c.intBits = 32
			case "FLOAT4":
				c.single = true
			case "BOOL":
				c.boolean = true
			case "TIMESTAMP", "TIMESTAMPTZ":
				c.timestamp = true
			}
		}
		byName[n] = c
	}
	nullable, unique, key, err := columnConstraints(ctx, tx, d, table)
	if err != nil {
		return nil, fmt.Errorf("constraints of %s: %w", table, err)
	}
	out := make([]restoreColumn, len(cols))
	for i, name := range cols {
		c, ok := byName[name]
		if !ok {
			return nil, fmt.Errorf("store: backup column %s.%s does not exist on this server", table, name)
		}
		c.nullable = nullable[name]
		c.unique = unique[name] || unique[""]
		c.key = key[name]
		out[i] = c
	}
	return out, nil
}

// columnConstraints reads which columns accept NULL and which take part in
// the primary key or a unique index. unique[""] means a unique index on an
// expression, which may involve any column.
func columnConstraints(ctx context.Context, tx *sql.Tx, d Dialect, table string) (nullable, unique, key map[string]bool, err error) {
	nullable, unique, key = map[string]bool{}, map[string]bool{}, map[string]bool{}
	if d == Postgres {
		rows, err := tx.QueryContext(ctx, `SELECT column_name, is_nullable='YES' FROM information_schema.columns WHERE table_schema=current_schema() AND table_name=?`, table)
		if err != nil {
			return nil, nil, nil, err
		}
		for rows.Next() {
			var name string
			var ok bool
			if err := rows.Scan(&name, &ok); err != nil {
				rows.Close()
				return nil, nil, nil, err
			}
			nullable[name] = ok
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, nil, nil, err
		}
		rows, err = tx.QueryContext(ctx, `SELECT COALESCE(a.attname, ''), i.indisprimary
			FROM pg_index i
			JOIN pg_class c ON c.oid=i.indrelid
			LEFT JOIN pg_attribute a ON a.attrelid=c.oid AND a.attnum = ANY(CAST(i.indkey AS int2[])) AND a.attnum > 0
			WHERE c.relname=? AND c.relnamespace=current_schema()::regnamespace AND i.indisunique
			UNION ALL
			SELECT '', false FROM pg_index i JOIN pg_class c ON c.oid=i.indrelid
			WHERE c.relname=? AND c.relnamespace=current_schema()::regnamespace AND i.indisunique AND i.indexprs IS NOT NULL`, table, table)
		if err != nil {
			return nil, nil, nil, err
		}
		defer rows.Close()
		for rows.Next() {
			var name string
			var primary bool
			if err := rows.Scan(&name, &primary); err != nil {
				return nil, nil, nil, err
			}
			unique[name] = true
			if primary && name != "" {
				key[name] = true
			}
		}
		return nullable, unique, key, rows.Err()
	}
	rows, err := tx.QueryContext(ctx, `SELECT name, "notnull"=0, pk>0 FROM pragma_table_info(?)`, table)
	if err != nil {
		return nil, nil, nil, err
	}
	for rows.Next() {
		var name string
		var null, pk bool
		if err := rows.Scan(&name, &null, &pk); err != nil {
			rows.Close()
			return nil, nil, nil, err
		}
		nullable[name] = null
		if pk {
			unique[name], key[name] = true, true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, nil, nil, err
	}
	rows, err = tx.QueryContext(ctx, `SELECT COALESCE(ii.name, ''), ii.cid FROM pragma_index_list(?) il, pragma_index_info(il.name) ii WHERE il."unique"=1`, table)
	if err != nil {
		return nil, nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var cid int
		if err := rows.Scan(&name, &cid); err != nil {
			return nil, nil, nil, err
		}
		if cid == -2 {
			name = "" // an expression
		}
		unique[name] = true
	}
	return nullable, unique, key, rows.Err()
}

// exportValue prepares one source value for the dump. Text is cleaned
// here, before JSON encoding would silently replace invalid UTF-8.
func exportValue(v any, kind string) (any, valueRepair) {
	switch x := v.(type) {
	case []byte:
		if kind == kindBlob {
			return base64.StdEncoding.EncodeToString(x), 0
		}
		return storableText(string(x), true)
	case string:
		if kind == kindBlob {
			// SQLite keeps text stored in a BLOB column as text.
			return base64.StdEncoding.EncodeToString([]byte(x)), 0
		}
		return storableText(x, true)
	case int64:
		if kind == kindBlob {
			return base64.StdEncoding.EncodeToString([]byte(strconv.FormatInt(x, 10))), 0
		}
	case float64:
		if kind == kindBlob {
			return base64.StdEncoding.EncodeToString([]byte(strconv.FormatFloat(x, 'g', -1, 64))), 0
		}
	}
	return encodeValue(v, kind), 0
}

// fitValue converts a decoded value to one column c accepts without
// changing what it means. It cleans text PostgreSQL cannot hold (the
// repair says how) and refuses any other change.
func fitValue(v any, c restoreColumn) (any, valueRepair, error) {
	if v == nil {
		return nil, 0, nil
	}
	if s, ok := v.(string); ok && c.kind == kindText && !c.boolean && !c.timestamp {
		out, r := storableText(s, true)
		return out, r, nil
	}
	if !c.postgres {
		if s, ok := v.(string); ok && c.kind == kindBlob {
			return []byte(s), 0, nil
		}
		return v, 0, nil
	}
	switch {
	case c.boolean:
		out, err := fitBool(v)
		return out, 0, err
	case c.timestamp:
		out, err := fitTimestamp(v)
		return out, 0, err
	}
	switch c.kind {
	case kindText:
		if s, ok := v.(string); ok {
			out, r := storableText(s, true)
			return out, r, nil
		}
	case kindInteger:
		out, err := fitInteger(v, c.intBits)
		return out, 0, err
	case kindReal:
		out, err := fitReal(v, c.single)
		return out, 0, err
	case kindBlob:
		if s, ok := v.(string); ok {
			return []byte(s), 0, nil
		}
	}
	return v, 0, nil
}

func intBounds(bits int) (int64, int64) {
	switch bits {
	case 16:
		return math.MinInt16, math.MaxInt16
	case 32:
		return math.MinInt32, math.MaxInt32
	}
	return math.MinInt64, math.MaxInt64
}

func integerColumn(bits int) string {
	if bits == 0 {
		return "a 64-bit whole-number column"
	}
	return fmt.Sprintf("a %d-bit whole-number column", bits)
}

func fitInteger(v any, bits int) (any, error) {
	lo, hi := intBounds(bits)
	switch x := v.(type) {
	case int64:
		if x < lo || x > hi {
			return nil, fmt.Errorf("%d does not fit %s", x, integerColumn(bits))
		}
		return x, nil
	case bool:
		if x {
			return int64(1), nil
		}
		return int64(0), nil
	case float64:
		// -lo is 2^(bits-1), exactly representable; hi may not be.
		if math.IsNaN(x) || math.IsInf(x, 0) || x != math.Trunc(x) || x < float64(lo) || x >= -float64(lo) {
			return nil, fmt.Errorf("%v is not a whole number that fits %s", x, integerColumn(bits))
		}
		return int64(x), nil
	case string:
		t := strings.TrimSpace(x)
		if n, err := strconv.ParseInt(t, 10, 64); err == nil {
			return fitInteger(n, bits)
		}
		if f, err := strconv.ParseFloat(t, 64); err == nil {
			return fitInteger(f, bits)
		}
		return nil, fmt.Errorf("text %s is not a number", keyValue(x))
	}
	return v, nil
}

func fitReal(v any, single bool) (any, error) {
	switch x := v.(type) {
	case int64:
		if x > 1<<53 || x < -(1<<53) {
			return nil, fmt.Errorf("%d cannot be stored exactly in a decimal-number column", x)
		}
		return float64(x), nil
	case bool:
		if x {
			return float64(1), nil
		}
		return float64(0), nil
	case float64:
		// float4 would turn a finite value into infinity.
		if single && !math.IsInf(x, 0) && math.Abs(x) > math.MaxFloat32 {
			return nil, fmt.Errorf("%v is too large for a single-precision column", x)
		}
		return x, nil
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
			return fitReal(f, single)
		}
		return nil, fmt.Errorf("text %s is not a number", keyValue(x))
	}
	return v, nil
}

func fitBool(v any) (any, error) {
	switch x := v.(type) {
	case bool:
		return x, nil
	case int64:
		if x == 0 || x == 1 {
			return x == 1, nil
		}
	case float64:
		if x == 0 || x == 1 {
			return x == 1, nil
		}
	case string:
		t := strings.TrimSpace(x)
		if b, err := strconv.ParseBool(t); err == nil {
			return b, nil
		}
	}
	return nil, fmt.Errorf("%s is not 0 or 1", keyValue(v))
}

// timestampLayouts are the text forms SQLite servers have written.
var timestampLayouts = []string{
	time.RFC3339Nano,
	"2006-01-02 15:04:05.999999999-07:00",
	"2006-01-02 15:04:05.999999999Z07:00",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02 15:04",
	"2006-01-02",
}

// maxUnixSeconds bounds a number read as Unix seconds (year 2286); a larger
// one is some other unit, and guessing which would change the time.
const maxUnixSeconds = 1e10

// fitTimestamp reads a SQLite timestamp. Numbers are Unix seconds, the form
// the rest of the schema uses.
func fitTimestamp(v any) (any, error) {
	switch x := v.(type) {
	case time.Time:
		return x, nil
	case int64:
		if x > -maxUnixSeconds && x < maxUnixSeconds {
			return time.Unix(x, 0).UTC(), nil
		}
	case float64:
		if !math.IsNaN(x) && x > -maxUnixSeconds && x < maxUnixSeconds {
			sec, frac := math.Modf(x)
			return time.Unix(int64(sec), int64(math.Round(frac*1e9))).UTC(), nil
		}
	case string:
		t := strings.TrimSpace(x)
		for _, layout := range timestampLayouts {
			if ts, err := time.Parse(layout, t); err == nil {
				return ts, nil
			}
		}
		if n, err := strconv.ParseInt(t, 10, 64); err == nil {
			return fitTimestamp(n)
		}
	}
	return nil, fmt.Errorf("%s is not a time Ether wrote", keyValue(v))
}

// moveRepairs counts converted values per table and column, and the rows a
// collision merged into an equal row. The export side of a copy also
// records which rows it changed, so the import side can tell a converted
// key it never saw in its original form.
type moveRepairs struct {
	mu      sync.Mutex
	values  int64 // cleaned values, each counted once
	counts  map[[2]string]map[valueRepair]int64
	rows    map[string]map[int64][]string
	merged  map[string]int64
	marking bool
}

func newMoveRepairs(marking bool) *moveRepairs {
	return &moveRepairs{counts: map[[2]string]map[valueRepair]int64{}, rows: map[string]map[int64][]string{}, merged: map[string]int64{}, marking: marking}
}

func (m *moveRepairs) note(table, column string, r valueRepair) {
	if m == nil || r == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values++
	key := [2]string{table, column}
	if m.counts[key] == nil {
		m.counts[key] = map[valueRepair]int64{}
	}
	for _, n := range repairNames {
		if r&n.bit != 0 {
			m.counts[key][n.bit]++
		}
	}
}

// mark records that the export changed column in row (0-based) of table.
func (m *moveRepairs) mark(table string, row int64, column string) {
	if m == nil || !m.marking {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rows[table] == nil {
		m.rows[table] = map[int64][]string{}
	}
	m.rows[table][row] = append(m.rows[table][row], column)
}

// marked returns the columns the export changed in row of table.
func (m *moveRepairs) marked(table string, row int64) []string {
	if m == nil || !m.marking {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.rows[table][row]
}

// totals returns how many values were cleaned and rows merged.
func (m *moveRepairs) totals() (cleaned, merged int64) {
	if m == nil {
		return 0, 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, n := range m.merged {
		merged += n
	}
	return m.values, merged
}

func (m *moveRepairs) mergedRows(table string, n int64) {
	if m == nil || n == 0 {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.merged[table] += n
}

// log writes one line per table, column and kind of change.
func (m *moveRepairs) log(op string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([][2]string, 0, len(m.counts))
	for k := range m.counts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		return keys[i][0] < keys[j][0] || keys[i][0] == keys[j][0] && keys[i][1] < keys[j][1]
	})
	for _, k := range keys {
		for _, n := range repairNames {
			if count := m.counts[k][n.bit]; count > 0 {
				storeLog().Warn("store: cleaned text the destination cannot hold", "op", op, "table", k[0], "column", k[1], "change", n.name, "values", count)
			}
		}
	}
	tables := make([]string, 0, len(m.merged))
	for t := range m.merged {
		tables = append(tables, t)
	}
	sort.Strings(tables)
	for _, t := range tables {
		storeLog().Warn("store: rows became equal to another row after conversion and were merged into it", "op", op, "table", t, "rows", m.merged[t])
	}
}

// CopyValueError names the table, column and row a copy could not store.
// Column or Row is empty when the database did not say.
type CopyValueError struct {
	Table, Column, Row string
	Err                error
}

func (e *CopyValueError) Error() string {
	where := e.Table
	if e.Column != "" {
		where += "." + e.Column
	}
	if e.Row != "" {
		where += " (" + e.Row + ")"
	}
	return "store: could not copy " + where + ": " + e.Err.Error()
}

func (e *CopyValueError) Unwrap() error { return e.Err }

// PostgreSQL names a rejected bind "parameter $n"; pgx names a value it
// could not encode "args[i]" (0-based).
var reBindParameter = regexp.MustCompile(`parameter \$(\d+)`)
var reEncodeArg = regexp.MustCompile(`failed to encode args\[(\d+)\]`)
var reKeyDetail = regexp.MustCompile(`^Key \((.*)\)=\((.*)\)`)

// rowKey describes one row by its primary key (or its position).
func rowKey(cols []restoreColumn, row []any, ordinal int64) string {
	var parts []string
	for i, c := range cols {
		if c.key && i < len(row) {
			parts = append(parts, c.name+"="+keyValue(row[i]))
		}
	}
	if len(parts) == 0 {
		return fmt.Sprintf("row %d", ordinal)
	}
	return strings.Join(parts, ", ")
}

func keyValue(v any) string {
	var s string
	switch x := v.(type) {
	case nil:
		return "NULL"
	case string:
		s = strconv.QuoteToASCII(x)
	case []byte:
		s = "0x" + fmt.Sprintf("%x", x)
	default:
		s = fmt.Sprint(x)
	}
	if len(s) > 120 {
		s = s[:117] + "..."
	}
	return s
}

// attributeBatchError names the value behind a failed multi-row insert.
// PostgreSQL reports a rejected bind as "parameter $n"; a constraint names
// its key in the detail. args holds rows of len(cols) values, the first
// at ordinal first (1-based).
func attributeBatchError(err error, table string, cols []restoreColumn, args []any, first int64) error {
	var already *CopyValueError
	if errors.As(err, &already) {
		return err
	}
	e := &CopyValueError{Table: table, Err: err}
	width := len(cols)
	rows := 0
	if width > 0 {
		rows = len(args) / width
	}
	row := func(r int) string { return rowKey(cols, args[r*width:(r+1)*width], first+int64(r)) }
	if m := reEncodeArg.FindStringSubmatch(err.Error()); m != nil {
		if k, convErr := strconv.Atoi(m[1]); convErr == nil && k < rows*width {
			e.Column, e.Row = cols[k%width].name, row(k/width)
		}
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		if m := reBindParameter.FindStringSubmatch(pgErr.Where); m != nil {
			if k, convErr := strconv.Atoi(m[1]); convErr == nil && k >= 1 && k <= rows*width {
				e.Column, e.Row = cols[(k-1)%width].name, row((k-1)/width)
			}
		}
		if e.Column == "" {
			e.Column = pgErr.ColumnName
		}
		if e.Row == "" {
			if m := reKeyDetail.FindStringSubmatch(pgErr.Detail); m != nil {
				e.Row = m[1] + "=" + m[2]
				if e.Column == "" && !strings.Contains(m[1], ",") {
					e.Column = m[1]
				}
			}
		}
	}
	if e.Row == "" && rows > 0 {
		e.Row = row(0)
		if rows > 1 {
			e.Row = "between " + row(0) + " and " + row(rows-1)
		}
	}
	return e
}
