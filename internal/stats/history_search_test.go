package stats

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestHistorySearchBeforeLimit(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	started := now.AddDate(0, 0, -8).Unix()
	svc := New(db, Options{Now: func() time.Time { return now }})
	if _, err := db.Exec(`INSERT INTO stats_plays
		(id,user_id,rating_key,username,title,platform,device,decision,started,updated,watched_ms,completed)
		VALUES ('older',7,1,'Sam Rivera','Éclair at 100%','iOS','Kitchen iPad','directplay',?,?,1000,1)`, started, started); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`WITH RECURSIVE recent(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM recent WHERE n<500)
		INSERT INTO stats_plays (id,user_id,rating_key,username,title,platform,device,decision,started,updated,watched_ms)
		SELECT 'recent-' || CAST(n AS TEXT),8,2,'Taylor','Another title','web','Browser','directplay',
			CAST(? AS BIGINT)+n,CAST(? AS BIGINT)+n,1000 FROM recent`, started, started); err != nil {
		t.Fatal(err)
	}
	handler := svc.Handler()
	for _, tc := range []struct {
		path string
		rows int
	}{
		{"/history", 500},
		{"/history?q=%20%C3%89CLAIR%20", 1},
		{"/history?q=eclair", 1},
		{"/history?q=RIVERA&user=7", 1},
		{"/history?q=Kitchen+iPad", 1},
		{"/history?q=%25", 1},
		{"/history?q=rivera&user=8", 0},
		{"/history?q=rivera&days=7", 0},
	} {
		t.Run(tc.path, func(t *testing.T) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tc.path, nil))
			var rows []Play
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", w.Code, w.Body)
			}
			if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
				t.Fatal(err)
			}
			if len(rows) != tc.rows {
				t.Fatalf("got %d plays, want %d", len(rows), tc.rows)
			}
			if tc.rows == 1 && rows[0].ID != "older" {
				t.Fatalf("play = %q, want older", rows[0].ID)
			}
		})
	}
	for _, tc := range []struct {
		query string
		rows  int
		want  historyTotals
	}{
		{"", 500, historyTotals{Plays: 501, UniqueViewers: 2, WatchedMS: 501000, Completed: 1}},
		{"&q=title", 500, historyTotals{Plays: 500, UniqueViewers: 1, WatchedMS: 500000}},
		{"&q=rivera&user=7", 1, historyTotals{Plays: 1, UniqueViewers: 1, WatchedMS: 1000, Completed: 1}},
		{"&q=rivera&user=8", 0, historyTotals{}},
		{"&q=rivera&days=7", 0, historyTotals{}},
	} {
		t.Run("totals/"+strings.TrimPrefix(tc.query, "&"), func(t *testing.T) {
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/history?include=totals"+tc.query, nil))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, body = %s", w.Code, w.Body)
			}
			var page historyPage
			if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
				t.Fatal(err)
			}
			if len(page.Rows) != tc.rows || page.Totals != tc.want {
				t.Fatalf("got %d rows and %+v, want %d rows and %+v", len(page.Rows), page.Totals, tc.rows, tc.want)
			}
		})
	}
}

func TestHistorySearchOverflowKeepsExactMatches(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	start := now.Add(-time.Hour).Unix()
	if _, err := db.Exec(`WITH RECURSIVE plays(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM plays WHERE n<1002)
		INSERT INTO stats_plays (id,user_id,rating_key,username,title,platform,device,decision,started,updated,watched_ms)
		SELECT 'play-' || CAST(n AS TEXT),1,0,'Sam',
			(CASE WHEN n<=501 THEN 'Éclair ' ELSE 'Other ' END) || CAST(n AS TEXT),'web','Browser','directplay',
			CAST(? AS BIGINT)+n,CAST(? AS BIGINT)+n,1000 FROM plays`, start, start); err != nil {
		t.Fatal(err)
	}
	svc := New(db, Options{Now: func() time.Time { return now }})
	page, err := svc.readHistory(t.Context(), now.AddDate(0, 0, -365), now, 0, "eclair", true)
	if err != nil {
		t.Fatal(err)
	}
	want := historyTotals{Plays: 501, UniqueViewers: 1, WatchedMS: 501000}
	if len(page.Rows) != 500 || page.Totals != want {
		t.Fatalf("got %d rows and %+v, want 500 rows and %+v", len(page.Rows), page.Totals, want)
	}
	if _, err := db.Exec(`UPDATE stats_plays SET title='Changed' WHERE id='play-1'; DELETE FROM stats_plays WHERE id='play-2';`); err != nil {
		t.Fatal(err)
	}
	page, err = svc.readHistory(t.Context(), now.AddDate(0, 0, -365), now, 0, "eclair", true)
	if err != nil {
		t.Fatal(err)
	}
	want = historyTotals{Plays: 499, UniqueViewers: 1, WatchedMS: 499000}
	if len(page.Rows) != 499 || page.Totals != want {
		t.Fatalf("after relabel and delete got %d rows and %+v, want 499 rows and %+v", len(page.Rows), page.Totals, want)
	}
	var retired int
	if err := db.QueryRow(`SELECT COUNT(*) FROM stats_history_labels WHERE dimension='title' AND label IN ('Éclair 1','Éclair 2')`).Scan(&retired); err != nil || retired != 0 {
		t.Fatalf("retired label count = %d, err = %v", retired, err)
	}
}
