package store

import (
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Copy and replay for an online move; see online_move.go.

// keyList is "a" or ("a","b") for a key comparison.
func (t *moveTable) keyList(dst bool) string {
	names := make([]string, len(t.pk))
	for i, p := range t.pk {
		if dst {
			names[i] = t.dstKey(i)
		} else {
			names[i] = quoteIdent(t.srcCols[p])
		}
	}
	if len(names) == 1 {
		return names[0]
	}
	return "(" + strings.Join(names, ",") + ")"
}

// dstKey is key position i as PostgreSQL's key names it: the column, or
// md5 of it (moveTable.hashedKey).
func (t *moveTable) dstKey(i int) string {
	c := quoteIdent(t.dstCols[t.pk[i]])
	if i < len(t.hashedKey) && t.hashedKey[i] {
		return "md5(" + c + ")"
	}
	return c
}

func (t *moveTable) tuple() string { return t.keyTuple(false) }

// keyTuple is the placeholders of one key, hashed where PostgreSQL's key is.
func (t *moveTable) keyTuple(dst bool) string {
	marks := make([]string, len(t.pk))
	for i := range t.pk {
		marks[i] = "?"
		if dst && i < len(t.hashedKey) && t.hashedKey[i] {
			marks[i] = "md5(CAST(? AS TEXT))"
		}
	}
	if len(marks) == 1 {
		return marks[0]
	}
	return "(" + strings.Join(marks, ",") + ")"
}

func quotedList(cols []string) string {
	q := make([]string, len(cols))
	for i, c := range cols {
		q[i] = quoteIdent(c)
	}
	return strings.Join(q, ",")
}

// keyMatch is "WHERE <key> IN (<n tuples>)" for SQLite or PostgreSQL.
func (t *moveTable) keyMatch(dst bool, n int) string {
	tuples := strings.TrimSuffix(strings.Repeat(t.keyTuple(dst)+",", n), ",")
	if !dst && len(t.pk) > 1 {
		tuples = "VALUES " + tuples
	}
	return ` WHERE ` + t.keyList(dst) + ` IN (` + tuples + `)`
}

// convertValue turns a SQLite value into the value PostgreSQL column c
// takes, exactly as a logical copy does (move_values.go): exportValue, then
// decodeValue and fitValue. Text PostgreSQL cannot hold is cleaned (the
// repair says how); any other change is refused with an error.
func convertValue(v any, srcKind string, c restoreColumn) (any, valueRepair, error) {
	plain := !c.boolean && !c.timestamp
	switch x := v.(type) {
	case nil:
		return nil, 0, nil
	case int64:
		if c.kind == kindInteger && plain {
			out, err := fitInteger(x, c.intBits)
			return out, 0, err
		}
	case string:
		if c.kind == kindText && plain && srcKind != kindBlob {
			out, r := storableText(x, true)
			return out, r, nil
		}
	case float64:
		if c.kind == kindReal && plain && !c.single && !math.IsNaN(x) && !math.IsInf(x, 0) {
			return x, 0, nil
		}
	case []byte:
		if c.kind == kindBlob && srcKind == kindBlob {
			return x, 0, nil
		}
	}
	exported, r := exportValue(v, srcKind)
	raw, err := json.Marshal(exported)
	if err != nil {
		return nil, 0, err
	}
	decoded, err := decodeValue(raw, c.kind)
	if err != nil {
		return nil, 0, err
	}
	out, r2, err := fitValue(decoded, c)
	return out, r | r2, err
}

// convertKey converts the key values of t (in key order) to PostgreSQL's,
// in canonical form. A key the conversion would change is refused: rows
// are matched by key on both sides, and SQLite holds the original.
func (t *moveTable) convertKey(vals []any) error {
	for i, p := range t.pk {
		if i >= len(vals) {
			break
		}
		v, r, err := convertValue(vals[i], t.srcKinds[p], t.dst[p])
		if err == nil && r != 0 {
			err = fmt.Errorf("the key holds text PostgreSQL cannot store")
		}
		if err != nil {
			return &CopyValueError{Table: t.name, Column: t.dstCols[p], Row: t.dstCols[p] + "=" + keyValue(vals[i]), Err: err}
		}
		vals[i] = normalizeKeyValue(v, t.dstKinds[p])
	}
	return nil
}

// moveRow is one row in PostgreSQL's terms.
type moveRow struct {
	key  string
	vals []any
	hash uint64
}

func (t *moveTable) fromSQLite(raw []any) (moveRow, error) { return t.convertRow(raw, nil) }

// convertRow converts one SQLite row; repairs, when set, counts the text
// it cleaned (the copy counts each value once, the replays do not).
func (t *moveTable) convertRow(raw []any, repairs *moveRepairs) (moveRow, error) {
	vals := make([]any, len(raw))
	for i, v := range raw {
		c, r, err := convertValue(v, t.srcKinds[i], t.dst[i])
		if err == nil && r != 0 && t.dst[i].key {
			err = fmt.Errorf("the key holds text PostgreSQL cannot store")
		}
		if err != nil {
			key := make([]string, 0, len(t.pk))
			for _, p := range t.pk {
				key = append(key, t.dstCols[p]+"="+keyValue(raw[p]))
			}
			return moveRow{}, &CopyValueError{Table: t.name, Column: t.dstCols[i], Row: strings.Join(key, ", "), Err: err}
		}
		if r != 0 {
			repairs.note(t.name, t.dstCols[i], r)
		}
		vals[i] = c
	}
	return t.row(vals), nil
}

func (t *moveTable) row(vals []any) moveRow {
	key := make([]any, len(t.pk))
	for i, p := range t.pk {
		key[i] = normalizeKeyValue(vals[p], t.dstKinds[p])
	}
	return moveRow{key: formatKey(key), vals: vals, hash: rowHash(vals, t.dstKinds)}
}

func normalizeKeyValue(v any, kind string) any {
	switch x := v.(type) {
	case int32:
		return int64(x)
	case int:
		return int64(x)
	case bool:
		if x {
			return int64(1)
		}
		return int64(0)
	case []byte:
		if kind != kindBlob {
			return string(x)
		}
	}
	return v
}

// targetKeyArgs turns canonical key values into PostgreSQL arguments: a
// boolean key column takes text, as writeRows binds it (a canonical key
// holds a flag as 0 or 1).
func (t *moveTable) targetKeyArgs(vals []any) []any {
	for i, p := range t.pk {
		if i < len(vals) && t.dst[p].boolean {
			if n, ok := vals[i].(int64); ok {
				vals[i] = strconv.FormatBool(n != 0)
			}
		}
	}
	return vals
}

// keyValues turns a canonical key into query arguments.
func (t *moveTable) keyValues(key string) ([]any, error) {
	vals, err := parseKey(key)
	if err != nil {
		return nil, err
	}
	if len(vals) != len(t.pk) {
		return nil, fmt.Errorf("store: key %s of %s has %d values, want %d", key, t.name, len(vals), len(t.pk))
	}
	return vals, nil
}

// rowHash is a content hash of one row over the copied columns, the same
// for a SQLite row (converted) and the PostgreSQL row it was written as.
func rowHash(vals []any, kinds []string) uint64 {
	h := fnv.New64a()
	var buf [8]byte
	for i, v := range vals {
		kind := kinds[i]
		switch x := v.(type) {
		case nil:
			h.Write([]byte{0})
			continue
		case bool:
			if x {
				v = int64(1)
			} else {
				v = int64(0)
			}
		case int32:
			v = int64(x)
		case float32:
			v = float64(x)
		case time.Time:
			v = x.UTC().Format(time.RFC3339Nano)
		}
		switch kind {
		case kindInteger:
			switch x := v.(type) {
			case int64:
				h.Write([]byte{1})
				binary.LittleEndian.PutUint64(buf[:], uint64(x))
				h.Write(buf[:])
				continue
			case float64:
				if x == math.Trunc(x) && math.Abs(x) < 1<<62 {
					h.Write([]byte{1})
					binary.LittleEndian.PutUint64(buf[:], uint64(int64(x)))
					h.Write(buf[:])
					continue
				}
			}
		case kindReal:
			switch x := v.(type) {
			case float64:
				h.Write([]byte{2})
				binary.LittleEndian.PutUint64(buf[:], math.Float64bits(x))
				h.Write(buf[:])
				continue
			case int64:
				h.Write([]byte{2})
				binary.LittleEndian.PutUint64(buf[:], math.Float64bits(float64(x)))
				h.Write(buf[:])
				continue
			}
		}
		var b []byte
		switch x := v.(type) {
		case []byte:
			b = x
		case string:
			b = []byte(x)
		case int64:
			b = []byte(strconv.FormatInt(x, 10))
		case float64:
			b = []byte(strconv.FormatFloat(x, 'g', -1, 64))
		default:
			b = []byte(fmt.Sprint(x))
		}
		h.Write([]byte{3})
		binary.LittleEndian.PutUint64(buf[:], uint64(len(b)))
		h.Write(buf[:])
		h.Write(b)
	}
	return h.Sum64()
}

// scanRows reads every row of rows as []any.
func scanRows(rows *sql.Rows, width int, each func([]any) error) error {
	defer rows.Close()
	for rows.Next() {
		vals := make([]any, width)
		ptrs := make([]any, width)
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		if err := each(vals); err != nil {
			return err
		}
	}
	return rows.Err()
}

// readChunk reads up to n rows of t after cursor (a canonical SQLite key,
// "" for the start) in key order, in one short read, and none past end
// when end is set.
func (m *OnlineMove) readChunk(ctx context.Context, q queryer, t *moveTable, cursor, end string, n int) (rows [][]any, last string, err error) {
	query := `SELECT ` + quotedList(t.srcCols) + ` FROM ` + quoteIdent(t.name)
	var args, conds []any
	var where []string
	for _, b := range []struct{ key, op string }{{cursor, " > "}, {end, " <= "}} {
		if b.key == "" {
			continue
		}
		vals, err := t.keyValues(b.key)
		if err != nil {
			return nil, "", err
		}
		conds = append(conds, vals...)
		where = append(where, t.keyList(false)+b.op+t.tuple())
	}
	if len(where) > 0 {
		args = conds
		query += ` WHERE ` + strings.Join(where, " AND ")
	}
	orderBy := make([]string, len(t.pk))
	for i, p := range t.pk {
		orderBy[i] = quoteIdent(t.srcCols[p])
	}
	query += ` ORDER BY ` + strings.Join(orderBy, ",") + ` LIMIT ` + strconv.Itoa(n)
	r, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, "", err
	}
	err = scanRows(r, len(t.srcCols), func(vals []any) error {
		rows = append(rows, vals)
		return nil
	})
	if err != nil || len(rows) == 0 {
		return rows, cursor, err
	}
	key := make([]any, len(t.pk))
	for i, p := range t.pk {
		key[i] = rows[len(rows)-1][p]
	}
	return rows, formatKey(key), nil
}

// lastKey is the greatest key t holds now, or "" when it is empty.
func (m *OnlineMove) lastKey(ctx context.Context, t *moveTable) (string, error) {
	cols := make([]string, len(t.pk))
	desc := make([]string, len(t.pk))
	for i, p := range t.pk {
		cols[i] = quoteIdent(t.srcCols[p])
		desc[i] = cols[i] + " DESC"
	}
	key := make([]any, len(t.pk))
	ptrs := make([]any, len(t.pk))
	for i := range key {
		ptrs[i] = &key[i]
	}
	err := m.src.QueryRowContext(ctx, `SELECT `+strings.Join(cols, ",")+` FROM `+quoteIdent(t.name)+` ORDER BY `+strings.Join(desc, ",")+` LIMIT 1`).Scan(ptrs...)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return formatKey(key), nil
}

// nullKeys reports whether t holds a row with a NULL key column, which a
// key-ordered copy cannot reach.
func (m *OnlineMove) nullKeys(ctx context.Context, t *moveTable) error {
	conds := make([]string, len(t.pk))
	for i, p := range t.pk {
		conds[i] = quoteIdent(t.srcCols[p]) + " IS NULL"
	}
	var found bool
	if err := m.src.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+quoteIdent(t.name)+` WHERE `+strings.Join(conds, " OR ")+`)`).Scan(&found); err != nil {
		return err
	}
	if found {
		return fmt.Errorf("%w (%s has rows with an empty key)", ErrMoveNoKey, t.name)
	}
	return nil
}

func pgCode(err error) string {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// retryable is a refusal a later round can resolve: a parent row not there
// yet, or a unique value another changed row still holds.
func retryable(err error) bool {
	switch pgCode(err) {
	case "23503", "23505":
		return true
	}
	return false
}

func (m *OnlineMove) exec(ctx context.Context, tx *sql.Tx, query string, args ...any) (sql.Result, error) {
	if m.stmts != nil {
		*m.stmts++
	}
	return tx.ExecContext(ctx, query, args...)
}

func (m *OnlineMove) query(ctx context.Context, q queryer, query string, args ...any) (*sql.Rows, error) {
	if m.stmts != nil {
		*m.stmts++
	}
	return q.QueryContext(ctx, query, args...)
}

func (t *moveTable) upsertSQL(rows int) string {
	cols := quotedList(t.dstCols)
	tuple := "(" + strings.TrimSuffix(strings.Repeat("?,", len(t.dstCols)), ",") + ")"
	pk := make([]string, len(t.pk))
	isKey := map[int]bool{}
	for i, p := range t.pk {
		pk[i] = t.dstKey(i)
		if t.hashedKey != nil && t.hashedKey[i] {
			pk[i] = "(" + pk[i] + ")"
		}
		isKey[p] = true
	}
	var set []string
	for i, c := range t.dstCols {
		if !isKey[i] {
			set = append(set, quoteIdent(c)+"=EXCLUDED."+quoteIdent(c))
		}
	}
	action := "DO NOTHING"
	if len(set) > 0 {
		action = "DO UPDATE SET " + strings.Join(set, ",")
	}
	return `INSERT INTO ` + quoteIdent(t.name) + `(` + cols + `) OVERRIDING SYSTEM VALUE VALUES ` +
		strings.TrimSuffix(strings.Repeat(tuple+",", rows), ",") + ` ON CONFLICT (` + strings.Join(pk, ",") + `) ` + action
}

func (t *moveTable) batchRows() int {
	return min(restoreBatchRows, max(1, restoreBatchParams/len(t.dstCols)))
}

// appendBindArgs appends one row's values as PostgreSQL arguments: a Go
// bool binds as 0/1 (pgdriver.go), and a boolean column takes text.
func appendBindArgs(args []any, vals []any) []any {
	for _, v := range vals {
		if b, ok := v.(bool); ok {
			v = strconv.FormatBool(b)
		}
		args = append(args, v)
	}
	return args
}

// writeRows upserts rows into PostgreSQL. Rows PostgreSQL refuses for now
// are returned by key for the retry set; any other error fails.
func (m *OnlineMove) writeRows(ctx context.Context, tx *sql.Tx, t *moveTable, rows []moveRow) (refused []string, err error) {
	batch := t.batchRows()
	for start := 0; start < len(rows); start += batch {
		part := rows[start:min(start+batch, len(rows))]
		args := make([]any, 0, len(part)*len(t.dstCols))
		for _, r := range part {
			args = appendBindArgs(args, r.vals)
		}
		if _, err := m.exec(ctx, tx, `SAVEPOINT ether_move_batch`); err != nil {
			return nil, err
		}
		_, err := m.exec(ctx, tx, t.upsertSQL(len(part)), args...)
		if err == nil {
			if _, err := m.exec(ctx, tx, `RELEASE SAVEPOINT ether_move_batch`); err != nil {
				return nil, err
			}
			continue
		}
		if !retryable(err) {
			return nil, fmt.Errorf("write %s: %w", t.name, err)
		}
		if _, err := m.exec(ctx, tx, `ROLLBACK TO SAVEPOINT ether_move_batch`); err != nil {
			return nil, err
		}
		one := t.upsertSQL(1)
		for _, r := range part {
			if _, err := m.exec(ctx, tx, `SAVEPOINT ether_move_row`); err != nil {
				return nil, err
			}
			if _, err := m.exec(ctx, tx, one, appendBindArgs(nil, r.vals)...); err != nil {
				if !retryable(err) {
					return nil, fmt.Errorf("write %s: %w", t.name, err)
				}
				m.noteRefusal(t.name, r.key, err)
				if _, err := m.exec(ctx, tx, `ROLLBACK TO SAVEPOINT ether_move_row`); err != nil {
					return nil, err
				}
				refused = append(refused, r.key)
			}
			if _, err := m.exec(ctx, tx, `RELEASE SAVEPOINT ether_move_row`); err != nil {
				return nil, err
			}
		}
		if _, err := m.exec(ctx, tx, `RELEASE SAVEPOINT ether_move_batch`); err != nil {
			return nil, err
		}
	}
	return refused, nil
}

// noteRefusal keeps PostgreSQL's latest reason for refusing a row of
// table, for the error of a cutover that cannot place it.
func (m *OnlineMove) noteRefusal(table, key string, err error) {
	if m.refusals == nil {
		m.refusals = map[string]string{}
	}
	m.refusals[table] = "row " + key + ": " + err.Error()
}

// refusedSummary names the tables with rows in the retry set, how many,
// and PostgreSQL's latest reason for each.
func (m *OnlineMove) refusedSummary(ctx context.Context) string {
	rows, err := m.tx().QueryContext(ctx, `SELECT tbl, COUNT(*) FROM `+moveKeysTable+` WHERE kind='retry' GROUP BY tbl ORDER BY 2 DESC LIMIT 5`)
	if err != nil {
		return err.Error()
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var tbl string
		var n int
		if err := rows.Scan(&tbl, &n); err != nil {
			return err.Error()
		}
		line := fmt.Sprintf("%s: %d", tbl, n)
		if why := m.refusals[tbl]; why != "" {
			line += " (" + why + ")"
		}
		out = append(out, line)
	}
	return strings.Join(out, "; ")
}

// deleteKeys removes rows from PostgreSQL by key; refused keys go to the
// retry set.
func (m *OnlineMove) deleteKeys(ctx context.Context, tx *sql.Tx, t *moveTable, keys []string) (refused []string, err error) {
	batch := max(1, 30000/len(t.pk))
	batch = min(batch, 500)
	for start := 0; start < len(keys); start += batch {
		part := keys[start:min(start+batch, len(keys))]
		args := make([]any, 0, len(part)*len(t.pk))
		for _, k := range part {
			v, err := t.keyValues(k)
			if err != nil {
				return nil, err
			}
			args = append(args, t.targetKeyArgs(v)...)
		}
		if _, err := m.exec(ctx, tx, `SAVEPOINT ether_move_batch`); err != nil {
			return nil, err
		}
		if _, err := m.exec(ctx, tx, `DELETE FROM `+quoteIdent(t.name)+t.keyMatch(true, len(part)), args...); err != nil {
			if !retryable(err) {
				return nil, fmt.Errorf("delete from %s: %w", t.name, err)
			}
			m.noteRefusal(t.name, part[0], err)
			if _, err := m.exec(ctx, tx, `ROLLBACK TO SAVEPOINT ether_move_batch`); err != nil {
				return nil, err
			}
			refused = append(refused, part...)
			continue
		}
		if _, err := m.exec(ctx, tx, `RELEASE SAVEPOINT ether_move_batch`); err != nil {
			return nil, err
		}
	}
	return refused, nil
}

// fetch reads t's current rows for keys from q (SQLite when src, else the
// target), by canonical key.
func (m *OnlineMove) fetch(ctx context.Context, q queryer, t *moveTable, keys []string, src bool) (map[string]moveRow, error) {
	out := make(map[string]moveRow, len(keys))
	cols := t.dstCols
	if src {
		cols = t.srcCols
	}
	batch := min(500, max(1, 30000/len(t.pk)))
	for start := 0; start < len(keys); start += batch {
		part := keys[start:min(start+batch, len(keys))]
		args := make([]any, 0, len(part)*len(t.pk))
		for _, k := range part {
			v, err := t.keyValues(k)
			if err != nil {
				return nil, err
			}
			if !src {
				v = t.targetKeyArgs(v)
			}
			args = append(args, v...)
		}
		rows, err := m.query(ctx, q, `SELECT `+quotedList(cols)+` FROM `+quoteIdent(t.name)+t.keyMatch(!src, len(part)), args...)
		if err != nil {
			return nil, err
		}
		err = scanRows(rows, len(cols), func(vals []any) error {
			var r moveRow
			if src {
				var err error
				if r, err = t.fromSQLite(vals); err != nil {
					return err
				}
			} else {
				r = t.row(vals)
			}
			out[r.key] = r
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// copyAll copies every table that is not loaded yet.
func (m *OnlineMove) copyAll(ctx context.Context) error {
	loaded := 0
	for _, t := range m.tables {
		if t.phase == tableLoaded {
			loaded++
		}
	}
	m.builders = startIndexBuilders(ctx, m.pg)
	for _, t := range m.tables {
		if t.phase == tableLoaded {
			continue
		}
		if err := m.copyTable(ctx, t, loaded); err != nil {
			return fmt.Errorf("copy %s: %w", t.name, err)
		}
		loaded++
		m.progress(OnlineMoveProgress{Stage: "copy", Tables: loaded, Total: len(m.tables)})
	}
	return nil
}

func (m *OnlineMove) copyTable(ctx context.Context, t *moveTable, done int) error {
	if err := m.nullKeys(ctx, t); err != nil {
		return err
	}
	tx := m.tx()
	var indexes []deferredIndex
	if t.phase == tablePending {
		// Seed rows written by migrations are replaced by SQLite's.
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+quoteIdent(t.name)); err != nil {
			return err
		}
		var err error
		if indexes, err = setAsideIndexes(ctx, tx, t.name); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE `+moveTablesTable+` SET phase=?, cursor=NULL, rows=0 WHERE name=?`, tableLoading, t.name); err != nil {
			return err
		}
		if _, err := m.step(ctx); err != nil {
			return err
		}
		t.phase, t.cursor, t.rows = tableLoading, "", 0
	}
	// Rows past the last key at this point were written after the change
	// capture began, so the journal carries them; copying only up to it
	// lets the copy end however fast rows are added.
	end, err := m.lastKey(ctx, t)
	if err != nil {
		return err
	}
	for {
		if _, err := activeMoveCapture(gateOfDB(ctx, m.src)); err != nil {
			return err
		}
		raw, last, err := m.readChunk(ctx, m.src, t, t.cursor, end, m.o.ChunkRows)
		if err != nil {
			return err
		}
		if len(raw) == 0 {
			break
		}
		rows := make([]moveRow, len(raw))
		for i, r := range raw {
			if rows[i], err = t.convertRow(r, m.repairs); err != nil {
				return err
			}
		}
		tx := m.tx()
		refused, err := m.writeRows(ctx, tx, t, rows)
		if err != nil {
			return err
		}
		if err := m.addKeys(ctx, tx, "retry", t.name, refused); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE `+moveTablesTable+` SET cursor=?, rows=rows+? WHERE name=?`, last, len(raw), t.name); err != nil {
			return err
		}
		if _, err := m.step(ctx); err != nil {
			return err
		}
		t.cursor, t.rows = last, t.rows+int64(len(raw))
		m.progress(OnlineMoveProgress{Stage: "copy", Tables: done, Total: len(m.tables), Rows: t.rows})
		if m.o.AfterChunk != nil {
			if err := m.o.AfterChunk(t.name, t.rows); err != nil {
				return err
			}
		}
		if _, err := m.replay(ctx, m.o.ReplayRows); err != nil {
			return err
		}
		lag, err := m.lag(ctx)
		if err != nil {
			return err
		}
		m.watchBacklog(ctx, lag, true, min(m.o.ReplayRows, m.o.BacklogCap), "backlog while copying "+t.name)
		if len(raw) < m.o.ChunkRows {
			break
		}
	}
	if _, err := m.tx().ExecContext(ctx, `UPDATE `+moveTablesTable+` SET phase=? WHERE name=?`, tableLoaded, t.name); err != nil {
		return err
	}
	if _, err := m.step(ctx); err != nil {
		return err
	}
	t.phase = tableLoaded
	if len(indexes) == 0 {
		return nil
	}
	if m.builders != nil {
		return m.builders.add(t.name, indexes)
	}
	for _, ix := range indexes {
		if err := buildRecordedIndex(ctx, m.tx(), ix); err != nil {
			return err
		}
	}
	_, err = m.step(ctx)
	return err
}

func (m *OnlineMove) addKeys(ctx context.Context, tx *sql.Tx, kind, table string, keys []string) error {
	for start := 0; start < len(keys); start += 500 {
		part := keys[start:min(start+500, len(keys))]
		args := make([]any, 0, len(part)*3)
		for _, k := range part {
			args = append(args, kind, table, k)
		}
		if _, err := m.exec(ctx, tx, `INSERT INTO `+moveKeysTable+`(kind, tbl, k) VALUES `+
			strings.TrimSuffix(strings.Repeat("(?,?,?),", len(part)), ",")+` ON CONFLICT DO NOTHING`, args...); err != nil {
			return err
		}
	}
	return nil
}

func (m *OnlineMove) removeKeys(ctx context.Context, tx *sql.Tx, kind, table string, keys []string) error {
	for start := 0; start < len(keys); start += 500 {
		part := keys[start:min(start+500, len(keys))]
		args := make([]any, 0, len(part)+2)
		args = append(args, kind, table)
		for _, k := range part {
			args = append(args, k)
		}
		if _, err := m.exec(ctx, tx, `DELETE FROM `+moveKeysTable+` WHERE kind=? AND tbl=? AND k IN (`+Placeholders(len(part))+`)`, args...); err != nil {
			return err
		}
	}
	return nil
}

// journalEntry is one recorded change.
type journalEntry struct {
	seq   int64
	table string
	key   string // canonical
}

// readJournal reads up to limit entries after the applied position (all of
// them when limit is 0).
func (m *OnlineMove) readJournal(ctx context.Context, q queryer, after int64, limit int) ([]journalEntry, error) {
	query := `SELECT seq, tbl, k FROM ` + moveJournal + ` WHERE seq > ? ORDER BY seq`
	if limit > 0 {
		query += ` LIMIT ` + strconv.Itoa(limit)
	}
	rows, err := m.query(ctx, q, query, after)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []journalEntry
	for rows.Next() {
		var e journalEntry
		var raw string
		if err := rows.Scan(&e.seq, &e.table, &raw); err != nil {
			return nil, err
		}
		t := m.byName[e.table]
		if t == nil {
			return nil, fmt.Errorf("store: journal names unknown table %s", e.table)
		}
		vals, err := parseKey(raw)
		if err != nil {
			return nil, err
		}
		if len(vals) != len(t.pk) {
			return nil, fmt.Errorf("store: journal key %s of %s has %d values", raw, e.table, len(vals))
		}
		if err := t.convertKey(vals); err != nil {
			return nil, err
		}
		e.key = formatKey(vals)
		out = append(out, e)
	}
	return out, rows.Err()
}

// replay applies recorded changes: up to limit journal entries (until the
// journal is empty when limit is 0) and the retry set. It returns the
// journal entries applied.
func (m *OnlineMove) replay(ctx context.Context, limit int) (int, error) {
	var head int64
	if limit == 0 {
		// Everything recorded so far, not what the application writes
		// meanwhile: a writer as fast as the replay would keep it going.
		if err := m.src.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM `+moveJournal).Scan(&head); err != nil {
			return 0, err
		}
	}
	total := 0
	for {
		n, err := m.replayRound(ctx, limit)
		total += n
		if err != nil || limit > 0 || n == 0 || m.applied >= head {
			return total, err
		}
		if m.stmts == nil {
			lag, err := m.lag(ctx)
			if err != nil {
				return total, err
			}
			m.watchBacklog(ctx, lag, true, m.o.CutoverLag, "backlog while replaying recorded changes")
		}
	}
}

func (m *OnlineMove) replayRound(ctx context.Context, limit int) (int, error) {
	if _, err := activeMoveCapture(gateOfDB(ctx, m.src)); err != nil {
		return 0, err
	}
	if limit == 0 {
		limit = m.o.ReplayRows
	}
	tx := m.tx()
	// The retry set first, then the journal, in one SQLite snapshot.
	pending := map[string]map[string]bool{}
	retry := map[string]map[string]bool{}
	rows, err := m.query(ctx, tx, `SELECT tbl, k FROM `+moveKeysTable+` WHERE kind='retry' LIMIT 5000`)
	if err != nil {
		return 0, err
	}
	err = scanRows(rows, 2, func(v []any) error {
		table, key := asString(v[0]), asString(v[1])
		if retry[table] == nil {
			retry[table] = map[string]bool{}
		}
		retry[table][key] = true
		if pending[table] == nil {
			pending[table] = map[string]bool{}
		}
		pending[table][key] = true
		return nil
	})
	if err != nil {
		return 0, err
	}
	src, err := m.src.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, err
	}
	defer src.Rollback()
	entries, err := m.readJournal(ctx, src, m.applied, limit)
	if err != nil {
		return 0, err
	}
	if len(entries) == 0 && len(retry) == 0 {
		return 0, nil
	}
	applied := m.applied
	for _, e := range entries {
		applied = e.seq
		t := m.byName[e.table]
		// A table not started yet is copied whole later.
		if t.phase == tablePending {
			continue
		}
		if pending[e.table] == nil {
			pending[e.table] = map[string]bool{}
		}
		pending[e.table][e.key] = true
	}
	current := map[string]map[string]moveRow{}
	for table, keys := range pending {
		t := m.byName[table]
		if t == nil {
			continue
		}
		list := make([]string, 0, len(keys))
		for k := range keys {
			list = append(list, k)
		}
		if current[table], err = m.fetch(ctx, src, t, list, true); err != nil {
			return 0, err
		}
	}
	_ = src.Rollback()
	accounting := len(pending) > 0 && slices.ContainsFunc(m.tables, func(t *moveTable) bool { return t.verified })
	if accounting {
		if _, err := m.exec(ctx, tx, `SET LOCAL ether.online_move_accounting = 'on'`); err != nil {
			return 0, err
		}
	}
	// Parents first for writes, children first for deletes; after the
	// finish, tables PostgreSQL's triggers write come last, so their rows
	// end as SQLite has them.
	ordered := make([]*moveTable, 0, len(pending))
	for _, t := range m.tables {
		if pending[t.name] != nil {
			ordered = append(ordered, t)
		}
	}
	groups := [][]*moveTable{ordered}
	if m.phase != movePhaseCopy {
		var plain, derived []*moveTable
		for _, t := range ordered {
			if t.triggerWritten {
				derived = append(derived, t)
			} else {
				plain = append(plain, t)
			}
		}
		groups = [][]*moveTable{plain, derived}
	}
	for _, group := range groups {
		deletes := map[string][]string{}
		refused := map[string][]string{}
		for _, t := range group {
			var upserts []moveRow
			var gone []string
			for k := range pending[t.name] {
				if r, ok := current[t.name][k]; ok {
					upserts = append(upserts, r)
				} else {
					gone = append(gone, k)
				}
			}
			deletes[t.name] = gone
			if refused[t.name], err = m.writeRows(ctx, tx, t, upserts); err != nil {
				return 0, err
			}
		}
		for i := len(group) - 1; i >= 0; i-- {
			t := group[i]
			gone, err := m.deleteKeys(ctx, tx, t, deletes[t.name])
			if err != nil {
				return 0, err
			}
			deletes[t.name] = gone
		}
		// A refused row usually waited on a change later in the same round
		// (a unique value freed by another row's update or delete), and
		// that change may wait on a third: try the refused rows again while
		// each pass places some, so a chain of such changes settles in one
		// round whatever order the rows come in.
		for _, t := range group {
			for len(refused[t.name]) > 0 {
				before := len(refused[t.name])
				again := make([]moveRow, 0, before)
				for _, k := range refused[t.name] {
					again = append(again, current[t.name][k])
				}
				if refused[t.name], err = m.writeRows(ctx, tx, t, again); err != nil {
					return 0, err
				}
				if len(refused[t.name]) == before {
					break
				}
			}
		}
		for _, t := range group {
			all := append(refused[t.name], deletes[t.name]...)
			if err := m.settle(ctx, tx, t, retry[t.name], all); err != nil {
				return 0, err
			}
		}
	}
	var totals map[*moveTable]moveTotals
	if accounting {
		totals, err = m.accountReplay(ctx, tx, pending)
		if err != nil {
			return 0, err
		}
	}
	for _, t := range m.tables {
		if !t.verified || len(pending[t.name]) == 0 {
			continue
		}
		keys := make([]string, 0, len(pending[t.name]))
		for k := range pending[t.name] {
			keys = append(keys, k)
		}
		if err := m.addKeys(ctx, tx, "recheck", t.name, keys); err != nil {
			return 0, err
		}
	}
	if applied != m.applied {
		if _, err := m.exec(ctx, tx, `UPDATE `+moveStateTable+` SET applied=? WHERE id=1`, applied); err != nil {
			return 0, err
		}
	}
	if m.stmts != nil {
		*m.stmts++
	}
	if _, err := m.step(ctx); err != nil {
		return 0, err
	}
	for t, total := range totals {
		t.count, t.sum = total.count, total.sum
	}
	m.applied = applied
	if err := m.trim(ctx); err != nil {
		return 0, err
	}
	return len(entries), nil
}

// settle drops retried keys that went through and adds refused ones.
func (m *OnlineMove) settle(ctx context.Context, tx *sql.Tx, t *moveTable, retried map[string]bool, refused []string) error {
	if len(retried) > 0 {
		refusedSet := map[string]bool{}
		for _, k := range refused {
			refusedSet[k] = true
		}
		var done []string
		for k := range retried {
			if !refusedSet[k] {
				done = append(done, k)
			}
		}
		if err := m.removeKeys(ctx, tx, "retry", t.name, done); err != nil {
			return err
		}
	}
	return m.addKeys(ctx, tx, "retry", t.name, refused)
}

// trim removes replayed journal entries from SQLite, a chunk at a time
// through the background writer gate.
func (m *OnlineMove) trim(ctx context.Context) error {
	if m.stmts != nil {
		// Nothing writes SQLite during the cutover, which drops the journal at its end.
		return nil
	}
	// The move's own writes pass the hold it takes on background writers,
	// and write only the journal, which records nothing. Mark each turn as
	// a chunk and handle WAL waits here instead of inside RunChunkTx.
	ctx = context.WithValue(withoutCapture(passBackgroundHold(ctx)), sqliteChunkWriterKey{}, true)
	gate := gateOfDB(ctx, m.src)
	var releaseBackground func()
	defer func() {
		if releaseBackground != nil {
			releaseBackground()
		}
	}()
	for {
		if gate != nil && gate.walHolding.Load() {
			// The backlog watch cannot run until trim returns. Ordinary
			// background writers on any handle can still append frames
			// while chunk writers wait, keeping the reclaimer from catching
			// up. Hold them for the rest of this trim so it can finish.
			if releaseBackground == nil {
				releaseBackground = gate.holdBackground()
			}
			if err := gate.awaitWAL(ctx); err != nil {
				return err
			}
		}
		var n int64
		// A backlog or WAL hold can park ordinary writers after they take
		// both admission slots. The move runs one trim chunk at a time and
		// takes a regular background writer turn directly, so a hold that
		// starts while it is waiting to write cannot block its admission.
		err := runBackgroundWriterTx(ctx, m.src, func(tx *sql.Tx) error {
			res, err := tx.ExecContext(ctx, `DELETE FROM `+moveJournal+` WHERE seq IN (SELECT seq FROM `+moveJournal+` WHERE seq <= ? ORDER BY seq LIMIT 5000)`, m.applied)
			if err != nil {
				return err
			}
			n, err = res.RowsAffected()
			return err
		})
		if errors.Is(err, errWALHeld) {
			// The WAL crossed its budget before the writer turn. Wait
			// again without a place in the queue or a connection.
			continue
		}
		if err != nil || n < 5000 {
			return err
		}
	}
}

func asString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case []byte:
		return string(x)
	}
	return fmt.Sprint(v)
}
