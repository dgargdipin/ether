package personalize

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRecommendationHistoryUpgrade(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 27, 18, 0, 0, 0, time.UTC)
	shown := now.Add(-25 * time.Hour)
	item := int64(core.MovieKey(17))
	src := store.OpenTest(t)
	exec := func(db *sql.DB, query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	show := func(hub, device string, viewer int, at time.Time) {
		t.Helper()
		exec(src, `INSERT INTO personalize_row_impressions
			(user_id,day,hub_id,kind,title,serves,best_position,first_at,last_at,device)
			VALUES (?,?,?,?,?,3,2,?,?,?)`, viewer, dayOf(at, time.UTC), hub, KindTop10, "Top 10", ms(at), ms(at), device)
		exec(src, `INSERT INTO personalize_item_impressions
			(user_id,day,item_key,hub_id,kind,shows,first_at,last_at) VALUES (?,?,?,?,?,3,?,?)`,
			viewer, dayOf(at, time.UTC), item, hub, KindTop10, ms(at), ms(at))
	}
	play := func(hub string, viewer int, at time.Time, completed int) {
		t.Helper()
		exec(src, `INSERT INTO personalize_plays
			(user_id,item_key,taste_key,hub_id,kind,started_at,updated_at,duration_ms,start_fraction,max_fraction,completed)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)`, viewer, item, item, hub, KindTop10, ms(at), ms(at), 3_600_000, 0.2, 1, completed)
	}
	show("home.top10", "tv", 1, shown)
	show("home.second", "Plex", 1, shown)
	show("home.expired", "plex", 1, shown.AddDate(0, 0, -16))
	for n := range recommendationHistoryBatch {
		show(fmt.Sprintf("home.extra-%d", n), "tv", 2, shown)
	}
	play("home.top10", 1, shown.Add(20*time.Hour), 1)
	play("home.top10", 1, shown.Add(21*time.Hour), 0)
	play("home.missing", 1, shown.Add(22*time.Hour), 0)
	for range recommendationHistoryBatch {
		play("", 1, shown.Add(23*time.Hour), 0)
	}
	play("home.expired", 1, shown.AddDate(0, 0, -16).Add(time.Hour), 0)

	upgrade := func(db *sql.DB, wantProgress []int) {
		t.Helper()
		opts := Options{DB: db, Now: func() time.Time { return now }, Location: time.UTC, Retention: 14 * 24 * time.Hour}
		var completed []int
		progressCtx := store.WithWorkProgress(ctx, func(name string, done, total int) {
			if name == "personalize/8" && total == 3 {
				completed = append(completed, done)
			}
		})
		if err := opts.UpgradeRecommendationHistory(progressCtx); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(completed, wantProgress) {
			t.Fatalf("history upgrade progress = %v, want %v", completed, wantProgress)
		}
	}
	restore := func(db *sql.DB) *sql.DB {
		t.Helper()
		var image bytes.Buffer
		if err := store.ExportLogical(ctx, db, &image); err != nil {
			t.Fatal(err)
		}
		target := store.OpenTest(t)
		if err := store.ImportLogical(ctx, target, &image); err != nil {
			t.Fatal(err)
		}
		var markers int
		if err := target.QueryRowContext(ctx, `SELECT COUNT(*) FROM personalize_recommendation_upgrades`).Scan(&markers); err != nil || markers != 0 {
			t.Fatalf("restore copied local markers: %d, %v", markers, err)
		}
		return target
	}
	verify := func(db *sql.DB) {
		t.Helper()
		engine := &Engine{store: &sqlStore{db: db, loc: time.UTC}, loc: time.UTC, opts: Options{Now: func() time.Time { return now }}}
		report, err := engine.RecommendationReport(ctx, 90, 0)
		if err != nil || report.Impressions != recommendationHistoryBatch+2 || report.Plays != 1 ||
			report.Completed != 1 || report.Measured != 1 || report.WatchedMS != 2_880_000 ||
			report.Starts != recommendationHistoryBatch+3 || report.AttributedStarts != 2 {
			t.Fatalf("backfilled report = %+v, %v", report, err)
		}
		detail, err := engine.RecommendationDetail(ctx, 90, KindTop10, 1)
		if err != nil || len(detail.Apps) != 2 || detail.Apps[0].Key != "unknown" || detail.Apps[1].Key != "plex" ||
			len(detail.Positions) != 1 || detail.Positions[0].Key != "3" ||
			len(detail.Top) != 1 || detail.Top[0].Impressions != 2 || detail.Top[0].Plays != 2 {
			t.Fatalf("backfilled row detail = %+v, %v", detail, err)
		}
	}

	legacyRestore := restore(src)
	upgrade(legacyRestore, []int{0, 1, 2, 3})
	verify(legacyRestore)
	upgrade(legacyRestore, nil)
	verify(legacyRestore)
	modernRestore := restore(legacyRestore)
	upgrade(modernRestore, nil)
	verify(modernRestore)
}

func TestRecommendationTitleHistorySeeksWithinDay(t *testing.T) {
	t.Setenv(store.TestPostgresEnv, "")
	ctx := t.Context()
	db := store.OpenTest(t)
	// A busy day and repeated viewers are the distribution that caused
	// SQLite to read and sort the remaining day for every 128-row page.
	if _, err := db.ExecContext(ctx, `WITH RECURSIVE seq(n) AS (
		VALUES(1) UNION ALL SELECT n+1 FROM seq WHERE n<8192
	) INSERT INTO personalize_item_impressions(user_id,day,item_key,hub_id,kind,first_at,last_at)
	SELECT 1+n%20,20261127,n,'home.top10','top10',0,0 FROM seq;
	ANALYZE`); err != nil {
		t.Fatal(err)
	}
	rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+recommendationTitleHistorySQL,
		20261127, 20261127, 10, 4096, "home.top10", recommendationHistoryBatch)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	description := strings.Join(plan, "\n")
	if !strings.Contains(description, "personalize_item_impr_history ((day,user_id,item_key,hub_id)>") ||
		strings.Contains(description, "TEMP B-TREE") {
		t.Fatalf("expected an ordered seek on the full cursor, got:\n%s", description)
	}
}
