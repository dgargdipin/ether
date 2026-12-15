package stats

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/store"
)

// One press of Play is one history row whatever the client sends: probes,
// a prepared source nobody read, and the open/stop/reopen churn of a
// direct-play client (the v0.3.2 production trace: eight sessions in six
// seconds) all fold into the viewing that delivered media. A later viewing
// past the play-session window is its own row, and a failed attempt is
// recorded, marked, and not counted as a play.
func TestOnePlayIsOneHistoryRow(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Date(2026, 11, 3, 20, 45, 45, 0, time.UTC)
	svc := New(db, Options{Now: func() time.Time { return now }})
	tv := core.ClientCaps{ClientID: "living-room", Platform: "tvOS", DeviceName: "Living Room TV"}
	session := func(id string, bytes int64) *core.PlaySession {
		return &core.PlaySession{ID: id, UserID: 7, ClientID: tv.ClientID, Key: 4001555370010004, Username: "Viewer", TitleName: "Black Bird - S01E04", Client: tv, Decision: core.DecisionDirectPlay, StartedAt: now, BytesServed: bytes}
	}
	record := func(p *core.PlaySession, ended bool, problem string) {
		t.Helper()
		if err := svc.Record(ctx, p, ended, problem); err != nil {
			t.Fatal(err)
		}
	}

	// A decision prepares a source the client never reads; the grace ends.
	prepared := session("prepared", 0)
	prepared.PreparedOnly = true
	record(prepared, false, "")
	record(prepared, true, "")
	// HEAD and range probes.
	record(session("probe", 2), false, "")
	record(session("probe", 64<<10), true, "")
	// Seven opens, each replaced by the next after serving its range.
	var want int64 = 64 << 10
	for i := range 7 {
		now = now.Add(800 * time.Millisecond)
		p := session(fmt.Sprintf("churn-%d", i), 3<<20)
		record(p, false, "")
		record(p, true, "")
		want += 3 << 20
	}
	// The open that plays for 41 minutes, sampled, then a sample that raced
	// its stop.
	now = now.Add(time.Second)
	live := session("watch", 1<<20)
	record(live, false, "")
	now = now.Add(41 * time.Minute)
	live.BytesServed = 4 << 30
	live.ViewerState = "playing"
	record(live, false, "")
	record(live, true, "")
	record(live, false, "")
	want += 4 << 30

	h, err := svc.History(ctx, now.Add(-time.Hour), now.Add(time.Hour), 7, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != 1 {
		t.Fatalf("one play recorded %d rows: %+v", len(h), h)
	}
	if h[0].Ended == 0 || h[0].Bytes != want || h[0].Started != time.Date(2026, 11, 3, 20, 45, 45, 0, time.UTC).Unix() {
		t.Fatalf("row %+v, want ended, %d bytes, first open's start", h[0], want)
	}

	// Watching again after the window is a second play; a failed attempt
	// that delivered nothing is shown with its error but is not a play.
	now = now.Add(10 * time.Minute)
	again := session("again", 32<<20)
	record(again, false, "")
	record(again, true, "")
	now = now.Add(10 * time.Minute)
	failed := session("failed", 0)
	record(failed, false, "Playback failed; see server logs")
	record(failed, true, "")
	h, err = svc.History(ctx, now.Add(-2*time.Hour), now.Add(time.Hour), 7, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(h) != 3 || h[0].Error == "" || h[0].Bytes != 0 || h[1].Error != "" {
		t.Fatalf("history %+v", h)
	}
	sum, err := svc.Summary(ctx, now.Add(-2*time.Hour), now.Add(time.Hour), 7)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Plays != 2 || sum.Bytes != want+32<<20 {
		t.Fatalf("summary %+v", sum)
	}
}

func TestRepeatedPlaybackFailureKeepsTypedOutcome(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 11, 3, 20, 45, 45, 0, time.UTC)
	svc := New(store.OpenTest(t), Options{Now: func() time.Time { return now }})
	p := core.PlaySession{ID: "failed", UserID: 7, Key: core.MovieKey(99), StartedAt: now}
	const problem = "Source failed"
	// Repeated observations of the same reason keep its first typed outcome.
	want := core.AttemptOutcome{State: core.AttemptFailed, Code: "source_failed"}
	for _, code := range []string{want.Code, "", "upstream_failed"} {
		p.AttemptOutcome = core.AttemptOutcome{}
		if code != "" {
			p.AttemptOutcome = core.AttemptOutcome{State: core.AttemptFailed, Code: code}
		}
		if err := svc.Record(ctx, &p, false, problem); err != nil {
			t.Fatal(err)
		}
		history, err := svc.History(ctx, now.Add(-time.Minute), now.Add(time.Minute), p.UserID, 10)
		if err != nil || len(history) != 1 || !history[0].FailedStart || history[0].Error != problem || history[0].AttemptOutcome != want {
			t.Fatalf("after outcome %q: history=%+v, err=%v, want one failure with outcome %+v", code, history, err, want)
		}
	}
}

func TestViewingStartUsesPauseFromFirstPicture(t *testing.T) {
	var start viewingStart
	at := time.Unix(100, 0)
	start.observe(&core.PlayExperience{Requested: true, RequestedAt: at}, core.AttemptOutcome{})
	start.observe(&core.PlayExperience{Requested: true, RequestedAt: at.Add(time.Second),
		Pictured: true, PicturedAt: at.Add(20*time.Minute + 3*time.Second), StartPaused: 20 * time.Minute}, core.AttemptOutcome{})
	start.observe(&core.PlayExperience{Requested: true, Pictured: true, PicturedAt: at.Add(21 * time.Minute)}, core.AttemptOutcome{})
	if got := start.experience(viewingPart{}); got.StartTime != 3*time.Second {
		t.Fatalf("viewing experience = %+v", got)
	}
}

func TestRefusedAttemptRetriesStaySeparateFromPlayback(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Unix(1000, 0)
	svc := New(db, Options{Now: func() time.Time { return now }})
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	for i, id := range []string{"decision", "part"} {
		elapsed := int64(53)
		start := now.Add(-time.Duration(elapsed+int64(i)*1000) * time.Millisecond)
		svc.ObservePlayback(playback.Event{Kind: "attempt", At: now, Error: "Forbidden", Session: &core.PlaySession{
			ID: id, UserID: 1, Key: 5, ClientID: "plex-device", StartedAt: start,
			Experience: &core.PlayExperience{Requested: true, RequestedAt: start, StartTime: -1, AttemptMS: &elapsed, StartFailure: "Forbidden"},
		}})
	}
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM stats_plays").Scan(&count); err != nil || count != 1 {
		t.Fatalf("refused attempts wrote %d rows, error %v", count, err)
	}
	var elapsed, ended int64
	var attemptID, failure string
	if err := db.QueryRow("SELECT id, attempt_ms, ended, error FROM stats_plays WHERE measured=0 AND played=0 AND pictured=0 AND start_failed=1").Scan(&attemptID, &elapsed, &ended, &failure); err != nil ||
		elapsed != 53 || ended == 0 || failure != "Forbidden" {
		t.Fatalf("attempt: %d ms, ended %d, failure %q, query error %v", elapsed, ended, failure, err)
	}
	ctx := t.Context()
	now = now.Add(3 * time.Minute)
	start := now
	now = start.Add(1200 * time.Millisecond)
	played := &core.PlaySession{
		ID: "played", UserID: 1, Key: 5, ClientID: "plex-device", StartedAt: start, BytesServed: viewingMinBytes, Origin: "Usenet",
		Experience: &core.PlayExperience{Requested: true, RequestedAt: start, Pictured: true, PicturedAt: now},
	}
	if err := svc.Record(ctx, played, true, ""); err != nil {
		t.Fatal(err)
	}
	history, err := svc.History(ctx, time.Unix(0, 0), now.Add(time.Second), 1, 10)
	if err != nil || len(history) != 1 || history[0].ID != played.ID || history[0].Error != "" {
		t.Fatalf("history = %+v, err %v", history, err)
	}
	viewer, err := svc.ExperienceForViewer(ctx, 1, 7)
	if err != nil {
		t.Fatal(err)
	}
	m := viewer.Metrics
	if m.Plays != 1 || m.MeasuredPlays != 1 || m.FailedStarts != 1 || m.PreSessionFailures != 1 ||
		len(viewer.Plays) != 1 || viewer.Plays[0].AttemptMS != nil || viewer.Plays[0].StartMS == nil || *viewer.Plays[0].StartMS != 1200 {
		t.Fatalf("viewer experience = %+v, recent plays = %+v", m, viewer.Plays)
	}
	overview, err := svc.Experience(ctx, 7)
	if err != nil || overview.Household.Plays != 1 || overview.Household.FailedStarts != 1 {
		t.Fatalf("household experience = %+v, err %v", overview.Household, err)
	}
	detail, err := svc.PlayByID(ctx, attemptID)
	if err != nil || detail["measured"] != false || detail["failed"] != true || detail["attemptMs"] != float64(53) {
		t.Fatalf("attempt detail = %+v, err %v", detail, err)
	}
	sources, err := svc.SourceHistoryFor(ctx, 1)
	if err != nil || len(sources.Plays) != 1 || len(sources.Hours) != 1 ||
		sources.Plays[0].Plays != 1 || sources.Plays[0].Failed != 0 || sources.Hours[0].Plays != 1 || sources.Hours[0].Failed != 0 {
		t.Fatalf("source history daily = %+v, hourly = %+v, err %v", sources.Plays, sources.Hours, err)
	}

}

func TestAttemptStormKeepsViewingAndDeviceHistory(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	now := time.Date(2026, 10, 19, 0, 0, 0, 0, time.UTC)
	start := now
	svc := New(db, Options{Now: func() time.Time { return now }})
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	played := &core.PlaySession{
		ID: "played", UserID: 1, Key: 5, ClientID: "known", StartedAt: now, BytesServed: viewingMinBytes,
		Client: core.ClientCaps{Model: "Apple TV"},
	}
	if err := svc.Record(ctx, played, true, ""); err != nil {
		t.Fatal(err)
	}
	for i := range attemptSlotsPerDay * 2 {
		now = now.Add(6 * time.Minute)
		device := fmt.Sprintf("retry-%d", i)
		if i == 0 {
			device = played.ClientID
		}
		attempt := &core.PlaySession{
			ID: fmt.Sprint(i), UserID: 1, Key: core.MovieKey(int64(i + 100)), ClientID: device,
			Experience: &core.PlayExperience{AttemptMS: new(int64), StartFailure: "Forbidden"},
		}
		if err := svc.Record(ctx, attempt, true, "Forbidden"); err != nil {
			t.Fatal(err)
		}
	}
	var attempts int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM stats_plays WHERE attempt_ms IS NOT NULL").Scan(&attempts); err != nil || attempts <= 1 || attempts > attemptSlotsPerDay {
		t.Fatalf("attempt rows = %d, err %v", attempts, err)
	}
	for _, user := range []int64{0, played.UserID} {
		history, err := svc.History(ctx, start, now.Add(time.Second), user, 1)
		if err != nil || len(history) != 1 || history[0].ID != played.ID {
			t.Fatalf("history for %d = %+v, err %v", user, history, err)
		}
	}
	outcomes, err := svc.experienceWindow(ctx, 1, "started>=?", start.Unix())
	if err != nil || len(outcomes) != 2 || outcomes[0].AttemptMS == nil || outcomes[1].ID != played.ID {
		t.Fatalf("experience = %+v, err %v", outcomes, err)
	}
	var latest, model string
	var lastSeen int64
	if err := db.QueryRowContext(ctx, `SELECT d.latest_play_id,d.last_seen,p.model FROM stats_device_registry d
		JOIN stats_plays p ON p.id=d.latest_play_id WHERE d.client_identifier=?`, played.ClientID).Scan(&latest, &lastSeen, &model); err != nil ||
		latest != played.ID || lastSeen != start.Unix() || model != played.Client.Model {
		t.Fatalf("device latest play = %q, last seen = %d, model = %q, err %v", latest, lastSeen, model, err)
	}
	var devices int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM stats_device_registry WHERE client_identifier<>''").Scan(&devices); err != nil || devices != 1 {
		t.Fatalf("registered devices = %d, err %v", devices, err)
	}
	now = now.Add(attemptRetention + time.Second)
	if n, err := svc.Prune(ctx); err != nil || n != int64(attempts) {
		t.Fatalf("prune removed %d rows, want %d, err %v", n, attempts, err)
	}
	history, err := svc.History(ctx, start, now, 0, 1)
	if err != nil || len(history) != 1 || history[0].ID != played.ID {
		t.Fatalf("history after prune = %+v, err %v", history, err)
	}
}

func TestStreamRefusalAppearsInActivityTimeline(t *testing.T) {
	ctx := t.Context()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now()
	svc := New(db, Options{Now: func() time.Time { return now }})
	defer svc.Close(ctx)

	elapsed := int64(10)
	reason := "server is at its limit of 2 streams"
	svc.ObservePlayback(playback.Event{Kind: "refusal", At: now, Error: reason, Session: &core.PlaySession{
		ID: "refused-source", UserID: 7, Key: core.MovieKey(1), ClientID: "tv", StartedAt: now.Add(-10 * time.Millisecond), LastActive: now,
		Experience: &core.PlayExperience{Requested: true, StartTime: -1, StartFailure: reason, AttemptMS: &elapsed},
	}})
	if err := svc.FlushTimeline(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := svc.History(ctx, now.Add(-time.Minute), now.Add(time.Minute), 7, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("Activity rows=%+v, err=%v", rows, err)
	}
	timeline, err := svc.PlayTimeline(ctx, rows[0].ID)
	if err != nil || !timeline.Failed || len(timeline.Entries) != 2 || timeline.Entries[1].Detail != reason {
		t.Fatalf("Activity timeline=%+v, err=%v", timeline, err)
	}
}

func TestAdmissionFailuresAppearInActivityWithoutAPlaybackSession(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Date(2026, 12, 9, 22, 0, 0, 0, time.UTC)
	ctx := t.Context()
	svc := New(db, Options{Now: func() time.Time { return now }})
	defer svc.Close(ctx)

	bus := events.NewBus(events.BusOptions{Now: func() time.Time { return now }})
	defer bus.Close()
	sub := bus.Subscribe(events.SubscriptionOptions{Patterns: []string{events.EventPlaybackSessionFailed}})
	title := &core.Title{Key: core.MovieKey(1), Title: "Test film"}
	for _, protocol := range []core.Protocol{"plex", "plex", "vela", "jellyfin", "silo"} {
		bus.PublishPlaybackAttemptFailure(ctx, "open", &core.User{ID: 7}, title.Key, title,
			core.ClientCaps{ClientID: "tv", Protocol: protocol}, &core.IndexerBudgetError{Names: []string{"Atlas"}, Cause: core.ErrBudgetExhausted}, "", now.Add(-800*time.Millisecond))
		select {
		case ev := <-sub.C():
			svc.ObservePlaybackFailure(ctx, ev)
		default:
			t.Fatalf("%s failure did not publish", protocol)
		}
	}
	rows, err := svc.History(ctx, now.Add(-time.Minute), now.Add(time.Minute), 7, 10)
	if err != nil || len(rows) != 4 {
		t.Fatalf("Activity rows=%+v, err=%v", rows, err)
	}
	viewer, err := svc.ExperienceForViewer(ctx, 7, 7)
	if err != nil || len(viewer.Plays) != len(rows) || viewer.Plays[0].Error != "Atlas daily limit reached" || !viewer.Plays[0].Failed {
		t.Fatalf("viewer experience = %+v, err=%v", viewer, err)
	}
	for _, row := range rows {
		timeline, err := svc.PlayTimeline(ctx, row.ID)
		if err != nil || !timeline.Failed || len(timeline.Entries) != 2 || timeline.Entries[1].OffsetMS != 800 ||
			timeline.Error != "Atlas daily limit reached" || !row.FailedStart || row.Title != title.Title || row.Key != int64(title.Key) || row.Bytes != 0 {
			t.Fatalf("row=%+v, timeline=%+v, err=%v", row, timeline, err)
		}
	}
}

func TestRefusalAndFailedSessionShareHistoryEntry(t *testing.T) {
	for _, refusalFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("refusal-first-%t", refusalFirst), func(t *testing.T) {
			db := store.OpenTest(t)
			now := time.Date(2026, 12, 10, 20, 27, 50, 0, time.UTC)
			ctx := t.Context()
			svc := New(db, Options{Now: func() time.Time { return now }})
			defer svc.Close(ctx)
			const reason = "this device needs video conversion, which is turned off"
			play := core.PlaySession{
				ID: "failed-session", UserID: 7, Key: core.EpisodeKey(8892, 20, 38), TitleName: "Show - S20E38 - Ambag",
				Client:     core.ClientCaps{ClientID: "browser", Protocol: "plex"},
				StartedAt:  now,
				Experience: &core.PlayExperience{Requested: true, RequestedAt: now, StartTime: -1, StartFailure: reason},
			}
			refusal := play
			refusal.ID, refusal.TitleName = "refusal", "Ambag"
			refusal.AttemptOutcome = core.AttemptOutcome{State: core.AttemptFailed, Code: "video_conversion_off", Stage: "admission", Detail: reason}
			refusal.StartedAt = now.Add(10 * time.Second)
			at := now.Add(21 * time.Second)
			elapsed := at.Sub(refusal.StartedAt).Milliseconds()
			refusal.Experience = &core.PlayExperience{AttemptMS: &elapsed, StartFailure: reason}
			recordRefusal := func() {
				t.Helper()
				if err := svc.recordRefusal(ctx, refusal, at, reason); err != nil {
					t.Fatal(err)
				}
			}
			if refusalFirst {
				recordRefusal()
			}
			now = now.Add(14 * time.Second)
			if err := svc.Record(ctx, &play, true, reason); err != nil {
				t.Fatal(err)
			}
			if !refusalFirst {
				recordRefusal()
			}
			rows, err := svc.History(ctx, now.Add(-time.Minute), now.Add(time.Minute), 7, 10)
			if err != nil || len(rows) != 1 || !rows[0].FailedStart || rows[0].Title != play.TitleName || rows[0].Error != reason {
				t.Fatalf("history=%+v, err=%v", rows, err)
			}
			if got := rows[0].AttemptOutcome; got != refusal.AttemptOutcome {
				t.Fatalf("attempt outcome = %+v, want %+v", got, refusal.AttemptOutcome)
			}
		})
	}
}
