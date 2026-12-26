package stats

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/store"
)

// Keep index membership independent of the failure badge shown on each row.
// SQLite requires the same predicate in the query and in a forced partial
// index. Delivery already covers every adapter row with bytes and every row
// with a picture, so failure classification for those rows cannot change
// index membership.
const historyRecorded = `(attempt_ms IS NULL AND ((pictured=1 OR bytes>0) OR (watched_ms>0 OR completed=1) OR ((start_failed=1 AND pictured=0) OR (ended<>0 AND played=1 AND channel_id='' AND origin<>'Catch-up' AND watched_ms=0 AND completed=0)) OR error<>''))`

func init() {
	const recordedByStart = `
CREATE INDEX stats_history_totals_by_start ON stats_plays(started,user_id,watched_ms,completed) WHERE ` + historyRecorded + `;
`
	const refusedByStart = `CREATE INDEX stats_history_refused_by_start ON stats_plays(started,user_id,watched_ms,completed) WHERE ` + historyRefused + `;`
	const recordedByViewer = `
CREATE INDEX stats_history_totals_by_viewer ON stats_plays(user_id,started,watched_ms,completed) WHERE ` + historyRecorded + `;
`
	const refusedByViewer = `CREATE INDEX stats_history_refused_by_viewer ON stats_plays(user_id,started,watched_ms,completed) WHERE ` + historyRefused + `;`
	const byStart = recordedByStart + refusedByStart
	const byViewer = recordedByViewer + refusedByViewer
	store.Register("stats", 30, byStart+byViewer)
	store.RegisterDialect("stats", 30, store.Postgres, byStart)
	store.Register("stats", 32, `SELECT 1;`)
	store.RegisterDialect("stats", 32, store.Postgres, byViewer)

	// Fresh beta.1 databases already applied these migrations with a different
	// predicate. Rebuild their recorded-play indexes for the pinned predicate.
	var sqlite, postgres strings.Builder
	for _, schema := range []*strings.Builder{&sqlite, &postgres} {
		schema.WriteString(`DROP INDEX IF EXISTS stats_history_totals_by_start;
DROP INDEX IF EXISTS stats_history_totals_by_viewer;`)
		schema.WriteString(recordedByStart + recordedByViewer)
	}
	for _, dim := range historyDimensions {
		index := `stats_history_search_` + dim.name
		create := `DROP INDEX IF EXISTS ` + index + `; CREATE INDEX ` + index +
			` ON stats_plays(` + dim.expression("") + `,started DESC`
		sqlite.WriteString(create + `,user_id,watched_ms,completed) WHERE ` + historyRecorded + `;`)
		postgres.WriteString(create + `) INCLUDE (user_id,watched_ms,completed) WHERE ` + historyRecorded + `;`)
	}
	store.Register("stats", 39, sqlite.String())
	store.RegisterDialect("stats", 39, store.Postgres, postgres.String())
}
