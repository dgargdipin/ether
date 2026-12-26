package stats

import (
	"context"
	"database/sql"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/usenet"
)

func TestHistoryUnreadableRows(t *testing.T) {
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("fixture uses SQLite's flexible column types")
	}
	ctx := t.Context()
	s := New(db, Options{})
	since, until := time.Unix(5, 0), time.Unix(30, 0)
	if rows, err := s.History(ctx, since, until, 0, 10); err != nil || len(rows) != 0 {
		t.Fatalf("empty history = %+v, %v", rows, err)
	}
	insert := func(id string, key any, started int64) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `INSERT INTO stats_plays
			(id,user_id,rating_key,username,title,platform,device,decision,started,updated,bytes)
			VALUES (?,1,?,'viewer','film','','','',?,?,1)`, id, key, started, started); err != nil {
			t.Fatal(err)
		}
	}
	insert("bad", "invalid rating key", 20)
	if rows, err := s.History(ctx, since, until, 0, 10); err == nil || !strings.Contains(err.Error(), "rating_key") || len(rows) != 0 {
		t.Fatalf("unreadable history = %+v, %v", rows, err)
	}
	insert("good", int64(1), 10)
	if rows, err := s.History(ctx, since, until, 0, 10); err != nil || len(rows) != 1 || rows[0].ID != "good" {
		t.Fatalf("mixed history = %+v, %v", rows, err)
	}
}

func TestHistoryTimelineAggregation(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	svc := New(db, Options{Now: func() time.Time { return now }})
	p := &core.PlaySession{ID: "one", UserID: 7, Key: 99, Username: "Sam", TitleName: "<Movie>", StartedAt: now, Experience: &core.PlayExperience{Requested: true, Pictured: true, PicturedAt: now}, BytesServed: 100 << 20, Client: core.ClientCaps{Platform: "iOS", DeviceName: "Phone"}}
	if err := svc.Record(ctx, p, false, ""); err != nil {
		t.Fatal(err)
	}
	svc.ObserveState(state.Event{Kind: state.EventProgress, UserID: 7, Key: 99, At: now, State: "playing", Duration: time.Hour})
	now = now.Add(30 * time.Second)
	svc.ObserveState(state.Event{Kind: state.EventProgress, UserID: 7, Key: 99, At: now, State: "playing"})
	svc.ObserveState(state.Event{Kind: state.EventCompleted, UserID: 7, Key: 99, At: now, Completed: true})
	p.BytesServed = 200 << 20
	now = now.Add(time.Second)
	if err := svc.Record(ctx, p, true, ""); err != nil {
		t.Fatal(err)
	}
	sum, err := svc.Summary(ctx, now.Add(-time.Hour), now.Add(time.Hour), 7)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Plays != 1 || sum.Bytes != 200<<20 || sum.WatchedMS != 30000 || sum.Completed != 1 || len(sum.Platforms) != 1 {
		t.Fatalf("summary: %+v", sum)
	}
	h, err := svc.History(ctx, now.Add(-time.Hour), now.Add(time.Hour), 7, 10)
	if err != nil || len(h) != 1 || h[0].Ended == 0 || h[0].Device != "Phone" {
		t.Fatalf("history: %+v, %v", h, err)
	}
	r := httptest.NewRequest("GET", "/newsletter", nil)
	w := httptest.NewRecorder()
	svc.Handler().ServeHTTP(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "&lt;Movie&gt;") {
		t.Fatalf("newsletter escaping: %d %s", w.Code, w.Body.String())
	}
}
func TestInfuseActivityRequiresPlaybackReport(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	s := New(db, Options{Now: func() time.Time { return now }})
	read := &core.PlaySession{ID: "infuse-read", UserID: 1, Key: core.MovieKey(1), StartedAt: now,
		BytesServed: 8 << 20, Client: core.ClientCaps{Protocol: "jellyfin", Product: "Infuse-Direct"}}
	play := *read
	play.ID, play.Key, play.ViewerState = "infuse-play", core.MovieKey(2), "playing"
	position := int64(0)
	play.ViewOffset = &position
	attempt := *read
	attempt.ID, attempt.Key, attempt.BytesServed = "infuse-attempt", core.MovieKey(3), 0
	attempt.PlaybackInfoRead = true
	attempt.Experience = &core.PlayExperience{Requested: true, RequestedAt: now}
	if err := s.Record(ctx, read, true, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Record(ctx, &play, true, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.Record(ctx, &attempt, true, ""); err != nil {
		t.Fatal(err)
	}
	history, err := s.History(ctx, now.Add(-time.Hour), now.Add(time.Hour), 1, 10)
	got := make(map[string]bool, len(history))
	for _, row := range history {
		got[row.ID] = true
	}
	if err != nil || len(history) != 2 || !got[play.ID] || !got[attempt.ID] {
		t.Fatalf("history = %+v, err = %v", history, err)
	}
}

func TestAmbiguousTimelineNotAttributed(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	s := New(db, Options{Now: func() time.Time { return now }})
	for _, id := range []string{"one", "two"} {
		if err := s.Record(ctx, &core.PlaySession{ID: id, UserID: 1, ClientID: id, Key: 1, StartedAt: now, BytesServed: 8 << 20}, false, ""); err != nil {
			t.Fatal(err)
		}
	}
	s.ObserveState(state.Event{Kind: state.EventCompleted, UserID: 1, Key: 1, Completed: true, At: now})
	v, err := s.Summary(ctx, now.Add(-time.Minute), now.Add(time.Minute), 1)
	if err != nil || v.Plays != 2 || v.Completed != 0 {
		t.Fatalf("ambiguous completion attributed: %+v %v", v, err)
	}
}
func TestProviderCounterDeltasAndIndexerOperations(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, Options{})
	p := usenet.ProviderStats{ID: "primary", Bytes: 1000, Articles: 5, Misses: 2}
	for _, bytes := range []int64{1000, 1500, 500} {
		p.Bytes = bytes
		if err := s.SnapshotProviders(ctx, []usenet.ProviderStats{p}); err != nil {
			t.Fatal(err)
		}
	}
	var n int64
	if err := db.QueryRow(`SELECT SUM(bytes) FROM stats_provider_days`).Scan(&n); err != nil || n != 2000 {
		t.Fatalf("reset delta got %d %v", n, err)
	}
	for _, spills := range []int64{3, 7} {
		p.Spillovers = spills
		if err := s.SnapshotProviders(ctx, []usenet.ProviderStats{p}); err != nil {
			t.Fatal(err)
		}
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/infrastructure", nil))
	if !strings.Contains(w.Body.String(), `"spillovers":7`) {
		t.Fatalf("spillovers not in provider usage: %s", w.Body.String())
	}
	if err := s.RecordIndexer(ctx, newznab.Event{Indexer: "ix", Kind: "search", Success: true, Duration: 100 * time.Millisecond, AverageAge: 24 * time.Hour}); err != nil {
		t.Fatal(err)
	}
	usage, err := s.IndexerMonth(ctx)
	if err != nil || len(usage) != 1 || usage[0].Successes != 1 || usage[0].AgeSeconds != 86400 {
		t.Fatalf("indexer usage: %+v %v", usage, err)
	}
}
func TestInfrastructureIncludesDailySeriesAndPlayFailures(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	s := New(db, Options{Now: func() time.Time { return now }})
	if _, err := db.Exec(`INSERT INTO stats_provider_days(provider,day,bytes,articles,misses,errors) VALUES('primary','2026-10-18',100,4,1,0)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO stats_indexer_days(indexer,day,searches,successes,grabs,latency_ms) VALUES('ix','2026-10-18',3,2,1,90)`); err != nil {
		t.Fatal(err)
	}
	if err := s.Record(ctx, &core.PlaySession{ID: "play", UserID: 1, StartedAt: now, Failovers: 2}, true, "source failed"); err != nil {
		t.Fatal(err)
	}
	if err := s.Record(ctx, &core.PlaySession{
		ID: "refused", UserID: 1, StartedAt: now,
		Experience: &core.PlayExperience{Requested: true, AttemptMS: new(int64), StartFailure: "Forbidden"},
	}, true, "Forbidden"); err != nil {
		t.Fatal(err)
	}

	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/infrastructure", nil))
	if w.Code != 200 {
		t.Fatalf("status %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	for _, needle := range []string{`"providerDays"`, `"2026-10-18"`, `"indexerDays"`, `"failovers":2`, `"failedPlays":1`, `"monthPlays":1`} {
		if !strings.Contains(body, needle) {
			t.Fatalf("missing %s in %s", needle, body)
		}
	}
}

func TestEmptyStatsAndCostValidation(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s := New(db, Options{})
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/summary", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"daily":[]`) {
		t.Fatalf("empty response: %s", w.Body.String())
	}
	if err := s.SetCost(ctx, Cost{Kind: "provider", ID: "p", Monthly: -1, Currency: "USD"}); err == nil {
		t.Fatal("accepted negative price")
	}
}

func TestWeeklyNewsletterOptInAndDurableLedger(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 10, 19, 8, 0, 0, 0, time.UTC)
	calls := 0
	s := New(db, Options{Now: func() time.Time { return now }, Newsletter: func(ctx context.Context, report NewsletterReport) error {
		calls++
		if !strings.Contains(report.HTML, "Your Ether week") {
			t.Error("not HTML report")
		}
		return nil
	}})
	if err := s.MaybeNewsletter(ctx); err != nil || calls != 0 {
		t.Fatal("newsletter not opt-in", err)
	}
	if err := s.SaveNewsletter(ctx, NewsletterSettings{Enabled: true, Weekday: 1, Hour: 9}); err != nil {
		t.Fatal(err)
	}
	settings, err := s.NewsletterSettings(ctx)
	if err != nil || settings.NextDue != now.Add(time.Hour).Unix() {
		t.Fatalf("schedule: %+v %v", settings, err)
	}
	now = now.Add(2 * time.Hour)
	if err := s.MaybeNewsletter(ctx); err != nil {
		t.Fatal(err)
	}
	if err := s.MaybeNewsletter(ctx); err != nil {
		t.Fatal(err)
	}
	settings, err = s.NewsletterSettings(ctx)
	if calls != 1 || err != nil || settings.LastStatus != "queued" || settings.NextDue <= now.Unix() {
		t.Fatalf("calls %d settings %+v err %v", calls, settings, err)
	}
	s2 := New(db, Options{Now: func() time.Time { return now }, Newsletter: func(context.Context, NewsletterReport) error { calls++; return nil }})
	if err := s2.MaybeNewsletter(ctx); err != nil || calls != 1 {
		t.Fatalf("repeated after restart: %d %v", calls, err)
	}
}

func TestHistoricalImportDoesNotChangeActivePlaybackStats(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
	svc := New(db, Options{Now: func() time.Time { return now }})
	key := core.MovieKey(99)
	if err := svc.Record(ctx, &core.PlaySession{ID: "active", UserID: 7, Key: key, StartedAt: now, Experience: &core.PlayExperience{Requested: true, Pictured: true, PicturedAt: now}, BytesServed: 8 << 20}, false, ""); err != nil {
		t.Fatal(err)
	}
	svc.ObserveState(state.Event{Kind: state.EventProgress, UserID: 7, Key: key, At: now, State: "playing", Duration: time.Hour})
	st := state.New(db, state.Options{Now: func() time.Time { return now }})
	st.Subscribe(svc.ObserveState)
	now = now.Add(15 * time.Second)
	if err := st.ImportTransaction(ctx, func(*sql.Tx) (state.ImportBatch, error) {
		return state.ImportBatch{Records: []state.ImportRecord{{UserID: 7, Key: key, Views: 1, ViewedAt: now.Add(-24 * time.Hour), Duration: 2 * time.Hour}}}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.Close(ctx); err != nil {
		t.Fatal(err)
	}
	now = now.Add(15 * time.Second)
	svc.ObserveState(state.Event{Kind: state.EventProgress, UserID: 7, Key: key, At: now, State: "playing", Duration: time.Hour})
	plays, err := svc.History(ctx, now.Add(-time.Hour), now.Add(time.Hour), 7, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(plays) != 1 || plays[0].Completed || plays[0].WatchedMS != 30000 || plays[0].DurationMS != 3600000 {
		t.Fatalf("historical import changed active play: %+v", plays)
	}
}

func TestObserveStateUsesLivePlayIndex(t *testing.T) {
	ctx := context.Background()
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.SQLite {
		t.Skip("SQLite query plan")
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{
			sql:  `EXPLAIN QUERY PLAN SELECT id,completed,(SELECT COUNT(*) FROM stats_plays WHERE user_id=? AND rating_key=? AND ended=0 AND channel_id='') FROM stats_plays WHERE user_id=? AND rating_key=? AND ended=0 AND channel_id='' LIMIT 1`,
			args: []any{7, 99, 7, 99},
		},
		{
			sql:  `EXPLAIN QUERY PLAN UPDATE stats_plays SET timeline=? WHERE id=(SELECT id FROM stats_plays WHERE user_id=? AND rating_key=? AND ended=0 AND channel_id='') AND (SELECT COUNT(*) FROM stats_plays WHERE user_id=? AND rating_key=? AND ended=0 AND channel_id='')=1`,
			args: []any{1000, 7, 99, 7, 99},
		},
	} {
		rows, err := db.QueryContext(ctx, q.sql, q.args...)
		if err != nil {
			t.Fatal(err)
		}
		var details []string
		for rows.Next() {
			var id, parent, unused int
			var detail string
			if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			details = append(details, detail)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			t.Fatal(err)
		}
		plan := strings.Join(details, "\n")
		if strings.Count(plan, "stats_plays_live") < 2 {
			t.Fatalf("ObserveState query did not use stats_plays_live for both subqueries:\n%s", plan)
		}
	}
}

func TestSummarySQLActivityAggregationAndLongRange(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Base time: 2026-10-19 (Monday) 02:00 UTC -> with tzMinutes=-300 (-5h), local is Sunday 21:00 (2026-10-18).
	base := time.Date(2026, 10, 19, 2, 0, 0, 0, time.UTC)
	now := base.Add(4 * time.Hour)
	svc := New(db, Options{Now: func() time.Time { return now }})

	insertPlay := func(id string, started, ended int64, watchedMS, bytes int64, decision string, audioCopy any) {
		t.Helper()
		if _, err := db.ExecContext(ctx,
			`INSERT INTO stats_plays(id,user_id,username,rating_key,title,platform,device,channel_id,started,ended,updated,watched_ms,bytes,decision,audio_copy,completed) VALUES(?,1,'u',?, 't', 'web', 'browser', '', ?, ?, ?, ?, ?, ?, ?, 0)`,
			id, int64(core.MovieKey(1)), started, ended, ended, watchedMS, bytes, decision, audioCopy,
		); err != nil {
			t.Fatal(err)
		}
	}

	// Overlapping & abutting streams to test exact concurrency peak:
	// s1: [0, 600], s2: [300, 900], s3: [600, 1200] (abutting s1 at 600 -> peak must be 2, not 3),
	// s4: [400, 0] (still active -> ends at min(now, until) -> overlaps s1 & s2 at 400..600 -> peak is 3).
	t0 := base.Unix()
	insertPlay("s1", t0, t0+600, 600_000, 1000, "directplay", nil)
	insertPlay("s2", t0+300, t0+900, 600_000, 2000, "copy", 1)
	insertPlay("s3", t0+600, t0+1200, 600_000, 3000, "copy", 0)
	insertPlay("s4", t0+400, 0, 600_000, 4000, "transcode", 0)

	// Verify exact heatmap, daily delivery, and peak streams with -5h shift.
	sum, err := svc.Summary(ctx, base.Add(-time.Hour), base.Add(2*time.Hour), 0, -300)
	if err != nil {
		t.Fatal(err)
	}
	if sum.PeakStreams != 3 {
		t.Fatalf("PeakStreams = %d, want 3", sum.PeakStreams)
	}
	if len(sum.Heatmap) != 1 || sum.Heatmap[0].Weekday != int(time.Sunday) || sum.Heatmap[0].Hour != 21 || sum.Heatmap[0].Plays != 4 || sum.Heatmap[0].WatchedMS != 2_400_000 {
		t.Fatalf("Heatmap = %+v", sum.Heatmap)
	}
	if len(sum.DailyDelivery) != 1 || sum.DailyDelivery[0].Label != "2026-10-18" || sum.DailyDelivery[0].Direct != 2 || sum.DailyDelivery[0].Transcode != 2 || sum.DailyDelivery[0].Bytes != 10_000 {
		t.Fatalf("DailyDelivery = %+v", sum.DailyDelivery)
	}

	// Insert 380 distinct days of history and verify Daily & DailyKinds are not truncated at 366.
	start := time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC)
	for d := 0; d < 380; d++ {
		ts := start.AddDate(0, 0, d).Unix()
		insertPlay(fmt.Sprintf("day-%d", d), ts, ts+60, 60_000, 100, "directplay", nil)
	}
	longSum, err := svc.Summary(ctx, start.Add(-time.Hour), start.AddDate(0, 0, 381), 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(longSum.Daily) != 380 || len(longSum.DailyKinds) != 380 || len(longSum.DailyDelivery) != 380 {
		t.Fatalf("long range counts: daily=%d dailyKinds=%d dailyDelivery=%d, want 380 each",
			len(longSum.Daily), len(longSum.DailyKinds), len(longSum.DailyDelivery))
	}
}
