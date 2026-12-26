package stats

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/store"
)

func TestHistoryDailyRollupMatchesRawPlays(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(store.WithMigrationCeiling(ctx, map[string]int{"stats": 39}))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec := func(query string) {
		t.Helper()
		if _, err := db.ExecContext(ctx, query); err != nil {
			t.Fatal(err)
		}
	}
	const insert = `INSERT INTO stats_plays
		(id,user_id,rating_key,username,title,platform,device,decision,started,updated,watched_ms,completed,attempt_ms) VALUES `
	exec(insert + `
		('before',3,1,'Viewer','Found title','web','Browser','directplay',-129601,1,900,1,NULL),
		('left',7,1,'Viewer','Found title','web','Browser','directplay',-129600,1,10,0,NULL),
		('first-full',7,1,'Viewer','Found title','web','Browser','directplay',-86400,1,100,1,NULL),
		('miss',8,2,'Viewer','Overture','web','Browser','directplay',-1,1,50,1,NULL),
		('refusal-stop',7,1,'Viewer','Found title','web','Browser','directplay',0,1,0,0,0),
		('attempt',9,1,'Viewer','Found title','web','Browser','directplay',1,1,1000,1,0),
		('pending',7,1,'Viewer','Found title','web','Browser','directplay',1,1,0,0,NULL),
		('last-full',7,1,'Viewer','Found title','web','Browser','directplay',86399,1,31,0,NULL),
		('right',9,1,'Viewer','Found title','web','Browser','directplay',86400,1,200,0,NULL),
		('after',9,1,'Viewer','Found title','web','Browser','directplay',129600,1,400,1,NULL)`)
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	svc := New(db, Options{})
	check := func() {
		t.Helper()
		for _, tt := range []struct {
			since, until, user int64
			query, predicate   string
		}{
			{-86400, 86400, 0, "", "1=1"},                        // Full UTC days, including before 1970.
			{-129600, 129600, 0, "", "1=1"},                      // Two edges and duplicate viewers.
			{-129600, 129600, 7, "", "1=1"},                      // Viewer filter across days and edges.
			{-129600, 129600, 0, "web", "1=1"},                   // Match-all search.
			{-129600, 129600, 0, "title", "title='Found title'"}, // Selective complement.
			{-129600, 129600, 0, "overture", "title='Overture'"}, // Selective positive filter.
			{-1, 2, 0, "", "1=1"},                                // Edges on either side of midnight.
			{0, 2, 0, "", "1=1"},                                 // One partial day.
		} {
			since, until := time.Unix(tt.since, 0), time.Unix(tt.until, 0)
			page, err := svc.readHistory(ctx, since, until, tt.user, tt.query, true)
			if err != nil {
				t.Fatal(err)
			}
			var want historyTotals
			where, args := historyWindow(since, until, tt.user)
			if err := db.QueryRowContext(ctx, `SELECT COUNT(*),COUNT(DISTINCT user_id),
				CAST(COALESCE(SUM(watched_ms),0) AS BIGINT),CAST(COALESCE(SUM(completed),0) AS BIGINT)
				FROM stats_plays WHERE (`+historyRecorded+` OR `+historyRefused+`) AND `+where+` AND `+tt.predicate, args...).
				Scan(&want.Plays, &want.UniqueViewers, &want.WatchedMS, &want.Completed); err != nil {
				t.Fatal(err)
			}
			if page.Totals != want {
				t.Fatalf("window [%d,%d) user %d query %q: got %+v, want %+v", tt.since, tt.until, tt.user, tt.query, page.Totals, want)
			}
		}
	}
	checkRollup := func(wantRefusals int) {
		t.Helper()
		var refused, empty int
		if err := db.QueryRowContext(ctx, `SELECT CAST(COALESCE(SUM(refused),0) AS BIGINT),
			COUNT(CASE WHEN plays<=0 THEN 1 END) FROM stats_history_daily`).Scan(&refused, &empty); err != nil {
			t.Fatal(err)
		}
		if refused != wantRefusals || empty != 0 {
			t.Fatalf("daily rollup has %d refusals and %d empty buckets", refused, empty)
		}
	}
	check()
	checkRollup(1)

	exec(`UPDATE stats_plays SET user_id=9,started=1,watched_ms=120,completed=0 WHERE id='miss';
		UPDATE stats_plays SET watched_ms=80,completed=1 WHERE id='last-full';
		UPDATE stats_plays SET attempt_ms=NULL WHERE id='attempt';
		UPDATE stats_plays SET start_failed=1 WHERE id='pending';
		DELETE FROM stats_plays WHERE id='first-full';`)
	exec(insert + `('refusal-stop',7,1,'Viewer','Found title','web','Browser','directplay',86401,1,1,0,NULL)
		ON CONFLICT(id) DO UPDATE SET started=excluded.started,watched_ms=excluded.watched_ms,attempt_ms=excluded.attempt_ms`)
	exec(insert + `('new',7,1,'Viewer','Found title','web','Browser','directplay',42,1,15,0,NULL)`)
	check()
	checkRollup(0)
}
