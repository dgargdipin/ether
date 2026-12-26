package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Change capture for an online move (online_move.go).
//
// While the move copies, SQLite stays the live store. Every copied table
// gets three AFTER triggers that append the primary key of each row an
// INSERT, UPDATE or DELETE touched to ether_move_journal, in the writer's
// own transaction: a write that rolls back leaves no entry, and every code
// path is covered, including rows written by other triggers and by foreign
// key actions. An UPDATE that changes the key records the old and the new
// key. INSERT OR REPLACE and UPDATE OR REPLACE delete rows that conflict on
// another UNIQUE index without firing DELETE triggers, so a table with such
// an index also gets BEFORE INSERT/UPDATE triggers that record the keys of
// the rows that conflict. The replay reads each recorded key's current row
// and writes it to PostgreSQL, or deletes it there when the row is gone, so
// the order and number of entries do not matter, only that every changed
// key is recorded.
//
// The triggers are TEMP triggers, which each connection keeps for itself.
// Permanent triggers changed the database's schema: every connection then
// read the whole schema again before its next statement (25-34 ms on a
// server's 3,300 schema objects), once per change, and a server needs
// thousands of triggers. TEMP triggers change nothing other connections
// see and take no write lock on the database file.
//
// The write gate carries the capture (writeGate.capture). A connection
// installs it before its first write turn after the capture changes
// (ensureCapture), checked at the start of every write turn with one
// pointer comparison; idle connections are converted ahead of that
// (convertCaptureIdle, and kickCapture as each connection goes back idle),
// and a writer takes an idle connection that has it when there is one. A
// write turn that began before the capture was set has ended once the move
// has taken a write turn of its own after setting it; only then does the
// copy read a row. The gate is shared by every connection this process
// opens to the database file, whichever *sql.DB opened it. No other
// process writes the file while the server runs: the server holds the data
// directory's instance lock (internal/app/instance_lock.go), and the ether
// commands that open the database for writing without the server (owner
// reset, cluster setup) take that lock first.
//
// A connection that drops a copied table (a schema change that rebuilds
// it) loses its TEMP triggers on that table; other connections keep
// theirs, which follow the table's name. Each write turn of a connection
// that holds the capture ends by comparing its TEMP schema version, and
// when a trigger has gone the capture is lost: the move fails with
// ErrMoveCaptureLost, as it did when a rebuilt table lost a permanent
// trigger.
//
// ether_move_capture records the capture for a server that restarts in
// the middle of a move: it opens SQLite with the capture on before any
// write (armCaptureAtOpen).
//
// Keys are recorded with quote(): an SQL literal that never fails for any
// value (json_array would refuse a BLOB and fail the application's write).

const (
	moveJournal       = "ether_move_journal"
	moveCaptureTable  = "ether_move_capture"
	moveTriggerPrefix = "ether_move_"
)

func init() {
	RegisterLocalTable(moveJournal)
	RegisterLocalTable(moveCaptureTable)
	// Both tables exist on every server, empty unless a move is running:
	// creating them for a move would change the schema of a live server.
	const tables = `
CREATE TABLE IF NOT EXISTS ` + moveJournal + ` (seq INTEGER PRIMARY KEY AUTOINCREMENT, tbl TEXT NOT NULL, k TEXT NOT NULL);
CREATE TABLE ` + moveCaptureTable + ` (id INTEGER PRIMARY KEY CHECK (id = 1), script TEXT NOT NULL, triggers TEXT NOT NULL);`
	Register("online_move_capture", 1, tables)
	RegisterSQLiteChunks("online_move_capture", 1, func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		if cursor != "" {
			return drainLegacyMoveJournal(ctx, tx, cursor)
		}
		// Earlier builds captured into the same journal with main-schema
		// triggers. Remove them before serving writes. The old move cannot
		// resume, so its journal can be drained after listening.
		rows, err := tx.QueryContext(ctx, `SELECT name FROM main.sqlite_master WHERE type='trigger' AND name GLOB 'ether_move_*'`)
		if err != nil {
			return "", false, err
		}
		var legacy []string
		if err := scanRows(rows, 1, func(v []any) error {
			legacy = append(legacy, asString(v[0]))
			return nil
		}); err != nil {
			return "", false, err
		}
		for _, name := range legacy {
			if _, err := tx.ExecContext(ctx, `DROP TRIGGER main.`+quoteIdent(name)); err != nil {
				return "", false, err
			}
		}
		if _, err := tx.ExecContext(ctx, tables); err != nil {
			return "", false, err
		}
		return backfillStart, false, nil
	})
}

func drainLegacyMoveJournal(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	if cursor == backfillStart {
		cursor = ""
	}
	r, err := NextKeyRange(ctx, tx, moveJournal, "", "seq", cursor, 256)
	if err != nil {
		return "", false, err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+moveJournal+` WHERE `+r.Where, r.Args...); err != nil {
		return "", false, err
	}
	if r.Last {
		_, err = tx.ExecContext(ctx, `DELETE FROM sqlite_sequence WHERE name=?`, moveJournal)
	}
	return r.Next, r.Last, err
}

// moveCapture is one installation of the capture: the TEMP triggers every
// writing connection holds while it is on. A new installation is a new
// value, so a connection compares pointers.
type moveCapture struct {
	// script creates every trigger.
	script string
	// triggers and tables name each trigger and the table it is on.
	triggers, tables []string
}

// captureTrigger names one of a table's capture triggers.
func captureTrigger(kind, table string) string {
	return moveTriggerPrefix + kind + "_" + table
}

// keyExpr is the journal key of the row ref ("NEW" or "OLD", or "" for a
// column of the table itself).
func keyExpr(ref string, cols []string) string {
	parts := make([]string, len(cols))
	for i, c := range cols {
		col := quoteIdent(c)
		if ref != "" {
			col = ref + "." + col
		}
		parts[i] = "quote(" + col + ")"
	}
	return strings.Join(parts, "||','||")
}

// captureKinds are the triggers a table gets.
func captureKinds(t *moveTable) []string {
	if len(t.uniques) > 0 {
		return []string{"i", "u", "d", "ri", "ru"}
	}
	return []string{"i", "u", "d"}
}

// captureDDL is the statements that create a table's capture triggers, in
// the order of captureKinds.
func captureDDL(t *moveTable) []string {
	name := "main." + quoteIdent(t.name)
	lit := "'" + strings.ReplaceAll(t.name, "'", "''") + "'"
	ins := `INSERT INTO ` + moveJournal + `(tbl,k) VALUES(` + lit + `,`
	same := make([]string, len(t.pkCols))
	for i, c := range t.pkCols {
		same[i] = "OLD." + quoteIdent(c) + " IS NEW." + quoteIdent(c)
	}
	create := func(kind string) string {
		return `CREATE TEMP TRIGGER ` + quoteIdent(captureTrigger(kind, t.name))
	}
	out := []string{
		create("i") + ` AFTER INSERT ON ` + name + ` BEGIN ` + ins + keyExpr("NEW", t.pkCols) + `); END`,
		create("u") + ` AFTER UPDATE ON ` + name + ` BEGIN ` + ins + keyExpr("OLD", t.pkCols) + `); ` +
			`INSERT INTO ` + moveJournal + `(tbl,k) SELECT ` + lit + `,` + keyExpr("NEW", t.pkCols) + ` WHERE NOT (` + strings.Join(same, " AND ") + `); END`,
		create("d") + ` AFTER DELETE ON ` + name + ` BEGIN ` + ins + keyExpr("OLD", t.pkCols) + `); END`,
	}
	if len(t.uniques) > 0 {
		var match []string
		for _, u := range t.uniques {
			eq := make([]string, len(u))
			for i, c := range u {
				eq[i] = quoteIdent(c) + "=NEW." + quoteIdent(c)
			}
			match = append(match, "("+strings.Join(eq, " AND ")+")")
		}
		conflicts := `INSERT INTO ` + moveJournal + `(tbl,k) SELECT ` + lit + `,` + keyExpr("", t.pkCols) + ` FROM ` + quoteIdent(t.name) + ` WHERE ` + strings.Join(match, " OR ") + `; END`
		out = append(out,
			create("ri")+` BEFORE INSERT ON `+name+` BEGIN `+conflicts,
			create("ru")+` BEFORE UPDATE ON `+name+` BEGIN `+conflicts)
	}
	return out
}

// newMoveCapture is the capture of tables.
func newMoveCapture(tables []*moveTable) *moveCapture {
	c := &moveCapture{}
	var script strings.Builder
	for _, t := range tables {
		for i, stmt := range captureDDL(t) {
			script.WriteString(stmt)
			script.WriteString(";\n")
			c.triggers = append(c.triggers, captureTrigger(captureKinds(t)[i], t.name))
			c.tables = append(c.tables, t.name)
		}
	}
	c.script = script.String()
	return c
}

// encodeTriggers and decodeTriggers keep a capture's trigger list in its
// row: a trigger and its table per line.
func (c *moveCapture) encodeTriggers() string {
	var b strings.Builder
	for i, name := range c.triggers {
		b.WriteString(name)
		b.WriteByte('\t')
		b.WriteString(c.tables[i])
		b.WriteByte('\n')
	}
	return b.String()
}

func decodeMoveCapture(script, triggers string) (*moveCapture, error) {
	c := &moveCapture{script: script}
	for line := range strings.SplitSeq(strings.TrimSuffix(triggers, "\n"), "\n") {
		name, table, ok := strings.Cut(line, "\t")
		if !ok {
			return nil, errors.New("store: malformed change capture record")
		}
		c.triggers = append(c.triggers, name)
		c.tables = append(c.tables, table)
	}
	return c, nil
}

// nativeExec and nativeQuery run SQL on a connection's SQLite handle, for
// the capture's own statements: they are no caller's work.
func nativeExec(ctx context.Context, conn driver.Conn, query string) error {
	exec, ok := conn.(driver.ExecerContext)
	if !ok {
		return errors.New("store: SQLite connection cannot exec")
	}
	_, err := exec.ExecContext(ctx, query, nil)
	return err
}

func nativeQuery(ctx context.Context, conn driver.Conn, query string, each func([]driver.Value)) error {
	queryer, ok := conn.(driver.QueryerContext)
	if !ok {
		return errors.New("store: SQLite connection cannot query")
	}
	rows, err := queryer.QueryContext(ctx, query, nil)
	if err != nil {
		return err
	}
	defer rows.Close()
	values := make([]driver.Value, len(rows.Columns()))
	for {
		err := rows.Next(values)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		each(values)
	}
}

// tempSchemaVersion is the connection's TEMP schema cookie: it changes
// whenever a TEMP object is created or dropped, including a TEMP trigger
// dropped with its table.
func tempSchemaVersion(ctx context.Context, conn driver.Conn) (int64, error) {
	var v int64
	err := nativeQuery(ctx, conn, `PRAGMA temp.schema_version`, func(row []driver.Value) {
		v, _ = row[0].(int64)
	})
	return v, err
}

// tempTransaction runs script in one transaction that writes only this
// connection's TEMP schema: a deferred BEGIN takes no lock on the
// database file.
func tempTransaction(ctx context.Context, conn driver.Conn, script string) error {
	if err := nativeExec(ctx, conn, "BEGIN"); err != nil {
		return err
	}
	err := nativeExec(ctx, conn, script)
	if err == nil {
		err = nativeExec(ctx, conn, "COMMIT")
	}
	if err != nil {
		return errors.Join(err, nativeExec(context.WithoutCancel(ctx), conn, "ROLLBACK"))
	}
	return nil
}

// captureExemptKey marks the move's own write turns, which write only its
// journal and record: they install no capture on their connection.
type captureExemptKey struct{}

func withoutCapture(ctx context.Context) context.Context {
	return context.WithValue(ctx, captureExemptKey{}, true)
}

// ensureCapture gives the connection the gate's current capture: it drops
// the triggers of an earlier one and installs the current one's. inTurn
// says the caller holds the write turn and is about to write: a capture
// that cannot be installed is then lost (the move fails) and the write
// goes ahead, so no client write fails for the move. Elsewhere the error
// is returned and the connection keeps no capture.
func (c *sqliteConn) ensureCapture(ctx context.Context, inTurn bool) error {
	if c.gate == nil || c.readOnlyPool {
		return nil
	}
	want := c.gate.capture.Load()
	if c.capture == want || ctx.Value(captureExemptKey{}) != nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	if old := c.capture; old != nil {
		var drop strings.Builder
		for _, name := range old.triggers {
			drop.WriteString("DROP TRIGGER IF EXISTS temp." + quoteIdent(name) + ";\n")
		}
		c.capture = nil
		if err := tempTransaction(ctx, c.inner, drop.String()); err != nil {
			// A connection that cannot drop its own TEMP triggers is not
			// one to keep using.
			c.discarded.Store(true)
			return c.observeIO(fmt.Errorf("store: drop the change capture: %w", err))
		}
	}
	if want == nil {
		return nil
	}
	if inTurn {
		c.gate.captureInTurn.Add(1)
		censusCaptureInTurn(ctx)
	}
	err := tempTransaction(ctx, c.inner, want.script)
	var version int64
	if err == nil {
		// Keep the installed trigger names even if reading the cookie
		// fails, so the next turn can drop the whole set.
		c.capture = want
		version, err = tempSchemaVersion(ctx, c.inner)
	}
	if err != nil {
		err = c.observeIO(fmt.Errorf("store: record changes on a connection: %w", err))
		if inTurn {
			c.gate.loseCapture(ctx, want, err.Error(), c.inner)
			return nil
		}
		return err
	}
	c.captureTemp = version
	return nil
}

// checkCapture ends a write turn on a connection that holds the capture:
// a statement that dropped a copied table dropped this connection's
// triggers on it, and the writes after that went unrecorded.
func (c *sqliteConn) checkCapture(ctx context.Context) {
	held := c.capture
	if held == nil {
		return
	}
	ctx = context.WithoutCancel(ctx)
	version, err := tempSchemaVersion(ctx, c.inner)
	if err == nil && version == c.captureTemp {
		return
	}
	present := map[string]bool{}
	if err == nil {
		err = nativeQuery(ctx, c.inner, `SELECT name FROM sqlite_temp_master WHERE type='trigger'`, func(row []driver.Value) {
			name, _ := row[0].(string)
			present[name] = true
		})
	}
	if err != nil {
		c.gate.loseCapture(ctx, held, fmt.Sprintf("could not read a connection's capture: %v", err), c.inner)
		return
	}
	for i, name := range held.triggers {
		if !present[name] {
			// The remaining triggers still belong to this connection.
			// Keep their names so the next turn can remove them.
			c.gate.loseCapture(ctx, held, "changes to "+held.tables[i]+" are no longer recorded", c.inner)
			return
		}
	}
	c.captureTemp = version
}

// loseCapture ends a capture that stopped recording on a connection. conn
// holds the write turn: it clears the capture's record, so that a server
// started again does not take the journal for whole, and the connections
// drop their triggers at their next write. The move learns of it at its
// next check (captureIntact).
func (g *writeGate) loseCapture(ctx context.Context, held *moveCapture, why string, conn driver.Conn) {
	if !g.capture.CompareAndSwap(held, nil) {
		return
	}
	g.captureLost.Store(&why)
	err := nativeExec(ctx, conn, `DELETE FROM `+moveCaptureTable)
	storeLog().Warn("store: SQLite stopped recording changes for the database move", "reason", why, "err", err)
}

// currentCapture is the capture connections must hold; nil on a gate-less
// pool.
func (g *writeGate) currentCapture() *moveCapture {
	if g == nil {
		return nil
	}
	return g.capture.Load()
}

// kickCapture has a goroutine give the idle connections the current
// capture, unless one is at it already.
func (g *writeGate) kickCapture() {
	if g == nil {
		return
	}
	g.captureAgain.Store(true)
	if !g.converting.CompareAndSwap(false, true) {
		return
	}
	go func() {
		for {
			for g.captureAgain.Swap(false) {
				convertCaptureIdle(context.Background(), g)
			}
			g.converting.Store(false)
			// A kick between the last pass and the store above found the
			// flag still set and left it to this goroutine.
			if !g.captureAgain.Load() || !g.converting.CompareAndSwap(false, true) {
				return
			}
		}
	}()
}

// MoveCaptureInstallsInTurn counts the connections to db that installed an
// online move's capture inside a write turn, for want of an idle one that
// had it.
func MoveCaptureInstallsInTurn(ctx context.Context, db *sql.DB) int64 {
	if g := gateOfDB(ctx, db); g != nil {
		return g.captureInTurn.Load()
	}
	return 0
}

// convertCaptureIdle gives every idle connection to the gate's database,
// in every pool of this process, the gate's current capture.
func convertCaptureIdle(ctx context.Context, g *writeGate) {
	var pools []*sqliteConns
	sqlitePools.Range(func(_, v any) bool {
		if p := v.(*sqliteConns); p.gate == g {
			pools = append(pools, p)
		}
		return true
	})
	for _, p := range pools {
		p.convertCapture(ctx)
	}
}

// convertCapture takes the pool's idle connections that lack the current
// capture one at a time, installs it and gives each back. A caller waiting
// for a connection is served by the next one given back.
func (p *sqliteConns) convertCapture(ctx context.Context) {
	for ctx.Err() == nil {
		want := p.gate.currentCapture()
		p.mu.Lock()
		var conn *sqliteConn
		if i := slices.IndexFunc(p.idle, func(c *sqliteConn) bool { return c.capture != want }); i >= 0 {
			conn = p.idle[i]
			p.idle = slices.Delete(p.idle, i, i+1)
		}
		p.mu.Unlock()
		if conn == nil {
			return
		}
		conn.closeLate()
		err := conn.ensureCapture(ctx, false)
		_ = p.takeBack(conn, err == nil)
	}
}

// installCapture turns the capture on for tables: it empties the journal,
// records the capture, sets it on the gate, converts the idle connections
// and then takes a write turn, which every write turn that began without
// the capture has ended by. It returns the journal position the copy
// starts after.
func installCapture(ctx context.Context, db *sql.DB, tables []*moveTable, armed func()) (int64, error) {
	g := gateOfDB(ctx, db)
	if g == nil {
		return 0, errors.New("store: an online move needs a SQLite database file")
	}
	capture := newMoveCapture(tables)
	ctx = withoutCapture(ctx)
	if err := RunBackgroundTx(ctx, db, func(tx *sql.Tx) error {
		// The catalogue may have staged its SQLite-only copy while the
		// PostgreSQL destination was being prepared. Serialize this check
		// with the first guarded write of the tier migration.
		if err := rejectStagedSQLiteTier(ctx, tx); err != nil {
			return err
		}
		if err := clearJournal(ctx, tx); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `INSERT OR REPLACE INTO `+moveCaptureTable+`(id, script, triggers) VALUES (1, ?, ?)`,
			capture.script, capture.encodeTriggers())
		return err
	}); err != nil {
		return 0, err
	}
	g.captureLost.Store(nil)
	g.capture.Store(capture)
	if armed != nil {
		armed()
	}
	convertCaptureIdle(ctx, g)
	var head int64
	err := RunBackgroundTx(ctx, db, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq),0) FROM `+moveJournal).Scan(&head)
	})
	return head, err
}

func rejectStagedSQLiteTier(ctx context.Context, q queryer) error {
	var hasMeta, staged bool
	if err := q.QueryRowContext(ctx, `SELECT
		EXISTS(SELECT 1 FROM main.sqlite_schema WHERE type='table' AND name='catalog_meta'),
		EXISTS(SELECT 1 FROM main.sqlite_schema WHERE type='table' AND name IN ('catalog_titles_keep','catalog_titles_tierold'))`).Scan(&hasMeta, &staged); err != nil {
		return err
	}
	if hasMeta && !staged {
		if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM main.catalog_meta WHERE
			k='tier_migrate_phase' AND v IN ('copy','swap','cleanup','orphans'))`).Scan(&staged); err != nil {
			return err
		}
	}
	if staged {
		return ErrMoveTierStaged
	}
	return nil
}

// clearJournal empties the journal and restarts its numbering.
func clearJournal(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM `+moveJournal); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM sqlite_sequence WHERE name=?`, moveJournal)
	return err
}

// removeCapture turns the capture off: the gate first, then, in a write
// turn every earlier one has ended by, its record and the journal. The
// connections drop their triggers before their next write, idle ones off
// any caller's path.
func removeCapture(ctx context.Context, db *sql.DB) error {
	return disarmCapture(ctx, db, true)
}

func disarmCapture(ctx context.Context, db *sql.DB, clear bool) error {
	g := gateOfDB(ctx, db)
	if g != nil {
		g.capture.Store(nil)
	}
	ctx = withoutCapture(ctx)
	err := RunBackgroundTx(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+moveCaptureTable+` WHERE id=1`); err != nil || !clear {
			return err
		}
		return clearJournal(ctx, tx)
	})
	// Idle connections drop their triggers off any caller's path.
	g.kickCapture()
	return err
}

// readMoveCapture reads the capture's record; nil when there is none.
func readMoveCapture(ctx context.Context, q queryer) (*moveCapture, error) {
	var script, triggers string
	err := q.QueryRowContext(ctx, `SELECT script, triggers FROM `+moveCaptureTable+` WHERE id=1`).Scan(&script, &triggers)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return decodeMoveCapture(script, triggers)
}

// armCaptureAtOpen turns on, as the database opens, the capture of a move
// that was running when the server stopped. It runs before the database
// serves anything. A start that migrated anything, or that leaves upgrade
// work for after it listens, cannot continue that move (its copy no longer
// matches the schema). Invalidate its record now. On an online open, the
// serving move lifecycle will clear the journal when it cleans up or starts
// the copy again.
func armCaptureAtOpen(ctx context.Context, db *sql.DB, capture *moveCapture, upgraded, online bool) error {
	g := gateOfDB(ctx, db)
	if g == nil {
		return nil
	}
	if upgraded {
		storeLog().Info("store: an earlier database move cannot continue after this start's upgrade; SQLite stops recording its changes")
		return disarmCapture(ctx, db, !online)
	}
	if current := g.capture.Load(); current != nil && current.script == capture.script {
		// This process has it on already: the move's switch opens SQLite
		// again while the server is stopped.
		return nil
	}
	g.capture.Store(capture)
	convertCaptureIdle(ctx, g)
	return nil
}

// MoveCaptureInstalled reports whether db (SQLite) records changes for an
// online move.
func MoveCaptureInstalled(ctx context.Context, db *sql.DB) (bool, error) {
	if DialectOf(db) != SQLite {
		return false, nil
	}
	if g := gateOfDB(ctx, db); g != nil && g.capture.Load() != nil {
		return true, nil
	}
	var n int
	err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+moveCaptureTable+`)`).Scan(&n)
	return n > 0, err
}

// ErrMoveTableRebuildDeferred means replacing a SQLite table would remove
// the triggers that record changes for a database move.
var ErrMoveTableRebuildDeferred = errors.New("store: table rebuild deferred until the database move ends")

// GuardMoveTableReplacement checks the durable capture marker inside the
// SQLite writer transaction that would replace a table. The same writer
// lock serializes the check with installing the capture.
func GuardMoveTableReplacement(ctx context.Context, tx *sql.Tx) error {
	var active bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM main.ether_move_capture)`).Scan(&active); err != nil {
		return err
	}
	if active {
		return ErrMoveTableRebuildDeferred
	}
	return nil
}

// RemoveMoveCapture turns off an online move's change capture and empties
// its journal: a move that failed or was abandoned, or a backup restored
// from the middle of one. A server that is not moving calls it at start.
func RemoveMoveCapture(ctx context.Context, db *sql.DB) error {
	if DialectOf(db) != SQLite {
		return nil
	}
	installed, err := MoveCaptureInstalled(ctx, db)
	if err != nil {
		return err
	}
	if !installed {
		var leftover int
		if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+moveJournal+`)`).Scan(&leftover); err != nil || leftover == 0 {
			return err
		}
		// The capture migration is already draining the legacy journal in
		// batches. A new move also waits for that migration to finish.
		if applied, err := Applied(ctx, db, "online_move_capture", 1); err != nil || !applied {
			return err
		}
	}
	return removeCapture(ctx, db)
}

// captureIntact reports whether SQLite still records the changes to every
// copied table with the capture installed for them.
func captureIntact(ctx context.Context, db *sql.DB, tables []*moveTable) error {
	current, err := activeMoveCapture(gateOfDB(ctx, db))
	if err != nil {
		return err
	}
	if current.script != newMoveCapture(tables).script {
		return fmt.Errorf("%w: the copied tables changed since SQLite began recording", ErrMoveCaptureLost)
	}
	return nil
}

// activeMoveCapture is the cheap check between copy and replay chunks. The
// write gate records loss as soon as a writer detects a missing trigger.
func activeMoveCapture(g *writeGate) (*moveCapture, error) {
	if g == nil {
		return nil, fmt.Errorf("%w: the database is not a file", ErrMoveCaptureLost)
	}
	current := g.capture.Load()
	if current == nil {
		why := "SQLite stopped recording changes"
		if lost := g.captureLost.Load(); lost != nil {
			why = *lost
		}
		return nil, fmt.Errorf("%w: %s", ErrMoveCaptureLost, why)
	}
	return current, nil
}

// parseKey reads a journal key: SQL literals (quote() output) separated by
// commas.
func parseKey(s string) ([]any, error) {
	var out []any
	i := 0
	for {
		if i >= len(s) {
			return nil, fmt.Errorf("store: malformed journal key %q", s)
		}
		switch {
		case strings.HasPrefix(s[i:], "NULL"):
			out = append(out, nil)
			i += 4
		case s[i] == '\'':
			var b strings.Builder
			j := i + 1
			for {
				if j >= len(s) {
					return nil, fmt.Errorf("store: malformed journal key %q", s)
				}
				if s[j] == '\'' {
					if j+1 < len(s) && s[j+1] == '\'' {
						b.WriteByte('\'')
						j += 2
						continue
					}
					break
				}
				b.WriteByte(s[j])
				j++
			}
			out = append(out, b.String())
			i = j + 1
		case (s[i] == 'X' || s[i] == 'x') && i+1 < len(s) && s[i+1] == '\'':
			end := strings.IndexByte(s[i+2:], '\'')
			if end < 0 {
				return nil, fmt.Errorf("store: malformed journal key %q", s)
			}
			b, err := hex.DecodeString(s[i+2 : i+2+end])
			if err != nil {
				return nil, err
			}
			out = append(out, b)
			i += 3 + end
		default:
			j := i
			for j < len(s) && s[j] != ',' {
				j++
			}
			lit := s[i:j]
			if n, err := strconv.ParseInt(lit, 10, 64); err == nil {
				out = append(out, n)
			} else if f, err := strconv.ParseFloat(lit, 64); err == nil {
				out = append(out, f)
			} else {
				return nil, fmt.Errorf("store: malformed journal key %q", s)
			}
			i = j
		}
		if i == len(s) {
			return out, nil
		}
		if s[i] != ',' {
			return nil, fmt.Errorf("store: malformed journal key %q", s)
		}
		i++
	}
}

// formatKey writes key values in parseKey's format. It is the canonical
// form of a key in memory and in the PostgreSQL side tables.
func formatKey(vals []any) string {
	var b strings.Builder
	for i, v := range vals {
		if i > 0 {
			b.WriteByte(',')
		}
		switch x := v.(type) {
		case nil:
			b.WriteString("NULL")
		case int64:
			b.WriteString(strconv.FormatInt(x, 10))
		case int32:
			b.WriteString(strconv.FormatInt(int64(x), 10))
		case int:
			b.WriteString(strconv.Itoa(x))
		case bool:
			if x {
				b.WriteString("1")
			} else {
				b.WriteString("0")
			}
		case float64:
			if math.Trunc(x) == x && math.Abs(x) < 1<<53 {
				b.WriteString(strconv.FormatFloat(x, 'f', 1, 64))
			} else {
				b.WriteString(strconv.FormatFloat(x, 'g', -1, 64))
			}
		case []byte:
			b.WriteString("X'" + strings.ToUpper(hex.EncodeToString(x)) + "'")
		case string:
			b.WriteString("'" + strings.ReplaceAll(x, "'", "''") + "'")
		default:
			b.WriteString("'" + strings.ReplaceAll(fmt.Sprint(x), "'", "''") + "'")
		}
	}
	return b.String()
}

// pendingMoveCapture reads, as the database opens, the record of a capture
// that was on when the server stopped, and the migration receipts the
// database holds before this start migrates. A database from before the
// capture's table, or one without a record, has none.
func pendingMoveCapture(ctx context.Context, db *sql.DB, log interface{ Warn(string, ...any) }) (*moveCapture, int64) {
	capture, err := readMoveCapture(ctx, db)
	if err != nil || capture == nil {
		return nil, 0
	}
	var receipts int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&receipts); err != nil {
		log.Warn("store: could not read the migrations of an earlier database move's database", "err", err)
		return nil, 0
	}
	return capture, receipts
}
