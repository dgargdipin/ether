package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"regexp"
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// The Continue Watching projection (continue_projection.go) is filled after
// the server listens, in chunks of history and watch rows. Its triggers keep
// what is already projected current; a chunk adds what its range is missing
// and merges its newest play into each series' leader. Until the backfill
// is done, readers read through ContinueTables, which computes the same rows
// from the history for the one viewer a query asks about, as v0.4.1 read
// the history.

const continueProjectionBackfill = "state_continue_projection_backfill"

// continueProjectionRows is the most source rows one chunk projects.
const continueProjectionRows = 2000

func continueProjectionChunk(pg bool) store.BackfillChunk {
	return func(ctx context.Context, tx *sql.Tx, cursor string) (string, bool, error) {
		var at struct {
			Source int    `json:"source"`
			Key    string `json:"key,omitempty"`
		}
		if cursor != "" {
			if err := json.Unmarshal([]byte(cursor), &at); err != nil {
				return "", false, err
			}
		}
		src := continueSources[at.Source]
		r, err := store.NextKeyRange(ctx, tx, src.table, "s", src.order, at.Key, continueProjectionRows)
		if err != nil {
			return "", false, err
		}
		candidates := "state_continue_" + src.name + "_candidates"
		leaders := "state_continue_" + src.name + "_leaders"
		if pg {
			// The triggers serialise each viewer's projection on an advisory
			// lock, and change it as a source row changes. Take both for the
			// range, viewers in order.
			if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('state_continue:' || CAST(v.user_id AS TEXT),0))"+
				" FROM (SELECT DISTINCT s.user_id FROM "+src.table+" s WHERE "+r.Where+" ORDER BY s.user_id) v", r.Args...); err != nil {
				return "", false, err
			}
			if _, err := tx.ExecContext(ctx, "SELECT 1 FROM "+src.table+" s WHERE "+r.Where+" ORDER BY "+src.order+" FOR SHARE", r.Args...); err != nil {
				return "", false, err
			}
		}
		projected := continueProjection(src, pg, "s", " FROM "+src.table+" s") + " AND " + r.Where
		if _, err := tx.ExecContext(ctx, "INSERT INTO "+candidates+"(user_id,source_id,rating_key,series,stamp) "+projected+
			" ON CONFLICT(user_id,source_id) DO NOTHING", r.Args...); err != nil {
			return "", false, err
		}
		if _, err := tx.ExecContext(ctx, "INSERT INTO "+leaders+"(user_id,source_id,rating_key,series,stamp) "+
			continueLeaders("("+projected+")")+
			" ON CONFLICT(user_id,series) DO UPDATE SET source_id=excluded.source_id,rating_key=excluded.rating_key,stamp=excluded.stamp"+
			" WHERE excluded.stamp>"+leaders+".stamp OR (excluded.stamp="+leaders+".stamp AND excluded.source_id>="+leaders+".source_id)",
			r.Args...); err != nil {
			return "", false, err
		}
		at.Key = r.Next
		if r.Last {
			if at.Source++; at.Source == len(continueSources) {
				return "", true, nil
			}
			at.Key = ""
		}
		next, err := json.Marshal(at)
		return string(next), false, err
	}
}

var continueTableName = regexp.MustCompile(`\bstate_continue_(history|watch)_(candidates|leaders)\b(\s+(?:AS\s+)?([A-Za-z_][A-Za-z_0-9]*))?`)

// continueKeywords are what may follow a table name that is not its alias.
var continueKeywords = map[string]bool{
	"WHERE": true, "JOIN": true, "LEFT": true, "INNER": true, "CROSS": true, "ON": true, "ORDER": true,
	"GROUP": true, "LIMIT": true, "UNION": true, "USING": true, "WINDOW": true, "HAVING": true,
}

// ContinueTables returns query, reading the Continue Watching projection,
// as it should run on db now: unchanged once the projection is filled, and
// until then with each projection table replaced by the same rows computed
// from the history. Queries read one viewer's rows at a time, so the
// computed rows are that viewer's.
func ContinueTables(ctx context.Context, db *sql.DB, query string) (string, error) {
	ready, err := store.Applied(ctx, db, continueProjectionBackfill, 1)
	if err != nil || ready {
		return query, err
	}
	pg := store.DialectOf(db) == store.Postgres
	return continueTableName.ReplaceAllStringFunc(query, func(match string) string {
		parts := continueTableName.FindStringSubmatch(match)
		var src continueSource
		for _, s := range continueSources {
			if s.name == parts[1] {
				src = s
			}
		}
		derived := continueProjection(src, pg, "s", " FROM "+src.table+" s")
		if parts[2] == "leaders" {
			derived = continueLeaders("(" + derived + ")")
		}
		alias, rest := parts[4], parts[3]
		if alias == "" || continueKeywords[strings.ToUpper(alias)] {
			// No alias: name the rows as the table was named.
			return "(" + derived + ") AS state_continue_" + parts[1] + "_" + parts[2] + rest
		}
		return "(" + derived + ") " + alias
	}), nil
}
