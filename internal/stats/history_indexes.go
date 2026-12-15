package stats

import "github.com/braedonsaunders/ether/internal/store"

func init() {
	const byStart = `
CREATE INDEX stats_history_totals_by_start ON stats_plays(started,user_id,watched_ms,completed) WHERE ` + historyRecorded + `;
CREATE INDEX stats_history_refused_by_start ON stats_plays(started,user_id,watched_ms,completed) WHERE ` + historyRefused + `;`
	const byViewer = `
CREATE INDEX stats_history_totals_by_viewer ON stats_plays(user_id,started,watched_ms,completed) WHERE ` + historyRecorded + `;
CREATE INDEX stats_history_refused_by_viewer ON stats_plays(user_id,started,watched_ms,completed) WHERE ` + historyRefused + `;`
	store.Register("stats", 30, byStart+byViewer)
	store.RegisterDialect("stats", 30, store.Postgres, byStart)
	store.Register("stats", 32, `SELECT 1;`)
	store.RegisterDialect("stats", 32, store.Postgres, byViewer)
}
