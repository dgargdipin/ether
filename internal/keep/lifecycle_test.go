package keep

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestAccountHistory(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	h := must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: "pack"}))
	r := Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "1", Status: RoutePresent, Origin: OriginMatched}
	check(t, s.PutRoute(ctx, r))
	read := func(fp string, gen int64, items map[string]RouteStatus) {
		ageRoutes(t, db)
		start := must(s.StartRead(ctx, "p", fp))
		if start.generation != gen {
			t.Fatal(start)
		}
		check(t, s.CompleteRead(ctx, start, items))
	}
	read("a", 0, map[string]RouteStatus{"1": RoutePresent})
	r.AccountFP = "b"
	check(t, s.PutRoute(ctx, r))
	read("b", 0, nil)
	read("b", 1, nil)
	rs := must(s.AllRoutes(ctx, h.ID))
	if len(rs) != 2 || rs[0].AccountFP != "a" || rs[0].Misses != 0 || rs[0].Status != RoutePresent || rs[1].Status != RouteGone {
		t.Fatal(rs)
	}
	if must(s.AccountRead(ctx, "p", "a")).Generation != 1 || must(s.AccountRead(ctx, "p", "b")).Generation != 2 {
		t.Fatal("account histories crossed")
	}
}

func TestConcurrentSighting(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	h := must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: "abc"}))
	start := must(s.StartRead(ctx, "p", "a"))
	clock.t = clock.t.Add(time.Minute)
	check(t, s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "1", Origin: OriginAdded, Status: RoutePending}))
	clock.t = clock.t.Add(time.Minute)
	check(t, s.CompleteRead(ctx, start, nil))
	if got := must(s.AllRoutes(ctx, h.ID))[0]; got.Misses != 0 || got.Status != RoutePending {
		t.Fatal(got)
	}
}

func TestRestoreSelections(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	pre := must(s.PutHold(ctx, Hold{ContentKey: "pre:x", Size: 100, Name: "pack"}))
	known := must(s.PutHold(ctx, Hold{ContentKey: "nzb:x"}))
	r := Route{ProviderID: "p", AccountFP: "a", HoldID: pre.ID, ItemID: "1", Origin: OriginMatched, Status: RoutePresent, Selection: Selection{Paths: []string{"2", "1", "2"}}}
	check(t, s.PutRoute(ctx, r))
	r.HoldID, r.AccountFP, r.Selection = known.ID, "b", Selection{Paths: []string{"2"}}
	check(t, s.PutRoute(ctx, r))
	merged := must(s.RekeyUsenet(ctx, pre.ID, known.ContentKey))
	if len(merged.Selections) != 2 {
		t.Fatal("lost selection during merge", merged)
	}
	must(s.PutHold(ctx, Hold{ContentKey: known.ContentKey, Selections: []Selection{{Paths: []string{"1", "2"}}}}))
	h := must(s.Hold(ctx, known.ID))
	if h.Size != 100 || h.Name != "pack" || h.ReleaseID != "" || len(h.Selections) != 2 || !slices.Equal(h.Selections[0].Paths, []string{"2"}) || !slices.Equal(h.Selections[1].Paths, []string{"1", "2"}) {
		t.Fatal(h)
	}
	routes := must(s.AllRoutes(ctx, h.ID))
	if len(routes) != 2 || !routes[0].Selection.Covers("1") || routes[1].Selection.Covers("1") {
		t.Fatal(routes)
	}
}

func TestMirrorAccountSelection(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	r := Route{ProviderID: "p", AccountFP: "a", ItemID: "1", Origin: OriginAdded, Status: RoutePresent, Selection: Selection{All: true}}
	check(t, s.Publish(ctx, j, Hold{Protocol: "torrent", ContentKey: "abc"}, r, Binding{FilePath: "video", BoundBy: BoundByAdd}))
	r.HoldID = must(s.Bindings(ctx, k.ID))[0].HoldID
	r.AccountFP, r.Selection = "b", Selection{Paths: []string{"other"}}
	check(t, s.PutRoute(ctx, r))
	var m Mirror
	check(t, m.Rebuild(ctx, s))
	lookup := func(fp string) HeldRoute {
		t.Helper()
		h, ok := m.Lookup(k.TitleKey, AutoSlot, map[string]string{"p": fp})
		if !ok || len(h.Routes) != 1 || h.Routes[0].AccountFP != fp {
			t.Fatal(h)
		}
		route := h.Routes[0]
		h.Routes[0].Status = RouteGone
		return route
	}
	if !lookup("a").Covers || lookup("b").Covers || lookup("a").Status != RoutePresent {
		t.Fatal("incorrect snapshot")
	}
}

func TestChoiceLifetime(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	list := Reason{Reason: "list"}
	must(s.Add(ctx, k, list))
	must(s.RemoveReason(ctx, k.ID, list))
	b := must(s.Bindings(ctx, k.ID))[0]
	b.PutBacks = 2
	check(t, s.UpdateHistory(ctx, b))
	check(t, s.Publish(ctx, j, Hold{Protocol: "torrent", ContentKey: "pack"}, Route{ProviderID: "p", AccountFP: "a", Origin: OriginAdded, Status: RoutePending, Selection: Selection{All: true}}, Binding{BoundBy: BoundByAdd, FilePath: "1"}))
	b = must(s.Bindings(ctx, k.ID))[0]
	old := b.HoldID
	if b.PutBacks != 2 {
		t.Fatal(b)
	}
	b.HoldID = must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: "other"})).ID
	check(t, s.Bind(ctx, b))
	check(t, s.Unbind(ctx, must(s.Bindings(ctx, k.ID))[0]))
	if _, err := s.Hold(ctx, b.HoldID); !errors.Is(err, ErrNotFound) {
		t.Fatal("orphan", err)
	}
	if h := must(s.Hold(ctx, old)); len(h.Selections) != 1 || !h.Selections[0].All {
		t.Fatal(h)
	}
}

func TestLateAddAfterUnkeep(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	must(s.RemoveReason(ctx, k.ID, owner))
	h := Hold{Protocol: "torrent", ContentKey: "late", Size: 42}
	if err := s.Publish(ctx, j, h, Route{ProviderID: "p", AccountFP: "a", Origin: OriginAdded, Status: RoutePresent}, Binding{BoundBy: BoundByAdd}); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	got := must(s.PutHold(ctx, Hold{Protocol: h.Protocol, ContentKey: h.ContentKey}))
	if got.Size != 42 || len(must(s.AllRoutes(ctx, got.ID))) != 1 || len(must(s.Bindings(ctx, k.ID))) != 0 {
		t.Fatal(got)
	}
}

func TestActiveJob(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.ShowKey(9), Scope: ScopeShow}, owner))
	request := Job{KeepID: k.ID, Kind: JobAdd, TitleKey: core.EpisodeKey(10, 1, 1)}
	if _, err := s.AddJob(ctx, request); err == nil {
		t.Fatal("episode from a different show")
	}
	request.TitleKey = core.EpisodeKey(9, 1, 1)
	if (Keep{Scope: ScopeShow, TitleKey: core.MovieKey(9)}).covers(request.TitleKey) {
		t.Fatal("a movie cannot supply episode ancestry")
	}
	j := must(s.AddJob(ctx, request))
	if j.BindingRevision != 1 {
		t.Fatal(j)
	}
	for _, status := range []JobStatus{JobQueued, JobRunning, JobParked} {
		j.Status = status
		if status == JobRunning {
			j.OwnerNode = "a"
			j.LeaseUntil = clock.t.Add(time.Minute)
		}
		j = must(s.UpdateJob(ctx, j))
		if got := must(s.AddJob(ctx, request)); got.ID != j.ID || got.Status != status {
			t.Fatal(got)
		}
		_, err := db.ExecContext(ctx, `INSERT INTO keep_jobs(keep_id,title_key,keep_revision,binding_revision,kind,status,created_at,updated_at)
SELECT keep_id,title_key,keep_revision,binding_revision,kind,'queued',created_at,updated_at FROM keep_jobs WHERE id=?`, j.ID)
		if err == nil {
			t.Fatal("second active job", status)
		}
	}
	if _, err := s.SupersedeJob(ctx, j, "invalid"); err == nil || must(s.Job(ctx, j.ID)).Status != JobParked {
		t.Fatal("failed replacement cancelled work", err)
	}
	next := must(s.SupersedeJob(ctx, j, JobRetry))
	if next.ID == j.ID || next.Kind != JobRetry || must(s.Job(ctx, j.ID)).Status != JobCancelled {
		t.Fatal(next)
	}
	if _, err := s.UpdateJob(ctx, j); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
}

func TestLeaseRecovery(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.ShowKey(9), Scope: ScopeShow}, owner))
	run := func(n int, node string, lease time.Duration) Job {
		return must(s.AddJob(ctx, Job{KeepID: k.ID, TitleKey: core.EpisodeKey(9, 1, n), Kind: JobAdd, Status: JobRunning, OwnerNode: node, LeaseUntil: clock.t.Add(lease)}))
	}
	a, b, c := run(1, "a", time.Hour), run(2, "b", time.Hour), run(3, "b", time.Minute)
	_, err := db.ExecContext(ctx, `UPDATE keep_jobs SET lease_until=1 WHERE id=?`, c.ID)
	check(t, err)
	s = clock.store(db)
	foreign := b
	foreign.OwnerNode = "a"
	if _, err := s.UpdateJob(ctx, foreign); !errors.Is(err, ErrStale) {
		t.Fatal("lease stolen", err)
	}
	expired := must(s.Job(ctx, c.ID))
	if _, err := s.UpdateJob(ctx, expired); !errors.Is(err, ErrStale) {
		t.Fatal("expired lease accepted as current", err)
	}
	c.LeaseUntil = clock.t.Add(time.Hour)
	if _, err := s.UpdateJob(ctx, c); !errors.Is(err, ErrStale) {
		t.Fatal("expired lease renewed", err)
	}
	if must(s.Requeue(ctx, "a")) != 2 || must(s.Job(ctx, a.ID)).Status != JobQueued || must(s.Job(ctx, c.ID)).Status != JobQueued || must(s.Job(ctx, b.ID)).Status != JobRunning {
		t.Fatal(must(s.Jobs(ctx, k.ID)))
	}
}

func TestRestartAtWait(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	j.Status, j.Adds, j.ResumeRelease, j.RetryAt = JobParked, 1, "next", clock.t.Add(time.Minute)
	j.Attempts = []Attempt{{"first", "failed"}, {"next", "waiting"}}
	must(s.UpdateJob(ctx, j))
	s = clock.store(db)
	if len(must(s.DueJobs(ctx, 1))) != 0 {
		t.Fatal("early retry")
	}
	saved := must(s.Job(ctx, j.ID))
	if !saved.RetryAt.Equal(j.RetryAt) {
		t.Fatal("retry deadline lost", saved)
	}
	saved.RetryAt = clock.t.Add(-time.Minute)
	must(s.UpdateJob(ctx, saved))
	got := must(s.DueJobs(ctx, 1))[0]
	if !got.RetryAt.Equal(saved.RetryAt) || got.ResumeRelease != "next" || got.Adds != 1 || !slices.Equal(got.Attempts, j.Attempts) {
		t.Fatal(got)
	}
	got.Adds = MaxAdds + 1
	if _, err := s.UpdateJob(ctx, got); err == nil {
		t.Fatal("accepted an add beyond the cap")
	}
}

func TestOpenStatuses(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	h := must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: "abc"}))
	r := Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", Origin: OriginMatched, Status: RoutePresent}
	check(t, s.PutRoute(ctx, r))
	for _, q := range []string{"UPDATE keep_routes SET status='damaged'", "UPDATE keep_jobs SET status='paused'"} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Errorf("status frozen: %v", err)
		}
	}
	r.Status = "damaged"
	if err := s.PutRoute(ctx, r); err == nil {
		t.Error("unknown route status")
	}
	j.Status = "paused"
	if _, err := s.AddJob(ctx, j); err == nil {
		t.Error("unknown job status")
	}
}

// With no test clock the store reads the database's own clock: a smoke
// test only, with no timing assertion.
func TestRealDatabaseClock(t *testing.T) {
	s := NewStore(store.OpenTest(t), nil)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	if d := must(s.NextDeadlines(ctx, time.Time{}, time.Time{})); d.Now.IsZero() || !d.Due {
		t.Fatalf("deadlines on the database clock: %+v", d)
	}
}

func TestDatabaseClock(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	now := clock.db
	clock.t = now.Add(-24 * time.Hour)
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Status: JobRunning, OwnerNode: "a", LeaseUntil: now.Add(time.Hour)}))
	h := must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: "abc"}))
	check(t, s.PutRoute(ctx, Route{HoldID: h.ID, ProviderID: "p", AccountFP: "a", ItemID: "item", Status: RoutePresent, Origin: OriginMatched}))
	if must(s.AllRoutes(ctx, h.ID))[0].UpdatedAt.Before(now) {
		t.Error("route used slow worker clock")
	}
	clock.t = now.Add(24 * time.Hour)
	start := must(s.StartRead(ctx, "p", "a"))
	if start.at.After(must(s.DatabaseTime(ctx))) {
		t.Fatal("read start used fast worker clock")
	}
	if must(s.Requeue(ctx, "b")) != 0 {
		t.Fatal("fast worker stole lease")
	}
	j = must(s.UpdateJob(ctx, j))
	r := Route{ProviderID: "p", AccountFP: "a", ItemID: "item", Origin: OriginMatched, Status: RoutePresent}
	check(t, s.Publish(ctx, j, h, r, Binding{BoundBy: BoundByMatch}))
}

func TestSpentAdd(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	r := Route{ProviderID: "p", AccountFP: "a", ItemID: "1", Status: RoutePresent, Origin: OriginAdded}
	add := func(id string) error {
		return s.Publish(ctx, j, Hold{ReleaseID: id, Protocol: "torrent", ContentKey: id}, r, Binding{BoundBy: BoundByAdd})
	}
	r.Status = "invalid"
	if err := add("bad"); err == nil {
		t.Fatal("invalid route accepted")
	}
	if got := must(s.Job(ctx, j.ID)); got.Adds != 0 || len(got.Attempts) != 0 || got.Revision != j.Revision {
		t.Fatal("rolled back route charged add", got)
	}
	r.Status = RoutePresent
	check(t, add("one"))
	j = must(s.Job(ctx, j.ID))
	if j.Adds != 1 || !slices.Equal(j.Attempts, []Attempt{{"one", "added"}}) {
		t.Error("missing first add", j)
	}
	next := must(s.SupersedeJob(ctx, j, JobRetry))
	r.ItemID = "2"
	if err := add("two"); !errors.Is(err, ErrStale) {
		t.Fatal(err)
	}
	got := must(s.Job(ctx, j.ID))
	if got.Adds != 2 || !slices.Equal(got.Attempts, []Attempt{{"one", "added"}, {"two", "added"}}) || must(s.Job(ctx, next.ID)).Adds != 0 {
		t.Fatal("miscounted late add", got)
	}
}

func TestProgressMonotone(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Tried: 2, Attempts: []Attempt{{"one", "failed"}, {"two", "waiting"}}}))
	for _, change := range []func(*Job){
		func(j *Job) { j.Tried-- },
		func(j *Job) { j.Attempts = j.Attempts[:1] },
		func(j *Job) { j.Attempts[1].ReleaseID = "other" },
	} {
		candidate := must(s.Job(ctx, j.ID))
		change(&candidate)
		if _, err := s.UpdateJob(ctx, candidate); !errors.Is(err, ErrStale) {
			t.Error("accepted history rewrite", candidate, err)
		}
	}
}

func TestSwappedRoutes(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	h := must(s.PutHold(ctx, Hold{Protocol: "torrent", ContentKey: "pack"}))
	check(t, s.PutRoute(ctx, Route{ProviderID: "p", AccountFP: "old", HoldID: h.ID, Status: RoutePresent, Origin: OriginMatched, Selection: Selection{All: true}}))
	in := Input{Bound: true, Payload: true}
	for _, r := range must(s.Routes(ctx, h.ID, map[string]string{"p": "new"})) {
		in.Routes = append(in.Routes, FileRoute{Status: r.Status, Covers: r.Selection.Covers("video")})
	}
	if StateOf(in).Kind == Ready {
		t.Error("swapped account still ready")
	}
}

func TestSlotReason(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	j, err := s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Status: JobParked, Outcome: JobWaiting, Reason: "waiting for a free slot"})
	check(t, err)
	if j.Reason != "waiting for a free slot" || StateOf(Input{Job: j.Outcome}).Detail != Waiting {
		t.Fatal(j)
	}
}

func TestOverspentJobRecovery(t *testing.T) {
	for _, status := range []JobStatus{JobDone, JobFailed} {
		t.Run(string(status), func(t *testing.T) {
			s, _, _ := newTestStore(t)
			ctx := t.Context()
			k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
			late := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Adds: MaxAdds - 1}))
			j := late
			j.Adds = MaxAdds
			must(s.UpdateJob(ctx, j))
			h := Hold{ReleaseID: "late", Protocol: "torrent", ContentKey: "abc"}
			r := Route{ProviderID: "p", AccountFP: "a", ItemID: "1", Origin: OriginAdded, Status: RoutePresent}
			if err := s.Publish(ctx, late, h, r, Binding{BoundBy: BoundByAdd}); !errors.Is(err, ErrStale) {
				t.Fatal("late publication", err)
			}
			j = must(s.Job(ctx, late.ID))
			j.Status = status
			extra := j
			extra.Adds++
			if _, err := s.UpdateJob(ctx, extra); err == nil {
				t.Fatal("terminal update increased the overspend")
			}
			got, err := s.UpdateJob(ctx, j)
			check(t, err)
			if got.Status != status || got.Adds != MaxAdds+1 || !slices.Equal(got.Attempts, []Attempt{{"late", "added"}}) {
				t.Fatal(got)
			}
		})
	}
}

func TestSupersedeDatabaseTime(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	clock.t = clock.t.Add(24 * time.Hour)
	next := must(s.SupersedeJob(ctx, j, JobRetry))
	old := must(s.Job(ctx, j.ID))
	if old.UpdatedAt.Before(j.CreatedAt) || old.UpdatedAt.After(next.CreatedAt) {
		t.Fatalf("cancellation %v outside job creation times %v to %v", old.UpdatedAt, j.CreatedAt, next.CreatedAt)
	}
}

func TestTenAddBoundary(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	for n := 1; n <= 10; n++ {
		j.Adds = n
		saved, err := s.UpdateJob(ctx, j)
		if err != nil {
			t.Fatalf("add %d: %v", n, err)
		}
		j = saved
	}
	j.Adds = 11
	if _, err := s.UpdateJob(ctx, j); err == nil || must(s.Job(ctx, j.ID)).Adds != 10 {
		t.Fatal("eleventh add accepted")
	}
}
