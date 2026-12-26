package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/jackc/pgx/v5/pgconn"
)

const postgresTrigramClassSQL = `SELECT quote_ident(n.nspname)||'.gin_trgm_ops'
	FROM pg_extension e JOIN pg_namespace n ON n.oid=e.extnamespace WHERE e.extname='pg_trgm'`

// pg_trgm belongs to the database, even when its objects live in a different
// schema. Serialize first installation across schema-specific migrations.
const postgresTrigramInstall = `
 IF NOT EXISTS (SELECT 1 FROM pg_extension WHERE extname='pg_trgm') THEN
  PERFORM pg_advisory_xact_lock(1165256818::bigint);
  %s
 END IF;`

// PostgresTrigramDDL builds optional indexes used by the initial catalogue
// migrations. Each statement uses %1$s for the extension's operator class.
func PostgresTrigramDDL(indexes ...string) string {
	var ddl strings.Builder
	ddl.WriteString(`DO $$ DECLARE opclass text;
BEGIN`)
	ddl.WriteString(strings.Replace(postgresTrigramInstall, "%s", `CREATE EXTENSION IF NOT EXISTS pg_trgm;`, 1))
	ddl.WriteString(`
 SELECT (` + postgresTrigramClassSQL + `) INTO opclass;
 IF opclass IS NOT NULL THEN`)
	for _, index := range indexes {
		ddl.WriteString("\n  EXECUTE format('" + strings.ReplaceAll(index, "'", "''") + "', opclass);")
	}
	ddl.WriteString(`
 END IF;
EXCEPTION WHEN OTHERS THEN
 RAISE NOTICE 'catalog: pg_trgm indexes unavailable: %', SQLERRM;
END $$;`)
	return ddl.String()
}

// PostgresEmptyTrigramIndexDDL builds a new index during a fresh install.
// Upgrades with data leave the work to the concurrent builder.
func PostgresEmptyTrigramIndexDDL(table, name, definition string) string {
	return `
DO $$ DECLARE opclass text;
BEGIN
 SELECT (` + postgresTrigramClassSQL + `) INTO opclass;
 IF opclass IS NOT NULL AND NOT EXISTS (SELECT 1 FROM ` + table + `) THEN
  EXECUTE format('CREATE INDEX IF NOT EXISTS ` + name + ` ON ` + table + ` ` + strings.ReplaceAll(definition, "'", "''") + `', opclass);
 END IF;
END $$;`
}

func init() {
	var upper, lower strings.Builder
	for _, span := range unicode.CaseRanges {
		for cp := span.Lo; cp <= span.Hi; cp++ {
			r := rune(cp)
			if folded := unicode.ToLower(r); folded != r {
				upper.WriteRune(r)
				lower.WriteRune(folded)
			}
		}
	}
	Register("search_unicode", 1, `SELECT 1;`)
	RegisterDialect("search_unicode", 1, Postgres, `
CREATE FUNCTION ether_search_lower(text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
 SELECT CASE WHEN octet_length($1)=length($1)
 THEN translate($1,'ABCDEFGHIJKLMNOPQRSTUVWXYZ','abcdefghijklmnopqrstuvwxyz')
 ELSE translate($1,'`+upper.String()+`','`+lower.String()+`') END
$$;
CREATE FUNCTION ether_search_key(text) RETURNS text
LANGUAGE sql IMMUTABLE STRICT PARALLEL SAFE AS $$
 SELECT encode(convert_to($1,'UTF8'),'hex')
$$;`)
}

// PostgresSearchPattern supplies ASCII trigrams even for UTF-8 text under C.
// A match must be rechecked against the folded text, since a hex substring can
// start at the second digit of a byte.
func PostgresSearchPattern(folded string) string {
	return "%" + hex.EncodeToString([]byte(folded)) + "%"
}

// PostgresTrigramClass returns the extension's qualified GIN operator class.
// Its schema may differ from the application's search path.
func PostgresTrigramClass(ctx context.Context, conn *sql.Conn) (string, error) {
	var name string
	err := conn.QueryRowContext(ctx, `SELECT COALESCE((`+postgresTrigramClassSQL+`), '')`).Scan(&name)
	return name, err
}

const postgresIndexName = `quote_ident(current_schema())||'.'||quote_ident(?)`

func PostgresIndexValid(ctx context.Context, db Querier, name string) (bool, error) {
	var valid bool
	err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT indisvalid FROM pg_index WHERE indexrelid=to_regclass(`+postgresIndexName+`)),false)`, name).Scan(&valid)
	return valid, err
}

// TryPostgresIndexBuild reserves one session for the DDL. Its schema lock
// excludes migrations, and its database-wide lock serializes builders that
// can wait on each other's snapshots even across schemas. Both locks survive
// the internal transactions of CREATE INDEX CONCURRENTLY.
//
// It never waits for a session another builder holds: a builder that
// blocked on the lock would hold a snapshot the holder's concurrent build
// waits for, and PostgreSQL would end one of them as a deadlock. Instead,
// once this process releases the session it tells what OnIndexBuildReleased
// registered for db, so work that found the session taken is picked up when
// the holder is done. A build that hits a lock timeout or a deadlock
// reports (false, nil): its caller tries again later.
func TryPostgresIndexBuild(ctx context.Context, db *sql.DB, build func(*sql.Conn) error) (bool, error) {
	held, err := tryPostgresIndexBuild(ctx, db, build)
	if postgresLockConflict(err) {
		return false, nil
	}
	return held && err == nil, err
}

// TryPostgresIndexBuildOrWait is TryPostgresIndexBuild that also reports
// busy: another builder held the session, so build did not run. Its caller
// runs again when the session is released (OnIndexBuildReleased) instead
// of at its next turn. A lock conflict of build itself is not busy: the
// release that follows it is the caller's own.
func TryPostgresIndexBuildOrWait(ctx context.Context, db *sql.DB, build func(*sql.Conn) error) (done, busy bool, err error) {
	held, err := tryPostgresIndexBuild(ctx, db, build)
	if postgresLockConflict(err) {
		return false, false, nil
	}
	return held && err == nil, !held && err == nil, err
}

// postgresLockConflict reports a lock timeout (55P03) or a deadlock (40P01).
func postgresLockConflict(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "55P03" || pgErr.Code == "40P01")
}

// postgresDeadlock reports a deadlock (40P01).
func postgresDeadlock(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "40P01"
}

// indexBuildUnlockTimeout bounds the release of the index-build session. On
// a connection that stopped answering (a network partition mid-build) the
// release would otherwise wait for TCP keepalive, and the server's shutdown
// waits for the builder. Discarding the session releases the locks too, once
// PostgreSQL notices it is gone.
const indexBuildUnlockTimeout = 5 * time.Second

// tryPostgresIndexBuild is TryPostgresIndexBuild reporting held, whether it
// took the session (and so ran build), and build's own error as it is,
// lock timeouts and deadlocks included. Without the session it returns
// (false, nil), or the error that kept it from asking for it.
//
// While a node's open waits for the migration lock it holds the "opener
// waiting" marker (beginPostgresMigration), and a builder that takes the
// session then hands it back at once, as if another held it: the open is
// owed the session next. That hand-back is not a release: whoever is told
// would only find the marker again. The open's own end is (indexBuildReleased
// after the migration, and the server's announcement once it is up).
func tryPostgresIndexBuild(ctx context.Context, db *sql.DB, build func(*sql.Conn) error) (held bool, err error) {
	held, _, err = tryPostgresIndexBuildFrom(ctx, db, build)
	return held, err
}

// indexBuildRefusal is why tryPostgresIndexBuildFrom did not take the
// session.
type indexBuildRefusal int

const (
	// sessionTaken: another session holds this schema's migration lock.
	sessionTaken indexBuildRefusal = iota
	// openerOwed: an open of this release waits for the lock (the "opener
	// waiting" marker) and announces when it is done.
	openerOwed
	// buildElsewhere: a build of another schema holds the database-wide
	// lock.
	buildElsewhere
)

// tryPostgresIndexBuildFrom is tryPostgresIndexBuild, also saying, when it
// did not take the session, why.
func tryPostgresIndexBuildFrom(ctx context.Context, db *sql.DB, build func(*sql.Conn) error) (held bool, refused indexBuildRefusal, err error) {
	released := false
	defer func() {
		// After the session is closed and its locks are released. An unlock
		// that did not finish (a connection that stopped answering) may
		// leave them held until PostgreSQL notices the session is gone:
		// nobody is told the session is free, and the next database check
		// picks up what waits for it.
		if held && released {
			indexBuildReleased(db)
		}
	}()
	conn, err := BackgroundDB(db).Conn(ctx)
	if err != nil {
		return false, sessionTaken, err
	}
	defer conn.Close()
	var acquired bool
	err = conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(?, hashtext(current_schema()))`, migrationLockKey).Scan(&acquired)
	if err != nil || acquired {
		defer func() {
			// Release the locks before the session is discarded, so that
			// whoever is told the session is free finds it free. Then
			// discard it, which also drops its lock_timeout setting and any
			// lock a cancelled acquisition may have left uncertain.
			unlock, cancel := context.WithTimeout(context.WithoutCancel(ctx), indexBuildUnlockTimeout)
			defer cancel()
			_, uerr := conn.ExecContext(unlock, `SELECT pg_advisory_unlock_all()`)
			released = uerr == nil
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}()
	}
	if err != nil || !acquired {
		return false, sessionTaken, err
	}
	// Taking the marker alone means no open waits; it is let go in the same
	// statement, so a waiting open finds it free at its next try.
	var openerWaiting bool
	if err := conn.QueryRowContext(ctx, `SELECT CASE WHEN pg_try_advisory_lock(?, hashtext(current_schema()))
		THEN NOT pg_advisory_unlock(?, hashtext(current_schema())) ELSE true END`, openerWaitingKey, openerWaitingKey).Scan(&openerWaiting); err != nil || openerWaiting {
		return false, openerOwed, err
	}
	// The database-wide lock is not announced across schemas: a builder
	// that finds it held by another schema's build stops (queued, for the
	// repair) and is not told when that build ends, since that schema's
	// releases go to its own nodes. The next database check picks it up.
	// Announcing this schema's hand-back here instead would only wake this
	// schema's other queued builders into the same held lock, each waking
	// the next, for as long as the other build runs. Several Ether schemas
	// in one database is rare (ResetSchema, a search_path per server).
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(CAST(? AS BIGINT))`, lockHash("background-index-build")).Scan(&acquired); err != nil || !acquired {
		return false, buildElsewhere, err
	}
	held = true
	if _, err := conn.ExecContext(ctx, `SET lock_timeout = '500ms'`); err != nil {
		return true, 0, err
	}
	return true, 0, build(conn)
}

// waitIndexBuildSession waits until whoever holds this schema's migration
// lock lets it go, and reports whether it did; it returns at once (false,
// nil) when a build of this release or 0.4.1 holds the session, or another
// schema's build the database-wide lock. Those say when they are done. The
// holder it waits for is a node's open or a build between its two locks:
// an open of an older release (0.4.1 holds the lock for its whole
// migration transaction and announces nothing), or a node that crashed,
// whose session PostgreSQL ends. It then lets the lock go at once and tells
// (indexBuildReleased), so that the passes of this node and of the others
// try the session again.
//
// The wait is one statement blocked on the lock, which holds a snapshot,
// and every CREATE INDEX CONCURRENTLY waits for snapshots older than its
// own: a build running while this waits would wait for it, and PostgreSQL
// would end one of them as a deadlock. So it first takes the database-wide
// build lock, which every builder (this release's and 0.4.1's) takes right
// after the migration lock, and only by trying: no build can start while
// this waits, and a builder that holds the migration lock without it gives
// both back at its next statement. Nothing ever waits for the build lock
// itself, and an open's migration runs no concurrent build, so nothing this
// waits for waits for it. The session holds nothing else, and is discarded
// afterwards.
func waitIndexBuildSession(ctx context.Context, db *sql.DB) (bool, error) {
	conn, err := BackgroundDB(db).Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	acquired := false
	defer func() {
		unlock, cancel := context.WithTimeout(context.WithoutCancel(ctx), indexBuildUnlockTimeout)
		_, uerr := conn.ExecContext(unlock, `SELECT pg_advisory_unlock_all()`)
		cancel()
		_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		if acquired && uerr == nil {
			indexBuildReleased(db)
		}
	}()
	var free bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(CAST(? AS BIGINT))`, lockHash("background-index-build")).Scan(&free); err != nil || !free {
		return false, err
	}
	for _, set := range []string{`SET lock_timeout = 0`, `SET statement_timeout = 0`} {
		if _, err := conn.ExecContext(ctx, set); err != nil {
			return false, err
		}
	}
	if _, err := conn.ExecContext(ctx, `SELECT pg_advisory_lock(?, hashtext(current_schema()))`, migrationLockKey); err != nil {
		return false, err
	}
	acquired = true
	return true, nil
}

type indexBuildReleasedHook struct {
	db       *sql.DB
	released func(resume bool)
}

var indexBuildReleasedHooks sync.Map // *sql.DB (either pool) -> indexBuildReleasedHook

// OnIndexBuildReleased registers released to run, in its own goroutine, each
// time this process releases the index-build session of db
// (TryPostgresIndexBuild) after holding it; nil removes it. resume is
// NoteIndexBuildReleased's answer for the release, which this package has
// already noted: the server starts the queued missing-index repair pass
// with it (ResumeIndexRepair) and tells the other nodes of its cluster, who
// note it themselves.
func OnIndexBuildReleased(db *sql.DB, released func(resume bool)) {
	for _, pool := range []*sql.DB{db, BackgroundDB(db)} {
		if released == nil {
			indexBuildReleasedHooks.Delete(pool)
		} else {
			indexBuildReleasedHooks.Store(pool, indexBuildReleasedHook{db, released})
		}
	}
}

func indexBuildReleased(db *sql.DB) {
	v, ok := indexBuildReleasedHooks.Load(db)
	if !ok {
		NoteIndexBuildReleased(db)
		return
	}
	hook := v.(indexBuildReleasedHook)
	// Noted before the builder goes on: a repair pass that tries the
	// session after this point is not told about this release.
	resume := NoteIndexBuildReleased(hook.db)
	go hook.released(resume)
}

// DropPostgresIndex removes index name with DROP INDEX CONCURRENTLY, in the
// locked session supplied by TryPostgresIndexBuild, as BuildPostgresIndex
// builds one: the session's lock_timeout does not apply. The drop waits for
// the transactions that use the index to end and blocks no read or write of
// its table meanwhile. An index that is not there is already dropped.
func DropPostgresIndex(ctx context.Context, conn *sql.Conn, name string) (err error) {
	var qualified string
	if err := conn.QueryRowContext(ctx, `SELECT `+postgresIndexName, name).Scan(&qualified); err != nil {
		return err
	}
	restore, err := postgresNoLockTimeout(ctx, conn)
	if err != nil {
		return err
	}
	defer func() {
		if rerr := restore(); err == nil {
			err = rerr
		}
	}()
	if _, err := conn.ExecContext(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+qualified); err != nil {
		return fmt.Errorf("drop index %s: %w", name, err)
	}
	return nil
}

// postgresNoLockTimeout sets the session's lock_timeout to 0 for a
// concurrent index statement; restore sets it back.
func postgresNoLockTimeout(ctx context.Context, conn *sql.Conn) (restore func() error, err error) {
	var timeout string
	if err := conn.QueryRowContext(ctx, `SELECT current_setting('lock_timeout')`).Scan(&timeout); err != nil {
		return nil, err
	}
	if _, err := conn.ExecContext(ctx, `SET lock_timeout = 0`); err != nil {
		return nil, err
	}
	return func() error {
		_, err := conn.ExecContext(context.WithoutCancel(ctx), `SELECT set_config('lock_timeout', ?, false)`, timeout)
		return err
	}, nil
}

// BuildPostgresIndex uses the locked session supplied by TryPostgresIndexBuild.
// Only an invalid leftover index is dropped before creating its replacement.
//
// The session's lock_timeout does not apply to the concurrent statements.
// CREATE INDEX CONCURRENTLY scans the table and then waits for every
// transaction older than its snapshot; with a timeout, one transaction that
// ran longer than it failed the build after the whole scan, left the index
// invalid, and the next attempt dropped it and scanned again, for as long as
// such transactions kept coming. Neither statement blocks reads or writes
// while it waits: the table lock it takes conflicts only with other schema
// changes and VACUUM.
func BuildPostgresIndex(ctx context.Context, conn *sql.Conn, name, definition string) error {
	return buildPostgresIndex(ctx, conn, name, definition, false)
}

// buildPostgresIndex is BuildPostgresIndex for a unique index too.
func buildPostgresIndex(ctx context.Context, conn *sql.Conn, name, definition string, unique bool) (err error) {
	var qualified string
	var valid sql.NullBool
	err = conn.QueryRowContext(ctx, `SELECT name, (SELECT indisvalid FROM pg_index WHERE indexrelid=to_regclass(name))
		FROM (SELECT `+postgresIndexName+` AS name) index_name`, name).Scan(&qualified, &valid)
	if err != nil || valid.Bool {
		return err
	}
	restore, err := postgresNoLockTimeout(ctx, conn)
	if err != nil {
		return err
	}
	defer func() {
		if rerr := restore(); err == nil {
			err = rerr
		}
	}()
	if valid.Valid {
		if _, err := conn.ExecContext(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+qualified); err != nil {
			return fmt.Errorf("drop invalid index %s: %w", name, err)
		}
	}
	create := `CREATE INDEX CONCURRENTLY `
	if unique {
		create = `CREATE UNIQUE INDEX CONCURRENTLY `
	}
	if _, err := conn.ExecContext(ctx, create+name+` ON `+definition); err != nil {
		return fmt.Errorf("build index %s: %w", name, err)
	}
	return nil
}
