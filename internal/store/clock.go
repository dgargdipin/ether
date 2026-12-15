package store

import "context"

// ClockMillisSQL is the database's current Unix time in milliseconds.
// PostgreSQL's clock_timestamp advances within a transaction, so callers
// can sample it after taking a lock.
func ClockMillisSQL(d Dialect) string {
	if d == Postgres {
		return `CAST(FLOOR(EXTRACT(EPOCH FROM clock_timestamp()) * 1000) AS BIGINT)`
	}
	return `CAST(ROUND(unixepoch('subsec') * 1000) AS INTEGER)`
}

func ClockMillis(ctx context.Context, d Dialect, q Querier) (int64, error) {
	var ms int64
	err := q.QueryRowContext(ctx, "SELECT "+ClockMillisSQL(d)).Scan(&ms)
	return ms, err
}
