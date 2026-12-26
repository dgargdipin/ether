package availability

import (
	"context"
	"database/sql"
	"math"
	"strconv"

	"github.com/braedonsaunders/ether/internal/store"
)

// availability_title_checks held the per-title probe schedule that
// f36168ba4 removed. Nothing has written it since, and its rows (a
// next_check long past, a last check from the day of that upgrade) read as
// checks that stopped running. The table is dropped after the server
// listens: its rows go a page at a time, then the empty table.
const titleChecksRetired = "availability_title_checks_retired"

const titleChecksRetirePage = 2000

func init() {
	store.RegisterAfter(titleChecksRetired, "availability", "availability_coverage", "availability_gate",
		"availability_check_policy", "availability_checks_retention", "availability_console_reads")
	store.Register(titleChecksRetired, 1, "")
	store.RegisterSQLiteChunks(titleChecksRetired, 1, retireTitleChecks)
	store.RegisterPostgresChunks(titleChecksRetired, 1, retireTitleChecks)
	store.RegisterSQLiteSchemaChanges(titleChecksRetired, 1, `DROP TABLE availability_title_checks;`)
	store.RegisterRetiredTable("availability_title_checks")
}

// retireTitleChecks deletes one page of rows per call and drops the table
// once it is empty. The first call, which an online upgrade makes before
// the server listens, does nothing.
func retireTitleChecks(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
	if cursor == "" {
		return strconv.FormatInt(math.MinInt64, 10), false, nil
	}
	if cursor == "drop" {
		_, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS availability_title_checks`)
		return cursor, err == nil, err
	}
	after, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil {
		return cursor, false, err
	}
	var last sql.NullInt64
	if err := tx.QueryRowContext(ctx, `SELECT MAX(rating_key) FROM (
		SELECT rating_key FROM availability_title_checks WHERE rating_key>? ORDER BY rating_key LIMIT ?
	) page`, after, titleChecksRetirePage).Scan(&last); err != nil {
		return cursor, false, err
	}
	if !last.Valid {
		// Persist the drop phase before dropping the table. PostgreSQL can
		// restart between committing the drop and recording the migration.
		return "drop", false, nil
	}
	_, err = tx.ExecContext(ctx, `DELETE FROM availability_title_checks WHERE rating_key>? AND rating_key<=?`, after, last.Int64)
	return strconv.FormatInt(last.Int64, 10), false, err
}
