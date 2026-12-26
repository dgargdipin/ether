package collections

import (
	"context"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

const scheduleBoundComponent = "collections_schedule_bound"

const postgresScheduleBound = `collection_refresh_bound(spec_json,last_built_at,build_hash,partial_build)`

var sqliteScheduleBound = earliestStoredRefresh(`CASE WHEN json_valid(spec_json) THEN json_extract(spec_json,'$.refresh') END`)

func init() {
	store.RegisterAfterVersion(scheduleBoundComponent, 1, "collections", 35)
	const indexes = `CREATE INDEX collections_specs_build_time ON collections_specs(last_built_at);
CREATE INDEX collections_specs_refresh_bound ON collections_specs((%s));`
	store.RegisterDialect(scheduleBoundComponent, 1, store.SQLite, fmt.Sprintf(indexes, sqliteScheduleBound))
	// Keep the PostgreSQL function in a separate schema step so its indexes
	// can be built by the online upgrade worker.
	const function = "collections_schedule_bound_function"
	store.RegisterAfter(function, "collections")
	store.RegisterAfter(scheduleBoundComponent, function)
	store.RegisterDialect(function, 1, store.SQLite, "")
	store.RegisterDialect(function, 1, store.Postgres, `CREATE FUNCTION collection_refresh_bound(spec_json TEXT,last_built_at BIGINT,build_hash TEXT,partial_build BIGINT)
		RETURNS BIGINT LANGUAGE SQL IMMUTABLE STRICT AS $$ SELECT `+earliestStoredRefresh(`(spec_json::jsonb->>'refresh') COLLATE "C"`)+` $$;`)
	store.RegisterDialect(scheduleBoundComponent, 1, store.Postgres, fmt.Sprintf(indexes, postgresScheduleBound))
}

// A source can raise the refresh interval. A live or partial build can have
// a shorter runtime-dependent interval, so let the scheduler handle it.
// Only trust an unambiguous JSON refresh key. Go accepts case variants and
// escaped keys, and different JSON decoders can choose different duplicates.
func earliestStoredRefresh(refresh string) string {
	const folded = `lower(replace(spec_json,'ſ','s'))`
	return fmt.Sprintf(`CASE
	WHEN last_built_at<=0 OR last_built_at>%d OR build_hash='' OR partial_build<>0 THEN 0
	WHEN length(spec_json)<>length(replace(spec_json,'\u','')) OR length(%s)-length(replace(%s,'"refresh"',''))<>9 THEN 0
	ELSE CASE %s
		WHEN 'hourly' THEN last_built_at+%d
		WHEN 'daily' THEN last_built_at+%d
		WHEN 'weekly' THEN last_built_at+%d
		ELSE 0
	END
END`, maxUnixStamp, folded, folded, refresh, refreshInterval(RefreshHourly)/time.Second,
		refreshInterval(RefreshDaily)/time.Second, refreshInterval(RefreshWeekly)/time.Second)
}

// A cold or invalidated schedule can stay empty until the earliest possible
// deadline. Both timestamp lookups seek to an index edge. A future stamp is
// due right away after a clock correction, even with a long refresh interval.
func (s *Service) scheduleQuietUntil(ctx context.Context, now time.Time, maintenance bool) time.Time {
	bound := sqliteScheduleBound
	// Until the online upgrade installs both indexes, use the usual scan.
	byBound := `collections_specs INDEXED BY collections_specs_refresh_bound`
	byBuildTime := `collections_specs INDEXED BY collections_specs_build_time`
	if store.DialectOf(s.db) == store.Postgres {
		bound = postgresScheduleBound
		byBound, byBuildTime = `collections_specs`, `collections_specs`
	}
	// Built-in Ether rows never publish a scheduled build. Check the
	// built-ins with no stored bound using the Go scheduler's rules so one
	// request-time row does not make every collection look due.
	query := `SELECT COALESCE((SELECT ` + bound + ` FROM ` + byBound + ` WHERE (` + bound + `)>0 OR builtin=0 ORDER BY ` + bound + ` LIMIT 1), ?),
		EXISTS(SELECT 1 FROM ` + byBuildTime + ` WHERE last_built_at>?),
		CASE WHEN CAST(? AS BIGINT)<>0 THEN EXISTS(SELECT 1 FROM collections_specs WHERE owner_user_id>0 AND builtin=0) ELSE FALSE END,
		EXISTS(SELECT 1 FROM ` + byBound + ` WHERE (` + bound + `)=0 AND builtin<>0)`
	var earliest int64
	var futureBuild, mayNeedCleanup, hasUnknownBuiltin bool
	// During maintenance the normal scan also removes empty private lists.
	if err := s.db.QueryRowContext(ctx, query, maxUnixStamp, now.Unix(), maintenance).Scan(&earliest, &futureBuild, &mayNeedCleanup, &hasUnknownBuiltin); err != nil || futureBuild || mayNeedCleanup {
		return time.Time{}
	}
	until := unixStamp(earliest)
	if !hasUnknownBuiltin || !now.Before(until) {
		return until
	}
	// A concurrent first build may give a built-in a positive bound after
	// the query above. Include it here to pick up its new deadline.
	rows, err := s.readSpecRows(ctx, ` WHERE builtin<>0`)
	if err != nil {
		return time.Time{}
	}
	for _, row := range rows {
		at, scheduled := s.dueAt(row)
		if !scheduled || row.seasonal() {
			continue
		}
		if now.Before(row.lastBuilt) || !now.Before(at) {
			return time.Time{}
		}
		if at.Before(until) {
			until = at
		}
	}
	return until
}
