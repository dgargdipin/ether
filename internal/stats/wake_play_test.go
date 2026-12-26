package stats

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// A paused session reaped while its device slept, then re-opened paused at
// the same position by the same client (a laptop dark wake), continues the
// original History row instead of minting a duplicate 0-minute row. A
// previous row that ended with an explicit stop is not continued.
func TestPausedWakeContinuesHistoryRow(t *testing.T) {
	for _, tc := range []struct {
		name       string
		endedState string
		wantRows   int
	}{
		{name: "reaped while paused", endedState: "paused", wantRows: 1},
		{name: "explicitly stopped", endedState: "stopped", wantRows: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := store.OpenTest(t)
			ctx := t.Context()
			now := time.Date(2026, 12, 18, 11, 0, 0, 0, time.UTC)
			svc := New(db, Options{Now: func() time.Time { return now }})
			t.Cleanup(func() { _ = svc.Close(ctx) })

			offset := int64(672000)
			play := core.PlaySession{
				ID: "original", UserID: 7, Key: core.MovieKey(99), TitleName: "Movie",
				Client:    core.ClientCaps{Protocol: "plex", ClientID: "macbook"},
				StartedAt: now, ViewerState: "playing", ViewOffset: &offset,
				Watched: 10 * time.Minute, BytesServed: 100 << 20,
				Experience: &core.PlayExperience{Requested: true, Pictured: true, PicturedAt: now},
			}
			if err := svc.Record(ctx, &play, false, ""); err != nil {
				t.Fatal(err)
			}
			// Persist the last timeline state the way a paused (or stopped)
			// report leaves it, then reap the session.
			if _, err := db.ExecContext(ctx, `UPDATE stats_plays SET timeline_state=?,timeline_position=? WHERE id=?`,
				tc.endedState, offset, play.ID); err != nil {
				t.Fatal(err)
			}
			now = now.Add(12 * time.Minute)
			play.ViewerState = tc.endedState
			if err := svc.Record(ctx, &play, true, ""); err != nil {
				t.Fatal(err)
			}

			// Hours later the sleeping laptop wakes and its paused tab
			// re-opens the title at the same position, still paused.
			now = now.Add(8 * time.Hour)
			wake := core.PlaySession{
				ID: "wake", UserID: play.UserID, Key: play.Key, TitleName: play.TitleName,
				Client:    play.Client,
				StartedAt: now, ViewerState: "paused", ViewOffset: &offset,
				BytesServed: 20 << 20,
				Experience:  &core.PlayExperience{Requested: true, PausedOpen: true, RequestedAt: now, StartTime: -1},
			}
			if err := svc.Record(ctx, &wake, false, ""); err != nil {
				t.Fatal(err)
			}
			history, err := svc.History(ctx, play.StartedAt.Add(-time.Second), now.Add(time.Second), play.UserID, 10)
			if err != nil || len(history) != 1 || history[0].ID != play.ID {
				t.Fatalf("live wake history: %+v, %v", history, err)
			}
			if err := svc.Record(ctx, &wake, true, ""); err != nil {
				t.Fatal(err)
			}
			history, err = svc.History(ctx, play.StartedAt.Add(-time.Second), now.Add(time.Second), play.UserID, 10)
			if err != nil || len(history) != tc.wantRows {
				t.Fatalf("history rows = %d, want %d: %+v, %v", len(history), tc.wantRows, history, err)
			}
			if tc.wantRows == 1 {
				row := history[0]
				if row.ID != play.ID || row.Ended == 0 || row.Bytes != 120<<20 || row.WatchedMS != 600000 {
					t.Fatalf("continued row: %+v", row)
				}
			}
		})
	}
}

// A live session that opened paused and has not played yet writes no
// History row on buffered bytes alone; the row appears when playback
// actually starts, and an unplayed paused open that ends keeps its
// existing opened_while_paused row.
func TestPausedOpenHistoryWaitsForPlayback(t *testing.T) {
	db := store.OpenTest(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 18, 20, 0, 0, 0, time.UTC)
	svc := New(db, Options{Now: func() time.Time { return now }})
	t.Cleanup(func() { _ = svc.Close(ctx) })

	offset := int64(60000)
	paused := core.PlaySession{
		ID: "paused-open", UserID: 7, Key: core.MovieKey(42), TitleName: "Movie",
		Client:    core.ClientCaps{Protocol: "plex", ClientID: "macbook"},
		StartedAt: now, ViewerState: "paused", ViewOffset: &offset,
		BytesServed: 50 << 20,
		Experience:  &core.PlayExperience{Requested: true, PausedOpen: true, RequestedAt: now, StartTime: -1},
	}
	if err := svc.Record(ctx, &paused, false, ""); err != nil {
		t.Fatal(err)
	}
	history, err := svc.History(ctx, now.Add(-time.Second), now.Add(time.Second), paused.UserID, 10)
	if err != nil || len(history) != 0 {
		t.Fatalf("paused-open live history: %+v, %v", history, err)
	}

	now = now.Add(time.Minute)
	paused.ViewerState = "playing"
	paused.Watched = 30 * time.Second
	offset += 30000
	exp := *paused.Experience
	exp.PausedOpen, exp.Pictured, exp.PicturedAt = false, true, now
	paused.Experience = &exp
	if err := svc.Record(ctx, &paused, false, ""); err != nil {
		t.Fatal(err)
	}
	history, err = svc.History(ctx, paused.StartedAt.Add(-time.Second), now.Add(time.Second), paused.UserID, 10)
	if err != nil || len(history) != 1 || history[0].ID != paused.ID || history[0].WatchedMS != 30000 {
		t.Fatalf("playing history: %+v, %v", history, err)
	}
}
