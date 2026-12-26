package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"time"
)

// An online move copies a live SQLite database into an empty PostgreSQL
// database while the server keeps serving from SQLite, and switches to
// PostgreSQL with a pause whose length does not depend on the size of the
// library.
//
//   - Capture (online_move_capture.go): triggers record the key of every
//     row written to a copied table in ether_move_journal, from before the
//     first row is read.
//   - Copy (online_move_copy.go): one table at a time, parents first, in
//     chunks read by primary key, each in its own short read, so the copy
//     never holds a snapshot that pins the WAL. Each chunk is written to
//     PostgreSQL together with the table's cursor in ether_online_move_tables,
//     so a restart resumes where the copy stopped. A table's secondary
//     indexes are set aside for its load and built right after it, on the
//     restore's index builders.
//   - Replay: between chunks the journal is replayed. The current row of
//     every recorded key is written to PostgreSQL, or deleted there when it
//     is gone, and the applied journal position is saved in the same
//     transaction. Rows PostgreSQL refuses for now (a parent that is not
//     there yet, a unique value another changed row still holds) wait in a
//     retry set for the next round.
//   - Finish: the restore hooks rebuild what PostgreSQL derives from the
//     copied tables, and the triggers that were off during the load come
//     back on, as for a logical restore. From here the replay writes with
//     PostgreSQL's triggers on; tables those triggers write are applied last
//     in each round, so they end exactly as SQLite has them.
//   - Verify (online_move_verify.go): per table, every SQLite row is
//     compared with PostgreSQL by key and content hash, and every
//     PostgreSQL key is looked up in SQLite. Keys that changed during the
//     check are rechecked at the cutover. The check also records each
//     table's row count and checksum, which every later replay keeps
//     current.
//   - Cutover: once the server serving from SQLite has stopped, the rest
//     of the journal is replayed, the keys changed since the check are rechecked, identities
//     are moved past the copied ids and the restore marker is removed. Its
//     work grows with the changes made since the check, not with the
//     library.
//
// Until the cutover the target carries the logical restore marker
// (restore_steps.go): no server starts on it, and a failure resets it to an
// empty Ether database a new attempt accepts.

const (
	moveStateTable  = "ether_online_move"
	moveTablesTable = "ether_online_move_tables"
	moveKeysTable   = "ether_online_move_keys"
)

func init() {
	RegisterLocalTable(moveStateTable)
	RegisterLocalTable(moveTablesTable)
	RegisterLocalTable(moveKeysTable)
}

var (
	// ErrMoveCaptureLost means a copied table lost its change capture.
	ErrMoveCaptureLost = errors.New("store: change capture lost")
	// ErrMoveDiverged means the copy does not match SQLite.
	ErrMoveDiverged = errors.New("store: the copy does not match SQLite")
	// ErrMoveSchemaChanged means the schema changed since the move began.
	ErrMoveSchemaChanged = errors.New("store: the database schema changed during the move")
	// ErrMoveNoKey means a copied table has no primary key to copy it by.
	ErrMoveNoKey = errors.New("store: a copied table has no primary key")
	// ErrMoveUpgradePending means SQLite still has online upgrade work.
	ErrMoveUpgradePending = errors.New("store: SQLite is still finishing a database update")
	// ErrMoveTierStaged means SQLite has a catalogue tier copy or cleanup in progress.
	ErrMoveTierStaged = fmt.Errorf("%w: resume and finish the SQLite catalogue tier migration before moving to PostgreSQL", ErrMoveUpgradePending)
)

// Move phases, persisted in ether_online_move.
const (
	movePhaseCopy      = "copy"
	movePhaseFinishing = "finishing"
	movePhaseReady     = "ready"
	// movePhaseSwitched: the cutover committed; the target serves once the
	// server confirms it (ConfirmOnlineMove). The state row keeps the
	// restore's record so AbortOnlineMove can still empty the target.
	movePhaseSwitched = "switched"
)

// Table phases.
const (
	tablePending = "pending"
	tableLoading = "loading"
	tableLoaded  = "loaded"
)

// OnlineMoveOptions configure an online move.
type OnlineMoveOptions struct {
	// Source is the live SQLite pool the server serves from.
	Source *sql.DB
	// TargetURL is the PostgreSQL database to move into.
	TargetURL string
	Logger    *slog.Logger
	// Progress hears the move's stage and counters.
	Progress func(OnlineMoveProgress)
	// ChunkRows bounds the rows one copy chunk reads (default 1000).
	ChunkRows int
	// ReplayRows bounds the journal entries one replay round applies
	// (default 5000).
	ReplayRows int
	// CutoverLag and CutoverRecheck bound the journal entries left to
	// replay and the keys left to recheck when Run reports the move ready
	// for its cutover (defaults 2000 and 20000).
	CutoverLag, CutoverRecheck int
	// BacklogCap is the journal backlog at which the copy holds SQLite's
	// background writers (stalled) rather than let it grow further
	// (default 50 replay rounds).
	BacklogCap int
	// AfterCaptureArmed runs during capture installation, when writes must
	// record changes and idle connections are about to be converted. Tests
	// use it to run requests across that boundary.
	AfterCaptureArmed func()
	// AfterChunk, when set, runs after each committed copy chunk; an error
	// stops the move there, as a crash would. Tests use it.
	AfterChunk func(table string, rows int64) error
}

// OnlineMoveProgress is what the move is doing.
type OnlineMoveProgress struct {
	// Stage is "prepare", "copy" or "verify".
	Stage         string
	Tables, Total int
	Rows          int64
	// Lag is the journal entries not yet replayed.
	Lag int64
	// Waiting says the move cannot catch up: writes outpace the replay
	// even with background writers held (OnlineMove.stalled). It clears
	// with the next progress once the move catches up.
	Waiting bool
	// Cleaned counts text values the copy changed because PostgreSQL
	// cannot store them (move_values.go), since this process resumed it.
	Cleaned int64
}

// OnlineMoveReport is a finished cutover's verification.
type OnlineMoveReport struct {
	Tables []OnlineMoveTableReport
	// Replayed and Rechecked are the journal entries replayed and the keys
	// rechecked during the cutover.
	Replayed, Rechecked int
	// Statements is the number of SQL statements the cutover ran.
	Statements int
}

// OnlineMoveTableReport is one table's row count and content checksum, the
// same on both sides, except for a table the move's ending owns
// (Owned): there they are PostgreSQL's.
type OnlineMoveTableReport struct {
	Table    string
	Rows     int64
	Checksum uint64
	Owned    bool
}

// moveTable is one copied table.
type moveTable struct {
	name  string
	order int
	// cols are the copied columns: SQLite name, PostgreSQL name and kinds.
	srcCols, dstCols   []string
	srcKinds, dstKinds []string
	// dst describes the PostgreSQL columns (move_values.go).
	dst []restoreColumn
	// pk are positions in cols of the primary key, in key order.
	pk     []int
	pkCols []string // SQLite names
	// hashedKey marks key positions PostgreSQL keys by md5 of the column,
	// a unique index on md5(v_text) standing in for a primary key on text
	// too long for a btree entry (plugin_item_fields, the field tally).
	// Rows are matched there by the same expression, so the index serves.
	hashedKey []bool
	// uniques are SQLite columns of the table's other UNIQUE indexes.
	uniques [][]string
	// triggerWritten: PostgreSQL triggers write this table.
	triggerWritten bool
	// owned: from the finish on, this table is not a copy: a restore hook
	// maintains it (RegisterRestore) or wrote it, or PostgreSQL's triggers
	// write it. Its rows are then theirs: an epoch a hook moves past the
	// copied value, a repair a hook makes, rows a trigger derives on its
	// own schedule or numbers from PostgreSQL's own sequence. The copy and
	// the replays write it like any table; it is checked before the finish
	// (Run), and the checks after it leave it out.
	owned bool

	// persisted state
	phase    string
	cursor   string
	rows     int64
	verified bool
	baseSeq  int64
	count    int64
	sum      uint64
}

// OnlineMove is one move in progress.
type OnlineMove struct {
	o        OnlineMoveOptions
	log      *slog.Logger
	src      *sql.DB
	pg       *sql.DB
	run      *restoreRun
	unlock   func()
	tables   []*moveTable
	byName   map[string]*moveTable
	triggers []suspendedTrigger
	versions map[string]int
	phase    string
	applied  int64
	// Test probes for the baseline scan and its incremental journal reads.
	beforeVerifyChunk func(string)
	verifyJournalRead func(table string, after, through, entries int64)
	builders          *indexBuilders
	// repairs counts the text the copy cleaned (move_values.go).
	repairs *moveRepairs
	// stmts counts statements while a cutover runs.
	stmts *int
	// releaseHold ends the hold on SQLite's background writers the move
	// took (stalled); nil when none is held. waiting says the
	// move reported that it cannot catch up.
	releaseHold func()
	waiting     bool
	// watch follows the backlog after the copy (watchBacklog).
	watch backlogWatch
	// writesAtBegin is tableWrites as the ending's current transaction
	// began (ownedBaseline).
	writesAtBegin map[string]int64
	// refusals is PostgreSQL's latest reason for refusing a row, by table.
	refusals map[string]string
}

// backlogWatch is the smallest backlog seen since the last action and how
// many observations since did not beat it.
type backlogWatch struct {
	best int64
	flat int
}

// watchBacklog observes the journal backlog. A full backlog holds the
// background writers. While replay is running, a backlog larger than one
// replay chunk (or CutoverLag, after the copy) should shrink within
// moveStallRounds observations. The baseline scan has no replay, so it
// uses only the cap.
func (m *OnlineMove) watchBacklog(ctx context.Context, lag int64, replay bool, tolerance int, why string) {
	if lag <= int64(tolerance) {
		m.watch = backlogWatch{best: lag}
		return
	}
	if lag > int64(m.o.BacklogCap) && m.releaseHold == nil {
		m.stalled(ctx, lag, why)
	}
	if !replay {
		return
	}
	if m.watch.best <= 0 || lag < m.watch.best {
		m.watch = backlogWatch{best: lag}
		return
	}
	if m.watch.flat++; m.watch.flat >= moveStallRounds {
		m.watch = backlogWatch{best: lag}
		m.stalled(ctx, lag, why)
	}
}

// moveStallRounds is how many replay rounds without a smaller backlog, or
// rechecks of the final convergence, the move tolerates before it acts.
const moveStallRounds = 3

// stalled runs when the move makes no headway on its backlog (watchBacklog,
// and rechecks of the final convergence that keep finding changes): the first time
// it holds SQLite's background writers (catalogue syncs, folds, backfills:
// work no client waits for) until the switch, so the backlog has to shrink
// and the pause stays bounded by CutoverLag whatever their pace; after
// that, writes that still outpace the replay are clients', and the move
// says it waits.
func (m *OnlineMove) stalled(ctx context.Context, lag int64, why string) {
	if m.releaseHold == nil {
		m.releaseHold = HoldBackgroundWriters(ctx, m.src)
		m.log.Info("database move: background work changes the database faster than the copy catches up; holding it until the switch",
			"why", why, "behind", lag)
		return
	}
	if !m.waiting {
		m.waiting = true
		m.log.Warn("database move: waiting for writes to slow down; they outpace the copy even with background work held",
			"why", why, "behind", lag)
	}
	m.progress(OnlineMoveProgress{Stage: "verify", Tables: len(m.tables), Total: len(m.tables), Lag: lag, Waiting: true})
}

// ReleaseBackgroundWriters ends the move's hold on SQLite's background
// writers. The switch calls it once the server that served from SQLite has
// stopped: nothing is left to hold, and the hold belongs to the file, so
// it would hold the switch's own open too.
func (m *OnlineMove) ReleaseBackgroundWriters() { m.releaseBackground() }

// releaseBackground ends the hold stalled took.
func (m *OnlineMove) releaseBackground() {
	if m.releaseHold != nil {
		m.releaseHold()
		m.releaseHold = nil
	}
}

func (m *OnlineMove) progress(p OnlineMoveProgress) {
	p.Cleaned, _ = m.repairs.totals()
	if m.o.Progress != nil {
		m.o.Progress(p)
	}
}

// OpenOnlineMove prepares a move into o.TargetURL, or resumes the one a
// restart interrupted there. The target must be empty (or hold a failed
// earlier attempt) or hold this move's own state.
func OpenOnlineMove(ctx context.Context, o OnlineMoveOptions) (_ *OnlineMove, err error) {
	if o.ChunkRows <= 0 {
		o.ChunkRows = 1000
	}
	if o.ReplayRows <= 0 {
		o.ReplayRows = 5000
	}
	if o.CutoverLag <= 0 {
		o.CutoverLag = 2000
	}
	if o.CutoverRecheck <= 0 {
		o.CutoverRecheck = 20000
	}
	if o.BacklogCap <= 0 {
		o.BacklogCap = 50 * o.ReplayRows
	}
	log := o.Logger
	if log == nil {
		log = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if DialectOf(o.Source) != SQLite {
		return nil, errors.New("store: an online move copies a SQLite database")
	}
	if OnlineUpgrade(ctx, o.Source).Pending() {
		return nil, ErrMoveUpgradePending
	}
	if err := rejectStagedSQLiteTier(ctx, o.Source); err != nil {
		return nil, err
	}
	m := &OnlineMove{o: o, log: log, src: o.Source, byName: map[string]*moveTable{}, repairs: newMoveRepairs(false)}
	m.progress(OnlineMoveProgress{Stage: "prepare"})
	probe, err := OpenPostgresMonitor(o.TargetURL)
	if err != nil {
		return nil, err
	}
	check, cancel := context.WithTimeout(ctx, 15*time.Second)
	schema, err := checkPostgresTransferDestination(check, probe)
	cancel()
	probe.Close()
	if err != nil {
		return nil, err
	}
	pg, _, err := OpenWith(context.WithValue(ctx, postgresTransferSchemaKey{}, schema), Options{Driver: Postgres.String(), URL: o.TargetURL, Logger: log})
	if err != nil {
		return nil, fmt.Errorf("store: open the target: %w", err)
	}
	m.pg = pg
	defer func() {
		if err != nil {
			m.Close()
		}
	}()
	conn, err := pg.Conn(ctx)
	if err != nil {
		return nil, err
	}
	m.run = &restoreRun{db: pg, conn: conn, split: true, lasting: true, checkpoint: &finishCheckpoint{done: map[string]bool{}, mark: markFinishStep}}
	if m.unlock, err = m.run.lockRestore(ctx); err != nil {
		return nil, err
	}
	// Replay serializes PostgreSQL row images as text. Keep floating-point
	// values round-trippable even if the database changed its default.
	if _, err := conn.ExecContext(ctx, "SET synchronous_commit = off; SET maintenance_work_mem = '256MB'; SET extra_float_digits = 3"); err != nil {
		return nil, err
	}
	if err := m.checkSchemas(ctx); err != nil {
		return nil, err
	}
	if _, err := m.run.begin(ctx); err != nil {
		return nil, err
	}
	resumed, err := m.resume(ctx)
	if err != nil {
		return nil, err
	}
	if !resumed {
		if err := m.start(ctx); err != nil {
			return nil, err
		}
	}
	if err := m.prepareAccounting(ctx); err != nil {
		return nil, err
	}
	return m, nil
}

// checkSchemas requires both databases to hold exactly the schema this
// build knows: the copy maps columns by name, and the target's own
// migrations must not run again on copied rows.
func (m *OnlineMove) checkSchemas(ctx context.Context) error {
	known := KnownMigrations()
	src, err := AppliedMigrations(ctx, m.src)
	if err != nil {
		return err
	}
	dst, err := AppliedMigrations(ctx, m.pg)
	if err != nil {
		return err
	}
	for c, v := range known {
		if src[c] != v || dst[c] != v {
			return fmt.Errorf("%w (%s: SQLite %d, PostgreSQL %d, expected %d)", ErrMoveSchemaChanged, c, src[c], dst[c], v)
		}
	}
	m.versions = map[string]int{}
	for c, v := range src {
		if _, ok := known[c]; ok {
			m.versions[c] = v
		}
	}
	return nil
}

func (m *OnlineMove) step(ctx context.Context) (*sql.Tx, error) {
	return m.run.step(ctx)
}

func (m *OnlineMove) tx() *sql.Tx { return m.run.tx }

// resume picks up the move a restart interrupted.
func (m *OnlineMove) resume(ctx context.Context) (bool, error) {
	tx := m.tx()
	var present bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass(quote_ident(current_schema())||'.`+moveStateTable+`') IS NOT NULL`).Scan(&present); err != nil {
		return false, err
	}
	marked, err := restoreMarked(ctx, tx)
	if err != nil {
		return false, err
	}
	if present && !marked {
		// A cutover that committed but never reached service.
		if marked, err = remarkSwitched(ctx, tx); err != nil {
			return false, err
		}
		if marked {
			m.log.Warn("database move: undoing a switch that never served")
			if err := resetRestore(ctx, m.run); err != nil {
				return false, fmt.Errorf("store: undo the earlier attempt: %w", err)
			}
			marked = false
		}
	}
	stale := func(why string) (bool, error) {
		if marked {
			m.log.Warn("database move: starting the copy again", "reason", why)
			if err := resetRestore(ctx, m.run); err != nil {
				return false, fmt.Errorf("store: undo the earlier attempt: %w", err)
			}
		}
		if err := dropMoveTables(ctx, m.tx()); err != nil {
			return false, err
		}
		_, err := m.step(ctx)
		return false, err
	}
	if !present || !marked {
		return stale("no earlier copy")
	}
	var phase, migrations, finished string
	var applied int64
	if err := tx.QueryRowContext(ctx, `SELECT phase, applied, migrations, finished FROM `+moveStateTable+` WHERE id=1`).Scan(&phase, &applied, &migrations, &finished); err != nil {
		return stale("no earlier copy")
	}
	var recorded map[string]int
	if err := json.Unmarshal([]byte(migrations), &recorded); err != nil || !mapsEqual(recorded, m.versions) {
		return stale("Ether was updated since the copy began")
	}
	if installed, err := MoveCaptureInstalled(ctx, m.src); err != nil {
		return false, err
	} else if !installed {
		return stale("SQLite no longer records changes for the copy")
	}
	state, err := readRestoreState(ctx, tx)
	if err != nil {
		return false, err
	}
	if err := m.loadTables(ctx); err != nil {
		return false, err
	}
	if err := captureIntact(ctx, m.src, m.tables); err != nil {
		return stale(err.Error())
	}
	// The journal must still hold everything after the applied position.
	var first sql.NullInt64
	if err := m.src.QueryRowContext(ctx, `SELECT MIN(seq) FROM `+moveJournal).Scan(&first); err != nil {
		return stale("SQLite no longer records changes for the copy")
	}
	if first.Valid && first.Int64 > applied+1 {
		return stale("part of the change journal is missing")
	}
	if err := m.loadTriggers(ctx, state.Triggers); err != nil {
		return false, err
	}
	if err := m.readTableState(ctx); err != nil {
		return false, err
	}
	for step := range strings.SplitSeq(finished, "\n") {
		if step != "" {
			m.run.checkpoint.done[step] = true
		}
	}
	m.phase, m.applied = phase, applied
	m.log.Info("database move: resuming the copy", "phase", phase, "applied", applied, "finished_steps", len(m.run.checkpoint.done))
	return true, nil
}

// markFinishStep records a finished step of the copy's ending (a trigger
// replay or a restore hook) with the step's own work: a restart resumes the
// ending after it, and the change journal covers the writes meanwhile.
func markFinishStep(ctx context.Context, tx *sql.Tx, step string) error {
	_, err := tx.ExecContext(ctx, `UPDATE `+moveStateTable+` SET finished=finished||? WHERE id=1`, step+"\n")
	return err
}

// remarkSwitched puts back the restore record of a move whose cutover
// committed but whose server never confirmed it, so resetRestore can empty
// the target. It reports whether there was such a move.
func remarkSwitched(ctx context.Context, tx *sql.Tx) (bool, error) {
	var present bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass(quote_ident(current_schema())||'.`+moveStateTable+`') IS NOT NULL`).Scan(&present); err != nil || !present {
		return false, err
	}
	var phase string
	var restore sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT phase, restore FROM `+moveStateTable+` WHERE id=1`).Scan(&phase, &restore)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (phase != movePhaseSwitched || !restore.Valid)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO `+logicalRestoreState+`(id,state) VALUES (1,?)`, restore.String); err != nil {
		return false, err
	}
	return true, nil
}

// ConfirmOnlineMove makes a move final once the server runs on the target:
// the record that let AbortOnlineMove empty it goes. It does nothing on a
// database no move switched to.
func ConfirmOnlineMove(ctx context.Context, db *sql.DB) error {
	if DialectOf(db) != Postgres {
		return nil
	}
	schema, err := postgresTransferSchema(ctx, db)
	if err != nil {
		return err
	}
	table := postgresTransferName(schema, moveStateTable)
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT to_regclass(?) IS NOT NULL`, table).Scan(&exists); err != nil || !exists {
		return err
	}
	var switched bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM `+table+` WHERE id=1 AND phase=?)`, movePhaseSwitched).Scan(&switched); err != nil || !switched {
		return err
	}
	_, err = db.ExecContext(ctx, `DROP TABLE `+table+` RESTRICT`)
	return restrictPostgresTransfer(err, table)
}

// UseSource points the move at another pool on the same SQLite file: the
// server's own pool closes before the cutover, which then reads SQLite
// through one nothing else writes.
func (m *OnlineMove) UseSource(db *sql.DB) { m.src = db }

func mapsEqual(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

func dropMoveTables(ctx context.Context, tx *sql.Tx) error {
	schema, err := postgresTransferSchema(ctx, tx)
	if err != nil {
		return err
	}
	table := postgresTransferName(schema, moveStateTable)
	var exists bool
	if err := tx.QueryRowContext(ctx, `SELECT to_regclass(?) IS NOT NULL`, table).Scan(&exists); err != nil || !exists {
		return err
	}
	_, err = tx.ExecContext(ctx, `DROP TABLE IF EXISTS `+table+`, `+postgresTransferName(schema, moveTablesTable)+
		`, `+postgresTransferName(schema, moveKeysTable)+` RESTRICT`)
	return restrictPostgresTransfer(err, table)
}

// start begins a new move: marks the target, turns its triggers off,
// installs change capture on SQLite.
func (m *OnlineMove) start(ctx context.Context) error {
	tx := m.tx()
	if _, err := checkPostgresTransferTarget(ctx, tx); err != nil {
		return err
	}
	all, err := schemaTables(ctx, tx)
	if err != nil {
		return err
	}
	occupied, err := occupiedTables(ctx, m.run, all)
	if err != nil {
		return err
	}
	tx = m.tx()
	if err := m.loadTables(ctx); err != nil {
		return err
	}
	seeded := seededTables()
	for _, t := range occupied {
		if _, copied := m.byName[t]; copied && !seeded[t] {
			return fmt.Errorf("%w (table %s has rows)", ErrNotEmpty, t)
		}
	}
	seeds, err := snapshotRows(ctx, tx, occupied)
	if err != nil {
		return err
	}
	triggers, err := postgresTriggers(ctx, tx)
	if err != nil {
		return err
	}
	if err := markRestore(ctx, tx, seeds, triggers); err != nil {
		return err
	}
	migrations, _ := json.Marshal(m.versions)
	if _, err := tx.ExecContext(ctx, `CREATE TABLE `+moveStateTable+` (id INTEGER PRIMARY KEY CHECK (id=1), phase TEXT NOT NULL, applied BIGINT NOT NULL, migrations TEXT NOT NULL, restore TEXT,
			finished TEXT NOT NULL DEFAULT '');
		CREATE TABLE `+moveTablesTable+` (name TEXT PRIMARY KEY, phase TEXT NOT NULL, cursor TEXT, rows BIGINT NOT NULL DEFAULT 0,
			verified BOOLEAN NOT NULL DEFAULT false, base_seq BIGINT NOT NULL DEFAULT 0, cnt BIGINT NOT NULL DEFAULT 0, sum BIGINT NOT NULL DEFAULT 0,
			owned BOOLEAN NOT NULL DEFAULT false);
		CREATE TABLE `+moveKeysTable+` (tbl TEXT NOT NULL, k TEXT NOT NULL, kind TEXT NOT NULL, PRIMARY KEY (kind, tbl, k))`); err != nil {
		return err
	}
	for _, t := range m.tables {
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+moveTablesTable+`(name, phase) VALUES (?, ?)`, t.name, tablePending); err != nil {
			return err
		}
		t.phase = tablePending
	}
	if _, err := m.step(ctx); err != nil {
		return err
	}
	if err := disableEach(ctx, m.run, triggers); err != nil {
		return err
	}
	m.setTriggers(triggers)
	// Capture starts before the first row is read: every change after this
	// point is in the journal.
	captureStart := time.Now()
	head, err := installCapture(ctx, m.src, m.tables, m.o.AfterCaptureArmed)
	if err != nil {
		return fmt.Errorf("store: record changes during the move: %w", err)
	}
	m.log.Info("database move: SQLite records its changes", "tables", len(m.tables), "took", time.Since(captureStart).Round(time.Millisecond))
	m.phase, m.applied = movePhaseCopy, head
	if _, err := m.tx().ExecContext(ctx, `INSERT INTO `+moveStateTable+`(id, phase, applied, migrations) VALUES (1, ?, ?, ?)`, m.phase, head, string(migrations)); err != nil {
		return err
	}
	_, err = m.step(ctx)
	return err
}

func (m *OnlineMove) setTriggers(triggers []suspendedTrigger) {
	m.triggers = triggers
	live, _ := m.splitTriggers()
	var reasons []string
	for _, t := range live {
		var copied, other []string
		for w := range t.writes {
			if m.byName[w] != nil {
				copied = append(copied, w)
			} else {
				other = append(other, w)
			}
		}
		if len(copied) > 0 {
			slices.Sort(copied)
			slices.Sort(other)
			why := "on " + t.table
			if m.byName[t.table] != nil {
				why += ", also writes " + strings.Join(other, ",")
			}
			reasons = append(reasons, t.name+" ("+why+") writes "+strings.Join(copied, ","))
		}
		for w := range t.writes {
			if mt := m.byName[w]; mt != nil {
				// After the finish PostgreSQL's own triggers maintain it,
				// and they need not agree row for row with SQLite's (which
				// may run later, as commit-time work).
				mt.triggerWritten, mt.owned = true, true
			}
		}
	}
	if len(reasons) > 0 {
		m.log.Info("database move: PostgreSQL triggers that stay on from the ending keep these copied tables", "triggers", strings.Join(reasons, "; "))
	}
}

// splitTriggers parts the target's suspended triggers into those the
// finish turns back on and those the cutover does. Until the cutover,
// PostgreSQL's triggers are needed only for tables the copy does not carry:
// nothing else keeps those current. A trigger on a copied table that
// writes nothing but copied tables would compute again, in its own order,
// rows SQLite's triggers already wrote and the journal brings over (Xtream
// ids numbered from PostgreSQL's counter, say, where clients hold SQLite's
// numbers). It stays off until the cutover, and the tables it writes stay
// plain copies, checked row for row.
func (m *OnlineMove) splitTriggers() (live, atCutover []suspendedTrigger) {
	for _, t := range m.triggers {
		copiedOnly := len(t.writes) > 0 && m.byName[t.table] != nil
		for w := range t.writes {
			if m.byName[w] == nil {
				copiedOnly = false
				break
			}
		}
		if copiedOnly {
			atCutover = append(atCutover, t)
		} else {
			live = append(live, t)
		}
	}
	return live, atCutover
}

// loadTriggers rebuilds the suspended trigger list a resumed move recorded.
func (m *OnlineMove) loadTriggers(ctx context.Context, recorded []restoreStateTrigger) error {
	all, err := listPostgresTriggers(ctx, m.tx(), true)
	if err != nil {
		return err
	}
	byName := map[string]suspendedTrigger{}
	for _, t := range all {
		byName[t.table+"."+t.name] = t
	}
	out := make([]suspendedTrigger, 0, len(recorded))
	for _, r := range recorded {
		if !postgresTransferTriggers[r.Table+":"+r.Name] {
			continue
		}
		t, ok := byName[r.Table+"."+r.Name]
		if !ok {
			return fmt.Errorf("store: trigger %s on %s is gone", r.Name, r.Table)
		}
		t.enabled = r.Enabled
		out = append(out, t)
	}
	m.setTriggers(out)
	return nil
}

func (m *OnlineMove) readTableState(ctx context.Context) error {
	rows, err := m.tx().QueryContext(ctx, `SELECT name, phase, COALESCE(cursor,''), rows, verified, base_seq, cnt, sum, owned FROM `+moveTablesTable)
	if err != nil {
		return err
	}
	defer rows.Close()
	seen := 0
	for rows.Next() {
		var name, phase, cursor string
		var n, base, count, sum int64
		var verified, owned bool
		if err := rows.Scan(&name, &phase, &cursor, &n, &verified, &base, &count, &sum, &owned); err != nil {
			return err
		}
		t := m.byName[name]
		if t == nil {
			return fmt.Errorf("%w (table %s)", ErrMoveSchemaChanged, name)
		}
		t.phase, t.cursor, t.rows, t.verified, t.baseSeq, t.count, t.sum = phase, cursor, n, verified, base, count, uint64(sum)
		t.owned = t.owned || owned
		seen++
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if seen != len(m.tables) {
		return fmt.Errorf("%w (copied tables changed)", ErrMoveSchemaChanged)
	}
	return nil
}

// loadTables reads the copied tables of SQLite and how they map onto the
// target.
func (m *OnlineMove) loadTables(ctx context.Context) error {
	m.tables, m.byName = nil, map[string]*moveTable{}
	srcTables, err := listLogicalTables(ctx, m.src, SQLite, true)
	if err != nil {
		return err
	}
	ordered, err := orderedTables(ctx, m.src, SQLite, srcTables)
	if err != nil {
		return err
	}
	dstTables, err := listLogicalTables(ctx, m.tx(), Postgres, true)
	if err != nil {
		return err
	}
	if err := verifyCopyTables(ordered, dstTables); err != nil {
		return err
	}
	history := migrationHistory()
	for i, name := range ordered {
		t, err := m.describe(ctx, name, i, history)
		if err != nil {
			return err
		}
		m.tables = append(m.tables, t)
		m.byName[name] = t
	}
	return nil
}

func (m *OnlineMove) describe(ctx context.Context, name string, order int, history schemaHistory) (*moveTable, error) {
	t := &moveTable{name: name, order: order}
	rows, err := m.src.QueryContext(ctx, `SELECT name, type, pk, hidden FROM pragma_table_xinfo(?) ORDER BY cid`, name)
	if err != nil {
		return nil, err
	}
	type col struct {
		name, typ  string
		pk, hidden int
	}
	var cols []col
	for rows.Next() {
		var c col
		if err := rows.Scan(&c.name, &c.typ, &c.pk, &c.hidden); err != nil {
			rows.Close()
			return nil, err
		}
		cols = append(cols, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	tx := m.tx()
	server, err := serverColumns(ctx, tx, name)
	if err != nil {
		return nil, err
	}
	generated, err := generatedColumns(ctx, tx, Postgres, name)
	if err != nil {
		return nil, err
	}
	pkPos := map[int]int{}
	for _, c := range cols {
		if c.hidden == 2 || c.hidden == 3 {
			continue
		}
		to, ok := history.column(name, c.name, server)
		if !ok {
			return nil, fmt.Errorf("store: column %s.%s does not exist on PostgreSQL", name, c.name)
		}
		if to == "" || generated[to] {
			if c.pk > 0 {
				return nil, fmt.Errorf("%w (%s.%s is not copied)", ErrMoveNoKey, name, c.name)
			}
			continue
		}
		if c.pk > 0 {
			pkPos[c.pk] = len(t.srcCols)
		}
		t.srcCols = append(t.srcCols, c.name)
		t.dstCols = append(t.dstCols, to)
		t.srcKinds = append(t.srcKinds, columnKind(c.typ))
	}
	if len(pkPos) == 0 {
		return nil, fmt.Errorf("%w (%s)", ErrMoveNoKey, name)
	}
	for i := 1; i <= len(pkPos); i++ {
		p, ok := pkPos[i]
		if !ok {
			return nil, fmt.Errorf("%w (%s)", ErrMoveNoKey, name)
		}
		t.pk = append(t.pk, p)
		t.pkCols = append(t.pkCols, t.srcCols[p])
	}
	if t.dst, err = targetColumns(ctx, tx, Postgres, name, t.dstCols); err != nil {
		return nil, err
	}
	t.dstKinds = make([]string, len(t.dst))
	for i, c := range t.dst {
		t.dstKinds[i] = c.kind
	}
	// The target must key rows by the same columns: rows are matched by
	// them on both sides. That is its primary key, or a unique index on the
	// same columns where a long text column enters as md5(column).
	want := make([]string, len(t.pk))
	for i, p := range t.pk {
		want[i] = t.dstCols[p]
	}
	if t.hashedKey, err = postgresRowKey(ctx, tx, name, want); err != nil {
		return nil, err
	}
	t.owned = maintained(name)
	if t.uniques, err = sqliteUniqueIndexes(ctx, m.src, name); err != nil {
		return nil, err
	}
	return t, nil
}

// postgresRowKey finds how PostgreSQL keys table by the columns want: its
// primary key, or else a unique index without a predicate whose elements
// are those columns in order, each either the column or md5 of it. It
// reports which positions are hashed.
func postgresRowKey(ctx context.Context, q queryer, table string, want []string) ([]bool, error) {
	pk, err := postgresPrimaryKey(ctx, q, table)
	if err != nil {
		return nil, err
	}
	if slices.Equal(pk, want) {
		return make([]bool, len(want)), nil
	}
	rows, err := q.QueryContext(ctx, `SELECT i.indexrelid::bigint, k.n, pg_get_indexdef(i.indexrelid, k.n::int, true)
		FROM pg_index i JOIN pg_class c ON c.oid=i.indrelid
		CROSS JOIN LATERAL generate_series(1, i.indnkeyatts) AS k(n)
		WHERE i.indisunique AND i.indpred IS NULL AND i.indnkeyatts=? AND c.relname=? AND c.relnamespace=current_schema()::regnamespace
		ORDER BY 1, 2`, len(want), table)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	elements := map[int64][]string{}
	var order []int64
	for rows.Next() {
		var id int64
		var n int
		var def string
		if err := rows.Scan(&id, &n, &def); err != nil {
			return nil, err
		}
		if elements[id] == nil {
			order = append(order, id)
		}
		elements[id] = append(elements[id], strings.ToLower(strings.TrimSpace(def)))
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, id := range order {
		hashed := make([]bool, len(want))
		match := true
		for i, el := range elements[id] {
			el = strings.Trim(el, "()")
			switch {
			case el == want[i] || el == `"`+want[i]+`"`:
			case el == "md5("+want[i] || el == `md5("`+want[i]+`"`:
				hashed[i] = true
			default:
				match = false
			}
		}
		if match {
			return hashed, nil
		}
	}
	return nil, fmt.Errorf("%w (%s: SQLite key %v, PostgreSQL key %v)", ErrMoveNoKey, table, want, pk)
}

func postgresPrimaryKey(ctx context.Context, q queryer, table string) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT a.attname FROM pg_index i
		JOIN pg_class c ON c.oid=i.indrelid
		JOIN LATERAL unnest(i.indkey) WITH ORDINALITY AS k(attnum, n) ON true
		JOIN pg_attribute a ON a.attrelid=c.oid AND a.attnum=k.attnum
		WHERE i.indisprimary AND c.relname=? AND c.relnamespace=current_schema()::regnamespace
		ORDER BY k.n`, table)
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
		out = append(out, strings.ToLower(name))
	}
	return out, rows.Err()
}

// sqliteUniqueIndexes lists the columns of table's UNIQUE indexes other than
// its primary key. An index over an expression is left out: its conflicts
// cannot be found by column.
func sqliteUniqueIndexes(ctx context.Context, db *sql.DB, table string) ([][]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT name FROM pragma_index_list(?) WHERE "unique"=1 AND origin<>'pk'`, table)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out [][]string
	for _, n := range names {
		cols, err := db.QueryContext(ctx, `SELECT cid, COALESCE(name,'') FROM pragma_index_info(?) ORDER BY seqno`, n)
		if err != nil {
			return nil, err
		}
		var list []string
		expr := false
		for cols.Next() {
			var cid int
			var c string
			if err := cols.Scan(&cid, &c); err != nil {
				cols.Close()
				return nil, err
			}
			if cid < 0 {
				expr = true
			}
			list = append(list, c)
		}
		cols.Close()
		if err := cols.Err(); err != nil {
			return nil, err
		}
		if !expr && len(list) > 0 {
			out = append(out, list)
		}
	}
	return out, nil
}

// Close ends the move's sessions. The target and SQLite keep the move's
// state, so a later OpenOnlineMove resumes it; Abort removes it.
func (m *OnlineMove) Close() {
	m.releaseBackground()
	if m.builders != nil {
		m.builders.close()
		m.builders = nil
	}
	if m.run != nil {
		m.run.rollback()
		m.run.tx = nil
	}
	if m.unlock != nil {
		m.unlock()
		m.unlock = nil
	}
	if m.run != nil && m.run.conn != nil {
		_ = m.run.conn.Close()
		m.run.conn = nil
	}
	if m.pg != nil {
		_ = m.pg.Close()
		m.pg = nil
	}
}

// Abort ends a move that will not finish: SQLite stops recording changes
// and the target goes back to an empty Ether database. Both happen even if
// the other fails.
func (m *OnlineMove) Abort(ctx context.Context) error {
	ctx = context.WithoutCancel(ctx)
	m.releaseBackground()
	if m.builders != nil {
		m.builders.close()
		m.builders = nil
	}
	captureErr := RemoveMoveCapture(ctx, m.src)
	var targetErr error
	if m.run != nil && m.run.conn != nil {
		targetErr = func() error {
			m.run.rollback()
			m.run.tx = nil
			if _, err := m.run.begin(ctx); err != nil {
				return err
			}
			marked, err := restoreMarked(ctx, m.run.tx)
			if err == nil && !marked {
				marked, err = remarkSwitched(ctx, m.run.tx)
			}
			if err != nil {
				return err
			}
			if marked {
				if err := resetRestore(ctx, m.run); err != nil {
					return err
				}
			}
			if err := dropMoveTables(ctx, m.run.tx); err != nil {
				return err
			}
			_, err = m.step(ctx)
			return err
		}()
	}
	m.Close()
	return errors.Join(captureErr, targetErr)
}

// AbortOnlineMove cleans up after a move whose process stopped, or whose
// switch never reached service: SQLite's change capture, and the target
// when it can be reached, which goes back to an empty Ether database. Only
// a server running on SQLite calls it; a target ConfirmOnlineMove made
// final is left alone.
func AbortOnlineMove(ctx context.Context, source *sql.DB, targetURL string, log *slog.Logger) error {
	captureErr := RemoveMoveCapture(ctx, source)
	if targetURL == "" {
		return captureErr
	}
	pg, err := OpenPostgresMonitor(targetURL)
	if err != nil {
		return errors.Join(captureErr, err)
	}
	defer pg.Close()
	conn, err := pg.Conn(ctx)
	if err != nil {
		return errors.Join(captureErr, err)
	}
	defer conn.Close()
	run := &restoreRun{db: pg, conn: conn, split: true}
	unlock, err := run.lockRestore(ctx)
	if err != nil {
		return errors.Join(captureErr, err)
	}
	defer unlock()
	targetErr := func() error {
		defer run.rollback()
		if _, err := run.begin(ctx); err != nil {
			return err
		}
		if _, err := checkPostgresTransferTarget(ctx, run.tx); err != nil {
			return err
		}
		marked, err := restoreMarked(ctx, run.tx)
		if err == nil && !marked {
			marked, err = remarkSwitched(ctx, run.tx)
		}
		if err != nil {
			return err
		}
		if marked {
			if err := resetRestore(ctx, run); err != nil {
				return err
			}
		}
		if err := dropMoveTables(ctx, run.tx); err != nil {
			return err
		}
		_, err = run.step(ctx)
		return err
	}()
	return errors.Join(captureErr, targetErr)
}

// Run copies, finishes and verifies, replaying changes as it goes, and
// returns once the move can cut over: every table copied and verified, and
// at most CutoverLag journal entries and CutoverRecheck keys left. It can be
// called again to catch up before a cutover. The final handoff holds SQLite's
// background writers until the cutover, Abort or Close. A move that cannot
// catch up may take the hold earlier (stalled).
func (m *OnlineMove) Run(ctx context.Context) (err error) {
	defer func() {
		if err != nil {
			m.releaseBackground()
		}
	}()
	if m.phase == movePhaseCopy {
		if err := m.copyAll(ctx); err != nil {
			return err
		}
		// The tables the finish hands to hooks and triggers are checked
		// now, while they are still plain copies: PostgreSQL's triggers
		// are off until the finish.
		if err := m.verifyAll(ctx, func(t *moveTable) bool { return t.owned }); err != nil {
			return err
		}
	}
	if m.phase == movePhaseCopy || m.phase == movePhaseFinishing {
		if err := m.finish(ctx); err != nil {
			return err
		}
	}
	if err := m.verifyAll(ctx, nil); err != nil {
		return err
	}
	best, flat := 0, 0
	for {
		lag, err := m.catchUp(ctx)
		if err != nil {
			return err
		}
		recheck, err := m.recheckSize(ctx)
		if err != nil {
			return err
		}
		if recheck <= m.o.CutoverRecheck {
			if m.releaseHold == nil {
				m.releaseHold = HoldBackgroundWriters(ctx, m.src)
				continue
			}
			m.waiting = false
			m.progress(OnlineMoveProgress{Stage: "verify", Tables: len(m.tables), Total: len(m.tables), Lag: lag})
			return nil
		}
		// Check replayed keys in chunks while still serving. A later replay
		// queues any new changes to these keys again.
		cleared, err := m.recheckWhileServing(ctx)
		if err != nil {
			return err
		}
		if cleared == 0 {
			if lag, err = m.lag(ctx); err != nil {
				return err
			}
			if lag == 0 {
				return fmt.Errorf("%w: could not verify changed rows: %s", ErrMoveDiverged, m.refusedSummary(ctx))
			}
		}
		if best == 0 || recheck < best {
			best, flat = recheck, 0
		} else if flat++; flat >= moveStallRounds {
			best, flat = recheck, 0
			m.stalled(ctx, lag, "changed keys "+strconv.Itoa(recheck))
		}
	}
}

// catchUp replays until at most CutoverLag entries are left, and returns
// how many are. A backlog that stops shrinking calls stalled, so the loop
// always ends: held background writers stop adding to it.
func (m *OnlineMove) catchUp(ctx context.Context) (int64, error) {
	for {
		n, err := m.replay(ctx, m.o.ReplayRows)
		if err != nil {
			return 0, err
		}
		lag, err := m.lag(ctx)
		if err != nil {
			return 0, err
		}
		if lag <= int64(m.o.CutoverLag) || n == 0 {
			return lag, nil
		}
		m.watchBacklog(ctx, lag, true, m.o.CutoverLag, "backlog")
	}
}

// lag is how many journal entries are not replayed yet. The journal's seq
// runs without gaps, so the last seq tells it without counting rows.
func (m *OnlineMove) lag(ctx context.Context) (int64, error) {
	var head int64
	err := m.src.QueryRowContext(ctx, `SELECT COALESCE(MAX(seq), 0) FROM `+moveJournal).Scan(&head)
	return max(head-m.applied, 0), err
}

func (m *OnlineMove) recheckSize(ctx context.Context) (int, error) {
	var n int
	err := m.tx().QueryRowContext(ctx, `SELECT COUNT(*) FROM `+moveKeysTable+` WHERE kind='recheck'`).Scan(&n)
	return n, err
}

// finish runs the restore's ending over the copied tables: the restore
// hooks, the triggers back on (replaying the ones that build tables the copy
// does not carry), identities moved past the copied ids.
func (m *OnlineMove) finish(ctx context.Context) error {
	if m.builders != nil {
		if err := m.builders.wait(); err != nil {
			return err
		}
		m.builders.close()
		m.builders = nil
	}
	if _, err := m.replay(ctx, 0); err != nil {
		return err
	}
	tx := m.tx()
	// Indexes a resumed copy set aside before its restart.
	if err := rebuildRecordedIndexes(ctx, tx); err != nil {
		return err
	}
	if m.phase != movePhaseFinishing {
		if err := m.setPhase(ctx, movePhaseFinishing); err != nil {
			return err
		}
	}
	start := time.Now()
	// The trigger replays and the hooks plan their set-based rebuilds
	// against the copied tables: collect their statistics first, as a
	// logical restore does after each table's load.
	if !m.run.finished("analyze") {
		for _, t := range m.tables {
			if _, err := m.tx().ExecContext(ctx, "ANALYZE "+quoteIdent(t.name)); err != nil {
				return fmt.Errorf("analyze %s: %w", t.name, err)
			}
			if (t.order+1)%restoreStepTables == 0 {
				if _, err := m.step(ctx); err != nil {
					return err
				}
			}
		}
		if err := m.run.markFinished(ctx, "analyze"); err != nil {
			return err
		}
		if _, err := m.step(ctx); err != nil {
			return err
		}
	}
	rctx := context.WithValue(withRestoreDialect(ctx, Postgres), restoreMigrationsKey{}, m.versions)
	rctx = context.WithValue(rctx, restoreSourceDialectKey{}, SQLite)
	rctx = context.WithValue(rctx, restoreSessionKey{}, m.run)
	// From here the hooks and trigger replays write. A copied table they
	// write is theirs from now on (moveTable.owned), recorded with the
	// write itself. The replay above commits first: its writes are copies.
	if _, err := m.step(ctx); err != nil {
		return err
	}
	if err := m.ownedBaseline(ctx, m.tx()); err != nil {
		return err
	}
	m.run.afterBegin, m.run.beforeCommit = m.ownedBaseline, m.recordOwned
	defer func() { m.run.afterBegin, m.run.beforeCommit = nil, nil }()
	after, err := beginRestoreHooks(rctx, m.tx(), false)
	if err != nil {
		return err
	}
	restored := map[string]bool{}
	for _, t := range m.tables {
		restored[t.name] = true
	}
	live, _ := m.splitTriggers()
	if err := resumeTriggers(ctx, m.run, Postgres, live, restored); err != nil {
		return err
	}
	if err := resetIdentities(ctx, m.tx()); err != nil {
		return err
	}
	if _, err := m.step(ctx); err != nil {
		return err
	}
	// Hooks suspend and resume the live triggers around their rebuilds;
	// the ones the cutover turns on stay off.
	rctx = context.WithValue(rctx, restoreTriggersKey{}, live)
	rctx = context.WithValue(rctx, restoreRunKey{}, m.run)
	rctx = context.WithValue(rctx, restoreTablesKey{}, restored)
	if err := after(rctx, m.run); err != nil {
		return err
	}
	// The tables the hooks and replays built.
	if err := m.analyzeLocal(ctx); err != nil {
		return err
	}
	// Owned tables were checked as copies before the ending. Establish
	// their report baselines again after the hooks and trigger replays.
	var owned []string
	for _, t := range m.tables {
		if t.owned && t.verified {
			owned = append(owned, t.name)
		}
	}
	if len(owned) > 0 {
		if _, err := m.tx().ExecContext(ctx, `UPDATE `+moveTablesTable+` SET verified=false WHERE name IN (`+Placeholders(len(owned))+`)`, anyStrings(owned)...); err != nil {
			return err
		}
	}
	if err := m.setPhase(ctx, movePhaseReady); err != nil {
		return err
	}
	for _, name := range owned {
		m.byName[name].verified = false
	}
	m.log.Info("database move: copy finished", "took", time.Since(start).Round(time.Millisecond))
	return nil
}

// tableWrites is the row changes this backend counts per table, from
// PostgreSQL's per-transaction statistics. Those hold the backend's pending
// counts, which can include earlier transactions not yet flushed to the
// shared statistics, so a transaction's own writes are the growth from its
// start (ownedBaseline) to its commit (recordOwned).
func tableWrites(ctx context.Context, tx *sql.Tx) (map[string]int64, error) {
	rows, err := tx.QueryContext(ctx, `SELECT relname, n_tup_ins+n_tup_upd+n_tup_del FROM pg_stat_xact_user_tables
		WHERE schemaname=current_schema() AND n_tup_ins+n_tup_upd+n_tup_del>0`)
	if err != nil {
		return nil, err
	}
	out := map[string]int64{}
	err = scanRows(rows, 2, func(v []any) error {
		n, _ := v[1].(int64)
		out[asString(v[0])] = n
		return nil
	})
	return out, err
}

// ownedBaseline records the counts tableWrites reports as tx begins.
func (m *OnlineMove) ownedBaseline(ctx context.Context, tx *sql.Tx) error {
	var err error
	m.writesAtBegin, err = tableWrites(ctx, tx)
	return err
}

// recordOwned marks the copied tables tx wrote as owned, in tx. PostgreSQL
// counts a transaction's row changes per table, triggers' included.
func (m *OnlineMove) recordOwned(ctx context.Context, tx *sql.Tx) error {
	now, err := tableWrites(ctx, tx)
	if err != nil {
		return err
	}
	var wrote []string
	for name, n := range now {
		if t := m.byName[name]; t != nil && !t.owned && n > m.writesAtBegin[name] {
			wrote = append(wrote, t.name)
		}
	}
	if len(wrote) == 0 {
		return nil
	}
	slices.Sort(wrote)
	if _, err := tx.ExecContext(ctx, `UPDATE `+moveTablesTable+` SET owned=true WHERE name IN (`+Placeholders(len(wrote))+`)`, anyStrings(wrote)...); err != nil {
		return err
	}
	for _, name := range wrote {
		m.byName[name].owned = true
	}
	m.log.Info("database move: the ending wrote copied tables; they are checked no further", "tables", strings.Join(wrote, ","))
	return nil
}

// analyzeLocal collects statistics for the tables the copy does not carry,
// which the restore hooks and trigger replays filled.
func (m *OnlineMove) analyzeLocal(ctx context.Context) error {
	rows, err := m.tx().QueryContext(ctx, `SELECT table_name FROM information_schema.tables
		WHERE table_schema=current_schema() AND table_type='BASE TABLE' ORDER BY table_name`)
	if err != nil {
		return err
	}
	var local []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		if m.byName[name] == nil {
			local = append(local, name)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for i, name := range local {
		if _, err := m.tx().ExecContext(ctx, "ANALYZE "+quoteIdent(name)); err != nil {
			return fmt.Errorf("analyze %s: %w", name, err)
		}
		if (i+1)%restoreStepTables == 0 {
			if _, err := m.step(ctx); err != nil {
				return err
			}
		}
	}
	_, err = m.step(ctx)
	return err
}

func (m *OnlineMove) setPhase(ctx context.Context, phase string) error {
	if _, err := m.tx().ExecContext(ctx, `UPDATE `+moveStateTable+` SET phase=? WHERE id=1`, phase); err != nil {
		return err
	}
	if _, err := m.step(ctx); err != nil {
		return err
	}
	m.phase = phase
	return nil
}

func anyStrings(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}
