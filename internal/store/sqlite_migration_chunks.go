package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

type sqliteRepair struct {
	pendingSQL string
	batch      func(context.Context, *sql.Tx) (bool, error)
}

func migrateSQLiteChunks(ctx context.Context, db *sql.DB, m migration) error {
	if _, err := db.ExecContext(ctx, createMigrationProgress); err != nil {
		return err
	}
	if m.sqliteFill != nil {
		if err := runSQLiteFill(ctx, db, m); err != nil {
			return err
		}
	}
	return runSQLiteMigrationChunks(ctx, db, func() (bool, error) {
		return migrateSQLiteChunk(ctx, db, m)
	})
}

// runSQLiteFill runs a migration's fill (RegisterSQLiteFill) from its beginning
// to its end, after the chunk that installs the schema.
func runSQLiteFill(ctx context.Context, db *sql.DB, m migration) (err error) {
	var begun bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migration_progress WHERE component=? AND version=? AND cursor<>'')`,
		m.component, m.version).Scan(&begun); err != nil {
		return err
	}
	if !begun {
		if done, err := migrateSQLiteChunk(ctx, db, m); err != nil || done {
			return err
		}
	}
	fill := m.sqliteFill(db)
	defer func() { err = errors.Join(err, fill.Close()) }()
	return runSQLiteMigrationChunks(ctx, db, func() (bool, error) { return fill.Next(ctx) })
}

func migrateSQLiteRepair(ctx context.Context, db *sql.DB, repair *sqliteRepair) error {
	var pending bool
	if err := db.QueryRowContext(ctx, repair.pendingSQL).Scan(&pending); err != nil || !pending {
		return err
	}
	return runSQLiteMigrationChunks(ctx, db, func() (bool, error) {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return false, err
		}
		defer tx.Rollback()
		done, err := repair.batch(ctx, tx)
		if err != nil {
			return false, err
		}
		return done, tx.Commit()
	})
}

func runSQLiteMigrationChunks(ctx context.Context, db *sql.DB, chunk func() (bool, error)) error {
	gate := gateOfDB(ctx, db)
	for {
		gate.extendMaintenance(time.Now().Add(maintenanceHold))
		done, err := chunk()
		if err != nil {
			return err
		}
		// Startup has no automatic checkpoint. Copy frames outside the
		// writer gate after commit so SQLite can reuse the WAL rather than
		// making later chunks search through an increasingly large log.
		// A reader holding an older snapshot limits the copy; it does not
		// wait for the migration or have its snapshot invalidated.
		if err := CheckpointBulkWrite(ctx, db); err != nil {
			return err
		}
		if done {
			return nil
		}
	}
}

func migrateSQLiteChunk(ctx context.Context, db *sql.DB, m migration) (bool, error) {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	done, err := migrateSQLiteChunkTx(ctx, tx, m, false)
	if err != nil {
		return false, err
	}
	return done, tx.Commit()
}

// migrateSQLiteChunkTx advances a chunked migration by one chunk inside tx
// and reports whether the migration is now recorded. An online chunk leaves
// statistics for new indexes to the index builder and scheduled maintenance:
// a full ANALYZE is not a bounded writer hold.
func migrateSQLiteChunkTx(ctx context.Context, tx *sql.Tx, m migration, online bool) (bool, error) {
	var applied bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE component=? AND version=?)`,
		m.component, m.version).Scan(&applied); err != nil || applied {
		return applied, err
	}
	var cursor string
	if err := tx.QueryRowContext(ctx, `SELECT cursor FROM schema_migration_progress WHERE component=? AND version=?`,
		m.component, m.version).Scan(&cursor); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	next, done, err := m.sqliteChunk(ctx, tx, cursor)
	if err != nil {
		return false, err
	}
	switch {
	case done:
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migrations(component,version) VALUES(?,?)`, m.component, m.version); err != nil {
			return false, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM schema_migration_progress WHERE component=? AND version=?`, m.component, m.version); err != nil {
			return false, err
		}
		if !online {
			if err := analyseNewIndexes(ctx, tx); err != nil {
				return false, err
			}
			if err := reloadSQLiteChunkStatistics(ctx, tx); err != nil {
				return false, err
			}
		}
	case next == cursor:
		return false, fmt.Errorf("chunk did not advance its cursor")
	default:
		if _, err := tx.ExecContext(ctx, `INSERT INTO schema_migration_progress(component,version,cursor) VALUES(?,?,?)
			ON CONFLICT(component,version) DO UPDATE SET cursor=excluded.cursor`, m.component, m.version, next); err != nil {
			return false, err
		}
	}
	return done, nil
}

// reloadSQLiteChunkStatistics ensures every pooled SQLite connection —
// including the connection committing this final chunk — reloads sqlite_stat1
// rows written by earlier chunks in a chunked migration.
func reloadSQLiteChunkStatistics(ctx context.Context, tx *sql.Tx) error {
	var stats int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM sqlite_schema WHERE name='sqlite_stat1'`).Scan(&stats); err != nil || stats == 0 {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP VIEW IF EXISTS store_statistics_reload`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE VIEW store_statistics_reload AS SELECT 1`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP VIEW store_statistics_reload`); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, `ANALYZE sqlite_schema`)
	return err
}
