package problems

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/store"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newTestService(t *testing.T, opts Options) (*Service, *clock) {
	t.Helper()
	c := &clock{t: time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)}
	opts.DB = store.OpenTest(t)
	opts.Now = c.now
	return New(opts), c
}

func envelope(t *testing.T, typ string, at time.Time, payload any) events.Envelope {
	t.Helper()
	ev, err := events.NewEnvelope(typ, payload)
	if err != nil {
		t.Fatal(err)
	}
	ev.OccurredAt = at
	return ev
}

func failed(device, title, key string) events.PlaybackSessionFailedPayload {
	p := events.PlaybackSessionFailedPayload{ReasonCode: "source_missing", Reason: "part of the release is missing from the provider"}
	p.Client = events.PlaybackClientContext{ID: device, Name: "Living Room TV"}
	p.Viewer = events.PlaybackViewerContext{ID: 7, DisplayName: "Sam"}
	p.TitleKey, p.TitleName = key, title
	return p
}

func TestNeverStartedCountsAClientRetryBurstOnce(t *testing.T) {
	s, c := newTestService(t, Options{})
	bus := events.NewBus(events.BusOptions{})
	defer bus.Close()
	sub := bus.Subscribe(events.SubscriptionOptions{Patterns: []string{events.EventPlaybackSessionFailed}})
	payload := failed("tv-1", "Arrival", "101")
	report := func(at time.Time) {
		t.Helper()
		bus.Publish(envelope(t, events.EventPlaybackSessionFailed, at, payload))
		s.HandleEvent(t.Context(), <-sub.C())
	}
	check := func(want int) {
		t.Helper()
		page, err := s.List(t.Context(), Query{})
		if err != nil || len(page.Items) != 1 || page.Items[0].Occurrences != want || page.Items[0].Affected.Plays != want {
			t.Fatalf("want %d plays and occurrences, got %+v, err=%v", want, page, err)
		}
	}
	for retry := range 8 {
		report(c.t.Add(time.Duration(retry) * 5 * time.Second))
	}
	if page, _ := s.List(t.Context(), Query{}); len(page.Items) != 0 {
		t.Fatalf("one Play with retries shouldn't open an incident: %+v", page.Items)
	}
	bus.Publish(envelope(t, events.EventPlaybackSessionStarted, c.t.Add(36*time.Second),
		events.PlaybackSessionStartedPayload{PlaybackSessionContext: payload.PlaybackSessionContext}))
	report(c.t.Add(37 * time.Second))
	check(2)
	report(c.t.Add(2 * time.Minute))
	check(3)
}

func TestNeverStartedGroupsByCauseAcrossDevicesAndTitles(t *testing.T) {
	ctx := context.Background()
	s, c := newTestService(t, Options{})
	for i, title := range []string{"Arrival", "Dune", "Arrival"} {
		failure := failed([]string{"tv-1", "tv-2", "tv-1"}[i], title, map[string]string{"Arrival": "101", "Dune": "102"}[title])
		failure.ReasonCode, failure.Reason, failure.QualityProfile = "release_unavailable", "Only 4K copies match the profile", "4K"
		s.HandleEvent(ctx, envelope(t, events.EventPlaybackSessionFailed, c.t.Add(time.Duration(i)*time.Minute), failure))
	}
	// A policy refusal is the owner's rule working, not a problem.
	refused := failed("tv-1", "Dune", "102")
	refused.ReasonCode = "bedtime"
	s.HandleEvent(ctx, envelope(t, events.EventPlaybackSessionFailed, c.t, refused))

	page, err := s.List(ctx, Query{})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Counts.Open != 1 {
		t.Fatalf("want one open problem, got %+v", page)
	}
	got := page.Items[0]
	if got.Type != TypePlaybackNeverStarted || got.Headline != "Couldn't start playing (3 attempts): Only 4K copies match the profile" || got.Occurrences != 3 {
		t.Fatalf("summary %+v", got)
	}
	if got.Affected.Viewers != 1 || got.Affected.Devices != 2 || got.Affected.Plays != 3 {
		t.Fatalf("affected %+v", got.Affected)
	}
	p, err := s.Get(ctx, got.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Timeline) != 3 || p.Timeline[0].Kind != KindOccurrence || len(p.Fixes) == 0 || p.SummaryText == "" {
		t.Fatalf("problem %+v", p)
	}
	if s.Summary(ctx).Open != 1 {
		t.Fatalf("badge %+v", s.Summary(ctx))
	}
}

func TestRecoveryResolvesAndComebackReopens(t *testing.T) {
	ctx := context.Background()
	var notes []string
	s, c := newTestService(t, Options{Notify: func(_ context.Context, kind, title, _, _ string) { notes = append(notes, kind+" "+title) }})
	outage := events.IndexerServiceOutagePayload{IndexerID: "idx-1", IndexerName: "Example Indexer", ConsecutiveFailures: 3, Error: "timeout"}
	s.HandleEvent(ctx, envelope(t, events.EventIndexerServiceOutage, c.t, outage))
	s.HandleEvent(ctx, envelope(t, events.EventIndexerServiceRecovered, c.t.Add(time.Minute), events.IndexerServiceRecoveredPayload{IndexerID: "idx-1", IndexerName: "Example Indexer"}))
	page, _ := s.List(ctx, Query{Status: StatusResolved})
	if len(page.Items) != 1 || page.Items[0].ResolvedAt == nil || page.Counts.Open != 0 {
		t.Fatalf("resolved page %+v", page)
	}
	id := page.Items[0].ID
	// However long ago it cleared, the same problem reopens and counts the return.
	c.t = c.t.Add(30 * 24 * time.Hour)
	s.HandleEvent(ctx, envelope(t, events.EventIndexerServiceOutage, c.t, outage))
	page, _ = s.List(ctx, Query{})
	if len(page.Items) != 1 || page.Items[0].ID != id || page.Items[0].Occurrences != 2 || page.Items[0].CameBack != 1 {
		t.Fatalf("reopened page %+v", page)
	}
	if len(notes) != 3 || !strings.HasPrefix(notes[0], "problem.opened") || !strings.HasPrefix(notes[1], "problem.resolved") {
		t.Fatalf("notifications %q", notes)
	}
}

func TestThresholdMuteAndReopen(t *testing.T) {
	ctx := context.Background()
	s, c := newTestService(t, Options{})
	stall := events.PlaybackStreamStalledPayload{SessionID: "s1", StallCount: 1}
	stall.Client = events.PlaybackClientContext{ID: "phone", Name: "Sam's Phone"}
	for i := range 2 {
		s.HandleEvent(ctx, envelope(t, events.EventPlaybackStreamStalled, c.t.Add(time.Duration(i)*time.Minute), stall))
	}
	if page, _ := s.List(ctx, Query{}); len(page.Items) != 0 {
		t.Fatalf("two stalls should not open a problem: %+v", page.Items)
	}
	s.HandleEvent(ctx, envelope(t, events.EventPlaybackStreamStalled, c.t.Add(2*time.Minute), stall))
	page, _ := s.List(ctx, Query{})
	if len(page.Items) != 1 || page.Items[0].Occurrences != 3 {
		t.Fatalf("third stall should open: %+v", page.Items)
	}
	id := page.Items[0].ID
	if err := s.Mute(ctx, id); err != nil {
		t.Fatal(err)
	}
	s.HandleEvent(ctx, envelope(t, events.EventPlaybackStreamStalled, c.t.Add(3*time.Minute), stall))
	if p, _ := s.Get(ctx, id); p.Status != StatusMuted || p.Occurrences != 3 {
		t.Fatalf("muted problem changed: %+v", p.Summary)
	}
	if err := s.Reopen(ctx, id); err != nil {
		t.Fatal(err)
	}
	if p, _ := s.Get(ctx, id); p.Status != StatusOpen {
		t.Fatalf("reopen: %+v", p.Summary)
	}
}

func TestSecondOccurrenceFocusesDetailUntilTheNext(t *testing.T) {
	ctx := context.Background()
	s, c := newTestService(t, Options{})
	// The debug gate compares the expiry with the wall clock.
	c.t = time.Now()
	for i := range 3 {
		s.HandleEvent(ctx, envelope(t, events.EventPlaybackSessionFailed, c.t.Add(time.Duration(i)*time.Minute), failed("tv-1", "Arrival", "4242")))
		focused := debuggate.Focused("title:4242")
		if want := i == 1; focused != want {
			t.Fatalf("after occurrence %d focused=%v", i+1, focused)
		}
	}
}

func TestLogSnapshotScrubsAndExplainPromptIsClean(t *testing.T) {
	ctx := context.Background()
	at := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	logs := func(from, to time.Time, limit int, keep func(LogLine) bool) []LogLine {
		all := []LogLine{
			{At: at, Level: "WARN", Msg: "indexer search failed url=https://idx.example/api?apikey=abc123", Attrs: map[string]string{"indexer": "Example Indexer", "apikey": "abc123", "remote_ip": "203.0.113.9"}},
			{At: at, Level: "INFO", Msg: "unrelated", Attrs: map[string]string{}},
		}
		var out []LogLine
		for _, l := range all {
			if keep(l) && len(out) < limit {
				out = append(out, l)
			}
		}
		return out
	}
	redactor := func() func(string) string {
		return func(v string) string { return strings.ReplaceAll(v, "s3cretvalue", "[secret]") }
	}
	s, c := newTestService(t, Options{Logs: logs, Redactor: redactor})
	s.HandleEvent(ctx, envelope(t, events.EventIndexerServiceOutage, at, events.IndexerServiceOutagePayload{IndexerID: "idx-1", IndexerName: "Example Indexer", Error: "timeout s3cretvalue"}))
	page, _ := s.List(ctx, Query{})
	id := page.Items[0].ID
	if err := s.snapshot(ctx, snapshotJob{problemID: id, seq: 1, at: c.t, correlate: []string{"Example Indexer"}}); err != nil {
		t.Fatal(err)
	}
	p, _ := s.Get(ctx, id)
	if len(p.Timeline[0].Logs) != 1 || strings.Contains(p.Timeline[0].Logs[0].Msg, "abc123") || p.Timeline[0].Logs[0].Attrs["apikey"] == "abc123" {
		t.Fatalf("stored logs %+v", p.Timeline[0].Logs)
	}
	prompt, err := s.AskPrompt(ctx, id)
	if err != nil || !strings.Contains(prompt, "P-1") {
		t.Fatalf("ask %q %v", prompt, err)
	}
	for _, leak := range []string{"abc123", "idx.example", "203.0.113.9", "Example Indexer", "s3cretvalue"} {
		if strings.Contains(prompt, leak) {
			t.Fatalf("prompt leaks %q:\n%s", leak, prompt)
		}
	}
	var buf bytes.Buffer
	if err := s.WriteBundle(ctx, id, &buf); err != nil {
		t.Fatal(err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		rc, _ := f.Open()
		raw, _ := io.ReadAll(rc)
		rc.Close()
		if bytes.Contains(raw, []byte("abc123")) || bytes.Contains(raw, []byte("203.0.113.9")) || bytes.Contains(raw, []byte("s3cretvalue")) {
			t.Fatalf("%s leaks a secret:\n%s", f.Name, raw)
		}
	}
}

func TestHTTPRoutes(t *testing.T) {
	ctx := context.Background()
	s, c := newTestService(t, Options{Actions: map[string]Action{ActionBackupNow: {Run: func(context.Context, string) error { return nil }}}})
	s.HandleEvent(ctx, envelope(t, events.EventSystemBackupFailed, c.t, events.SystemBackupFailedPayload{Kind: "scheduled", Error: "disk full", ConsecutiveFailures: 2}))
	mux := http.NewServeMux()
	for _, p := range []string{"GET /api/problems", "GET /api/problems/summary", "GET /api/problems/{id}", "POST /api/problems/{id}/resolve",
		"POST /api/problems/{id}/ask", "POST /api/problems/{id}/actions/{action}", "GET /api/problems/{id}/bundle"} {
		mux.Handle(p, s)
	}
	do := func(method, path string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
		return rec
	}
	var page Page
	if rec := do("GET", "/api/problems?status=open"); rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &page) != nil || len(page.Items) != 1 {
		t.Fatalf("list %d %s", rec.Code, rec.Body)
	}
	id := page.Items[0].ID
	var p Problem
	if rec := do("GET", "/api/problems/"+id); rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &p) != nil || p.Fixes[0].Kind != "action" {
		t.Fatalf("get %d %s", rec.Code, rec.Body)
	}
	if rec := do("POST", strings.TrimPrefix(p.Fixes[0].Href, "/ether")); rec.Code != http.StatusAccepted {
		t.Fatalf("action %d %s", rec.Code, rec.Body)
	}
	if rec := do("POST", "/api/problems/"+id+"/ask"); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"prompt"`) {
		t.Fatalf("ask %d %s", rec.Code, rec.Body)
	}
	if rec := do("GET", "/api/problems?q=P-1"); rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &page) != nil || len(page.Items) != 1 || page.Items[0].Ref != "P-1" {
		t.Fatalf("search by ref %d %s", rec.Code, rec.Body)
	}
	if rec := do("GET", "/api/problems/"+id+"/bundle"); rec.Code != 200 || rec.Header().Get("Content-Type") != "application/zip" {
		t.Fatalf("bundle %d", rec.Code)
	}
	if rec := do("POST", "/api/problems/"+id+"/resolve"); rec.Code != 200 {
		t.Fatalf("resolve %d", rec.Code)
	}
	if rec := do("GET", "/api/problems/summary"); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"open":0`) {
		t.Fatalf("summary %s", rec.Body)
	}
	if rec := do("GET", "/api/problems/nope"); rec.Code != 404 {
		t.Fatalf("missing %d", rec.Code)
	}
}

func TestQuietProblemsResolveAndRetentionPrunes(t *testing.T) {
	ctx := context.Background()
	s, c := newTestService(t, Options{})
	s.Report(ctx, crashOccurrence("panic", "0.4.0"))
	c.t = c.t.Add(25 * time.Hour)
	s.resolveQuiet(ctx)
	page, _ := s.List(ctx, Query{Status: StatusResolved})
	if len(page.Items) != 1 {
		t.Fatalf("crash should resolve after a quiet day: %+v", page)
	}
	c.t = c.t.Add(Retention + time.Hour)
	if err := s.prune(ctx); err != nil {
		t.Fatal(err)
	}
	if page, _ = s.List(ctx, Query{Status: StatusResolved}); len(page.Items) != 0 {
		t.Fatalf("retention kept %+v", page.Items)
	}
}

func TestEveryRuleHasRecommendations(t *testing.T) {
	for typ := range catalog {
		sp := catalog[typ]
		r := &record{Type: typ, Subject: Subject{Name: "Thing"}, Occurrences: 2, Facts: map[string]string{}}
		if sp.headline(r).english == "" || sp.summary(r).english == "" || len(sp.alreadyDone) == 0 || len(sp.fixes) == 0 {
			t.Errorf("%s lacks text or fixes", typ)
		}
	}
}

func TestRecordOwnerSavesTheRecordingAsAProblem(t *testing.T) {
	logs := func(from, to time.Time, limit int, keep func(LogLine) bool) []LogLine {
		return []LogLine{{At: to, Level: "WARN", Msg: "hls: segment late", Attrs: map[string]string{"token": "secret"}}}
	}
	s, c := newTestService(t, Options{Logs: logs})
	ctx := context.Background()
	rec := Recorded{CaptureID: "abc123", Category: "playback", Note: "freezes at the intro",
		Device: &Ref{ID: "tv-1", Name: "Den TV"}, Started: c.now().Add(-time.Minute), Finished: c.now(),
		Steps: []TimelineEntry{{At: c.now().Add(-30 * time.Second), Kind: KindEvent, Text: "Play was pressed (4 times)"}}}
	id, err := s.RecordOwner(ctx, rec)
	if err != nil {
		t.Fatal(err)
	}
	if again, _ := s.RecordOwner(ctx, rec); again != id {
		t.Fatalf("second save made %s, want %s", again, id)
	}
	p, err := s.Get(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if p.Type != TypeRecorded || p.Status != StatusOpen || p.Headline != "You recorded a problem on Den TV" || p.HeadlineKey == "" {
		t.Fatalf("problem = %+v", p.Summary)
	}
	if len(p.Timeline) != 3 || p.Timeline[0].Detail["note"] != "freezes at the intro" {
		t.Fatalf("timeline = %+v", p.Timeline)
	}
	if p.Timeline[0].TextKey != "You started recording" || p.Timeline[2].TextKey != "You finished recording" {
		t.Fatalf("recording boundary keys = %q, %q", p.Timeline[0].TextKey, p.Timeline[2].TextKey)
	}
	if step := p.Timeline[1]; step.Text != "Play was pressed (4 times)" || step.TextKey != "Play was pressed" || step.Count != 4 {
		t.Fatalf("recorded step = %+v", step)
	}
	last := p.Timeline[2]
	if len(last.Logs) != 1 || last.Logs[0].Attrs["token"] == "secret" {
		t.Fatalf("logs = %+v", last.Logs)
	}
	if page, _ := s.List(ctx, Query{Status: StatusOpen}); len(page.Items) != 1 {
		t.Fatalf("list = %+v", page.Items)
	}
}

func TestFailedPlayFiledUnderCauseAndRelated(t *testing.T) {
	ctx := context.Background()
	s, c := newTestService(t, Options{})
	s.HandleEvent(ctx, envelope(t, events.EventIndexerBudgetExhausted, c.t, events.IndexerBudgetExhaustedPayload{IndexerID: "idx-1", IndexerName: "Example Indexer", Metric: "hits", Limit: 100}))
	play := failed("tv-1", "Arrival", "101")
	play.ReasonCode, play.Reason, play.PlayID = "indexer_budget_exhausted", "Example Indexer reached its daily search limit", "play-9"
	s.HandleEvent(ctx, envelope(t, events.EventPlaybackSessionFailed, c.t.Add(time.Minute), play))
	rejected := failed("tv-2", "Arrival", "101")
	rejected.ReasonCode, rejected.Reason = "no_matching_version", "None of the versions matched this title"
	s.HandleEvent(ctx, envelope(t, events.EventPlaybackSessionFailed, c.t.Add(2*time.Minute), rejected))
	s.HandleEvent(ctx, envelope(t, events.EventPlaybackSessionFailed, c.t.Add(3*time.Minute), rejected))

	page, _ := s.List(ctx, Query{Type: TypeIndexerBudget})
	if len(page.Items) != 1 || page.Items[0].Affected.Plays != 1 || page.Items[0].Affected.Viewers != 1 {
		t.Fatalf("budget problem should list the turned-away Play: %+v", page.Items)
	}
	if page, _ = s.List(ctx, Query{Type: TypePlaybackNeverStarted}); len(page.Items) != 1 || page.Items[0].Subject.Name != "Arrival" {
		t.Fatalf("rejected versions problem: %+v", page.Items)
	}
	p, err := s.Get(ctx, page.Items[0].ID)
	if err != nil || len(p.Related) == 0 || p.Error == "" {
		t.Fatalf("related %+v error %q %v", p.Related, p.Error, err)
	}
}

func TestServerErrorsOpenOnlyAfterRepeats(t *testing.T) {
	ctx := context.Background()
	var lines []LogLine
	logs := func(from, to time.Time, limit int, keep func(LogLine) bool) []LogLine {
		var out []LogLine
		for _, l := range lines {
			if !l.At.Before(from) && !l.At.After(to) && keep(l) {
				out = append(out, l)
			}
		}
		return out
	}
	s, c := newTestService(t, Options{Logs: logs})
	line := func(i int, msg string) LogLine {
		return LogLine{At: c.t.Add(time.Duration(i) * time.Second), Level: "ERROR", Msg: msg, Attrs: map[string]string{"component": "backups"}}
	}
	lines = append(lines, line(1, "upload failed"), line(2, "upload failed"))
	c.t = c.t.Add(time.Minute)
	since := s.scanServerErrors(ctx, time.Time{})
	if page, _ := s.List(ctx, Query{}); len(page.Items) != 0 {
		t.Fatalf("two errors should not open a problem: %+v", page.Items)
	}
	lines = append(lines, line(70, "upload failed"), LogLine{At: c.t.Add(71 * time.Second), Level: "ERROR", Msg: "unrelated", Attrs: map[string]string{"sessionId": "s1"}})
	c.t = c.t.Add(2 * time.Minute)
	s.scanServerErrors(ctx, since)
	page, _ := s.List(ctx, Query{})
	if len(page.Items) != 1 || page.Items[0].Type != TypeServerError {
		t.Fatalf("third repeat should open one server problem: %+v", page.Items)
	}
}
