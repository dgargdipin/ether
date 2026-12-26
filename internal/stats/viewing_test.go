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

func TestPausedOpenHistoryDoesNotInferAStartFailure(t *testing.T) {
	db := store.OpenTest(t)
	now := time.Unix(1000, 0)
	svc := New(db, Options{Now: func() time.Time { return now }})
	t.Cleanup(func() { _ = svc.Close(context.Background()) })
	p := &core.PlaySession{
		ID: "paused", UserID: 1, Key: 5, ClientID: "plex-web", StartedAt: now, BytesServed: 34 << 20,
		Experience: &core.PlayExperience{Requested: true, RequestedAt: now, StartTime: -1},
	}
	if err := svc.Record(t.Context(), p, false, ""); err != nil {
		t.Fatal(err)
	}
	now = now.Add(30 * time.Minute)
	p.ViewerState = "paused"
	p.Experience.PausedOpen = true
	if err := svc.Record(t.Context(), p, true, ""); err != nil {
		t.Fatal(err)
	}
	history, err := svc.History(t.Context(), p.StartedAt.Add(-time.Second), now.Add(time.Second), p.UserID, 10)
	if err != nil || len(history) != 1 {
		t.Fatalf("History = %+v, error %v", history, err)
	}
	row := history[0]
	if row.FailedStart || row.Error != "" || row.WatchedMS != 0 || row.AttemptOutcome.Code != "opened_while_paused" {
		t.Fatalf("paused open = %+v", row)
	}
	var failed bool
	if err := db.QueryRow("SELECT "+experienceFailedStart+" FROM stats_plays WHERE id=?", p.ID).Scan(&failed); err != nil || failed {
		t.Fatalf("experience failure = %t, error %v", failed, err)
	}
}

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
	for _, tc := range []struct {
		refusalFirst, differentCause bool
	}{{false, false}, {true, false}, {false, true}, {true, true}} {
		t.Run(fmt.Sprintf("refusal-first-%t/different-cause-%t", tc.refusalFirst, tc.differentCause), func(t *testing.T) {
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
			refusalReason := reason
			if tc.differentCause {
				refusalReason = "The local folder is offline"
				refusal.AttemptOutcome = core.AttemptOutcome{State: core.AttemptFailed, Code: "local_root_offline", Stage: "admission", Detail: refusalReason}
				play.AttemptOutcome = core.AttemptOutcome{State: core.AttemptFailed, Code: "video_conversion_off", Stage: "playback", Detail: reason}
			}
			refusal.StartedAt = now.Add(10 * time.Second)
			at := now.Add(21 * time.Second)
			elapsed := at.Sub(refusal.StartedAt).Milliseconds()
			refusal.Experience = &core.PlayExperience{AttemptMS: &elapsed, StartFailure: refusalReason}
			recordRefusal := func() {
				t.Helper()
				if err := svc.recordRefusal(ctx, refusal, at, refusalReason); err != nil {
					t.Fatal(err)
				}
			}
			if tc.refusalFirst {
				recordRefusal()
			}
			now = now.Add(14 * time.Second)
			if err := svc.Record(ctx, &play, true, reason); err != nil {
				t.Fatal(err)
			}
			if !tc.refusalFirst {
				recordRefusal()
			}
			wantReason, wantOutcome := reason, refusal.AttemptOutcome
			if tc.differentCause {
				if tc.refusalFirst {
					wantReason = refusalReason
				} else {
					wantOutcome = play.AttemptOutcome
				}
			}
			rows, err := svc.History(ctx, now.Add(-time.Minute), now.Add(time.Minute), 7, 10)
			if err != nil || len(rows) != 1 || !rows[0].FailedStart || rows[0].Title != play.TitleName || rows[0].Error != wantReason {
				t.Fatalf("history=%+v, err=%v", rows, err)
			}
			if got := rows[0].AttemptOutcome; got != wantOutcome {
				t.Fatalf("attempt outcome = %+v, want %+v", got, wantOutcome)
			}
		})
	}
}

func TestAdapterTicketHistoryMeasuresOnlyReportedPlayback(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	now := time.Now().UTC()
	svc := New(db, Options{Now: func() time.Time { return now }})
	play := &core.PlaySession{
		ID: "ticket-play", ClientID: "ticket-client", UserID: 7, Key: core.PluginKey(1), TitleName: "Sample video",
		Decision: core.DecisionDirectPlay, StartedAt: now, BytesServed: 8, Info: core.MediaInfo{Duration: time.Minute},
		Client: core.ClientCaps{Protocol: "plugin:fixture", DeviceName: "Living room", NoPlaybackTelemetry: true},
	}
	check := func(measured bool, watched int64, completed bool) {
		t.Helper()
		rows, err := svc.experienceRowsFilter(ctx, "1=1", realPlay, 10)
		if err != nil || len(rows) != 1 {
			t.Fatalf("experience rows = %+v, err = %v", rows, err)
		}
		if p := rows[0]; p.Measured != measured || p.Failed || p.WatchedMS != watched || p.Device != "Living room" {
			t.Fatalf("experience = %+v", p)
		}
		history, err := svc.History(ctx, now.Add(-time.Hour), now.Add(time.Hour), 7, 10)
		if err != nil || len(history) != 1 || history[0].FailedStart || history[0].WatchedMS != watched || history[0].Completed != completed {
			t.Fatalf("history = %+v, err = %v", history, err)
		}
	}
	if err := svc.Record(ctx, play, false, ""); err != nil {
		t.Fatal(err)
	}
	check(false, 0, false)
	play.Client.NoPlaybackTelemetry = false
	play.Experience = &core.PlayExperience{Requested: true, Pictured: true, RequestedAt: now, PicturedAt: now}
	play.Watched, play.PlayedTo, play.ViewerState = 30*time.Second, time.Minute, "stopped"
	if err := svc.Record(ctx, play, true, ""); err != nil {
		t.Fatal(err)
	}
	check(true, 30000, true)
}

func TestHistoryKeepsPlaybackAndRefusalOutcomes(t *testing.T) {
	const offline = "The local folder is offline"
	const stall = "stalled"
	failure := core.AttemptOutcome{State: core.AttemptFailed, Stage: "admission", Code: "local_root_offline", Detail: offline}
	type observation struct {
		id, device, kind string
		at               time.Duration
		watched          time.Duration
	}
	type historyRow struct {
		device    string
		watchedMS int64
		failed    bool
		stall     bool
	}
	for _, tc := range []struct {
		name  string
		steps []observation
		want  map[string]historyRow
	}{
		{
			name: "successful plays surround a rate-limited refusal burst",
			steps: []observation{
				{"first", "tv", "success", 0, 4 * time.Second},
				{"offline", "tv", "refusal", 10 * time.Second, 0},
				{"offline-retry", "tv", "refusal", 20 * time.Second, 0},
				{"restored", "tv", "success", 30 * time.Second, 8 * time.Second},
			},
			want: map[string]historyRow{
				"first": {"tv", 4000, false, false}, "refusal-offline": {"tv", 0, true, false}, "restored": {"tv", 8000, false, false},
			},
		},
		{
			name: "immediate successful retry recovers a failed start",
			steps: []observation{
				{"failed-start", "tv", "silent-stall", 0, 0},
				{"retry", "tv", "playing", 10 * time.Second, 0},
				{"retry", "tv", "success", 18 * time.Second, 8 * time.Second},
			},
			want: map[string]historyRow{"failed-start": {"tv", 8000, false, false}},
		},
		{
			name: "two devices have independent views and refusal bursts",
			steps: []observation{
				{"first", "tv", "success", 0, 4 * time.Second},
				{"tv-offline", "tv", "refusal", 10 * time.Second, 0},
				{"tablet-offline", "tablet", "refusal", 11 * time.Second, 0},
				{"tablet-restored", "tablet", "success", 30 * time.Second, 8 * time.Second},
			},
			want: map[string]historyRow{
				"first": {"tv", 4000, false, false}, "refusal-tv-offline": {"tv", 0, true, false},
				"refusal-tablet-offline": {"tablet", 0, true, false}, "tablet-restored": {"tablet", 8000, false, false},
			},
		},
		{
			name: "picture then stall retains its reason beside a refusal burst",
			steps: []observation{
				{"picture", "tv", "stall", time.Second, 0},
				{"offline", "tv", "refusal", 10 * time.Second, 0},
				{"offline-retry", "tv", "refusal", 20 * time.Second, 0},
				{"restored", "tv", "success", 30 * time.Second, 8 * time.Second},
			},
			want: map[string]historyRow{
				"picture": {"tv", 0, true, true}, "refusal-offline": {"tv", 0, true, false}, "restored": {"tv", 8000, false, false},
			},
		},
		{
			name: "watched progress proves delivery without a picture signal",
			steps: []observation{
				{"watched", "tv", "progress-only", 0, 4 * time.Second},
				{"offline", "tv", "refusal", 10 * time.Second, 0},
				{"restored", "tv", "success", 20 * time.Second, 8 * time.Second},
			},
			want: map[string]historyRow{
				"watched": {"tv", 4000, false, false}, "refusal-offline": {"tv", 0, true, false}, "restored": {"tv", 8000, false, false},
			},
		},
		{
			name: "refusal bursts expire from the first refusal",
			steps: []observation{
				{"first", "tv", "success", 0, 4 * time.Second},
				{"offline", "tv", "refusal", 10 * time.Second, 0},
				{"offline-retry", "tv", "refusal", 50 * time.Second, 0},
				{"offline-later", "tv", "refusal", 55 * time.Second, 0},
			},
			want: map[string]historyRow{
				"first": {"tv", 4000, false, false}, "refusal-offline": {"tv", 0, true, false}, "refusal-offline-later": {"tv", 0, true, false},
			},
		},
		{
			name: "a continuous session keeps its row across a refusal",
			steps: []observation{
				{"playing", "tv", "playing", 0, 4 * time.Second},
				{"offline", "tv", "refusal", 10 * time.Second, 0},
				{"playing", "tv", "success", 20 * time.Second, 8 * time.Second},
			},
			want: map[string]historyRow{"playing": {"tv", 8000, false, false}, "refusal-offline": {"tv", 0, true, false}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			start := time.Date(2026, 12, 10, 20, 27, 50, 0, time.UTC)
			now := start
			svc := New(store.OpenTest(t), Options{Now: func() time.Time { return now }})
			t.Cleanup(func() { _ = svc.Close(context.Background()) })
			started := make(map[string]time.Time)
			for _, step := range tc.steps {
				now = start.Add(step.at)
				if started[step.id].IsZero() {
					started[step.id] = now
				}
				p := &core.PlaySession{
					ID: step.id, UserID: 7, Key: core.MovieKey(61), StartedAt: started[step.id],
					Client:     core.ClientCaps{ClientID: step.device, DeviceName: step.device, Protocol: "jellyfin"},
					Experience: &core.PlayExperience{Requested: true, RequestedAt: started[step.id]},
				}
				problem := ""
				switch step.kind {
				case "success", "playing", "progress-only":
					p.Decision, p.Watched = core.DecisionDirectPlay, step.watched
					if step.kind != "progress-only" {
						p.Experience.Pictured, p.Experience.PicturedAt = true, now
					}
				case "stall", "silent-stall":
					p.Decision = core.DecisionDirectPlay
					p.Experience.RequestedAt = now.Add(-time.Second)
					p.Experience.Pictured, p.Experience.PicturedAt = true, now
					p.Experience.StartupStalled = true
					if step.kind == "stall" {
						p.Experience.StartFailure = stall
					}
				case "refusal", "failed-start":
					p.Experience.StartFailure, p.AttemptOutcome, problem = offline, failure, offline
				}
				if step.kind == "refusal" {
					p.Experience.AttemptMS = new(int64)
					svc.ObservePlayback(playback.Event{Kind: "refusal", Session: p, Error: problem, At: now})
				} else if err := svc.Record(ctx, p, step.kind != "playing" && step.kind != "prepared", problem); err != nil {
					t.Fatal(err)
				}
			}
			rows, err := svc.History(ctx, start, now.Add(time.Second), 7, 10)
			if err != nil || len(rows) != len(tc.want) {
				t.Fatalf("history = %+v, err = %v, want %+v", rows, err, tc.want)
			}
			for _, row := range rows {
				want, ok := tc.want[row.ID]
				if !ok || row.Device != want.device || row.WatchedMS != want.watchedMS || row.FailedStart != want.failed {
					t.Fatalf("unexpected row %+v, want %+v", row, want)
				}
				if want.stall {
					if row.Error != stall || row.AttemptOutcome.State != core.AttemptFailed || row.StartMS == nil || *row.StartMS != 1000 {
						t.Fatalf("stalled row = %+v, want failed with reason %q", row, stall)
					}
				} else if want.failed {
					if row.Error != offline || row.AttemptOutcome != failure {
						t.Fatalf("failure row = %+v, want %q and %+v", row, offline, failure)
					}
				} else if row.Error != "" || row.AttemptOutcome.State != core.AttemptSucceeded || row.AttemptOutcome.Code != "" {
					t.Fatalf("successful row retained failure: %+v", row)
				}
			}
		})
	}
}

func TestHistoryFailedStartRetryBoundary(t *testing.T) {
	const offline = "The local folder is offline"
	playbackFailure := core.AttemptOutcome{State: core.AttemptFailed, Stage: "playback", Code: "local_root_offline", Detail: offline}
	codeOnly := playbackFailure
	codeOnly.Detail = ""
	for _, tc := range []struct {
		name       string
		failure    core.AttemptOutcome
		retryAt    time.Duration
		addRefusal bool
		wantOldRow bool
	}{
		{"session errors form a burst and preserve the successful play's own time", playbackFailure, 30 * time.Second, false, true},
		{"a code without text is a recorded cause", codeOnly, 30 * time.Second, false, true},
		{"an unexplained stall can recover within the retry window", core.AttemptOutcome{}, 30 * time.Second, false, false},
		{"an unexplained stall remains after the retry window", core.AttemptOutcome{}, 49 * time.Second, false, true},
		{"a refusal leaves an unexplained stall's reason and end time intact", core.AttemptOutcome{}, 30 * time.Second, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			start := time.Date(2026, 12, 10, 20, 27, 50, 0, time.UTC)
			now := start
			svc := New(store.OpenTest(t), Options{Now: func() time.Time { return now }})
			t.Cleanup(func() { _ = svc.Close(context.Background()) })
			play := func(id string, begin time.Time) core.PlaySession {
				return core.PlaySession{
					ID: id, UserID: 7, Key: core.MovieKey(61), StartedAt: begin,
					Client:     core.ClientCaps{ClientID: "tv", Protocol: "jellyfin"},
					Experience: &core.PlayExperience{Requested: true, RequestedAt: begin},
				}
			}

			first := play("first", start)
			first.AttemptOutcome = tc.failure
			first.Experience.Pictured = tc.failure.IsZero()
			first.Experience.StartupStalled = first.Experience.Pictured
			now = start.Add(3 * time.Second)
			first.Experience.PicturedAt = start
			if err := svc.Record(ctx, &first, true, tc.failure.Detail); err != nil {
				t.Fatal(err)
			}
			wantFirstEnd := now.Unix()
			if !tc.failure.IsZero() {
				for i := range 2 {
					now = start.Add(time.Duration(i+1) * 10 * time.Second)
					retry := play(fmt.Sprintf("offline-%d", i), now)
					retry.AttemptOutcome = tc.failure
					if err := svc.Record(ctx, &retry, true, tc.failure.Detail); err != nil {
						t.Fatal(err)
					}
					wantFirstEnd = now.Unix()
				}
			}
			if tc.addRefusal {
				now = start.Add(10 * time.Second)
				refusal := play("offline", now)
				refusal.AttemptOutcome = playbackFailure
				refusal.Experience.AttemptMS = new(int64)
				svc.ObservePlayback(playback.Event{Kind: "refusal", At: now, Session: &refusal, Error: offline})
			}
			retryStart := start.Add(tc.retryAt)
			retry := play("restored", retryStart)
			now = retryStart
			if err := svc.Record(ctx, &retry, false, ""); err != nil {
				t.Fatal(err)
			}
			now = retryStart.Add(2 * time.Second)
			retry.Experience.Pictured, retry.Experience.PicturedAt = true, now
			if err := svc.Record(ctx, &retry, false, ""); err != nil {
				t.Fatal(err)
			}
			now = now.Add(8 * time.Second)
			retry.Watched = 8 * time.Second
			if err := svc.Record(ctx, &retry, true, ""); err != nil {
				t.Fatal(err)
			}

			rows, err := svc.History(ctx, start, now.Add(time.Second), 7, 10)
			wantCount := 1
			if tc.wantOldRow {
				wantCount++
			}
			if tc.addRefusal {
				wantCount++
			}
			if err != nil || len(rows) != wantCount {
				t.Fatalf("history = %+v, err = %v, want %d rows", rows, err, wantCount)
			}
			got := rows[0]
			wantID := first.ID
			if tc.wantOldRow {
				wantID = retry.ID
				if got.Started != retryStart.Unix() || got.StartMS == nil || *got.StartMS != 2000 {
					t.Fatalf("successful retry inherited startup timing: %+v", got)
				}
				old := rows[len(rows)-1]
				wantError, wantCode := tc.failure.Detail, tc.failure.Code
				if tc.failure.IsZero() {
					wantError, wantCode = stalledPictureReason, stalledPictureCode
				}
				if old.ID != first.ID || !old.FailedStart || old.Ended != wantFirstEnd || old.Error != wantError || old.AttemptOutcome.Code != wantCode || old.AttemptOutcome.State != core.AttemptFailed {
					t.Fatalf("failed start row = %+v, want original cause and end time %d", old, wantFirstEnd)
				}
			}
			if got.ID != wantID || got.FailedStart || got.WatchedMS != 8000 || got.AttemptOutcome.State != core.AttemptSucceeded {
				t.Fatalf("successful retry = %+v, want successful row %q", got, wantID)
			}
			if tc.addRefusal && (rows[1].ID != "refusal-offline" || !rows[1].FailedStart || rows[1].Error != offline) {
				t.Fatalf("refusal row = %+v", rows[1])
			}
		})
	}
}

func TestHistoryRecoversCancellationOnlyAfterPromptPlayback(t *testing.T) {
	for _, tc := range []struct {
		name        string
		retryAt     time.Duration
		retryDevice string
		wantCancel  bool
		failedOpen  bool
		lateReport  bool
	}{
		{"no retry", 0, "", true, false, false},
		{"same device retries", 10 * time.Second, "tv", false, false, false},
		{"same device retries a canceled admission", 10 * time.Second, "tv", false, true, false},
		{"cancellation is reported after playback advances", 10 * time.Second, "tv", false, true, true},
		{"other device retries", 10 * time.Second, "tablet", true, false, false},
		{"retry starts outside the window", 46 * time.Second, "tv", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			start := time.Date(2026, 12, 10, 20, 27, 50, 0, time.UTC)
			now := start
			svc := New(store.OpenTest(t), Options{Now: func() time.Time { return now }})
			t.Cleanup(func() { _ = svc.Close(context.Background()) })
			newPlay := func(id, device string, requested time.Time) core.PlaySession {
				return core.PlaySession{
					ID: id, UserID: 7, Key: core.MovieKey(61), StartedAt: requested,
					Client:     core.ClientCaps{ClientID: device, Protocol: "jellyfin"},
					Experience: &core.PlayExperience{Requested: true, RequestedAt: requested},
				}
			}
			first := newPlay("backed-out", "tv", start)
			if tc.failedOpen {
				first.Experience.AttemptMS = new(int64)
			} else if err := svc.Record(ctx, &first, false, ""); err != nil {
				t.Fatal(err)
			}
			now = start.Add(time.Second)
			first.Experience.StartFailure = core.AppStoppedWaiting
			if !tc.lateReport {
				if err := svc.Record(ctx, &first, true, core.AppStoppedWaiting); err != nil {
					t.Fatal(err)
				}
			}
			if tc.retryAt != 0 {
				now = start.Add(tc.retryAt)
				retry := newPlay("retry", tc.retryDevice, now)
				if err := svc.Record(ctx, &retry, false, ""); err != nil {
					t.Fatal(err)
				}
				now = now.Add(2 * time.Second)
				retry.Experience.Pictured, retry.Experience.PicturedAt = true, now
				if err := svc.Record(ctx, &retry, false, ""); err != nil {
					t.Fatal(err)
				}
				now = now.Add(time.Minute) // The retry started inside the window.
				retry.Watched = 8 * time.Second
				if err := svc.Record(ctx, &retry, true, ""); err != nil {
					t.Fatal(err)
				}
			}
			if tc.lateReport {
				svc.ObservePlayback(playback.Event{Kind: "attempt", At: start.Add(time.Second), Session: &first, Error: core.AppStoppedWaiting})
			}
			rows, err := svc.History(ctx, start, now.Add(time.Second), 7, 10)
			wantCount := 1
			if tc.wantCancel && tc.retryAt != 0 {
				wantCount++
			}
			if err != nil || len(rows) != wantCount {
				t.Fatalf("history = %+v, err = %v, want %d rows", rows, err, wantCount)
			}
			if tc.retryAt != 0 {
				got := rows[0]
				if got.ID != "retry" || got.Started != start.Add(tc.retryAt).Unix() || got.StartMS == nil || *got.StartMS != 2000 ||
					got.Error != "" || got.AttemptOutcome.State != core.AttemptSucceeded {
					t.Fatalf("retry inherited cancellation data: %+v", got)
				}
			}
			if tc.wantCancel {
				cancel := rows[len(rows)-1]
				if !cancel.FailedStart || cancel.Error != core.AppStoppedWaiting || cancel.AttemptOutcome.State != core.AttemptCanceled {
					t.Fatalf("cancellation row = %+v", cancel)
				}
			}
		})
	}
}

func TestHistoryLatePlexStartRefusalReplacesCancellation(t *testing.T) {
	for _, refusalFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("refusal-first-%t", refusalFirst), func(t *testing.T) {
			viewings := newViewings()
			now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
			device := core.ClientCaps{ClientID: "plex-player", Protocol: "plex", ClientAttemptID: "delivery"}
			canceled := core.PlaySession{
				ID: "refusal-canceled", UserID: 1, Key: core.MovieKey(61), Client: device, StartedAt: now,
				Experience:     &core.PlayExperience{StartFailure: core.AppStoppedWaiting, AttemptMS: new(int64)},
				AttemptOutcome: core.AttemptOutcome{State: core.AttemptCanceled, Code: "canceled"},
			}
			reason := core.ErrPlaybackAlreadyStopped.Error()
			refused := canceled
			refused.ID = "refusal-late-start"
			refused.Experience = &core.PlayExperience{StartFailure: reason, AttemptMS: new(int64)}
			refused.AttemptOutcome = core.AttemptOutcome{State: core.AttemptRejected, Code: core.PlaybackAlreadyStoppedCode}
			if refusalFirst {
				viewings.observe(refused, now.Add(time.Second), true, reason, true)
				if _, _, _, ok := viewings.observe(canceled, now, true, core.AppStoppedWaiting, true); ok {
					t.Fatal("cancellation wrote a second row after the refusal")
				}
				return
			}
			viewings.observe(canceled, now, true, core.AppStoppedWaiting, true)
			snapshot, row, _, ok := viewings.observe(refused, now.Add(time.Second), true, reason, true)
			if !ok || row != canceled.ID || snapshot.problem != reason || snapshot.p.AttemptOutcome.Code != core.PlaybackAlreadyStoppedCode {
				t.Fatalf("late start did not update the canceled row: %q, %q, %+v", row, snapshot.problem, snapshot.p.AttemptOutcome)
			}
		})
	}
}

func TestStaticOpenReportsKeepSpecificAdmissionReason(t *testing.T) {
	for _, refusalFirst := range []bool{false, true} {
		t.Run(fmt.Sprintf("refusal-first-%t", refusalFirst), func(t *testing.T) {
			ctx := t.Context()
			start := time.Date(2026, 12, 10, 20, 27, 50, 0, time.UTC)
			now := start
			svc := New(store.OpenTest(t), Options{Now: func() time.Time { return now }})
			t.Cleanup(func() { _ = svc.Close(context.Background()) })
			bus := events.NewBus(events.BusOptions{Now: func() time.Time { return now }})
			defer bus.Close()
			sub := bus.Subscribe(events.SubscriptionOptions{Patterns: []string{events.EventPlaybackSessionFailed}})
			viewer := &core.User{ID: 7}
			title := &core.Title{Key: core.MovieKey(61), Title: "Test film"}
			play := &core.PlaySession{
				ID: "static-open", UserID: viewer.ID, Key: title.Key, TitleName: title.Title, StartedAt: start,
				Client:     core.ClientCaps{ClientID: "tv", Protocol: "jellyfin"},
				Experience: &core.PlayExperience{Requested: true, RequestedAt: start},
			}
			if err := svc.Record(ctx, play, false, ""); err != nil {
				t.Fatal(err)
			}
			refuse := func() {
				t.Helper()
				bus.PublishPlaybackAttemptFailure(ctx, "admission", viewer, title.Key, title,
					core.ClientCaps{ClientID: "tv"}, core.ErrNotAvailable, "", now)
				select {
				case ev := <-sub.C():
					svc.ObservePlaybackFailure(ctx, ev)
				default:
					t.Fatal("admission failure did not publish")
				}
			}
			if refusalFirst {
				now = start.Add(100 * time.Millisecond)
				refuse()
				play.Experience.RequestedAt = start.Add(200 * time.Millisecond)
			}
			now = start.Add(300 * time.Millisecond)
			play.AttemptOutcome = core.AttemptOutcome{State: core.AttemptFailed, Stage: "playback"}
			if err := svc.Record(ctx, play, true, "Playback failed"); err != nil {
				t.Fatal(err)
			}
			if !refusalFirst {
				now = start.Add(400 * time.Millisecond)
				refuse()
			}
			rows, err := svc.History(ctx, start, start.Add(time.Second), viewer.ID, 10)
			if err != nil || len(rows) != 1 || !rows[0].FailedStart ||
				rows[0].AttemptOutcome.Code != "no_release" || rows[0].Error != "no release found yet" {
				t.Fatalf("history = %+v, err = %v, want one no_release row", rows, err)
			}
		})
	}
}

// A History row folds every session of a viewing. When the viewer pressed
// Play again after an attempt that never showed a picture, the row's start
// is measured from that Play, and a late sample of the abandoned attempt
// cannot pull it back to the first request half an hour earlier.
func TestViewingStartCountsFromTheNewPlay(t *testing.T) {
	first := time.Unix(1000, 0)
	replay := first.Add(30 * time.Minute)
	abandoned := &core.PlayExperience{Requested: true, StartTime: -1, RequestedAt: first}
	var s viewingStart
	s.observe(abandoned, core.AttemptOutcome{})
	s.observe(&core.PlayExperience{Requested: true, Pictured: true, StartTime: 4 * time.Second,
		RequestedAt: replay, NewPlayAt: replay, PicturedAt: replay.Add(4 * time.Second)}, core.AttemptOutcome{})
	s.observe(abandoned, core.AttemptOutcome{})
	if e := s.experience(viewingPart{}); e == nil || !e.Pictured || e.StartTime != 4*time.Second {
		t.Fatalf("row start = %+v, want 4 s from the new Play", e)
	}
}
