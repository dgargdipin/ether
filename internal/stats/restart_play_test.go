package stats

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestInterruptedPlayRetainsOneHistoryRow(t *testing.T) {
	for _, protocol := range []core.Protocol{"plex", "jellyfin", "emby"} {
		t.Run(string(protocol), func(t *testing.T) {
			db := store.OpenTest(t)
			ctx := t.Context()
			now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
			opts := Options{Now: func() time.Time { return now }}
			before := New(db, opts)
			play := core.PlaySession{
				ID: "before", UserID: 7, Key: core.MovieKey(99), TitleName: "Movie",
				Client:    core.ClientCaps{Protocol: protocol, ClientID: "living-room"},
				StartedAt: now.Add(-time.Minute), ViewOffset: new(int64(60000)),
				Watched: time.Minute, BytesServed: 100 << 20,
				Experience: &core.PlayExperience{Requested: true, Pictured: true, PicturedAt: now.Add(-time.Minute)},
			}
			if err := before.Record(ctx, &play, false, ""); err != nil {
				t.Fatal(err)
			}

			now = now.Add(10 * time.Second)
			after := New(db, opts)
			report := state.Event{
				Kind: state.EventPlayback, UserID: play.UserID, Key: play.Key,
				At: now, Offset: 70 * time.Second, HasOffset: true, State: "playing",
				Origin: state.Origin{Surface: protocol, ClientID: "wrong-device"},
			}
			after.ObserveState(report)
			report.Origin.ClientID = play.Client.ClientID
			report.Origin.PlaybackProbe = true
			after.ObserveState(report)
			if got := after.RestartedSessions(); len(got) != 0 {
				t.Fatalf("unmatched report or HEAD restored %d sessions", len(got))
			}
			report.Origin.PlaybackProbe = false
			after.ObserveState(report)
			if got := after.RestartedSessions(); len(got) != 1 || got[0].ID != play.ID {
				t.Fatalf("restarted sessions: %+v", got)
			}

			now = now.Add(10 * time.Second)
			report.At, report.Offset = now, 80*time.Second
			after.ObserveState(report)
			replacement := play
			replacement.ID, replacement.StartedAt = "after", now
			replacement.BytesServed, replacement.Watched = 10<<20, 0
			replacement.ViewOffset = new(int64(80000))
			if err := after.Record(ctx, &replacement, false, ""); err != nil {
				t.Fatal(err)
			}
			if got := after.RestartedSessions(); len(got) != 0 {
				t.Fatalf("source and restart projection both active: %+v", got)
			}
			now = now.Add(time.Second)
			if err := after.Record(ctx, &replacement, true, ""); err != nil {
				t.Fatal(err)
			}
			rows, err := after.History(ctx, play.StartedAt.Add(-time.Second), now.Add(time.Second), play.UserID, 10)
			if err != nil || len(rows) != 1 || rows[0].ID != play.ID || rows[0].Ended == 0 ||
				rows[0].Bytes != 110<<20 || rows[0].WatchedMS != 70000 {
				t.Fatalf("history: %+v, %v", rows, err)
			}
		})
	}
}
