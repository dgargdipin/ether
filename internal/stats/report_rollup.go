package stats

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

const (
	reportTitleKey = "CASE WHEN channel_id='' AND rating_key>0 THEN rating_key ELSE 0 END"
	reportFallback = "CASE WHEN channel_id='' AND rating_key<=0 THEN title ELSE '' END"
	reportLabel    = "CASE WHEN channel_id<>'' THEN COALESCE(NULLIF(channel_name,''),title) ELSE title END"
)

type reportRollup struct {
	name, grain  string
	keys, totals []reportColumn
}

type reportColumn struct{ name, typ, expr string }

var reportMetrics = []reportColumn{
	{"plays", "BIGINT", "1"}, {"completed", "BIGINT", "completed"},
	{"watched_ms", "BIGINT", "watched_ms"}, {"bytes", "BIGINT", "bytes"},
	{"bitrate_bytes", "BIGINT", "CASE WHEN watched_ms>0 THEN bytes ELSE 0 END"},
	{"bitrate_time", "BIGINT", "CASE WHEN watched_ms>0 THEN watched_ms ELSE 0 END"},
}

var reportViewers = reportRollup{"stats_report_viewer_hours", sourcePlayHour, []reportColumn{
	{"user_id", "BIGINT", "user_id"}, {"username", "TEXT", "username"},
}, reportMetrics}

var reportTitles = reportRollup{"stats_report_title_hours", sourcePlayHour, []reportColumn{
	{"user_id", "BIGINT", "user_id"}, {"channel_id", "TEXT", "channel_id"},
	{"title_key", "BIGINT", reportTitleKey}, {"fallback", "TEXT", reportFallback},
	{"label", "TEXT", reportLabel}, {"rating_key", "BIGINT", "rating_key"},
}, reportMetrics[:4]}

var reportBreakdown = reportRollup{"stats_report_breakdown_minutes", "started/60", []reportColumn{
	{"user_id", "BIGINT", "user_id"}, {"delivery", "TEXT", deliveryKind},
	{"origin", "TEXT", "origin"}, {"uhd", "BIGINT", "uhd"}, {"hdr", "BIGINT", "hdr"},
	{"remote", "BIGINT", "remote"}, {"live", "BIGINT", "CASE WHEN channel_id<>'' THEN 1 ELSE 0 END"},
	{"kind", "BIGINT", "rating_key/1000000000000000"}, {"platform", "TEXT", "platform"},
}, reportMetrics[:4]}

// Peak concurrency needs the order of transitions within an hour. Keep net
// changes at each second and an hourly sum for the opening balance.
var reportEdges = reportRollup{"stats_report_edges", "edge_at", []reportColumn{
	{"user_id", "BIGINT", "user_id"}, {"is_open", "BIGINT", "is_open"},
}, []reportColumn{{"delta", "BIGINT", "delta"}}}

var reportEdgeHours = reportRollup{"stats_report_edge_hours", "edge_at/3600 - CASE WHEN edge_at%3600<0 THEN 1 ELSE 0 END", reportEdges.keys, reportEdges.totals}

func (r reportRollup) keyNames() string {
	names := []string{"bucket"}
	for _, key := range r.keys {
		names = append(names, key.name)
	}
	return strings.Join(names, ",")
}

func (r reportRollup) columns() []reportColumn {
	return append(append([]reportColumn(nil), r.keys...), r.totals...)
}

func (r reportRollup) schema() string {
	columns := []string{"bucket BIGINT NOT NULL"}
	for _, col := range r.columns() {
		columns = append(columns, col.name+" "+col.typ+" NOT NULL")
	}
	return "CREATE TABLE " + r.name + "(" + strings.Join(columns, ",") + ",PRIMARY KEY(" +
		r.keyNames() + ")); CREATE INDEX " + r.name + "_viewer ON " + r.name + "(user_id,bucket);"
}

func (r reportRollup) contributions(source, sign string) string {
	filter := summaryPlayFilter
	if r.name == reportEdges.name || r.name == reportEdgeHours.name {
		source = "(SELECT started AS edge_at,user_id,CASE WHEN ended=0 THEN 1 ELSE 0 END AS is_open,1 AS delta FROM " +
			source + " WHERE (ended=0 OR ended>started) AND " + filter +
			" UNION ALL SELECT ended AS edge_at,user_id,0 AS is_open,-1 AS delta FROM " +
			source + " WHERE ended<>0 AND ended>started AND " + filter + ") AS edges"
		filter = "1=1"
	}
	cols := []string{r.grain + " AS bucket"}
	for _, key := range r.keys {
		cols = append(cols, key.expr+" AS "+key.name)
	}
	for _, metric := range r.totals {
		cols = append(cols, sign+"*("+metric.expr+") AS "+metric.name)
	}
	return "SELECT " + strings.Join(cols, ",") + " FROM " + source + " WHERE " + filter
}

func (r reportRollup) apply(changes string) string {
	keys := r.keyNames()
	columns, sums, updates := keys, keys, []string{}
	for _, metric := range r.totals {
		columns += "," + metric.name
		sums += ",SUM(" + metric.name + ")"
		updates = append(updates, metric.name+"="+r.name+"."+metric.name+"+excluded."+metric.name)
	}
	return "INSERT INTO " + r.name + "(" + columns + ") SELECT " + sums +
		" FROM (" + changes + ") AS changes GROUP BY " + keys + " HAVING SUM(" + r.totals[0].name + ")<>0" + r.metricChanges() + " ORDER BY " + keys +
		" ON CONFLICT(" + keys + ") DO UPDATE SET " + strings.Join(updates, ",") + ";"
}

func (r reportRollup) metricChanges() string {
	var clause strings.Builder
	for _, metric := range r.totals[1:] {
		clause.WriteString(" OR SUM(" + metric.name + ")<>0")
	}
	return clause.String()
}

func (r reportRollup) prune(removed string) string {
	keys := r.keyNames()
	return "DELETE FROM " + r.name + " WHERE " + r.totals[0].name + "=0 AND (" + keys + ") IN (SELECT " +
		keys + " FROM (" + removed + ") AS previous);"
}

func init() {
	const component = "stats_report_rollup"
	store.RegisterAfter(component, "stats")
	rollups := []reportRollup{reportViewers, reportTitles, reportBreakdown, reportEdges, reportEdgeHours}
	var schema, sqlite, postgres strings.Builder
	// Raw name lookups are needed only when the rollup found conflicting
	// nonempty names for a title or viewer in the window.
	schema.WriteString("CREATE INDEX stats_report_title_label ON stats_plays(channel_id, (" + reportTitleKey +
		"), (" + reportFallback + "), started DESC,id DESC) WHERE " + summaryPlayFilter + " AND (" + reportLabel + ")<>'';" +
		"CREATE INDEX stats_report_viewer_label ON stats_plays(user_id,started DESC,id DESC) WHERE " + summaryPlayFilter + " AND username<>'';")
	fields := strings.Fields("started ended user_id username channel_id rating_key title channel_name decision audio_copy origin uhd hdr remote platform completed watched_ms bytes attempt_ms pictured start_failed client_protocol")
	row := func(alias string) string {
		columns := make([]string, len(fields))
		for i, field := range fields {
			columns[i] = alias + "." + field + " AS " + field
		}
		return "(SELECT " + strings.Join(columns, ",") + ") AS play"
	}
	for _, r := range rollups {
		backfill := r.apply(r.contributions("stats_plays", "1"))
		schema.WriteString(r.schema() + backfill)
		install := func(w *strings.Builder, d store.Dialect, added, removed string) {
			add, remove := r.contributions(added, "1"), r.contributions(removed, "-1")
			for _, op := range []struct{ name, body, references string }{
				{"INSERT", r.apply(add), "NEW TABLE AS added"},
				{"DELETE", r.apply(remove) + r.prune(remove), "OLD TABLE AS removed"},
				{"UPDATE", r.apply(remove+" UNION ALL "+add) + r.prune(remove), "OLD TABLE AS removed NEW TABLE AS added"},
			} {
				name := r.name + "_" + strings.ToLower(op.name)
				if d == store.Postgres {
					fmt.Fprintf(w, "CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN %s RETURN NULL; END $$;\n", name, op.body)
					fmt.Fprintf(w, "CREATE TRIGGER %s AFTER %s ON stats_plays REFERENCING %s FOR EACH STATEMENT EXECUTE FUNCTION %s();\n", name, op.name, op.references, name)
				} else {
					event := op.name
					if event == "UPDATE" {
						event += " OF " + strings.Join(fields, ",")
					}
					fmt.Fprintf(w, "CREATE TRIGGER %s AFTER %s ON stats_plays BEGIN %s END;\n", name, event, op.body)
				}
			}
		}
		install(&sqlite, store.SQLite, row("NEW"), row("OLD"))
		install(&postgres, store.Postgres, "added", "removed")
		fmt.Fprintf(&postgres, "CREATE FUNCTION %s_truncate() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN TRUNCATE %s; RETURN NULL; END $$;\n", r.name, r.name)
		fmt.Fprintf(&postgres, "CREATE TRIGGER %s_truncate AFTER TRUNCATE ON stats_plays FOR EACH STATEMENT EXECUTE FUNCTION %s_truncate();\n", r.name, r.name)

		store.RegisterDerivedViewerTable(r.name, "Maintained by stats_plays triggers during viewer purge and merge")
		store.RegisterLocalTable(r.name)
		store.RegisterRestore(r.name, func(context.Context, *sql.Tx) (func(context.Context, *sql.Tx) error, error) {
			return func(ctx context.Context, tx *sql.Tx) error {
				if _, err := tx.ExecContext(ctx, "DELETE FROM "+r.name); err != nil {
					return err
				}
				_, err := tx.ExecContext(ctx, backfill)
				return err
			}, nil
		}, r.name)
	}
	store.Register(component, 1, schema.String()+sqlite.String())
	store.RegisterDialect(component, 1, store.Postgres, "LOCK TABLE stats_plays IN SHARE ROW EXCLUSIVE MODE;"+schema.String()+postgres.String())
}

// period combines full buckets with disjoint, indexed edge ranges. The
// minute rollup keeps legacy integer bucketing for pre-epoch local dates.
func (r reportRollup) period(since, until time.Time, user, seconds int64) (string, []any) {
	start, end := since.Unix(), until.Unix()
	first := floorReportBucket(start, seconds)
	if first < start {
		first += seconds
	}
	last := floorReportBucket(end, seconds)
	if r.name == reportBreakdown.name {
		first = max(first, 86400)
	}
	first = min(first, end)
	last = max(last, first)
	rawCols := []string{"started"}
	rollupCols := []string{"bucket*" + fmt.Sprint(seconds) + " AS started"}
	for _, col := range r.columns() {
		rawCols = append(rawCols, col.expr+" AS "+col.name)
		rollupCols = append(rollupCols, col.name)
	}
	viewer := ""
	var viewerArgs []any
	if user != 0 {
		viewer, viewerArgs = " AND user_id=?", []any{user}
	}
	args := append([]any{first / seconds, last / seconds}, viewerArgs...)
	raw := "SELECT " + strings.Join(rawCols, ",") + " FROM stats_plays WHERE started>=? AND started<? AND " + summaryPlayFilter + viewer
	args = append(args, start, first)
	args = append(args, viewerArgs...)
	args = append(args, last, end)
	args = append(args, viewerArgs...)
	return "(SELECT " + strings.Join(rollupCols, ",") + " FROM " + r.name + " WHERE bucket>=? AND bucket<?" +
		viewer + " UNION ALL " + raw + " UNION ALL " + raw + ") AS period", args
}

// floorReportBucket handles times on either side of the Unix epoch.
func floorReportBucket(at, seconds int64) int64 {
	return at - (at%seconds+seconds)%seconds
}
