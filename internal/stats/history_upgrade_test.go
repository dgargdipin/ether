package stats

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/auth"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestHistoryRepairsBetaPartialIndexes(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenPath(ctx, filepath.Join(t.TempDir(), "history.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	start := now.Add(-6 * time.Hour).Unix()
	exec(`INSERT INTO auth_users(id,plex_id,username,created_at,updated_at)
		VALUES (1,1001,'Plex owner',1,1),(2,1002,'Plex friend',1,1),(3,NULL,'Local viewer',1,1)`)
	exec(`INSERT INTO identity_links(viewer_id,provider,subject,verified_at)
		VALUES (1,'plex','1001',1),(2,'plex','1002',1)`)
	exec(`INSERT INTO auth_tokens(token_hash,user_id,source,created_at) VALUES (?,1,'owner',1)`,
		auth.HashToken("test-owner-token"))
	exec(`WITH RECURSIVE plays(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM plays WHERE n<3639)
		INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,started,updated,watched_ms,ended)
		SELECT 'play-' || n,1+(n-1)%3,1+(n-1)%2395,
			CASE n%3 WHEN 1 THEN 'Plex owner' WHEN 2 THEN 'Plex friend' ELSE 'Local viewer' END,
			'Title ' || (1+(n-1)%2395),'web','Browser','directplay',?+n,?+n,1000,?+n FROM plays`, start, start, start)
	exec(`WITH RECURSIVE
		play(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM play WHERE n<3639),
		entry(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM entry WHERE n<87)
		INSERT INTO stats_play_timeline(play_id,seq,at_ms,entry_type,level,message)
		SELECT 'play-' || play.n,entry.n,(?+play.n)*1000+entry.n,'event','info','Playback event'
		FROM play CROSS JOIN entry WHERE entry.n<=86 OR play.n<=3628`, start)
	assertCount := func(table string, want int) {
		t.Helper()
		var got int
		if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM "+table).Scan(&got); err != nil || got != want {
			t.Fatalf("%s count = %d, err = %v, want %d", table, got, err, want)
		}
	}
	assertCount("stats_history_labels", 2400)
	assertCount("stats_play_timeline", 316582)

	// A fresh beta.1 install stored this predicate under the same index names
	// and migration IDs that v0.4.1 used for the older predicate.
	const betaPredicate = `(attempt_ms IS NULL AND ((pictured=1 OR bytes>0) OR (watched_ms>0 OR completed=1) OR ((start_failed=1 AND pictured=0 AND NOT (substr(client_protocol,1,7)='plugin:' AND bytes>0)) OR (ended<>0 AND played=1 AND channel_id='' AND origin<>'Catch-up' AND watched_ms=0 AND completed=0 AND NOT (substr(client_protocol,1,7)='plugin:' AND bytes>0))) OR error<>''))`
	exec(`DELETE FROM schema_migrations WHERE component='stats' AND version=39`)
	names := []string{"stats_history_totals_by_start", "stats_history_totals_by_viewer"}
	for _, dim := range historyDimensions {
		names = append(names, "stats_history_search_"+dim.name)
	}
	indexSQL := func(name string) string {
		t.Helper()
		var definition string
		if err := db.QueryRowContext(ctx, `SELECT sql FROM sqlite_schema WHERE type='index' AND name=?`, name).Scan(&definition); err != nil {
			t.Fatal(err)
		}
		return definition
	}
	for _, name := range names {
		betaSQL := strings.Replace(indexSQL(name), historyRecorded, betaPredicate, 1)
		if !strings.Contains(betaSQL, betaPredicate) {
			t.Fatalf("%s has no recorded History predicate", name)
		}
		exec(`DROP INDEX ` + name)
		exec(betaSQL)
	}
	assertHistoryPlannerError := func(predicate string) {
		t.Helper()
		var n int
		err := db.QueryRowContext(ctx, `SELECT count(*) FROM stats_plays INDEXED BY stats_history_totals_by_viewer WHERE `+predicate).Scan(&n)
		if err == nil || !strings.Contains(err.Error(), "no query solution") {
			t.Fatalf("stale partial index produced %v, want no query solution", err)
		}
	}
	assertHistoryPlannerError(historyRecorded)
	// Recreate the original upgrade direction as well: beta.1 SQL against the
	// index predicate installed on v0.4.1.
	exec(`DROP INDEX stats_history_totals_by_viewer`)
	exec(`CREATE INDEX stats_history_totals_by_viewer ON stats_plays(user_id,started,watched_ms,completed) WHERE ` + historyRecorded)
	assertHistoryPlannerError(betaPredicate)
	// Leave all six indexes in the beta.1 state for the migration check.
	definition := indexSQL("stats_history_totals_by_viewer")
	exec(`DROP INDEX stats_history_totals_by_viewer`)
	exec(strings.Replace(definition, historyRecorded, betaPredicate, 1))

	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if !strings.HasSuffix(indexSQL(name), " WHERE "+historyRecorded) {
			t.Errorf("%s still has the wrong predicate after migration 39", name)
		}
	}
	// SQLite allows legacy values that cannot be decoded into the Go record.
	exec(`UPDATE stats_plays SET rating_key='invalid' WHERE id='play-3639'`)
	svc := New(db, Options{Now: func() time.Time { return now }})
	t.Cleanup(func() {
		if err := svc.Close(context.Background()); err != nil {
			t.Error(err)
		}
	})
	read := func(path string, out any) {
		t.Helper()
		reqCtx, queries := store.WithQueryStats(ctx)
		w := httptest.NewRecorder()
		svc.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil).WithContext(reqCtx))
		if w.Code != http.StatusOK {
			t.Fatalf("%s: status = %d, body = %s", path, w.Code, w.Body)
		}
		if queries.Writes() != 0 || queries.WriteTransactions() != 0 {
			t.Fatalf("%s: wrote to the database: %+v", path, queries.Statements())
		}
		if err := json.Unmarshal(w.Body.Bytes(), out); err != nil {
			t.Fatal(err)
		}
	}

	// A SQLite writer in flight must not block History's read snapshot.
	writer, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Rollback()
	var page historyPage
	read("/history?days=30&user=&tz=-300&include=totals", &page)
	if len(page.Rows) != 499 || page.Rows[0].ID != "play-3638" ||
		page.Totals != (historyTotals{Plays: 3639, UniqueViewers: 3, WatchedMS: 3639000}) {
		t.Fatalf("page has %d rows and totals %+v", len(page.Rows), page.Totals)
	}
	var filtered historyPage
	read("/history?days=30&user=2&tz=-300&include=totals", &filtered)
	if len(filtered.Rows) != 500 || filtered.Totals != (historyTotals{Plays: 1213, UniqueViewers: 1, WatchedMS: 1213000}) {
		t.Fatalf("viewer page has %d rows and totals %+v", len(filtered.Rows), filtered.Totals)
	}
	var searched historyPage
	read("/history?days=30&q=plex&include=totals", &searched)
	if len(searched.Rows) != 500 || searched.Totals != (historyTotals{Plays: 2426, UniqueViewers: 2, WatchedMS: 2426000}) {
		t.Fatalf("search page has %d rows and totals %+v", len(searched.Rows), searched.Totals)
	}
	var span historyYearRange
	read("/history?include=year-range", &span)
	if span.OldestYear != 2026 || span.CurrentYear != 2026 {
		t.Fatalf("year range = %+v", span)
	}
}

// Installed databases keep their original partial indexes. Changing either
// predicate requires a new migration to rebuild its indexes.
func TestHistoryRecordedMatchesInstalledIndexes(t *testing.T) {
	const installedRecorded = `(attempt_ms IS NULL AND ((pictured=1 OR bytes>0) OR (watched_ms>0 OR completed=1) OR ` +
		`((start_failed=1 AND pictured=0) OR (ended<>0 AND played=1 AND channel_id='' AND origin<>'Catch-up' AND watched_ms=0 AND completed=0)) OR error<>''))`
	if historyRecorded != installedRecorded {
		t.Fatalf("historyRecorded changed without rebuilding its indexes (last rebuilt by stats migration 39):\n got %s\nwant %s", historyRecorded, installedRecorded)
	}
	const installedRefused = `(attempt_ms IS NOT NULL AND id LIKE 'refusal-%')`
	if historyRefused != installedRefused {
		t.Fatalf("historyRefused changed without rebuilding its indexes:\n got %s\nwant %s", historyRefused, installedRefused)
	}
}
