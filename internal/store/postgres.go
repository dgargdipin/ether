package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/dburl"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// minServerVersion is PostgreSQL 14 (server_version_num).
const minServerVersion = 140000

const PostgresCatalogueCapacity = 4

var postgresCatalogueReaders sync.Map // primary *sql.DB -> catalogue *sql.DB

type postgresWorkPools struct {
	background *sql.DB
	locks      *sql.DB
	workerLock *sql.DB
}

var postgresWorkers sync.Map // primary *sql.DB -> postgresWorkPools

type backgroundDBKey struct{}

// WithBackgroundDB marks work that can queue independently of requests.
func WithBackgroundDB(ctx context.Context) context.Context {
	return WithSQLiteBackgroundWriter(context.WithValue(ctx, backgroundDBKey{}, true))
}

func WorkDB(ctx context.Context, db *sql.DB) *sql.DB {
	if marked, _ := ctx.Value(backgroundDBKey{}).(bool); marked {
		return BackgroundDB(db)
	}
	return db
}

// BackgroundDB isolates jobs that may scan large relations or wait for locks.
func BackgroundDB(db *sql.DB) *sql.DB {
	if pools, ok := postgresWorkers.Load(db); ok {
		return pools.(postgresWorkPools).background
	}
	return db
}

func postgresAuxPool(cfg *pgx.ConnConfig, name string, capacity int, opts ...stdlib.OptionOpenDB) *sql.DB {
	cfg = cfg.Copy()
	cfg.RuntimeParams["application_name"] += "-" + name
	db := sql.OpenDB(newPGConnector(cfg, nil, opts...))
	db.SetMaxOpenConns(capacity)
	db.SetMaxIdleConns(capacity)
	db.SetConnMaxIdleTime(5 * time.Minute)
	return db
}

type catalogueReadKey struct{}
type catalogueReaderPoolKey struct{}

// WithCatalogueReaderPool routes independent reads to the interactive pool
// without applying catalogue browse policies to the request.
func WithCatalogueReaderPool(ctx context.Context) context.Context {
	return context.WithValue(ctx, catalogueReaderPoolKey{}, true)
}

// WithCatalogueRead puts eligible independent reads on the bounded catalogue pool.
func WithCatalogueRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, catalogueReadKey{}, true)
}

// WithoutCatalogueRead returns detached work to the ordinary database pools.
func WithoutCatalogueRead(ctx context.Context) context.Context {
	ctx = context.WithValue(ctx, catalogueReadKey{}, false)
	ctx = context.WithValue(ctx, catalogueReaderPoolKey{}, false)
	ctx = context.WithValue(ctx, sqliteCatalogueReaderKey{}, nil)
	ctx = context.WithValue(ctx, bulkCatalogueReadKey{}, false)
	ctx = context.WithValue(ctx, catalogueReadGateKey{}, nil)
	return context.WithValue(ctx, catalogueReadLeaseKey{}, nil)
}

// CatalogueRead reports whether a read is serving an interactive catalogue page.
func CatalogueRead(ctx context.Context) bool {
	on, _ := ctx.Value(catalogueReadKey{}).(bool)
	return on
}

func CatalogueReader(ctx context.Context, db *sql.DB) *sql.DB {
	poolOnly, _ := ctx.Value(catalogueReaderPoolKey{}).(bool)
	if poolOnly || CatalogueRead(ctx) {
		if gate, ok := ctx.Value(sqliteCatalogueReaderKey{}).(*CatalogueReadGate); ok && gate.primary == db {
			return gate.db
		}
		if reader, ok := postgresCatalogueReaders.Load(db); ok {
			return reader.(*sql.DB)
		}
	}
	return WorkDB(ctx, db)
}

// migrationLockKey is the first half of the two-key transaction advisory
// lock taken while migrating ("Ethr"); the second half is a hash of the
// target schema, so nodes sharing one schema migrate once while unrelated
// schemas (test runs) do not serialise on each other.
const migrationLockKey int32 = 0x45746872

// parsePostgresConfig requires verified TLS unless the owner explicitly selects
// another mode in the connection string. pgx otherwise defaults to "prefer",
// which silently retries without encryption. A default supplied in the DSN also
// takes precedence over ambient PGSSLMODE, keeping service behavior predictable.
func parsePostgresConfig(raw string) (*pgx.ConnConfig, error) {
	if dburl.IsPostgres(raw) {
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil {
			return nil, err
		}
		q, err := url.ParseQuery(u.RawQuery)
		if err != nil {
			return nil, err
		}
		if q.Get("sslmode") == "" {
			q.Set("sslmode", "verify-full")
			u.RawQuery = q.Encode()
		}
		raw = u.String()
	} else {
		// pgx's keyword parser uses the last occurrence, preserving an
		// explicit owner mode while providing a secure default otherwise.
		raw = "sslmode=verify-full " + raw
	}
	return pgx.ParseConfig(raw)
}

// PostgresEndpoint returns the configured host and port without credentials.
func PostgresEndpoint(rawURL string) string {
	cfg, err := parsePostgresConfig(rawURL)
	if err != nil || strings.HasPrefix(cfg.Host, "/") {
		return ""
	}
	return net.JoinHostPort(cfg.Host, strconv.Itoa(int(cfg.Port)))
}

// OpenPostgresMonitor uses a separate connection so request-pool contention
// cannot be mistaken for a database outage. It opens lazily and runs no migrations.
func OpenPostgresMonitor(rawURL string) (*sql.DB, error) {
	cfg, err := parsePostgresConfig(rawURL)
	if err != nil {
		return nil, errors.New("invalid PostgreSQL connection settings")
	}
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = make(map[string]string)
	}
	cfg.RuntimeParams["application_name"] = "ether-database-monitor"
	db := sql.OpenDB(newPGConnector(cfg, nil))
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	return db, nil
}

// openPostgres connects to an owner-supplied PostgreSQL database, checks
// the server and migrates the schema under a cluster-wide lock.
//
// Checkpoints stay on the server's checkpointer process. This client does
// not issue CHECKPOINT and does not set synchronous_commit, checkpoint_timeout,
// or max_wal_size, so a request commit waits for its own WAL record and not
// for a checkpoint.
func openPostgres(ctx context.Context, rawURL string, log *slog.Logger, gate MigrationGate, progress func(Progress)) (*sql.DB, error) {
	cfg, err := parsePostgresConfig(rawURL)
	if err != nil {
		// pgx errors can echo the connection string; never surface it.
		return nil, fmt.Errorf("store: invalid postgres URL %s", dburl.Redact(rawURL))
	}
	if cfg.RuntimeParams == nil {
		cfg.RuntimeParams = map[string]string{}
	}
	if cfg.RuntimeParams["application_name"] == "" {
		cfg.RuntimeParams["application_name"] = "ether"
	}
	commits := &postgresCatalogueCommitObserver{}
	watchCommit := stdlib.OptionBeforeConnect(commits.configure)
	connect := []stdlib.OptionOpenDB{watchCommit}
	if schema, ok := ctx.Value(postgresTransferSchemaKey{}).(string); ok {
		// A migration can drop an obsolete unqualified name. Limit these
		// sessions to the validated schema, with SQL after connecting.
		connect = append(connect, stdlib.OptionAfterConnect(func(ctx context.Context, conn *pgx.Conn) error {
			_, err := conn.Exec(ctx, `SELECT set_config('search_path',$1,false)`, quoteIdent(schema))
			return err
		}))
	}
	reader := postgresAuxPool(cfg, "catalogue", PostgresCatalogueCapacity, connect...)
	workers := postgresWorkPools{
		background: postgresAuxPool(cfg, "background", 4, connect...),
		locks:      postgresAuxPool(cfg, "session-lock", 4, connect...),
		workerLock: postgresAuxPool(cfg, "worker-lock", 1, connect...),
	}
	var db *sql.DB
	db = sql.OpenDB(newPGConnector(cfg, func() error {
		postgresCatalogueReaders.Delete(db)
		postgresWorkers.Delete(db)
		postgresCatalogueCommitObservers.Delete(db)
		return errors.Join(reader.Close(), workers.background.Close(), workers.locks.Close(), workers.workerLock.Close())
	}, connect...))
	db.SetMaxOpenConns(16 - PostgresCatalogueCapacity)
	db.SetMaxIdleConns(8)
	db.SetConnMaxIdleTime(5 * time.Minute)
	if err := preparePostgres(ctx, db, log.With("database", dburl.Redact(rawURL)), gate, progress); err != nil {
		db.Close()
		return nil, err
	}
	postgresCatalogueReaders.Store(db, reader)
	postgresWorkers.Store(db, workers)
	postgresCatalogueCommitObservers.Store(db, commits)
	return db, nil
}

// preparePostgres verifies the server and applies migrations.
func preparePostgres(ctx context.Context, db *sql.DB, log *slog.Logger, gate MigrationGate, progress func(Progress)) error {
	pingCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		return fmt.Errorf("store: connect to postgres: %w", err)
	}
	if err := checkPostgresServer(ctx, db, log); err != nil {
		return err
	}
	if err := migratePostgresWithLog(ctx, db, log, gate, progress); err != nil {
		return err
	}
	warnSchemaAhead(ctx, db, log, "")
	return nil
}

// checkPostgresServer requires PostgreSQL 14+. The database collation does
// not matter: every comparison and order that must match SQLite's byte order
// names COLLATE "C" itself, so any collation the owner created works.
func checkPostgresServer(ctx context.Context, db *sql.DB, log *slog.Logger) error {
	var num string
	if err := db.QueryRowContext(ctx, `SHOW server_version_num`).Scan(&num); err != nil {
		return fmt.Errorf("store: read postgres version: %w", err)
	}
	v, _ := strconv.Atoi(strings.TrimSpace(num))
	if v < minServerVersion {
		return fmt.Errorf("store: PostgreSQL %s is too old; Ether requires 14 or newer", num)
	}
	return nil
}

// migratePostgres applies all pending migrations of an upgrade in one
// transaction holding a transaction-scoped advisory lock, so concurrently
// starting nodes migrate exactly once and a failed upgrade leaves nothing
// half-applied; a fresh install commits in batches, each under the same
// lock (freshInstallBatchSteps). gate, when set, is consulted under the lock
// before anything is applied.
func migratePostgres(ctx context.Context, db *sql.DB, gate MigrationGate, progress func(Progress)) error {
	return migratePostgresWithLog(ctx, db, nil, gate, progress)
}

// beginPostgresMigration begins the migration transaction holding the
// migration lock, on a connection of its own; done returns that connection
// once the transaction has ended. It never waits for the lock inside the
// database: a statement blocked on it holds a snapshot, and the index-build
// session that holds the same lock (TryPostgresIndexBuild) runs CREATE
// INDEX CONCURRENTLY, which waits for every snapshot older than its own.
// The two would wait for each other until PostgreSQL ended one as a
// deadlock: the open, which then failed the node's start, or the build.
// Instead each try is a transaction of its own that asks once and, when the
// lock is taken, ends before the next: between tries this node holds no
// snapshot. The wait has no limit; it ends when the holder is done.
//
// Asking without waiting gives the open no place in line, so builders that
// take the session one after another (a repair pass over several indexes, a
// release's deferred index migrations, other nodes' queued passes) would
// each go first. So from its first try until it holds the lock, the open
// holds the "opener waiting" marker, a shared session-level advisory lock on
// its idle connection, which holds no snapshot. Every builder looks for it
// right after it takes the session and, while it is held, hands the session
// back at once (tryPostgresIndexBuild). The open so waits for the build
// that holds the session when it arrives, never for a chain of them.
//
// Mid-rollout from 0.4.1: a 0.4.1 node still waits for the migration lock
// inside a statement, and knows no marker. If one restarts during a rolling
// update while a repair build of this release runs, PostgreSQL ends one of
// the two as a deadlock. When it ends the build, that is a failure of the
// index, built again at the next database check. When it ends the open, the
// 0.4.1 node fails to start, since its OpenWithRetry does not retry a
// deadlock (40P01); starting it again, or finishing the rollout, gets past
// it. No change in this release can reach the older binary.
func beginPostgresMigration(ctx context.Context, db *sql.DB, log *slog.Logger) (_ *sql.Tx, done func(), err error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, nil, err
	}
	marked := false
	release := func() {
		if marked {
			unlock, cancel := context.WithTimeout(context.WithoutCancel(ctx), indexBuildUnlockTimeout)
			_, err := conn.ExecContext(unlock, `SELECT pg_advisory_unlock_shared(?, hashtext(current_schema()))`, openerWaitingKey)
			cancel()
			if err != nil {
				// The session goes, and the marker with it.
				_ = conn.Raw(func(any) error { return driver.ErrBadConn })
			}
		}
		_ = conn.Close()
	}
	defer func() {
		if err != nil {
			release()
		}
	}()
	var since time.Time
	pause := migrationLockFirstPause
	for {
		if !marked {
			// A builder looking for the marker holds it alone for that one
			// statement; then this asks again at the next try.
			if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock_shared(?, hashtext(current_schema()))`, openerWaitingKey).Scan(&marked); err != nil {
				// The lock is session-scoped. PostgreSQL may have granted
				// it before the statement was cancelled or its reply lost.
				// Unlock it or discard the session before returning it.
				marked = true
				return nil, nil, fmt.Errorf("store: migration lock: %w", err)
			}
		}
		tx, err := conn.BeginTx(ctx, nil)
		if err != nil {
			return nil, nil, err
		}
		var acquired bool
		if err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock(?, hashtext(current_schema()))`, migrationLockKey).Scan(&acquired); err != nil {
			_ = tx.Rollback()
			return nil, nil, fmt.Errorf("store: migration lock: %w", err)
		}
		if acquired {
			if marked {
				// The migration lock keeps builders out from here on. A
				// session-level lock is let go at once, whatever becomes of
				// the transaction.
				if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_unlock_shared(?, hashtext(current_schema()))`, openerWaitingKey); err != nil {
					_ = tx.Rollback()
					return nil, nil, fmt.Errorf("store: migration lock: %w", err)
				}
				marked = false
			}
			if !since.IsZero() {
				log.Info("database: the other schema or index work is done; migrating", "waited", time.Since(since).Round(time.Millisecond))
			}
			return tx, release, nil
		}
		if err := tx.Rollback(); err != nil {
			return nil, nil, err
		}
		if since.IsZero() {
			since = time.Now()
			log.Info("database: another node is changing the schema or building an index; waiting for it to finish")
		}
		t := time.NewTimer(pause)
		select {
		case <-ctx.Done():
			t.Stop()
			return nil, nil, ctx.Err()
		case <-t.C:
		}
		pause = min(pause*2, migrationLockMaxPause)
	}
}

// openerWaitingKey is the first half of the "opener waiting" marker
// ("Etho"), held shared by each open that waits for the migration lock
// (beginPostgresMigration); the second half is the schema's hash, as for
// migrationLockKey.
const openerWaitingKey int32 = 0x4574686f

// The pause between two tries for the migration lock starts short, since
// most holders keep it for a moment, and grows to a second.
const (
	migrationLockFirstPause = 25 * time.Millisecond
	migrationLockMaxPause   = time.Second
)

// A fresh install commits in batches. Creating Ether's whole schema in one
// transaction held a lock on every table, index, sequence and function it
// created until commit: 6,909 objects in 1,273 migrations at v0.4.2, with
// the server's whole lock table, shared by every session, some 7,800
// entries on a stock server (max_locks_per_transaction 64 for 122
// backends). A server that also serves other applications could not
// install Ether, and two installs at once failed with "out of shared
// memory".
//
// A batch applies freshInstallBatchSteps migrations. A migration's locks are
// its DDL, the same whatever the data, so a batch holds a bounded number:
// about 2,000 objects at most, well inside a stock lock table
// (TestPostgresFreshInstallBatchesStayInsideAStockLockTable). Each batch
// commits its migrations with their ledger rows, as an upgrade does. The
// table schema_fresh_install marks an install that has not finished: the
// next start continues it in batches from the last committed migration.
// Nothing opens the database before the ledger is complete, which is the
// rule every upgrade follows. An upgrade, which has a ledger already, stays
// one transaction, so a failed upgrade still leaves the schema as it was.
const freshInstallBatchSteps = 200

// freshInstallMarker exists, empty, while a fresh install is unfinished.
const freshInstallMarker = "schema_fresh_install"

// FreshInstallProbe lets a test watch, or interrupt, a PostgreSQL fresh
// install (WithFreshInstallProbe).
type FreshInstallProbe struct {
	// BatchSteps replaces freshInstallBatchSteps; a negative value installs
	// in one transaction.
	BatchSteps int
	// Committed runs after each batch commits, with the number of objects
	// the batch held locked when it committed. An error ends the install
	// there, as a crash after that commit would.
	Committed func(objects int) error
}

type freshInstallProbeKey struct{}

// WithFreshInstallProbe sets a probe on the PostgreSQL migrations opened
// with ctx.
func WithFreshInstallProbe(ctx context.Context, probe *FreshInstallProbe) context.Context {
	return context.WithValue(ctx, freshInstallProbeKey{}, probe)
}

// migrationProgress counts the migrations of one open across its batches.
type migrationProgress struct{ done, total int }

func migratePostgresWithLog(ctx context.Context, db *sql.DB, log *slog.Logger, gate MigrationGate, progress func(Progress)) error {
	if log == nil {
		log = storeLog()
	}
	probe, _ := ctx.Value(freshInstallProbeKey{}).(*FreshInstallProbe)
	var counted migrationProgress
	for {
		chunked, finished, err := migratePostgresBatch(ctx, db, log, gate, progress, probe, &counted)
		if err != nil {
			return err
		}
		if finished {
			return finishPostgresChunkMigrations(ctx, db, gate, chunked)
		}
	}
}

// migratePostgresBatch applies, in one transaction, every pending migration
// of an upgrade, or the next batch of a fresh install. finished reports
// that no migration is left for another batch.
func migratePostgresBatch(ctx context.Context, db *sql.DB, log *slog.Logger, gate MigrationGate, progress func(Progress),
	probe *FreshInstallProbe, counted *migrationProgress) (chunked []migration, finished bool, err error) {
	tx, release, err := beginPostgresMigration(ctx, db, log)
	if err != nil {
		return nil, false, err
	}
	defer func() {
		_ = tx.Rollback()
		release()
		// The migration lock is the index-build session's lock too: a
		// builder of this process that found it taken hears that it is
		// free, as after a build (TryPostgresIndexBuild).
		indexBuildReleased(db)
	}()
	if _, err := tx.ExecContext(ctx, TranslateDDL(createMigrationsTable)); err != nil {
		return nil, false, err
	}
	applied := map[string]bool{}
	rows, err := tx.QueryContext(ctx, `SELECT component, version FROM schema_migrations`)
	if err != nil {
		return nil, false, err
	}
	for rows.Next() {
		var c string
		var v int
		if err := rows.Scan(&c, &v); err != nil {
			rows.Close()
			return nil, false, err
		}
		applied[c+"/"+strconv.Itoa(v)] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	installing := len(applied) == 0
	if !installing {
		if err := tx.QueryRowContext(ctx, `SELECT to_regclass(quote_ident(current_schema())||'.`+freshInstallMarker+`') IS NOT NULL`).Scan(&installing); err != nil {
			return nil, false, err
		}
	}
	if gate != nil {
		var pending []string
		for _, m := range pendingFor(ctx) {
			if key := m.component + "/" + strconv.Itoa(m.version); !applied[key] {
				pending = append(pending, key)
			}
		}
		if len(pending) > 0 {
			if err := gate(ctx, tx, pending); err != nil {
				return nil, false, err
			}
		}
	}
	steps, chunked := splitPostgresChunkMigrations(pendingFor(ctx))
	if len(chunked) > 0 {
		if err := ensurePostgresMigrationProgress(ctx, tx); err != nil {
			return nil, false, err
		}
	}
	deferIndexes, _ := ctx.Value(deferPostgresIndexesKey{}).(bool)
	// Fresh schemas have no populated tables to index.
	online := deferIndexes && !installing
	if online {
		steps = slices.DeleteFunc(steps, func(m migration) bool { return len(deferredPostgresIndexes(m)) != 0 })
		chunked = nil
	}
	// A migration an online open splits (postgres_online_split.go) runs its
	// part before listening here and leaves its index work for after; an
	// offline open finishes one an online open began.
	begun, err := postgresSplitsBegun(ctx, tx)
	if err != nil {
		return nil, false, err
	}
	var splits map[migrationVersion]postgresSplit
	if online || len(begun) != 0 {
		splits = postgresSplitPlan(pendingFor(ctx))
	}
	splitOf := func(m migration) (postgresSplit, bool) {
		key := migrationVersion{m.component, m.version}
		if !online && !begun[key] {
			return postgresSplit{}, false
		}
		split, ok := splits[key]
		return split, ok
	}
	var pending []migration
	for _, m := range steps {
		if !applied[m.component+"/"+strconv.Itoa(m.version)] {
			pending = append(pending, m)
		}
	}
	if counted.total == 0 {
		counted.total = len(pending)
	}
	limit := len(pending)
	if installing {
		batch := freshInstallBatchSteps
		if probe != nil && probe.BatchSteps != 0 {
			batch = probe.BatchSteps
		}
		if batch > 0 {
			limit = min(limit, batch)
		}
		if len(applied) == 0 && len(pending) > limit {
			if _, err := tx.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS `+freshInstallMarker+` (started BIGINT)`); err != nil {
				return nil, false, err
			}
		}
	}
	finished = limit == len(pending)
	if len(pending) > 0 {
		if err := tunePostgresUpgrade(ctx, tx); err != nil {
			return nil, false, err
		}
	}
	seeded := map[string]bool{}
	for _, m := range pending[:limit] {
		report(progress, Progress{Stage: StageMigrate, Name: fmt.Sprintf("%s/%d", m.component, m.version), Done: counted.done, Total: counted.total})
		debug := debuggate.Enabled(ctx, log)
		var stepStart time.Time
		if debug {
			log.Debug("store: applying migration", "dialect", "postgres", "component", m.component, "version", m.version, "step", counted.done+1, "total", counted.total)
			stepStart = time.Now()
		}
		counted.done++
		key := m.component + "/" + strconv.Itoa(m.version)
		meter, err := startPostgresStep(ctx, tx)
		if err != nil {
			return nil, false, err
		}
		for _, match := range reSeedInsert.FindAllStringSubmatch(m.sqlFor(Postgres), -1) {
			seeded[match[1]] = true
			seeded[strings.ToLower(match[1])] = true // PostgreSQL folds unquoted identifiers.
		}
		if split, ok := splitOf(m); ok {
			mv := migrationVersion{m.component, m.version}
			if online {
				// Recorded once RunDeferredPostgresIndexes has done the index
				// work.
				if !begun[mv] {
					if err := beginPostgresSplit(ctx, tx, m, split); err != nil {
						return nil, false, fmt.Errorf("migration %s/%d: %w", m.component, m.version, err)
					}
				}
			} else {
				if err := finishPostgresSplitInline(ctx, tx, m, split); err != nil {
					return nil, false, fmt.Errorf("migration %s/%d: %w", m.component, m.version, err)
				}
				if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(component, version) VALUES (?, ?)`, m.component, m.version); err != nil {
					return nil, false, err
				}
			}
			if err := meter.finish(ctx, tx, key); err != nil {
				return nil, false, err
			}
			continue
		}
		if begun[migrationVersion{m.component, m.version}] {
			// An earlier release began it in two parts and its second, the
			// indexes, is retired: the first must not run again.
			if _, err := tx.ExecContext(ctx, `DELETE FROM schema_migration_progress WHERE component=? AND version=?`, m.component, m.version); err != nil {
				return nil, false, err
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(component, version) VALUES (?, ?)`, m.component, m.version); err != nil {
				return nil, false, err
			}
			if err := meter.finish(ctx, tx, key); err != nil {
				return nil, false, err
			}
			continue
		}
		// No arguments: pgx sends this over the simple query protocol, which
		// accepts several ;-separated statements in one round trip.
		// sqliteApply is not called on PostgreSQL; pgApply, when bound, runs
		// instead of the SQL. sqlFor returns the RegisterDialect override when
		// one exists (auth/4 drops NOT NULL).
		if m.pgIndexReplacementReady != nil {
			if err := applyPostgresIndexReplacements(ctx, tx, m); err != nil {
				return nil, false, fmt.Errorf("migration %s/%d: %w", m.component, m.version, err)
			}
		} else if m.pgApply != nil {
			if err := m.pgApply(ctx, tx); err != nil {
				return nil, false, fmt.Errorf("migration %s/%d: %w", m.component, m.version, err)
			}
		} else if _, err := tx.ExecContext(ctx, m.sqlFor(Postgres)); err != nil {
			return nil, false, fmt.Errorf("migration %s/%d: %w", m.component, m.version, err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(component, version) VALUES (?, ?)`, m.component, m.version); err != nil {
			return nil, false, err
		}
		if err := meter.finish(ctx, tx, key); err != nil {
			return nil, false, err
		}
		if debug {
			log.Debug("store: applied migration", "dialect", "postgres", "component", m.component, "version", m.version, "duration", time.Since(stepStart))
		}
	}
	if len(seeded) > 0 {
		meter, err := startPostgresStep(ctx, tx)
		if err != nil {
			return nil, false, err
		}
		if err := advanceIdentities(ctx, tx, seeded); err != nil {
			return nil, false, err
		}
		if err := meter.finish(ctx, tx, "identities"); err != nil {
			return nil, false, err
		}
	}
	if installing && finished {
		if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS `+freshInstallMarker); err != nil {
			return nil, false, err
		}
	}
	objects := 0
	if probe != nil && probe.Committed != nil {
		// What the batch holds now, it holds until it commits.
		if err := tx.QueryRowContext(ctx, `SELECT count(DISTINCT format('%s|%s|%s|%s|%s|%s|%s|%s|%s|%s', locktype, database, relation, page, tuple,
			virtualxid, transactionid, classid, objid, objsubid)) FROM pg_locks WHERE pid=pg_backend_pid() AND NOT fastpath`).Scan(&objects); err != nil {
			return nil, false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	if probe != nil && probe.Committed != nil {
		if err := probe.Committed(objects); err != nil {
			return nil, false, err
		}
	}
	return chunked, finished, nil
}

// tunePostgresUpgrade asks the server to check the client connection during
// long statements of the upgrade transaction, so that stopping Ether ends
// the upgrade promptly (it rolls back) instead of after the statement in
// progress, which can run for many minutes and holds its locks meanwhile.
// Servers whose platform lacks the check upgrade without it.
func tunePostgresUpgrade(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT upgrade_connection_check`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_config('client_connection_check_interval', '5s', true)`); err != nil {
		if _, err := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT upgrade_connection_check`); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT upgrade_connection_check`)
	return err
}
