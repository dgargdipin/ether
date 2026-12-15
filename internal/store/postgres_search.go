package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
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

func PostgresIndexValid(ctx context.Context, db *sql.DB, name string) (bool, error) {
	var valid bool
	err := db.QueryRowContext(ctx, `SELECT COALESCE((SELECT indisvalid FROM pg_index WHERE indexrelid=to_regclass(`+postgresIndexName+`)),false)`, name).Scan(&valid)
	return valid, err
}

// TryPostgresIndexBuild reserves one session for the DDL. Its schema lock
// excludes migrations, and its database-wide lock serializes builders that
// can wait on each other's snapshots even across schemas. Both locks survive
// the internal transactions of CREATE INDEX CONCURRENTLY.
func TryPostgresIndexBuild(ctx context.Context, db *sql.DB, build func(*sql.Conn) error) (bool, error) {
	conn, err := db.Conn(ctx)
	if err != nil {
		return false, err
	}
	defer conn.Close()
	var acquired bool
	err = conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(?, hashtext(current_schema()))`, migrationLockKey).Scan(&acquired)
	if err != nil || acquired {
		// Discard the session to release the lock and its lock_timeout setting,
		// including when cancellation leaves the lock acquisition uncertain.
		defer conn.Raw(func(any) error { return driver.ErrBadConn })
	}
	if err != nil || !acquired {
		return false, err
	}
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock(CAST(? AS BIGINT))`, lockHash("background-index-build")).Scan(&acquired); err != nil || !acquired {
		return false, err
	}
	if _, err := conn.ExecContext(ctx, `SET lock_timeout = '500ms'`); err != nil {
		return false, err
	}
	err = build(conn)
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && (pgErr.Code == "55P03" || pgErr.Code == "40P01") {
		return false, nil
	}
	return err == nil, err
}

// BuildPostgresIndex uses the locked session supplied by TryPostgresIndexBuild.
// Only an invalid leftover index is dropped before creating its replacement.
func BuildPostgresIndex(ctx context.Context, conn *sql.Conn, name, definition string) error {
	var qualified string
	var valid sql.NullBool
	err := conn.QueryRowContext(ctx, `SELECT name, (SELECT indisvalid FROM pg_index WHERE indexrelid=to_regclass(name))
		FROM (SELECT `+postgresIndexName+` AS name) index_name`, name).Scan(&qualified, &valid)
	if err != nil || valid.Bool {
		return err
	}
	if valid.Valid {
		if _, err := conn.ExecContext(ctx, `DROP INDEX CONCURRENTLY IF EXISTS `+qualified); err != nil {
			return fmt.Errorf("drop invalid index %s: %w", name, err)
		}
	}
	if _, err := conn.ExecContext(ctx, `CREATE INDEX CONCURRENTLY `+name+` ON `+definition); err != nil {
		return fmt.Errorf("build index %s: %w", name, err)
	}
	return nil
}
