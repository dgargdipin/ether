package livetv

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/livetv/dvr"
)

type dvrTestUsers []core.User

func (u dvrTestUsers) Users(context.Context) ([]core.User, error) { return u, nil }

func testDVRViewerService(t *testing.T, o Options) *Service {
	t.Helper()
	// Register directory cleanup before testService registers shutdown.
	// The DVR worker reads these settings until Service.Close drains it.
	dir := t.TempDir()
	o.DVR = func() DVRSettings { return DVRSettings{Dir: dir} }
	return testService(t, o)
}

func TestDVRViewerAccessFollowsTheOwnersSwitch(t *testing.T) {
	owner := &core.User{ID: 1, IsOwner: true}
	s := testDVRViewerService(t, Options{
		InputUser: func(context.Context) (*core.User, error) { return owner, nil },
	})
	ctx := t.Context()
	viewer := &core.User{ID: 2}
	if err := s.DVRRecordAccess(ctx, owner); err != nil {
		t.Fatalf("owner: %v", err)
	}
	if err := s.DVRRecordAccess(ctx, viewer); !errors.Is(err, ErrDVRNotAllowed) {
		t.Fatalf("viewer without the switch: %v", err)
	}
	if err := s.SavePolicy(ctx, Policy{UserID: viewer.ID, Record: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.DVRRecordAccess(ctx, viewer); err != nil {
		t.Fatalf("viewer with the switch: %v", err)
	}
	if err := s.DVRRecordAccess(ctx, &core.User{ID: 2, Delegated: true}); !errors.Is(err, ErrDVRNotAllowed) {
		t.Fatalf("delegated credential: %v", err)
	}
	if err := s.SavePolicy(ctx, Policy{UserID: viewer.ID, Record: true, Disabled: true}); err != nil {
		t.Fatal(err)
	}
	if err := s.DVRRecordAccess(ctx, viewer); !errors.Is(err, ErrDVRNotAllowed) {
		t.Fatalf("viewer with Live TV off: %v", err)
	}

	off := testService(t, Options{InputUser: func(context.Context) (*core.User, error) { return owner, nil }})
	if err := off.DVRRecordAccess(ctx, owner); !errors.Is(err, ErrDVROff) {
		t.Fatalf("no recorder: %v", err)
	}
	if pre, post := off.DVRDefaultPadding(); pre != dvr.DefaultPrePad || post != dvr.DefaultPostPad {
		t.Fatalf("nil recorder defaults = %v, %v", pre, post)
	}
}

func TestDVRViewerSeesAndChangesOnlyTheirOwn(t *testing.T) {
	owner := &core.User{ID: 1, IsOwner: true}
	s := testDVRViewerService(t, Options{
		InputUser: func(context.Context) (*core.User, error) { return owner, nil },
	})
	ctx := t.Context()
	alice, bob := &core.User{ID: 2}, &core.User{ID: 3}
	for _, u := range []*core.User{alice, bob} {
		if err := s.SavePolicy(ctx, Policy{UserID: u.ID, Record: true}); err != nil {
			t.Fatal(err)
		}
	}
	start := s.o.Now().Add(time.Hour)
	p := dvr.Programme{ID: "news-1", ChannelID: "news", Title: "News", Start: start, End: start.Add(time.Hour)}
	job, err := s.recorder.store.ScheduleOnce(ctx, alice.ID, p, 0, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	rule := dvr.Rule{UserID: alice.ID, Kind: dvr.RuleSeries, Title: "News", SlotMinute: -1, Enabled: true}
	if err := s.recorder.store.SaveRule(ctx, &rule); err != nil {
		t.Fatal(err)
	}

	jobs, err := s.DVRViewerJobs(ctx, bob, start.Add(-time.Hour), start.Add(3*time.Hour))
	if err != nil || len(jobs) != 0 {
		t.Fatalf("bob sees %v, %v", jobs, err)
	}
	if rules, err := s.DVRViewerRules(ctx, bob); err != nil || len(rules) != 0 {
		t.Fatalf("bob sees rules %v, %v", rules, err)
	}
	if _, err := s.DVRCancelJob(ctx, bob, job.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("bob cancelled alice's recording: %v", err)
	}
	if err := s.DVRDeleteRule(ctx, bob, rule.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("bob deleted alice's rule: %v", err)
	}

	jobs, err = s.DVRViewerJobs(ctx, alice, start.Add(-time.Hour), start.Add(3*time.Hour))
	if err != nil || len(jobs) != 1 || jobs[0].ID != job.ID {
		t.Fatalf("alice sees %v, %v", jobs, err)
	}
	if _, err := s.DVRViewerJobs(ctx, alice, start, start.Add(8*24*time.Hour)); !errors.Is(err, ErrDVRInvalid) {
		t.Fatalf("eight-day window err = %v, want ErrDVRInvalid", err)
	}
	cancelled, err := s.DVRCancelJob(ctx, alice, job.ID)
	if err != nil || cancelled.Status != dvr.JobCancelled {
		t.Fatalf("alice cancelled: %v, %v", cancelled.Status, err)
	}
	if jobs, _ := s.DVRViewerJobs(ctx, alice, start.Add(-time.Hour), start.Add(3*time.Hour)); len(jobs) != 0 {
		t.Fatalf("a cancelled airing is still listed: %v", jobs)
	}
	if err := s.DVRDeleteRule(ctx, alice, rule.ID); err != nil {
		t.Fatalf("alice deleted her rule: %v", err)
	}
	if err := s.DVRDeleteRule(ctx, alice, rule.ID); err != nil {
		t.Fatalf("alice retries deleting her rule: %v", err)
	}
	if err := s.DVRDeleteRule(ctx, bob, rule.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("bob deleting alice's removed rule: %v", err)
	}
	if _, err := s.DVRCancelJob(ctx, alice, job.ID); err != nil {
		t.Fatalf("alice retries cancelling her recording: %v", err)
	}
}

func TestDVRCreateSeriesReturnsPersistedSelectedAiring(t *testing.T) {
	owner := &core.User{ID: 1, IsOwner: true}
	s := testDVRViewerService(t, Options{
		Now:       func() time.Time { return guideTestNow },
		InputUser: func(context.Context) (*core.User, error) { return owner, nil },
	})
	ctx := t.Context()
	guide := xmltvFixture(4, "news=News")
	index := strings.Index(guide, guideTestNow.Add(time.Hour).Format("20060102150405 -0700")+`" stop=`)
	if index < 0 {
		t.Fatal("missing selected airing in guide fixture")
	}
	guide = guide[:index] + strings.ReplaceAll(guide[index:], "</title>", `</title><episode-num system="xmltv_ns">0.0.</episode-num>`)
	if _, err := s.ImportSource(ctx, Source{ID: "src", Name: "IPTV", Playlist: m3uFixture("news=News"), Guide: guide}); err != nil {
		t.Fatal(err)
	}
	programmes, err := (dvrGuide{s: s}).DVRGuide(ctx, owner.ID, guideTestNow.Add(time.Hour), guideTestNow.Add(3*time.Hour))
	if err != nil || len(programmes) != 2 {
		t.Fatalf("guide: %+v, %v", programmes, err)
	}
	p := programmes[0]
	rule, job, outcome, err := s.DVRCreateSeriesForAiring(ctx, owner, p.ID)
	if err != nil || job.ID == "" || job.RuleID != rule.ID || job.Programme.ID != p.ID || job.Status != dvr.JobScheduled || outcome != "" {
		t.Fatalf("selected airing: %+v %+v %q %v", rule, job, outcome, err)
	}
	saved, err := s.recorder.store.Job(ctx, job.ID)
	if err != nil || saved.Status != job.Status || saved.RuleID != rule.ID {
		t.Fatalf("persisted job: %+v %v", saved, err)
	}
	if err := s.recorder.store.SaveRecording(ctx, &dvr.Recording{UserID: owner.ID, JobID: job.ID, RuleID: rule.ID, Programme: p, SizeBytes: 1, Status: dvr.JobCompleted}); err != nil {
		t.Fatal(err)
	}
	_, omitted, outcome, err := s.DVRCreateSeriesForAiring(ctx, owner, programmes[1].ID)
	if err != nil || omitted.ID != "" || outcome != "already_recorded" {
		t.Fatalf("repeat already recorded: %+v %q %v", omitted, outcome, err)
	}
}

func TestDVROwnerSeesAndManagesAllViewerRecordings(t *testing.T) {
	owner := &core.User{ID: 1, IsOwner: true}
	alice := &core.User{ID: 2}
	s := testDVRViewerService(t, Options{
		InputUser: func(context.Context) (*core.User, error) { return owner, nil },
		Users:     dvrTestUsers{*owner, *alice},
	})
	ctx := t.Context()
	if err := s.SavePolicy(ctx, Policy{UserID: alice.ID, Record: true}); err != nil {
		t.Fatal(err)
	}
	start := s.o.Now().Add(time.Hour)
	ownerJob, err := s.recorder.store.ScheduleOnce(ctx, owner.ID, dvr.Programme{ID: "o-1", ChannelID: "c1", Title: "Owner Show", Start: start, End: start.Add(time.Hour)}, 0, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	aliceJob, err := s.recorder.store.ScheduleOnce(ctx, alice.ID, dvr.Programme{ID: "a-1", ChannelID: "c1", Title: "Alice Show", Start: start, End: start.Add(time.Hour)}, 0, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	aliceRule := dvr.Rule{UserID: alice.ID, Kind: dvr.RuleSeries, Title: "Alice Series", SlotMinute: -1, Enabled: true}
	if err := s.recorder.store.SaveRule(ctx, &aliceRule); err != nil {
		t.Fatal(err)
	}

	jobs, err := s.DVRViewerJobs(ctx, owner, start.Add(-time.Hour), start.Add(3*time.Hour))
	if err != nil || len(jobs) != 2 {
		t.Fatalf("owner sees jobs = %+v, %v (want 2)", jobs, err)
	}
	rules, err := s.DVRViewerRules(ctx, owner)
	if err != nil || len(rules) != 1 || rules[0].ID != aliceRule.ID {
		t.Fatalf("owner sees rules = %+v, %v", rules, err)
	}
	// Owner can edit Alice's rule while preserving Alice as its UserID.
	newOnly := true
	if err := s.DVRUpdateSubscription(ctx, owner, aliceRule.ID, true, frontend.LiveRecordingOptions{NewOnly: &newOnly}); err != nil {
		t.Fatalf("owner update alice rule: %v", err)
	}
	gotRule, err := s.recorder.store.Rule(ctx, aliceRule.ID)
	if err != nil || gotRule.UserID != alice.ID || !gotRule.NewOnly {
		t.Fatalf("updated rule = %+v, %v", gotRule, err)
	}
	// Owner can edit Alice's one-off padding, cancel Alice's job, and delete Alice's rule.
	pad := 3 * time.Minute
	if err := s.DVRUpdateSubscription(ctx, owner, aliceJob.ID, false, frontend.LiveRecordingOptions{PrePad: &pad}); err != nil {
		t.Fatalf("owner update alice job: %v", err)
	}
	if _, err := s.DVRCancelJob(ctx, owner, aliceJob.ID); err != nil {
		t.Fatalf("owner cancel alice job: %v", err)
	}
	if err := s.DVRDeleteRule(ctx, owner, aliceRule.ID); err != nil {
		t.Fatalf("owner delete alice rule: %v", err)
	}
	// Owner's own job remains untouched.
	if got, err := s.recorder.store.Job(ctx, ownerJob.ID); err != nil || got.Status != dvr.JobScheduled {
		t.Fatalf("owner job = %+v, %v", got, err)
	}
}

func TestDVRGuideSkipsRevokedViewer(t *testing.T) {
	owner := &core.User{ID: 1, IsOwner: true}
	alice := &core.User{ID: 2}
	s := testDVRViewerService(t, Options{
		Now:       func() time.Time { return guideTestNow },
		InputUser: func(context.Context) (*core.User, error) { return owner, nil },
		Users:     dvrTestUsers{*owner, *alice},
	})
	ctx := t.Context()
	playlist := "#EXTM3U\n#EXTINF:-1 tvg-id=\"news\" tvg-chno=\"1\",News\nhttp://example.invalid/live.ts\n"
	if _, err := s.ImportSource(ctx, Source{ID: "src", Name: "IPTV", Playlist: playlist, Guide: xmltvFixture(2, "news=News")}); err != nil {
		t.Fatal(err)
	}
	guide := dvrGuide{s: s}
	// Revoked viewer gets empty guide (nil, nil) so the planner stops scheduling doomed jobs.
	ps, err := guide.DVRGuide(ctx, alice.ID, guideTestNow.Add(-time.Hour), guideTestNow.Add(2*time.Hour))
	if err != nil || len(ps) != 0 {
		t.Fatalf("revoked viewer guide = %+v, %v", ps, err)
	}
	// Re-enabling Record restores guide visibility.
	if err := s.SavePolicy(ctx, Policy{UserID: alice.ID, Record: true}); err != nil {
		t.Fatal(err)
	}
	ps, err = guide.DVRGuide(ctx, alice.ID, guideTestNow.Add(-time.Hour), guideTestNow.Add(2*time.Hour))
	if err != nil || len(ps) == 0 {
		t.Fatalf("allowed viewer guide = %+v, %v", ps, err)
	}
}

func TestDVRYieldRequiresAProviderHold(t *testing.T) {
	owner := &core.User{ID: 1, IsOwner: true}
	alice := &core.User{ID: 2}
	bob := &core.User{ID: 3}
	s := testDVRViewerService(t, Options{
		InputUser: func(context.Context) (*core.User, error) { return owner, nil },
	})
	ctx := t.Context()
	ch1, err := s.SaveChannel(ctx, Channel{Name: "One", Number: "1", Kind: "iptv", SourceID: "prov-1", Enabled: true, StreamURL: "http://example.invalid/1.ts"})
	if err != nil {
		t.Fatal(err)
	}
	ch2, err := s.SaveChannel(ctx, Channel{Name: "Two", Number: "2", Kind: "iptv", SourceID: "prov-1", Enabled: true, StreamURL: "http://example.invalid/2.ts"})
	if err != nil {
		t.Fatal(err)
	}
	// Register an active recording session owned by Alice on prov-1.
	ss := &session{info: SessionInfo{ID: "dvr-alice-sess", UserID: alice.ID, Channel: ch1}, user: *alice, ready: true}
	s.mu.Lock()
	s.sessions[ss.info.ID] = ss
	s.mu.Unlock()
	rec := &dvrRecorder{d: s.recorder, userID: alice.ID}
	sid := ss.info.ID
	rec.session.Store(&sid)
	s.recorder.mu.Lock()
	s.recorder.active["job-alice"] = rec
	s.recorder.mu.Unlock()

	// Per-viewer stream limit for Bob must NOT yield Alice's recording.
	if stopped, _ := s.recorder.yieldSession(ctx, viewerCapacity{userID: bob.ID}); stopped {
		t.Fatal("Bob's per-viewer stream limit yielded Alice's recording")
	}
	// Matching the busy provider alone does not prove a release.
	if stopped, _ := s.recorder.yieldSession(ctx, viewerCapacity{account: ch2.SourceID}); stopped {
		t.Fatal("provider contention yielded a recording without an input hold")
	}
	s.mu.Lock()
	_, stillOpen := s.sessions[ss.info.ID]
	s.mu.Unlock()
	if !stillOpen {
		t.Fatal("recording without a provider hold was stopped")
	}
}
