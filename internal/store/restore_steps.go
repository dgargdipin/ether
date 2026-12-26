package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
)

// A logical restore into PostgreSQL commits in steps: one transaction per
// table, per derived-state rebuild and per restore hook. A single
// transaction over the whole schema holds a lock on every table and index
// it touches until commit, thousands of them, beyond the server's default
// lock table (max_locks_per_transaction 64 × max_connections 100), so a
// large restore failed with "out of shared memory".
//
// The steps never leave a database that looks usable. The first step
// records the restore in logical_restore_state together with the target's
// pre-restore rows (migration seeds) and the triggers it suspends; the last
// step deletes that record in the same transaction that writes the import
// receipt. Until then:
//   - the server refuses to start on the database (RestoreUnfinished);
//   - a later restore into it, such as the next start retrying a backup
//     import, first returns it to its pre-restore state (resetRestore).
//
// A restore that returns an error after its first step resets the target
// at once (undoFailedRestore), so a damaged dump or a backup this server
// cannot read leaves the database as it was, as a single transaction did.
// Only a crash or a lost connection leaves the record behind.
//
// The reset replays rows recorded under the schema the restore began with.
// The record keeps the applied migrations; when Ether was updated since,
// the reset is refused (ErrRestoreSchemaChanged) rather than replayed into
// a different schema.
//
// What excludes other writers: the schema's restore lock (lockRestore)
// serializes restores and resets; the record stops every server start on
// the database, and startup holds its maintenance gate while it restores;
// a move's target is a new database. The table locks a single transaction
// held from the emptiness check to commit are gone: on PostgreSQL they were
// the lock-table exhaustion this design avoids. Restore hooks that must
// exclude a live writer for the whole restore hold its advisory lock for
// the session (LockRestoreKey).
//
// SQLite restores keep one transaction; its single writer has no lock table.

const (
	logicalRestoreState = "logical_restore_state"
	// restoreLockKey serializes restores into one schema across sessions.
	restoreLockKey int32 = 0x45745273
	// restoreStepTables bounds the tables one step of a schema-wide
	// operation (emptiness check, reset, trigger changes) locks.
	restoreStepTables = 40
)

func init() {
	RegisterLocalTable(logicalRestoreState)
}

// ErrRestoreUnfinished means a PostgreSQL database holds a logical restore
// that stopped before it finished.
var ErrRestoreUnfinished = errors.New("store: an earlier restore into this database did not finish; restore the backup again, or use a new, empty database")

// ErrRestoreSchemaChanged means a PostgreSQL database holds a logical
// restore that stopped before Ether was updated: its database updates ran
// on the partly restored tables, and the rows recorded to undo the restore
// no longer fit them. Only a new, empty database can take the backup.
var ErrRestoreSchemaChanged = errors.New("store: Ether was updated after this restore stopped; restore the backup into a new, empty database")

// CheckRestoreFinished returns ErrRestoreUnfinished when db holds a logical
// restore that stopped part way, or ErrRestoreSchemaChanged when Ether was
// also updated since. The server must not run on such a database: restore
// the backup again (or copy the database again) to finish it, or use a
// new, empty database.
func CheckRestoreFinished(ctx context.Context, db *sql.DB) error {
	if DialectOf(db) != Postgres {
		return nil
	}
	marked, err := restoreMarked(ctx, db)
	if err != nil || !marked {
		return err
	}
	state, err := readRestoreState(ctx, db)
	if err != nil {
		return err
	}
	if err := state.sameSchema(ctx, db); err != nil {
		return err
	}
	return ErrRestoreUnfinished
}

func restoreMarked(ctx context.Context, q queryer) (bool, error) {
	var marked bool
	err := q.QueryRowContext(ctx, `SELECT to_regclass(quote_ident(current_schema())||'.`+logicalRestoreState+`') IS NOT NULL`).Scan(&marked)
	if err != nil || !marked {
		return false, err
	}
	err = q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+logicalRestoreState+`)`).Scan(&marked)
	return marked, err
}

// restoreRun is a logical restore's current transaction. On PostgreSQL it
// lives on one session (temporary tables and session settings persist
// across steps) and step commits it and begins the next.
type restoreRun struct {
	db    *sql.DB
	conn  *sql.Conn
	tx    *sql.Tx
	split bool
	// builders builds the loaded tables' indexes on other sessions
	// (restore_indexes.go); nil builds them in the restore's own step.
	builders *indexBuilders
	// pendingIndexes are set aside by the running restore hook.
	pendingIndexes []deferredIndex
	// checkpoint, when set, makes the restore's ending resumable: an
	// online move records each finished step (a trigger replay, a restore
	// hook) in the step's own transaction and skips it after a restart.
	checkpoint *finishCheckpoint
	// beforeCommit, when set, runs in each step's transaction just before
	// it commits (an online move records the copied tables its ending
	// wrote).
	beforeCommit func(context.Context, *sql.Tx) error
	// afterBegin, when set, runs first in each step's new transaction.
	afterBegin func(context.Context, *sql.Tx) error
	// lasting begins each transaction free of the caller's cancellation:
	// the online move's transaction outlives the server that ran its copy
	// and is ended by Cutover, Abort or Close, not by that server stopping.
	lasting bool
}

// finishCheckpoint is the set of finished ending steps and how to record one.
type finishCheckpoint struct {
	done map[string]bool
	mark func(ctx context.Context, tx *sql.Tx, step string) error
}

// finished reports whether step already ran.
func (r *restoreRun) finished(step string) bool {
	return r.checkpoint != nil && r.checkpoint.done[step]
}

// markFinished records step in the transaction that did its work, so the
// two commit together.
func (r *restoreRun) markFinished(ctx context.Context, step string) error {
	if r.checkpoint == nil {
		return nil
	}
	if err := r.checkpoint.mark(ctx, r.tx, step); err != nil {
		return err
	}
	r.checkpoint.done[step] = true
	return nil
}

func (r *restoreRun) begin(ctx context.Context) (*sql.Tx, error) {
	var err error
	if r.lasting {
		ctx = context.WithoutCancel(ctx)
	}
	if r.conn != nil {
		r.tx, err = r.conn.BeginTx(ctx, nil)
	} else {
		r.tx, err = r.db.BeginTx(ctx, nil)
	}
	if err == nil && r.afterBegin != nil {
		err = r.afterBegin(ctx, r.tx)
	}
	return r.tx, err
}

// step commits the work so far on PostgreSQL and begins the next
// transaction. On SQLite the restore stays in one transaction.
func (r *restoreRun) step(ctx context.Context) (*sql.Tx, error) {
	if !r.split {
		return r.tx, nil
	}
	tx := r.tx
	if r.beforeCommit != nil {
		if err := r.beforeCommit(ctx, tx); err != nil {
			return nil, err
		}
	}
	r.tx = nil
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return r.begin(ctx)
}

func (r *restoreRun) rollback() {
	if r.tx != nil {
		_ = r.tx.Rollback()
	}
}

// lockRestore takes the schema's restore lock on the run's session.
func (r *restoreRun) lockRestore(ctx context.Context) (func(), error) {
	var acquired bool
	if err := r.conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(?, hashtext(current_schema()))`, restoreLockKey).Scan(&acquired); err != nil {
		return nil, err
	}
	if !acquired {
		return nil, errors.New("store: another restore into this database is running")
	}
	return func() {
		// This releases the locks restore hooks held for the whole restore
		// (LockRestoreKey) too. A session whose unlock fails is discarded,
		// which drops its locks.
		if _, err := r.conn.ExecContext(context.WithoutCancel(ctx), `SELECT pg_advisory_unlock_all()`); err != nil {
			_ = r.conn.Raw(func(any) error { return driver.ErrBadConn })
		}
	}, nil
}

// restoreCrashForTest leaves a failed restore's record behind, as a crash
// would (SimulateRestoreCrash).
var restoreCrashForTest atomic.Bool

type restoreSessionKey struct{}

// LockRestoreKey is LockKey for a restore hook that must exclude key's other
// holders for the whole restore. A PostgreSQL restore commits in steps,
// which ends a transaction lock at the first commit, so there it holds the
// lock on the restore's session until the restore ends.
func LockRestoreKey(ctx context.Context, d Dialect, tx *sql.Tx, key string) error {
	if run, _ := ctx.Value(restoreSessionKey{}).(*restoreRun); run != nil && run.split && d == Postgres && tx == run.tx {
		_, err := tx.ExecContext(ctx, `SELECT pg_advisory_lock(CAST(? AS BIGINT))`, lockHash(key))
		return err
	}
	return LockKey(ctx, d, tx, key)
}

// undoFailedRestore resets a target whose restore returned cause after
// its first step committed, on a new transaction: an error that is not a
// crash leaves the database as it was before the restore. The restore's
// lock is still held. If the reset cannot run, the record stays and the
// next restore into the database resets it.
func undoFailedRestore(ctx context.Context, run *restoreRun, cause error) error {
	if restoreCrashForTest.Load() {
		return cause
	}
	ctx = context.WithoutCancel(ctx)
	run.rollback()
	run.tx = nil
	run.pendingIndexes = nil
	run.builders = nil // closed by now; the reset builds on this session
	err := func() error {
		if _, err := run.begin(ctx); err != nil {
			return err
		}
		marked, err := restoreMarked(ctx, run.tx)
		if err != nil || !marked {
			return err // !marked: the final commit went through after all
		}
		return resetRestore(ctx, run)
	}()
	if err != nil {
		return fmt.Errorf("%w (the database still holds the unfinished restore: %v)", cause, err)
	}
	return cause
}

// restoreState is what a reset needs to return the target to its state
// before the restore began.
type restoreState struct {
	// Migrations are the target's applied migrations ("component/version")
	// when the restore began: the schema the seeds were recorded under.
	Migrations []string              `json:"migrations"`
	Triggers   []restoreStateTrigger `json:"triggers"`
	Seeds      []restoreSeed         `json:"seeds"`
}

func readRestoreState(ctx context.Context, q queryer) (restoreState, error) {
	var raw string
	var state restoreState
	if err := q.QueryRowContext(ctx, `SELECT state FROM `+logicalRestoreState+` WHERE id=1`).Scan(&raw); err != nil {
		return state, fmt.Errorf("read unfinished restore: %w", err)
	}
	if err := json.Unmarshal([]byte(raw), &state); err != nil {
		return state, fmt.Errorf("read unfinished restore: %w", err)
	}
	return state, nil
}

// sameSchema returns ErrRestoreSchemaChanged unless the database's applied
// migrations are those the restore began with.
func (s restoreState) sameSchema(ctx context.Context, q queryer) error {
	now, err := migrationList(ctx, q)
	if err != nil {
		return err
	}
	if !slices.Equal(now, s.Migrations) {
		return ErrRestoreSchemaChanged
	}
	return nil
}

// migrationList is every applied migration as "component/version", sorted.
func migrationList(ctx context.Context, q queryer) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT component, version FROM schema_migrations`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var c string
		var v int
		if err := rows.Scan(&c, &v); err != nil {
			return nil, err
		}
		out = append(out, c+"/"+strconv.Itoa(v))
	}
	slices.Sort(out)
	return out, rows.Err()
}

type restoreStateTrigger struct {
	Table     string `json:"table"`
	Qualified string `json:"qualified"`
	Name      string `json:"name"`
	Enabled   string `json:"enabled"`
}

type restoreSeed struct {
	Table string          `json:"table"`
	Rows  json.RawMessage `json:"rows"`
}

func stateTriggers(triggers []suspendedTrigger) []restoreStateTrigger {
	out := make([]restoreStateTrigger, len(triggers))
	for i, t := range triggers {
		out[i] = restoreStateTrigger{Table: t.table, Qualified: t.qualified, Name: t.name, Enabled: t.enabled}
	}
	return out
}

func (t restoreStateTrigger) trigger() suspendedTrigger {
	return suspendedTrigger{table: t.Table, name: t.Name, qualified: t.Qualified, enabled: t.Enabled}
}

// schemaTables lists Ether's existing tables in the target schema.
func schemaTables(ctx context.Context, q queryer) ([]string, error) {
	rows, err := q.QueryContext(ctx, `SELECT c.relname FROM pg_class c
		WHERE c.relnamespace=current_schema()::regnamespace AND c.relkind='r' AND NOT c.relispartition
		AND NOT EXISTS (SELECT 1 FROM pg_depend d WHERE d.classid='pg_class'::regclass AND d.objid=c.oid
			AND d.refclassid='pg_extension'::regclass AND d.deptype='e')
		ORDER BY c.relname`)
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
		if (name != "schema_migrations" && postgresTransferTables[name]) || name == logicalImportReceipts {
			out = append(out, name)
		}
	}
	return out, rows.Err()
}

// CountPostgresTransferTables counts Ether's tables when checking a setup
// destination. Tables belonging to other applications or extensions do not
// make the destination nonempty.
func CountPostgresTransferTables(ctx context.Context, db *sql.DB) (int, error) {
	tables, err := schemaTables(ctx, db)
	return len(tables), err
}

// Each foreign-key component has to be truncated together. Packing
// independent components keeps the usual transaction's lock count bounded.
func restoreTableBatches(ctx context.Context, q queryer, tables []string) ([][]string, error) {
	parent := make(map[string]string, len(tables))
	for _, table := range tables {
		parent[table] = table
	}
	root := func(table string) string {
		for parent[table] != table {
			table = parent[table]
		}
		return table
	}
	rows, err := q.QueryContext(ctx, `SELECT c.relname,p.relname
		FROM pg_constraint f JOIN pg_class c ON c.oid=f.conrelid JOIN pg_class p ON p.oid=f.confrelid
		WHERE f.contype='f' AND c.relnamespace=current_schema()::regnamespace AND p.relnamespace=c.relnamespace`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var child, referenced string
		if err := rows.Scan(&child, &referenced); err != nil {
			return nil, err
		}
		if parent[child] != "" && parent[referenced] != "" {
			parent[root(child)] = root(referenced)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	groups := map[string][]string{}
	for _, table := range tables {
		key := root(table)
		groups[key] = append(groups[key], table)
	}
	var batches [][]string
	var batch []string
	for _, table := range tables {
		group := groups[table]
		if len(group) == 0 {
			continue
		}
		if len(batch) > 0 && len(batch)+len(group) > restoreStepTables {
			batches = append(batches, batch)
			batch = nil
		}
		batch = append(batch, group...)
	}
	if len(batch) != 0 {
		batches = append(batches, batch)
	}
	return batches, nil
}

// occupiedTables returns the tables that hold at least one row, a few
// tables per step so the read does not lock the whole schema at once.
func occupiedTables(ctx context.Context, run *restoreRun, tables []string) ([]string, error) {
	var out []string
	for i, table := range tables {
		var any bool
		if err := run.tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+quoteIdent(table)+`)`).Scan(&any); err != nil {
			return nil, err
		}
		if any {
			out = append(out, table)
		}
		if (i+1)%restoreStepTables == 0 {
			if _, err := run.step(ctx); err != nil {
				return nil, err
			}
		}
	}
	return out, nil
}

// snapshotRows records the rows of the occupied tables (migration seeds and
// their derived rows), parents first, before the restore writes anything.
func snapshotRows(ctx context.Context, tx *sql.Tx, occupied []string) ([]restoreSeed, error) {
	ordered, err := orderedTables(ctx, tx, Postgres, occupied)
	if err != nil {
		return nil, err
	}
	seeds := make([]restoreSeed, 0, len(ordered))
	for _, table := range ordered {
		var rows string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(json_agg(x),'[]')::text FROM `+quoteIdent(table)+` x`).Scan(&rows); err != nil {
			return nil, fmt.Errorf("record %s before restore: %w", table, err)
		}
		seeds = append(seeds, restoreSeed{Table: table, Rows: json.RawMessage(rows)})
	}
	return seeds, nil
}

// markRestore records the restore with the target's earlier rows and the
// triggers it is about to suspend.
func markRestore(ctx context.Context, tx *sql.Tx, seeds []restoreSeed, triggers []suspendedTrigger) error {
	migrations, err := migrationList(ctx, tx)
	if err != nil {
		return err
	}
	state := restoreState{Migrations: migrations, Seeds: seeds, Triggers: stateTriggers(triggers)}
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+logicalRestoreState+` (id INTEGER PRIMARY KEY CHECK (id=1), state TEXT NOT NULL);
		CREATE TABLE IF NOT EXISTS `+logicalRestoreIndexes+` (name TEXT PRIMARY KEY, definition TEXT NOT NULL)`); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `INSERT INTO `+logicalRestoreState+`(id,state) VALUES (1,?)`, string(data))
	return err
}

// disableEach turns the suspended triggers off, a few tables per step.
func disableEach(ctx context.Context, run *restoreRun, triggers []suspendedTrigger) error {
	return setRestoreTriggers(ctx, run, stateTriggers(triggers), func(t suspendedTrigger, tx *sql.Tx) error {
		return t.disablePostgres(ctx, tx)
	})
}

// finishRestore ends the restore in its last transaction.
func finishRestore(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM `+logicalRestoreState)
	return err
}

// resetRestore returns a database holding an unfinished restore to its
// state before that restore: every table emptied, the recorded rows put
// back with triggers off (they are the complete earlier state, derived rows
// included), any index it set aside built again, then the recorded triggers
// re-enabled as they were. It refuses a database Ether's updates changed
// since the restore began (ErrRestoreSchemaChanged): the recorded rows,
// triggers and indexes belong to the earlier schema.
func resetRestore(ctx context.Context, run *restoreRun) error {
	schema, err := checkPostgresTransferTarget(ctx, run.tx)
	if err != nil {
		return err
	}
	state, err := readRestoreState(ctx, run.tx)
	if err != nil {
		return err
	}
	if err := state.sameSchema(ctx, run.tx); err != nil {
		return err
	}
	if err := dropMoveAccounting(ctx, run.tx); err != nil {
		return err
	}
	WorkProgress(ctx, "restore_reset", 0, 0)
	// The earlier attempt may have stopped with any of its triggers off or
	// back on. Turn them all off while the rows go back.
	if err := setRestoreTriggers(ctx, run, state.Triggers, func(t suspendedTrigger, tx *sql.Tx) error {
		return t.disablePostgres(ctx, tx)
	}); err != nil {
		return err
	}
	tables, err := schemaTables(ctx, run.tx)
	if err != nil {
		return err
	}
	batches, err := restoreTableBatches(ctx, run.tx, tables)
	if err != nil {
		return err
	}
	for _, batch := range batches {
		names := make([]string, 0, len(batch))
		for _, table := range batch {
			names = append(names, "ONLY "+postgresTransferName(schema, table))
		}
		if _, err := run.tx.ExecContext(ctx, `TRUNCATE `+strings.Join(names, ",")+` RESTRICT`); err != nil {
			return fmt.Errorf("clear unfinished restore: %w", restrictPostgresTransfer(err, batch[0]))
		}
		if _, err := run.step(ctx); err != nil {
			return err
		}
	}
	for _, seed := range state.Seeds {
		if !slices.Contains(tables, seed.Table) {
			continue
		}
		generated, err := generatedColumns(ctx, run.tx, Postgres, seed.Table)
		if err != nil {
			return err
		}
		server, err := serverColumnNames(ctx, run.tx, seed.Table)
		if err != nil {
			return err
		}
		cols := make([]string, 0, len(server))
		for _, c := range server {
			if !generated[c] {
				cols = append(cols, quoteIdent(c))
			}
		}
		list := strings.Join(cols, ",")
		table := postgresTransferName(schema, seed.Table)
		if _, err := run.tx.ExecContext(ctx, `INSERT INTO `+table+`(`+list+`) OVERRIDING SYSTEM VALUE
			SELECT `+list+` FROM json_populate_recordset(NULL::`+table+`, CAST(? AS json))`, string(seed.Rows)); err != nil {
			return fmt.Errorf("put back %s: %w", seed.Table, err)
		}
	}
	if _, err := run.step(ctx); err != nil {
		return err
	}
	// Indexes the earlier attempt set aside and never built.
	if err := rebuildRecordedIndexes(ctx, run.tx); err != nil {
		return err
	}
	if _, err := run.step(ctx); err != nil {
		return err
	}
	if err := setRestoreTriggers(ctx, run, state.Triggers, func(t suspendedTrigger, tx *sql.Tx) error {
		return t.resume(ctx, tx, Postgres)
	}); err != nil {
		return err
	}
	if err := finishRestore(ctx, run.tx); err != nil {
		return err
	}
	_, err = run.step(ctx)
	return err
}

// setRestoreTriggers applies change to each trigger, committing after every
// few tables.
func setRestoreTriggers(ctx context.Context, run *restoreRun, triggers []restoreStateTrigger, change func(suspendedTrigger, *sql.Tx) error) error {
	schema, err := postgresTransferSchema(ctx, run.tx)
	if err != nil {
		return err
	}
	tables := 0
	last := ""
	for _, t := range triggers {
		if !postgresTransferTriggers[t.Table+":"+t.Name] {
			continue
		}
		t.Qualified = postgresTransferName(schema, t.Table)
		if t.Table != last {
			last = t.Table
			if tables++; tables%restoreStepTables == 0 {
				if _, err := run.step(ctx); err != nil {
					return err
				}
			}
		}
		if err := change(t.trigger(), run.tx); err != nil {
			return err
		}
	}
	_, err = run.step(ctx)
	return err
}

func serverColumnNames(ctx context.Context, tx *sql.Tx, table string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT * FROM `+quoteIdent(table)+` WHERE 1=0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return rows.Columns()
}

// EmptyEtherSchema reports whether db's schema holds an Ether database with
// no data of its own: migrated, with rows only in the tables Ether's
// updates seed, or holding a restore that stopped part way, which the next
// restore undoes before it checks the same. A copy that fails leaves its
// target like this, so moving to PostgreSQL can be retried on it.
func EmptyEtherSchema(ctx context.Context, db *sql.DB) (bool, error) {
	if DialectOf(db) != Postgres {
		return false, nil
	}
	var migrated bool
	if err := db.QueryRowContext(ctx, `SELECT to_regclass(quote_ident(current_schema())||'.schema_migrations') IS NOT NULL`).Scan(&migrated); err != nil || !migrated {
		return false, err
	}
	if marked, err := restoreMarked(ctx, db); err != nil || marked {
		return marked, err
	}
	tables, err := listLogicalTables(ctx, db, Postgres, true)
	if err != nil {
		return false, err
	}
	seeded := seededTables()
	for _, table := range tables {
		if seeded[table] {
			continue
		}
		var rows bool
		if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM `+quoteIdent(table)+`)`).Scan(&rows); err != nil || rows {
			return false, err
		}
	}
	return true, nil
}
