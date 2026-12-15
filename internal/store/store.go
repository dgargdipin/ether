// Package store opens Ether's database and applies each component's
// migrations. Components own their tables: they register migrations under
// their own name (table names prefixed with it) and receive *sql.DB.
//
//	func init() {
//		store.Register("catalog", 1, `CREATE TABLE catalog_titles (...)`)
//	}
//
// A standalone server uses SQLite in its data directory. A clustered node
// uses an owner-supplied PostgreSQL database; component SQL is written once
// with `?` placeholders (rebound to $n by the "ether-pgx" driver) and
// migrations are translated from SQLite DDL (see TranslateDDL). DialectOf
// tells a component which engine it is talking to for the few constructs
// that differ.
package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/atomicfile"
	"github.com/braedonsaunders/ether/internal/datafs"
	"github.com/braedonsaunders/ether/internal/dburl"
	"github.com/braedonsaunders/ether/internal/debuggate"

	_ "modernc.org/sqlite"
)

type migration struct {
	component   string
	version     int
	sql         string
	registered  bool
	overrides   map[Dialect]string
	sqliteApply func(context.Context, *sql.Tx) error
	pgApply     func(context.Context, *sql.Tx) error
}

var (
	regMu        sync.Mutex
	migrations   []migration
	dependencies = map[string]map[string]bool{}
)

// RegisterAfter declares component-level migration dependencies. Every
// migration of a dependency is applied before any migration of component.
// Unrelated components retain their alphabetical order. Dependencies absent
// from a partial binary are ignored; cycles fail migration startup.
func RegisterAfter(component string, dependsOn ...string) {
	regMu.Lock()
	defer regMu.Unlock()
	if dependencies[component] == nil {
		dependencies[component] = map[string]bool{}
	}
	for _, dependency := range dependsOn {
		dependencies[component][dependency] = true
	}
}

// Register adds a migration written in SQLite's dialect. Versions are per
// component and start at 1. Call from init(); a migration must never change
// after release. On PostgreSQL the DDL is translated by TranslateDDL unless
// RegisterDialect supplied an override. Register panics if the base migration
// for a component/version was already registered.
func Register(component string, version int, sql string) {
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		if migrations[i].component == component && migrations[i].version == version {
			// RegisterDialect may reserve the version before its base SQL.
			if migrations[i].registered || migrations[i].sql != "" {
				panic("store: Register " + component + "/" + strconv.Itoa(version) + " already registered")
			}
			migrations[i].sql = sql
			migrations[i].registered = true
			return
		}
	}
	migrations = append(migrations, migration{component: component, version: version, sql: sql, registered: true})
}

// RegisterDialect overrides one registered migration for dialect d, for DDL
// the mechanical translation cannot express. It may be called before or
// after the matching Register (both from init()).
func RegisterDialect(component string, version int, d Dialect, sql string) {
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		if migrations[i].component == component && migrations[i].version == version {
			if migrations[i].overrides == nil {
				migrations[i].overrides = map[Dialect]string{}
			}
			migrations[i].overrides[d] = sql
			return
		}
	}
	migrations = append(migrations, migration{component: component, version: version, overrides: map[Dialect]string{d: sql}})
}

// RegisterSQLiteApply binds apply to a migration Register or RegisterDialect
// already recorded. It does not create a version. SQLite Migrate calls apply
// instead of that version's SQLite SQL. PostgreSQL never calls apply; it
// still runs the registered SQL or the RegisterDialect override. Success and
// failure use the same version bookkeeping as every other migration: the
// schema_migrations row is inserted only after apply returns nil, and an
// error rolls the version's transaction back with no row written. apply does
// not disable foreign keys.
func RegisterSQLiteApply(component string, version int, apply func(context.Context, *sql.Tx) error) {
	if apply == nil {
		panic("store: RegisterSQLiteApply requires a function")
	}
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		if migrations[i].component == component && migrations[i].version == version {
			if migrations[i].sqliteApply != nil {
				panic("store: RegisterSQLiteApply " + component + "/" + strconv.Itoa(version) + " already bound")
			}
			migrations[i].sqliteApply = apply
			return
		}
	}
	panic("store: RegisterSQLiteApply " + component + "/" + strconv.Itoa(version) + " is not registered")
}

// RegisterPostgresApply binds apply to a migration Register or
// RegisterDialect already recorded, for PostgreSQL. It is the counterpart of
// RegisterSQLiteApply, for data migrations that need Go (for example label
// normalisation) rather than SQL. PostgreSQL Migrate calls apply inside the
// migration transaction instead of that version's PostgreSQL SQL; `?`
// placeholders are rebound as for every other statement. SQLite never calls
// it. Version bookkeeping is unchanged.
func RegisterPostgresApply(component string, version int, apply func(context.Context, *sql.Tx) error) {
	if apply == nil {
		panic("store: RegisterPostgresApply requires a function")
	}
	regMu.Lock()
	defer regMu.Unlock()
	for i := range migrations {
		if migrations[i].component == component && migrations[i].version == version {
			if migrations[i].pgApply != nil {
				panic("store: RegisterPostgresApply " + component + "/" + strconv.Itoa(version) + " already bound")
			}
			migrations[i].pgApply = apply
			return
		}
	}
	panic("store: RegisterPostgresApply " + component + "/" + strconv.Itoa(version) + " is not registered")
}

// RegisterApply binds one Go data migration to both dialects. The function
// must use portable SQL with `?` placeholders.
func RegisterApply(component string, version int, apply func(context.Context, *sql.Tx) error) {
	RegisterSQLiteApply(component, version, apply)
	RegisterPostgresApply(component, version, apply)
}

// sqlFor returns the migration text to run on dialect d.
func (m migration) sqlFor(d Dialect) string {
	if s, ok := m.overrides[d]; ok {
		return s
	}
	if d == Postgres {
		return TranslateDDL(m.sql)
	}
	return m.sql
}

// Options selects and configures the database backend.
type Options struct {
	// DataDir holds ether.db for SQLite.
	DataDir string
	// Driver is "sqlite" (default) or "postgres".
	Driver string
	// URL is the PostgreSQL connection URL (postgres://...). A postgres://
	// or postgresql:// URL implies Driver "postgres".
	URL string
	// Logger receives open-time warnings; nil uses slog.Default().
	Logger *slog.Logger
	// MigrationGate, when set, decides on PostgreSQL whether this node may
	// apply its pending migrations now (see MigrationGate).
	MigrationGate MigrationGate
	// SnapshotFiles are stored with a SQLite pre-migrate snapshot (the
	// settings and credential key matching the database), if one is taken.
	SnapshotFiles []SnapshotFile
	// Progress, when set, hears what opening is doing: the pre-migrate
	// snapshot and each pending migration (for a startup status page).
	Progress func(Progress)
}

// Progress is reported while a database opens. Stage is StageSnapshot
// (copying a SQLite database before migrating it) or StageMigrate, where
// Done of Total pending migrations have been applied.
type Progress struct {
	Name        string
	Stage       string
	Done, Total int
}

// Progress stages.
const (
	StageSnapshot = "snapshot"
	StageMigrate  = "migrate"
)

// report calls fn when it is set.
func report(fn func(Progress), p Progress) {
	if fn != nil {
		fn(p)
	}
}

// Querier is the read side of *sql.DB and *sql.Tx.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// MigrationGate is consulted while the cluster-wide migration lock is held
// and before any of pending ("component/version", in apply order) is
// applied. Returning an error wrapping ErrMigrationDeferred makes
// OpenWithRetry wait and try again; any other error fails the open. q
// reads inside the migration transaction.
type MigrationGate func(ctx context.Context, q Querier, pending []string) error

// ErrMigrationDeferred means this node must not migrate the shared schema
// yet (another live node runs a binary that does not know the pending
// migrations and the owner asked to wait for it).
var ErrMigrationDeferred = errors.New("store: schema migration deferred")

// KnownMigrations is the highest migration version this binary registers
// for each component.
func KnownMigrations() map[string]int {
	out := map[string]int{}
	for _, m := range registered() {
		if m.version > out[m.component] {
			out[m.component] = m.version
		}
	}
	return out
}

// UnknownApplied lists migrations ("component/version") recorded in db that
// this binary does not register: the database was migrated by a newer
// version of Ether.
func UnknownApplied(ctx context.Context, db *sql.DB) ([]string, error) {
	known := map[string]bool{}
	for _, m := range registered() {
		known[m.component+"/"+strconv.Itoa(m.version)] = true
	}
	rows, err := db.QueryContext(ctx, `SELECT component, version FROM schema_migrations ORDER BY component, version`)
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
		if k := c + "/" + strconv.Itoa(v); !known[k] {
			out = append(out, k)
		}
	}
	return out, rows.Err()
}

// Dialect is the backend these options select.
func (o Options) Dialect() Dialect {
	if dburl.IsPostgres(o.URL) {
		return Postgres
	}
	return ParseDialect(o.Driver)
}

// OpenWith opens and migrates the database the options select and reports
// its dialect.
func OpenWith(ctx context.Context, o Options) (*sql.DB, Dialect, error) {
	log := o.Logger
	if log == nil {
		log = slog.Default()
	}
	switch d := o.Dialect(); d {
	case Postgres:
		if o.URL == "" {
			return nil, d, errors.New("store: postgres requires a database URL")
		}
		db, err := openPostgres(ctx, o.URL, log, o.MigrationGate, o.Progress)
		return db, d, err
	default:
		if o.DataDir == "" {
			return nil, d, errors.New("store: sqlite requires a data directory")
		}
		db, err := openSQLiteWithLog(ctx, filepath.Join(o.DataDir, "ether.db"), log, o.SnapshotFiles, o.Progress)
		return db, d, err
	}
}

// Open opens (creating if needed) ether.db in dataDir and migrates it.
func Open(ctx context.Context, dataDir string) (*sql.DB, error) {
	return openSQLite(ctx, filepath.Join(dataDir, "ether.db"), nil, nil)
}

// OpenPath opens a database file; ":memory:" works for tests (single conn).
// Like OpenMemory, ":memory:" is a fresh PostgreSQL schema instead when
// TestPostgresEnv is set.
func OpenPath(ctx context.Context, path string) (*sql.DB, error) {
	if path == ":memory:" {
		return OpenMemory(ctx)
	}
	return openSQLite(ctx, path, nil, nil)
}

func openSQLite(ctx context.Context, path string, files []SnapshotFile, progress func(Progress)) (*sql.DB, error) {
	return openSQLiteWithLog(ctx, path, nil, files, progress)
}

func openSQLiteWithLog(ctx context.Context, path string, log *slog.Logger, files []SnapshotFile, progress func(Progress)) (*sql.DB, error) {
	if log == nil {
		log = storeLog()
	}
	// journal_size_limit trims retained WAL on writer reuse after a full
	// checkpoint. It does not cap pinned/active frames or bound truncate I/O.
	// Without it a large transaction can leave its allocation indefinitely.
	// auto_vacuum=INCREMENTAL is part of a new database's image (below): as
	// a DSN pragma every new pool connection ran it, and it waits on the
	// write lock, so a held writer stalled fresh reads for busy_timeout.
	// wal_autocheckpoint=0 keeps a commit from running a checkpoint. Under
	// WAL + synchronous=NORMAL the checkpoint is the fsync; a request must
	// not wait on it. RunCheckpointer does that work in the background.
	cacheKiB, mmapBytes := sqliteCachePragmas(path)
	journalMode, synchronous := "WAL", "NORMAL"
	if path != ":memory:" {
		info, err := sqliteFilesystem(path)
		if err != nil {
			return nil, err
		}
		if datafs.SQLiteNeedsRollbackJournal(info) {
			journalMode, synchronous, mmapBytes = "DELETE", "EXTRA", 0
			log.Warn("store: using a rollback journal and disabling SQLite memory mapping on a shared folder",
				"path", path, "filesystem", info.Type)
		}
	}
	log.Info("store: sqlite page cache sized from host memory",
		"cache_kib_per_conn", cacheKiB, "warm_conns", sqliteIdleConns, "mmap_bytes", mmapBytes)
	dsn := sqliteFileURI(path) + "?mode=rw&_txlock=immediate&_pragma=busy_timeout(10000)&_pragma=foreign_keys(1)&_pragma=synchronous(" + synchronous + ")&_pragma=wal_autocheckpoint(0)&_pragma=temp_store(MEMORY)" +
		fmt.Sprintf("&_pragma=cache_size(%d)&_pragma=mmap_size(%d)&_pragma=journal_size_limit(%d)", -cacheKiB, mmapBytes, journalSizeLimit)
	if path == ":memory:" {
		// Only migratedImage opens ":memory:" here, to build the image every
		// new database file starts from; auto_vacuum must be set before its
		// first table.
		dsn = memoryDSN + "&_pragma=auto_vacuum(INCREMENTAL)"
	} else if err := protectDBFiles(path); err != nil {
		return nil, err
	}
	if path != ":memory:" {
		newDB, err := checkSQLiteStartupFile(path)
		if err != nil {
			return nil, err
		}
		if newDB {
			// A new database is written whole from the migrated image, so a
			// crash leaves either no database or a complete one.
			image, err := migratedImage(ctx, progress)
			if err != nil {
				return nil, err
			}
			if err := atomicfile.Write(path, image, 0o600); err != nil {
				return nil, fmt.Errorf("store: create database: %w", err)
			}
		}
	}
	db, err := sql.Open("sqlite-cached", dsn)
	if err != nil {
		return nil, err
	}
	if path == ":memory:" {
		db.SetMaxOpenConns(1)
	} else {
		// WAL persists in the database. Switch modes before any readers or
		// writers start. SQLite checkpoints an existing WAL when leaving
		// WAL mode, preserving committed writes from the previous run.
		// DELETE is the default for new connections to a rollback database.
		var mode string
		if err := db.QueryRowContext(ctx, "PRAGMA journal_mode="+journalMode).Scan(&mode); err != nil {
			db.Close()
			return nil, fmt.Errorf("store: set SQLite journal mode to %s: %w", journalMode, err)
		}
		if !strings.EqualFold(mode, journalMode) {
			db.Close()
			return nil, fmt.Errorf("store: could not enable %s journal mode (got %q)", journalMode, mode)
		}
	}
	if path != ":memory:" {
		ok, err := snapshotBeforeMigrate(ctx, db, path, registered(), files, progress)
		if err != nil {
			// Best effort: a full disk or read-only directory must not stop
			// the server from starting.
			log.Warn("store: could not snapshot the database before migrating", "path", path+PreMigrateSuffix, "err", err)
		} else if ok {
			log.Info("store: snapshot taken before applying database migrations", "path", path+PreMigrateSuffix)
		}
	}
	if err := migrateSQLiteWithLog(ctx, db, log, progress); err != nil {
		db.Close()
		return nil, err
	}
	if path != ":memory:" {
		db, err = reopenAfterMigrationCheckpoint(ctx, db, path, dsn)
		if err != nil {
			return nil, err
		}
		if err := verifyPreMigrate(ctx, db, path); err != nil {
			db.Close()
			return nil, err
		}
		warnSchemaAhead(ctx, db, log, path+PreMigrateSuffix)
		// Finish the transition from the old numbered snapshot format.
		// Retiring the current recovery snapshot by age is scheduled upkeep.
		removeOlderPreMigrate(path + PreMigrateSuffix)
	}
	// Seed missing statistics before requests can use new indexes.
	// Routine refreshes of existing statistics wait for maintenance.
	WorkProgress(ctx, "optimizing", 0, 0)
	if _, err := refreshStatistics(ctx, db, true); err != nil {
		log.Warn("store: could not refresh planner statistics", "err", err)
	}
	if path != ":memory:" {
		// Opening SQLite re-reads the whole schema. The default idle pool
		// drops every connection past the second, so a play paid that cost
		// again. Keep the connections a server actually uses.
		db.SetMaxIdleConns(sqliteIdleConns)
		if err := db.PingContext(ctx); err != nil {
			db.Close()
			return nil, err
		}
	}
	return db, nil
}

// protectDBFiles keeps a database file and its SQLite sidecars owner-only,
// since ether.db holds tokens and credentials. SQLite creates -wal, -shm
// and -journal with the database file's mode. The initial image is written
// with mode 0600; existing files lose group and other access.
// Files owned by another user are left alone. On Windows the data
// directory's ACL protects them instead.
func protectDBFiles(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	for _, p := range []string{path, path + "-wal", path + "-shm", path + "-journal"} {
		fi, err := os.Stat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if m := fi.Mode().Perm(); m&0o077 != 0 {
			if err := os.Chmod(p, m&^0o077); err != nil && !errors.Is(err, fs.ErrPermission) {
				return err
			}
		}
	}
	return nil
}

// registered returns components in stable dependency order, versions ascending.
func registered() []migration {
	regMu.Lock()
	ms := append([]migration(nil), migrations...)
	deps := make(map[string][]string, len(dependencies))
	for component, requirements := range dependencies {
		for requirement := range requirements {
			deps[component] = append(deps[component], requirement)
		}
		sort.Strings(deps[component])
	}
	regMu.Unlock()
	sort.Slice(ms, func(i, j int) bool {
		if ms[i].component != ms[j].component {
			return ms[i].component < ms[j].component
		}
		return ms[i].version < ms[j].version
	})
	groups := make(map[string][]migration)
	var components []string
	for _, m := range ms {
		if _, ok := groups[m.component]; !ok {
			components = append(components, m.component)
		}
		groups[m.component] = append(groups[m.component], m)
	}
	done := make(map[string]bool, len(groups))
	ordered := make([]migration, 0, len(ms))
	for len(done) < len(components) {
		chosen := ""
		for _, component := range components {
			if done[component] {
				continue
			}
			ready := true
			for _, requirement := range deps[component] {
				if _, present := groups[requirement]; present && !done[requirement] {
					ready = false
					break
				}
			}
			if ready {
				chosen = component
				break
			}
		}
		if chosen == "" {
			panic("store: cyclic migration dependency")
		}
		done[chosen] = true
		ordered = append(ordered, groups[chosen]...)
	}
	return ordered
}

// ceilingKey carries MigrateThrough's per-component version ceiling.
type ceilingKey struct{}

// WithMigrationCeiling makes opening or migrating with ctx apply only
// migrations at or below ceiling[component] (components absent from ceiling
// apply in full). Upgrade tests use it to build an older release's schema
// through the real migrations, then open again without it to upgrade.
func WithMigrationCeiling(ctx context.Context, ceiling map[string]int) context.Context {
	return context.WithValue(ctx, ceilingKey{}, ceiling)
}

// pendingFor is registered() limited to ctx's migration ceiling, if any.
func pendingFor(ctx context.Context) []migration {
	ms := registered()
	ceiling, _ := ctx.Value(ceilingKey{}).(map[string]int)
	if ceiling == nil {
		return ms
	}
	out := ms[:0]
	for _, m := range ms {
		if top, ok := ceiling[m.component]; !ok || m.version <= top {
			out = append(out, m)
		}
	}
	return out
}

const createMigrationsTable = `CREATE TABLE IF NOT EXISTS schema_migrations (
		component TEXT NOT NULL, version INTEGER NOT NULL, PRIMARY KEY (component, version))`

// Migrate applies every registered migration db has not yet recorded.
func Migrate(ctx context.Context, db *sql.DB) error {
	if DialectOf(db) == Postgres {
		return migratePostgres(ctx, db, nil, nil)
	}
	return migrateSQLite(ctx, db, nil)
}

func migrateSQLite(ctx context.Context, db *sql.DB, progress func(Progress)) error {
	return migrateSQLiteWithLog(ctx, db, nil, progress)
}

func migrateSQLiteWithLog(ctx context.Context, db *sql.DB, log *slog.Logger, progress func(Progress)) error {
	if log == nil {
		log = storeLog()
	}
	// Migration steps are startup's longest writers (a full ANALYZE, a
	// table rebuild). Hold the write gate in maintenance mode for the
	// whole run, refreshed per step, so any writer already running
	// beside startup queues instead of failing at 10 s (#407).
	gate := gateOfDB(ctx, db)
	gate.beginMaintenance(time.Now().Add(maintenanceHold))
	defer gate.endMaintenance()
	if _, err := db.ExecContext(ctx, createMigrationsTable); err != nil {
		return err
	}
	applied := func(m migration) (bool, error) {
		var n int
		err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE component=? AND version=?`,
			m.component, m.version).Scan(&n)
		return n > 0, err
	}
	// Counted up front for progress; each is checked again right before it
	// runs, because a migration may record another as applied.
	var pending []migration
	for _, m := range pendingFor(ctx) {
		done, err := applied(m)
		if err != nil {
			return err
		}
		if !done {
			pending = append(pending, m)
		}
	}
	for i, m := range pending {
		if done, err := applied(m); err != nil {
			return err
		} else if done {
			continue
		}
		report(progress, Progress{Stage: StageMigrate, Name: fmt.Sprintf("%s/%d", m.component, m.version), Done: i, Total: len(pending)})
		debug := debuggate.Enabled(ctx, log)
		var stepStart time.Time
		if debug {
			log.Debug("store: applying migration", "dialect", "sqlite", "component", m.component, "version", m.version, "step", i+1, "total", len(pending))
			stepStart = time.Now()
		}
		gate.extendMaintenance(time.Now().Add(maintenanceHold))
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		// sqliteApply is SQLite-only. A nil callback runs sqlFor(SQLite), the
		// same statement as before this hook existed. PostgreSQL goes through
		// migratePostgres and never reaches this branch.
		var applyErr error
		if m.sqliteApply != nil {
			applyErr = m.sqliteApply(ctx, tx)
		} else {
			_, applyErr = tx.ExecContext(ctx, m.sqlFor(SQLite))
		}
		if applyErr != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s/%d: %w", m.component, m.version, applyErr)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(component, version) VALUES (?, ?)`,
			m.component, m.version); err != nil {
			tx.Rollback()
			return err
		}
		WorkProgress(ctx, "statistics", 0, 0)
		if err := analyseNewIndexes(ctx, tx); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %s/%d: statistics: %w", m.component, m.version, err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		if debug {
			log.Debug("store: applied migration", "dialect", "sqlite", "component", m.component, "version", m.version, "duration", time.Since(stepStart))
		}
	}
	return nil
}

// analyseNewIndexes gives planner statistics to indexes a migration just
// created on tables that already have them. Without statistics such an
// index carries SQLite's default estimates beside analysed siblings and can
// look far more selective than it is: catalog/26's type-prefixed index drew
// a later per-show backfill into scanning every episode for each show (ten
// minutes on a 270k-title library). Only those indexes are analysed. Use
// complete statistics: a 1000-row sample estimated just 1001 rows per media
// type on a 285k-title catalogue, making the planner scan all seasons instead
// of using its per-show index. A fresh database has no statistics; every index is then
// estimated alike and nothing is analysed. Statistics that count no rows
// are no statistics either. ANALYZE of an empty table records zero counts
// for its partial indexes only (catalog/43 does that on a new database);
// its other indexes never gain a row, so every later migration analysed
// them again and reloaded the whole database's statistics each time.
func analyseNewIndexes(ctx context.Context, tx *sql.Tx) error {
	var stats int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE name='sqlite_stat1'`).Scan(&stats); err != nil || stats == 0 {
		return err
	}
	// Each migration asks, so the question must not cost the schema times
	// the statistics: the subqueries are uncorrelated and built once.
	rows, err := tx.QueryContext(ctx, `SELECT name FROM sqlite_schema WHERE type='index'
		AND tbl_name IN (SELECT tbl FROM sqlite_stat1 WHERE CAST(stat AS INTEGER) > 0)
		AND name NOT IN (SELECT idx FROM sqlite_stat1 WHERE idx IS NOT NULL)`)
	if err != nil {
		return err
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return err
		}
		names = append(names, n)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(names) == 0 {
		return err
	}
	var limit int
	if err := tx.QueryRowContext(ctx, `PRAGMA analysis_limit`).Scan(&limit); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `PRAGMA analysis_limit=0`); err != nil {
		return err
	}
	for _, n := range names {
		if _, err := tx.ExecContext(ctx, `ANALYZE "`+strings.ReplaceAll(n, `"`, `""`)+`"`); err != nil {
			return err
		}
	}
	_, err = tx.ExecContext(ctx, `PRAGMA analysis_limit=`+strconv.Itoa(limit))
	return err
}

// AppliedMigrations returns the recorded (component -> highest version).
func AppliedMigrations(ctx context.Context, db *sql.DB) (map[string]int, error) {
	rows, err := db.QueryContext(ctx, `SELECT component, MAX(version) FROM schema_migrations GROUP BY component`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var c string
		var v int
		if err := rows.Scan(&c, &v); err != nil {
			return nil, err
		}
		out[c] = v
	}
	return out, rows.Err()
}

// RetryOptions configure OpenWithRetry. Zero durations take the defaults
// in parentheses.
type RetryOptions struct {
	MinBackoff time.Duration // first wait (1s), doubling
	MaxBackoff time.Duration // longest wait (30s)
	// OnRetry is called before every wait with the failed attempt's error
	// (attempt counts from 1).
	OnRetry func(attempt int, wait time.Duration, err error)
}

// OpenWithRetry is OpenWith that keeps retrying a PostgreSQL database that
// cannot be reached (refused, timed out, shutting down), with backoff,
// until it opens or ctx ends. It gives up at once on errors retrying cannot
// fix: an invalid URL, failed authentication, a database that does not
// exist, an unsupported server or a failing migration. SQLite is opened
// once, as by OpenWith.
func OpenWithRetry(ctx context.Context, o Options, r RetryOptions) (*sql.DB, Dialect, error) {
	if r.MinBackoff <= 0 {
		r.MinBackoff = time.Second
	}
	if r.MaxBackoff < r.MinBackoff {
		r.MaxBackoff = max(30*time.Second, r.MinBackoff)
	}
	wait := r.MinBackoff
	for attempt := 1; ; attempt++ {
		db, d, err := OpenWith(ctx, o)
		retry := IsUnavailable(err) || errors.Is(err, ErrMigrationDeferred)
		if err == nil || d != Postgres || IsPermanent(err) || !retry {
			return db, d, err
		}
		if ctx.Err() != nil {
			return nil, d, err
		}
		if r.OnRetry != nil {
			r.OnRetry(attempt, wait, err)
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, d, fmt.Errorf("%w (gave up waiting for the database: %v)", err, ctx.Err())
		case <-t.C:
		}
		wait = min(wait*2, r.MaxBackoff)
	}
}
