package store

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"time"
)

// Verification and cutover for an online move; see online_move.go.
//
// A table is checked against a PostgreSQL side that nothing writes during
// the check: the replay waits, so the target holds every change up to the
// applied position S0 and none after it. Two passes:
//
//   - PostgreSQL to SQLite: every PostgreSQL row is read once (which gives
//     the table's row count and checksum at S0) and its key is looked up in
//     SQLite. A key SQLite lacks must have changed after S0.
//   - SQLite to PostgreSQL: SQLite is read by key in chunks, each in a short
//     read that also reads the journal's end h. Each row is compared, by
//     content hash, with PostgreSQL's row for the same key. A row that
//     differs must have changed after S0, and the chunk's read shows that:
//     its key is in the journal between S0 and h.
//
// So when both pass, SQLite and PostgreSQL hold the same rows, except keys
// changed after S0. Every such key is replayed later and, because the table
// is now verified, recorded for a recheck at the cutover, where it is
// compared again once nothing writes SQLite. Replay accounts for the actual
// PostgreSQL row changes after S0, so cutover can report the current row
// count and checksum without reading the table again.

// verifyAll checks every table that is not verified; with only, just the
// tables it selects.
func (m *OnlineMove) verifyAll(ctx context.Context, only func(*moveTable) bool) error {
	done := 0
	for _, t := range m.tables {
		if t.verified {
			done++
		}
	}
	for _, t := range m.tables {
		if t.verified || (only != nil && !only(t)) {
			continue
		}
		m.progress(OnlineMoveProgress{Stage: "verify", Tables: done, Total: len(m.tables)})
		if err := m.verifyTable(ctx, t); err != nil {
			return fmt.Errorf("verify %s: %w", t.name, err)
		}
		done++
	}
	return nil
}

// journalKeys adds to into the canonical keys of table recorded after
// after, up to through, and returns how many journal entries it read.
func (m *OnlineMove) journalKeys(ctx context.Context, q queryer, table string, after, through int64, into map[string]bool) (int64, error) {
	rows, err := q.QueryContext(ctx, `SELECT k FROM `+moveJournal+` WHERE seq > ? AND seq <= ? AND tbl=?`, after, through, table)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	t := m.byName[table]
	var read int64
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			return read, err
		}
		read++
		vals, err := parseKey(raw)
		if err != nil {
			return read, err
		}
		if err := t.convertKey(vals); err != nil {
			return read, err
		}
		into[formatKey(vals)] = true
	}
	return read, rows.Err()
}

const verifyMaxMissing = 10000

func (m *OnlineMove) verifyTable(ctx context.Context, t *moveTable) error {
	// Up to what is recorded now; the check accepts any later change.
	if _, err := m.replay(ctx, 0); err != nil {
		return err
	}
	lag, err := m.lag(ctx)
	if err != nil {
		return err
	}
	m.watchBacklog(ctx, lag, false, 0, "backlog while checking "+t.name)
	s0 := m.applied
	tx := m.tx()
	if err := m.nullKeys(ctx, t); err != nil {
		return err
	}
	// Rows waiting in the retry set are written by a later round and, once
	// the table is verified, rechecked at the cutover.
	waiting := map[string]bool{}
	rows, err := tx.QueryContext(ctx, `SELECT k FROM `+moveKeysTable+` WHERE kind='retry' AND tbl=?`, t.name)
	if err != nil {
		return err
	}
	if err := scanRows(rows, 1, func(v []any) error { waiting[asString(v[0])] = true; return nil }); err != nil {
		return err
	}
	// PostgreSQL to SQLite, and the table's count and checksum at S0.
	var count int64
	var sum uint64
	var missing []string
	rows, err = tx.QueryContext(ctx, `SELECT `+quotedList(t.dstCols)+` FROM `+quoteIdent(t.name))
	if err != nil {
		return err
	}
	if t.owned && m.phase != movePhaseCopy {
		// After the finish its rows are the hooks' and triggers': counted
		// for the report, not compared. (Before the finish it is checked
		// like any table.)
		if err := scanRows(rows, len(t.dstCols), func(vals []any) error {
			count++
			sum += t.row(vals).hash
			return nil
		}); err != nil {
			return err
		}
		return m.markVerified(ctx, t, s0, count, sum)
	}
	var batch []string
	// Rows SQLite deleted after S0 are missing there and expected: the
	// journal names them. Writers keep deleting while this pass scans, so
	// those are set aside as the journal shows them, and only rows it does
	// not explain count toward the cap that bounds what is held here.
	// changedSince is every key the journal names in (s0, through]; both
	// passes extend it, so each journal entry is read once per table.
	changedSince, through := map[string]bool{}, s0
	changedThrough := func(head int64) error {
		if head <= through {
			return nil
		}
		n, err := m.journalKeys(ctx, m.src, t.name, through, head, changedSince)
		if err != nil {
			return err
		}
		if m.verifyJournalRead != nil {
			m.verifyJournalRead(t.name, through, head, n)
		}
		through = head
		return nil
	}
	observe := func() (int64, error) {
		var head int64
		if err := m.src.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM `+moveJournal).Scan(&head); err != nil {
			return 0, err
		}
		m.watchBacklog(ctx, head-m.applied, false, 0, "backlog while checking "+t.name)
		return head, nil
	}
	explain := func(head int64) error {
		if err := changedThrough(head); err != nil {
			return err
		}
		kept := missing[:0]
		for _, k := range missing {
			if !changedSince[k] && !waiting[k] {
				kept = append(kept, k)
			}
		}
		missing = kept
		return nil
	}
	check := func() error {
		if len(batch) == 0 {
			return nil
		}
		found, err := m.exists(ctx, t, batch)
		if err != nil {
			return err
		}
		for _, k := range batch {
			if !found[k] {
				missing = append(missing, k)
			}
		}
		batch = batch[:0]
		head, err := observe()
		if err != nil {
			return err
		}
		if len(missing) > verifyMaxMissing {
			if err := explain(head); err != nil {
				return err
			}
			if len(missing) > verifyMaxMissing {
				return m.verificationMismatch(ctx, t, "missing on SQLite",
					"target_rows_read", count, "unexplained_missing_rows", len(missing), "journal_head", head, "retry_keys", len(waiting))
			}
		}
		return nil
	}
	err = scanRows(rows, len(t.dstCols), func(vals []any) error {
		r := t.row(vals)
		count++
		sum += r.hash
		batch = append(batch, r.key)
		if len(batch) == 500 {
			return check()
		}
		return nil
	})
	if err == nil {
		err = check()
	}
	if err != nil {
		return err
	}
	// SQLite to PostgreSQL, up to the last key it holds now. Rows past it
	// were written after S0, so the journal names them and they are
	// replayed and rechecked like any later change; without the bound
	// the pass would chase rows as fast as a writer adds them, as the
	// copy would.
	end, err := m.lastKey(ctx, t)
	if err != nil {
		return err
	}
	var sourceRowsRead int64
	for cursor := ""; end != ""; {
		if m.beforeVerifyChunk != nil {
			m.beforeVerifyChunk(t.name)
		}
		src, err := m.src.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		raw, last, err := m.readChunk(ctx, src, t, cursor, end, m.o.ChunkRows)
		var head int64
		if err == nil {
			err = src.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM `+moveJournal).Scan(&head)
		}
		_ = src.Rollback()
		if err != nil {
			return err
		}
		if len(raw) == 0 {
			break
		}
		sourceRowsRead += int64(len(raw))
		// The pass replays nothing, so what writers add meanwhile waits in
		// the journal: past the cap, background writers wait too, as they
		// do for the copy.
		m.watchBacklog(ctx, head-m.applied, false, 0, "backlog while checking "+t.name)
		keys := make([]string, len(raw))
		mine := make(map[string]moveRow, len(raw))
		for i, v := range raw {
			r, err := t.fromSQLite(v)
			if err != nil {
				return err
			}
			keys[i] = r.key
			mine[r.key] = r
		}
		theirs, err := m.fetch(ctx, m.tx(), t, keys, false)
		if err != nil {
			return err
		}
		for _, k := range keys {
			if r, ok := theirs[k]; (ok && r.hash == mine[k].hash) || waiting[k] {
				continue
			}
			if err := changedThrough(head); err != nil {
				return err
			}
			if !changedSince[k] {
				r, ok := theirs[k]
				details := []any{"source_rows_read", sourceRowsRead, "target_rows_read", count,
					"journal_head", head, "retry_keys", len(waiting)}
				if !ok {
					// A single-key lookup distinguishes a missing row from a
					// difference in what the batch lookup returned. Verification
					// still fails, regardless of the result of this extra read.
					single, err := m.fetch(ctx, tx, t, []string{k}, false)
					_, found := single[k]
					return m.verificationMismatch(ctx, t, "missing on PostgreSQL", append(details,
						"single_key_lookup_failed", err != nil, "single_key_rows", len(single), "single_key_matched", found)...)
				}
				return m.verificationMismatch(ctx, t, "copied columns differ", append(details,
					"different_columns", t.differentColumns(mine[k], r))...)
			}
		}
		cursor = last
		if len(raw) < m.o.ChunkRows || cursor == end {
			break
		}
	}
	if len(missing) > 0 {
		head, err := observe()
		if err != nil {
			return err
		}
		if err := explain(head); err != nil {
			return err
		}
		if len(missing) > 0 {
			return m.verificationMismatch(ctx, t, "missing on SQLite",
				"source_rows_read", sourceRowsRead, "target_rows_read", count,
				"unexplained_missing_rows", len(missing), "journal_head", head, "retry_keys", len(waiting))
		}
	}
	return m.markVerified(ctx, t, s0, count, sum)
}

// verificationMismatch records only schema names and move bookkeeping. Keys,
// row values and raw driver errors can include private data.
func (m *OnlineMove) verificationMismatch(ctx context.Context, t *moveTable, reason string, details ...any) error {
	if _, err := activeMoveCapture(gateOfDB(ctx, m.src)); err != nil {
		return err
	}
	m.log.ErrorContext(ctx, "database move: verification mismatch", append([]any{
		"table", t.name, "phase", m.phase, "reason", reason, "copied_rows", t.rows, "applied_seq", m.applied,
		"owned", t.owned, "trigger_written", t.triggerWritten,
	}, details...)...)
	return fmt.Errorf("%w: %s", ErrMoveDiverged, reason)
}

// markVerified records t as verified at journal position s0.
func (m *OnlineMove) markVerified(ctx context.Context, t *moveTable, s0, count int64, sum uint64) error {
	tx := m.tx()
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+moveKeysTable+` WHERE kind='recheck' AND tbl=?`, t.name); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE `+moveTablesTable+` SET verified=true, base_seq=?, cnt=?, sum=? WHERE name=?`, s0, count, int64(sum), t.name); err != nil {
		return err
	}
	if err := t.installAccounting(ctx, tx); err != nil {
		return err
	}
	if _, err := m.step(ctx); err != nil {
		return err
	}
	t.verified, t.baseSeq, t.count, t.sum = true, s0, count, sum
	return nil
}

// exists reports which keys SQLite holds.
func (m *OnlineMove) exists(ctx context.Context, t *moveTable, keys []string) (map[string]bool, error) {
	args := make([]any, 0, len(keys)*len(t.pk))
	for _, k := range keys {
		v, err := t.keyValues(k)
		if err != nil {
			return nil, err
		}
		args = append(args, v...)
	}
	cols := make([]string, len(t.pk))
	for i, p := range t.pk {
		cols[i] = t.srcCols[p]
	}
	rows, err := m.src.QueryContext(ctx, `SELECT `+quotedList(cols)+` FROM `+quoteIdent(t.name)+t.keyMatch(false, len(keys)), args...)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	err = scanRows(rows, len(cols), func(vals []any) error {
		if err := t.convertKey(vals); err != nil {
			return err
		}
		out[formatKey(vals)] = true
		return nil
	})
	return out, err
}

// countingQueryer counts the statements run through it.
type countingQueryer struct {
	q queryer
	n *int
}

func (c countingQueryer) QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error) {
	*c.n++
	return c.q.QueryContext(ctx, query, args...)
}

func (c countingQueryer) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	*c.n++
	return c.q.QueryRowContext(ctx, query, args...)
}

func (c countingQueryer) ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error) {
	*c.n++
	return c.q.ExecContext(ctx, query, args...)
}

// Ready reports whether Run has finished the copy and verified every table.
func (m *OnlineMove) Ready() bool {
	if m.phase != movePhaseReady {
		return false
	}
	for _, t := range m.tables {
		if !t.verified {
			return false
		}
	}
	return true
}

// Cutover finishes the move. The caller guarantees that nothing writes
// SQLite any more: the server that served from it has stopped, and m reads
// it through a pool of its own (UseSource). Cutover replays the rest of the
// journal, rechecks the keys changed since each table was verified, moves
// identities past the copied ids and ends the restore on the target. Its
// work depends on the changes made since the verification, not on the size
// of the tables. The change capture stays on SQLite for RemoveSourceCapture,
// after the pause: dropping hundreds of triggers is not pause work. After it
// returns successfully nothing may write SQLite again: the target is the
// database, until ConfirmOnlineMove makes that final or AbortOnlineMove
// empties the target again. On an error the target still holds the move,
// so Abort (or a later Run and Cutover) can follow.
func (m *OnlineMove) Cutover(ctx context.Context) (*OnlineMoveReport, error) {
	if !m.Ready() {
		return nil, fmt.Errorf("store: the copy is not verified yet")
	}
	start := time.Now()
	stmts := 0
	m.stmts = &stmts
	defer func() { m.stmts = nil }()
	// Background writers held for the final convergence resume once the
	// cutover ends; on SQLite only if it failed.
	defer m.releaseBackground()
	report := &OnlineMoveReport{}
	var err error
	if report.Replayed, err = m.replay(ctx, 0); err != nil {
		return nil, err
	}
	var retries int
	stmts++
	if err := m.tx().QueryRowContext(ctx, `SELECT COUNT(*) FROM `+moveKeysTable+` WHERE kind='retry'`).Scan(&retries); err != nil {
		return nil, err
	}
	if retries > 0 {
		if _, err := m.replayRound(ctx, 1); err != nil {
			return nil, err
		}
		stmts++
		if err := m.tx().QueryRowContext(ctx, `SELECT COUNT(*) FROM `+moveKeysTable+` WHERE kind='retry'`).Scan(&retries); err != nil {
			return nil, err
		}
		if retries > 0 {
			return nil, fmt.Errorf("%w: PostgreSQL refused %d changed rows: %s", ErrMoveDiverged, retries, m.refusedSummary(ctx))
		}
	}
	stmts++
	if err := captureIntact(ctx, m.src, m.tables); err != nil {
		return nil, err
	}
	stmts++
	now, err := AppliedMigrations(ctx, m.src)
	if err != nil {
		return nil, err
	}
	for c, v := range m.versions {
		if now[c] != v {
			return nil, fmt.Errorf("%w (%s)", ErrMoveSchemaChanged, c)
		}
	}
	if report.Rechecked, err = m.recheck(ctx); err != nil {
		return nil, err
	}
	tx := m.tx()
	if err := advanceIdentities(ctx, countingQueryer{q: tx, n: &stmts}, nil); err != nil {
		return nil, err
	}
	// The restore's record stays with the move until the server confirms
	// it runs on the target, so a failed start can still empty it.
	var restore string
	stmts++
	if err := tx.QueryRowContext(ctx, `SELECT state FROM `+logicalRestoreState+` WHERE id=1`).Scan(&restore); err != nil {
		return nil, err
	}
	// The triggers that wrote only copied tables come on with the switch
	// (splitTriggers): a fixed number, set by the schema.
	_, atCutover := m.splitTriggers()
	for _, t := range atCutover {
		stmts++
		if err := t.resume(ctx, tx, Postgres); err != nil {
			return nil, err
		}
	}
	if err := finishRestore(ctx, tx); err != nil {
		return nil, err
	}
	stmts++
	if err := dropMoveAccounting(ctx, tx); err != nil {
		return nil, err
	}
	stmts++
	if _, err := tx.ExecContext(ctx, `DROP TABLE `+moveTablesTable+`, `+moveKeysTable); err != nil {
		return nil, err
	}
	stmts++
	if _, err := tx.ExecContext(ctx, `UPDATE `+moveStateTable+` SET phase=?, restore=? WHERE id=1`, movePhaseSwitched, restore); err != nil {
		return nil, err
	}
	stmts++
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+logicalRestoreIndexes); err != nil {
		return nil, err
	}
	stmts++
	if _, err := tx.ExecContext(ctx, "SET LOCAL synchronous_commit = on"); err != nil {
		return nil, err
	}
	stmts++
	m.run.tx = nil
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	stmts++
	for _, t := range m.tables {
		report.Tables = append(report.Tables, OnlineMoveTableReport{Table: t.name, Rows: t.count, Checksum: t.sum, Owned: t.owned})
	}
	slices.SortFunc(report.Tables, func(a, b OnlineMoveTableReport) int {
		if a.Table < b.Table {
			return -1
		}
		if a.Table > b.Table {
			return 1
		}
		return 0
	})
	report.Statements = stmts
	m.repairs.log("move")
	m.log.Info("database move: switched", "pause_work", time.Since(start).Round(time.Millisecond),
		"replayed", report.Replayed, "rechecked", report.Rechecked, "statements", stmts)
	m.phase = ""
	return report, nil
}

// recheck compares every key changed since its table was verified.
func (m *OnlineMove) recheck(ctx context.Context) (int, error) {
	rows, err := m.query(ctx, m.tx(), `SELECT tbl, k FROM `+moveKeysTable+` WHERE kind='recheck' ORDER BY tbl`)
	if err != nil {
		return 0, err
	}
	keys := map[string][]string{}
	n := 0
	err = scanRows(rows, 2, func(v []any) error {
		table := asString(v[0])
		keys[table] = append(keys[table], asString(v[1]))
		n++
		return nil
	})
	if err != nil {
		return 0, err
	}
	if n == 0 {
		return 0, nil
	}
	src, err := m.src.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return 0, err
	}
	defer src.Rollback()
	for table, list := range keys {
		t := m.byName[table]
		if t == nil || t.owned {
			continue
		}
		_, mismatch, err := m.matchRecheck(ctx, src, t, list)
		if err != nil {
			return 0, err
		}
		if mismatch != "" {
			return 0, fmt.Errorf("recheck %s: %w", table, m.verificationMismatch(ctx, t, "changed rows differ at cutover", "recheck_keys", len(list)))
		}
	}
	return n, nil
}

// recheckWhileServing clears the keys that agree in each small snapshot.
// Replaying a later change to a cleared key queues it again in the same
// transaction as that change. Keys that disagree stay queued.
func (m *OnlineMove) recheckWhileServing(ctx context.Context) (int, error) {
	var table, key string
	cleared := 0
	for {
		rows, err := m.tx().QueryContext(ctx, `SELECT tbl, k FROM `+moveKeysTable+
			` WHERE kind='recheck' AND (tbl,k)>(?,?) ORDER BY tbl,k LIMIT ?`, table, key, m.o.ChunkRows)
		if err != nil {
			return cleared, err
		}
		keys := map[string][]string{}
		n := 0
		if err := scanRows(rows, 2, func(v []any) error {
			table, key = asString(v[0]), asString(v[1])
			keys[table] = append(keys[table], key)
			n++
			return nil
		}); err != nil {
			return cleared, err
		}
		for name, list := range keys {
			matching := list
			if t := m.byName[name]; t != nil && !t.owned {
				// Each fetch is one query per key batch. Newer source writes
				// are still in the journal, regardless of which batch sees them.
				matching, _, err = m.matchRecheck(ctx, m.src, t, list)
				if err != nil {
					return cleared, err
				}
			}
			if err := m.removeKeys(ctx, m.tx(), "recheck", name, matching); err != nil {
				return cleared, err
			}
			cleared += len(matching)
		}
		if n < m.o.ChunkRows {
			return cleared, nil
		}
		if _, err := m.step(ctx); err != nil {
			return cleared, err
		}
	}
}

func (m *OnlineMove) matchRecheck(ctx context.Context, src queryer, t *moveTable, keys []string) (matching []string, mismatch string, err error) {
	mine, err := m.fetch(ctx, src, t, keys, true)
	if err != nil {
		return nil, "", err
	}
	theirs, err := m.fetch(ctx, m.tx(), t, keys, false)
	if err != nil {
		return nil, "", err
	}
	for _, k := range keys {
		a, inSQLite := mine[k]
		b, inPG := theirs[k]
		if inSQLite == inPG && (!inSQLite || a.hash == b.hash) {
			matching = append(matching, k)
		} else if mismatch == "" {
			mismatch = k
		}
	}
	return matching, mismatch, nil
}

// MoveChecksums reads every table a move copies, on both sides, and
// returns each side's row count and content checksum per table, in copy
// order. Each side is read on its own, with the rows normalized as the
// move compares them, so equal reports mean equal tables. Tests use it to
// check a finished move independently of the move's own bookkeeping.
// Tables a restore hook maintains are left out: on PostgreSQL their rows
// are the hook's (moveTable.owned). So should be the other tables the
// move's report marks Owned.
func MoveChecksums(ctx context.Context, src, pg *sql.DB) (sqlite, postgres []OnlineMoveTableReport, err error) {
	m := &OnlineMove{src: src, pg: pg, byName: map[string]*moveTable{}, log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	m.run = &restoreRun{db: pg}
	if _, err := m.run.begin(ctx); err != nil {
		return nil, nil, err
	}
	defer m.run.rollback()
	if err := m.loadTables(ctx); err != nil {
		return nil, nil, err
	}
	for _, t := range m.tables {
		if t.owned {
			continue
		}
		lite := OnlineMoveTableReport{Table: t.name}
		cursor := ""
		for {
			raw, last, err := m.readChunk(ctx, src, t, cursor, "", 1000)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: %w", t.name, err)
			}
			if len(raw) == 0 {
				break
			}
			for _, v := range raw {
				r, err := t.fromSQLite(v)
				if err != nil {
					return nil, nil, fmt.Errorf("%s: %w", t.name, err)
				}
				lite.Rows++
				lite.Checksum += r.hash
			}
			cursor = last
		}
		post := OnlineMoveTableReport{Table: t.name}
		rows, err := m.run.tx.QueryContext(ctx, `SELECT `+quotedList(t.dstCols)+` FROM `+quoteIdent(t.name))
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", t.name, err)
		}
		if err := scanRows(rows, len(t.dstCols), func(vals []any) error {
			r := t.row(vals)
			post.Rows++
			post.Checksum += r.hash
			return nil
		}); err != nil {
			return nil, nil, fmt.Errorf("%s: %w", t.name, err)
		}
		sqlite = append(sqlite, lite)
		postgres = append(postgres, post)
	}
	return sqlite, postgres, nil
}

// RemoveSourceCapture returns SQLite to how it was before the move once
// Cutover has succeeded: the capture goes off and the journal is emptied.
// It runs after the pause, while the server starts on PostgreSQL; nothing
// else uses the SQLite file then. A capture it leaves behind is removed at
// the next start on SQLite (RemoveMoveCapture).
func (m *OnlineMove) RemoveSourceCapture(ctx context.Context) error {
	start := time.Now()
	if err := removeCapture(ctx, m.src); err != nil {
		return err
	}
	m.log.Info("database move: SQLite stopped recording changes", "took", time.Since(start).Round(time.Millisecond))
	return nil
}

// differentColumns names up to four columns where the converted rows differ.
func (t *moveTable) differentColumns(sqlite, pg moveRow) []string {
	var out []string
	for i := range sqlite.vals {
		kinds := t.dstKinds[i : i+1]
		if rowHash(sqlite.vals[i:i+1], kinds) == rowHash(pg.vals[i:i+1], kinds) {
			continue
		}
		out = append(out, t.dstCols[i])
		if len(out) == 4 {
			break
		}
	}
	return out
}
