package stats

import (
	"context"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
	"github.com/braedonsaunders/ether/internal/store"
)

func viewingTimeService(t *testing.T, now *time.Time) *Service {
	t.Helper()
	db, err := store.OpenMemory(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return New(db, Options{Now: func() time.Time { return *now }})
}

func historyRow(t *testing.T, svc *Service, now time.Time, id string) Play {
	t.Helper()
	plays, err := svc.History(context.Background(), now.Add(-24*time.Hour), now.Add(time.Hour), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range plays {
		if p.ID == id {
			return p
		}
	}
	t.Fatalf("no history row %s in %+v", id, plays)
	return Play{}
}

// A finished play shows its viewing time and completion from its own
// session's viewer reports, even when watch-state events cannot be matched
// to it: here two devices of one viewer play the same title, so a progress
// event for the title names neither play.
func TestHistoryViewingTimeFromSessionReports(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	svc := viewingTimeService(t, &now)
	info := core.MediaInfo{Duration: 44 * time.Minute}
	tv := &core.PlaySession{ID: "tv", UserID: 7, ClientID: "tv", Key: 99, StartedAt: now, Experience: &core.PlayExperience{Requested: true, Pictured: true, PicturedAt: now}, BytesServed: 900 << 20, Info: info}
	phone := &core.PlaySession{ID: "phone", UserID: 7, ClientID: "phone", Key: 99, StartedAt: now, Experience: &core.PlayExperience{Requested: true, Pictured: true, PicturedAt: now}, BytesServed: 40 << 20, Info: info}
	for _, p := range []*core.PlaySession{tv, phone} {
		if err := svc.Record(ctx, p, false, ""); err != nil {
			t.Fatal(err)
		}
	}
	for range 4 {
		now = now.Add(30 * time.Second)
		svc.ObserveState(state.Event{Kind: state.EventProgress, UserID: 7, Key: 99, At: now, State: "playing", Duration: info.Duration})
	}
	svc.ObserveState(state.Event{Kind: state.EventCompleted, UserID: 7, Key: 99, At: now, Completed: true})

	now = now.Add(43 * time.Minute)
	tv.Watched, tv.PlayedTo = 43*time.Minute, 43*time.Minute
	phone.Watched, phone.PlayedTo = 90*time.Second, 2*time.Minute
	for _, p := range []*core.PlaySession{tv, phone} {
		if err := svc.Record(ctx, p, true, ""); err != nil {
			t.Fatal(err)
		}
	}
	if got := historyRow(t, svc, now, "tv"); got.WatchedMS != (43*time.Minute).Milliseconds() || !got.Completed || got.Ended == 0 {
		t.Fatalf("finished play: watched %d ms completed %v ended %d", got.WatchedMS, got.Completed, got.Ended)
	}
	if got := historyRow(t, svc, now, "phone"); got.WatchedMS != (90*time.Second).Milliseconds() || got.Completed {
		t.Fatalf("short play: watched %d ms completed %v", got.WatchedMS, got.Completed)
	}
}

// The session reports and the watch-state timeline measure the same viewing.
// History keeps the larger measure.
func TestHistoryViewingTimeNotCountedTwice(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	svc := viewingTimeService(t, &now)
	p := &core.PlaySession{ID: "one", UserID: 7, ClientID: "tv", Key: 99, StartedAt: now, Experience: &core.PlayExperience{Requested: true, Pictured: true, PicturedAt: now}, BytesServed: 100 << 20, Info: core.MediaInfo{Duration: time.Hour}}
	if err := svc.Record(ctx, p, false, ""); err != nil {
		t.Fatal(err)
	}
	svc.ObserveState(state.Event{Kind: state.EventProgress, UserID: 7, Key: 99, At: now, State: "playing", Duration: time.Hour})
	for range 3 {
		now = now.Add(10 * time.Second)
		svc.ObserveState(state.Event{Kind: state.EventProgress, UserID: 7, Key: 99, At: now, State: "playing", Duration: time.Hour})
	}
	p.Watched = 30 * time.Second
	if err := svc.Record(ctx, p, false, ""); err != nil {
		t.Fatal(err)
	}
	now = now.Add(10 * time.Second)
	svc.ObserveState(state.Event{Kind: state.EventProgress, UserID: 7, Key: 99, At: now, State: "playing", Duration: time.Hour})
	if got := historyRow(t, svc, now, "one"); got.WatchedMS != 40_000 {
		t.Fatalf("watched %d ms, want 40000", got.WatchedMS)
	}
	p.Watched = 45 * time.Second
	if err := svc.Record(ctx, p, true, ""); err != nil {
		t.Fatal(err)
	}
	if got := historyRow(t, svc, now, "one"); got.WatchedMS != 45_000 {
		t.Fatalf("watched %d ms, want 45000", got.WatchedMS)
	}
}

// A session that reported playing but delivered nothing, played nothing and
// failed nothing is not a play: History does not list it as one.
func TestHistoryOmitsNonPlays(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 12, 1, 20, 0, 0, 0, time.UTC)
	svc := viewingTimeService(t, &now)
	probe := &core.PlaySession{ID: "probe", UserID: 7, ClientID: "tv", Key: 99, StartedAt: now, ViewerState: "playing"}
	if err := svc.Record(ctx, probe, true, ""); err != nil {
		t.Fatal(err)
	}
	brief := &core.PlaySession{ID: "brief", UserID: 7, ClientID: "tv", Key: 100, StartedAt: now, Experience: &core.PlayExperience{Requested: true, Pictured: true, PicturedAt: now}, ViewerState: "playing", Watched: 20 * time.Second}
	if err := svc.Record(ctx, brief, true, ""); err != nil {
		t.Fatal(err)
	}
	plays, err := svc.History(ctx, now.Add(-time.Hour), now.Add(time.Hour), 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	if len(plays) != 1 || plays[0].ID != "brief" || plays[0].WatchedMS != 20_000 {
		t.Fatalf("history %+v, want only the 20 s play", plays)
	}
}
