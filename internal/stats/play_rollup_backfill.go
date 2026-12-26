package stats

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"

	"github.com/braedonsaunders/ether/internal/store"
)

// A play rollup is a table of totals of stats_plays by a span of time (a
// UTC day or hour), kept current by triggers on stats_plays. Its migration
// installs the table and the triggers and owes a backfill, which totals the
// plays already there after the server listens, a run of whole UTC days at
// a time. Until the backfill's receipt exists, readers total the plays
// themselves, as the release before the rollup did.

// playRollupDay is the span a backfill chunk is cut on. Every bucket, a day
// or an hour, lies within one.
const playRollupDay = 86400

// playRollupPlays is about how many plays one chunk totals: the chunk ends
// at the end of the day of the play this far along.
const playRollupPlays = 5000

type playRollup struct {
	table string
	// backfill is the component of the rollup's backfill.
	backfill string
	// bucket names the table's column of the span, and seconds its length.
	bucket  string
	seconds int64
	// total is the statement that inserts the totals of the plays that
	// match where, a condition on started with its own arguments.
	total func(where string) string
}

// chunk totals the plays of the next run of whole days into the rollup,
// replacing what the triggers kept of them until then. The cursor is the
// first second of the next day to total.
func (r playRollup) chunk(pg bool) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		if pg {
			// A play written during the count lands wholly before or after
			// it: the rollup's triggers share the backfill's mark
			// (store.BackfillHold), which the chunk holds. No table is held.
			if err := store.HoldBackfill(ctx, tx, r.backfill); err != nil {
				return "", false, err
			}
		}
		var low *int64
		if cursor != "" {
			var from int64
			if err := json.Unmarshal([]byte(cursor), &from); err != nil {
				return "", false, fmt.Errorf("stats: %s backfill cursor %q: %w", r.table, cursor, err)
			}
			low = &from
		}
		after, args := "1=1", []any{}
		if low != nil {
			after, args = "started>=?", []any{*low}
		}
		var started int64
		err := tx.QueryRowContext(ctx, `SELECT started FROM stats_plays WHERE `+after+` ORDER BY started LIMIT 1 OFFSET ?`,
			append(args, store.ChunkRows(ctx, playRollupPlays)-1)...).Scan(&started)
		last := errors.Is(err, sql.ErrNoRows)
		if err != nil && !last {
			return "", false, err
		}
		var high int64
		if !last {
			high = (floorDiv(started, playRollupDay) + 1) * playRollupDay
		}
		var where, bucket string
		var whereArgs, bucketArgs []any
		switch {
		case low != nil && !last:
			where, whereArgs = "started>=? AND started<?", []any{*low, high}
			bucket, bucketArgs = r.bucket+">=? AND "+r.bucket+"<?", []any{*low / r.seconds, high / r.seconds}
		case low != nil:
			where, whereArgs = "started>=?", []any{*low}
			bucket, bucketArgs = r.bucket+">=?", []any{*low / r.seconds}
		case !last:
			where, whereArgs = "started<?", []any{high}
			bucket, bucketArgs = r.bucket+"<?", []any{high / r.seconds}
		default:
			where, bucket = "1=1", "1=1"
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM `+r.table+` WHERE `+bucket, bucketArgs...); err != nil {
			return "", false, err
		}
		if _, err := tx.ExecContext(ctx, r.total(where), whereArgs...); err != nil {
			return "", false, err
		}
		return strconv.FormatInt(high, 10), last, nil
	}
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}

// registerPlayRollupBackfill registers component/1 as the backfill of the
// rollup that parent/version installs.
func registerPlayRollupBackfill(component, parent string, version int, r playRollup) {
	r.backfill = component
	store.RegisterBackfill(component, parent, version, r.chunk(false), r.chunk(true))
}
