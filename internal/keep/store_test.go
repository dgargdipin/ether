package keep

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// testClock holds a test store's node clock (t) and its database clock
// (db), both starting at testEpoch: no test depends on the database's real
// clock. A test moves either by assignment.
type testClock struct{ t, db time.Time }

func (c *testClock) now() time.Time { return c.t }

func (c *testClock) database(context.Context) (time.Time, error) { return c.db, nil }

// testEpoch is a fixed instant, so a test reads the same times on every run
// and engine.
var testEpoch = time.UnixMilli(1_900_000_000_000)

func newTestStore(t *testing.T) (*Store, *sql.DB, *testClock) {
	t.Helper()
	db := store.OpenTest(t)
	clock := &testClock{t: testEpoch, db: testEpoch}
	return clock.store(db), db, clock
}

// fixedStore opens a store whose clocks both stand at testEpoch.
func fixedStore(db *sql.DB) *Store {
	return (&testClock{t: testEpoch, db: testEpoch}).store(db)
}

// store opens another store on db with these clocks, as a restart would.
func (c *testClock) store(db *sql.DB) *Store {
	s := NewStore(db, c.now)
	s.SetDatabaseClock(c.database)
	return s
}

var owner = Reason{Reason: "owner"}

// The migration applies on the engine under test (SQLite, or PostgreSQL
// with ETHER_TEST_POSTGRES) and records keep version 1.
func TestMigrationCreatesKeepTables(t *testing.T) {
	_, db, _ := newTestStore(t)
	ctx := t.Context()
	t.Logf("engine: %v", store.DialectOf(db))
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE component='keep' AND version=1`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("keep migration recorded %d times: %v", n, err)
	}
	for _, table := range []string{"keep_titles", "keep_reasons", "keep_holds", "keep_bindings", "keep_routes", "keep_account_reads", "keep_jobs"} {
		if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM `+table).Scan(&n); err != nil || n != 0 {
			t.Fatalf("%s: %d rows, %v", table, n, err)
		}
	}
	// A second Migrate is a no-op.
	if err := store.Migrate(ctx, db); err != nil {
		t.Fatalf("migrate again: %v", err)
	}
}

// The schema checks scope. The store checks extensible job fields.
func TestSchemaChecks(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	k, err := s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner)
	if err != nil {
		t.Fatal(err)
	}
	j, err := s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE keep_titles SET scope='library' WHERE id=?`, k.ID); err == nil {
		t.Fatal("accepted unknown scope")
	}
	j.Status = "sleeping"
	if _, err := s.UpdateJob(ctx, j); err == nil {
		t.Fatal("accepted unknown job status")
	}
	if _, err := s.AddJob(ctx, Job{KeepID: k.ID, Kind: "delete"}); err == nil {
		t.Fatal("accepted unknown job kind")
	}
}

func TestKeepRoundTrip(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	title := core.MovieKey(603)
	k, err := s.Add(ctx, Keep{TitleKey: title, Profile: "4K", Monitor: json.RawMessage(`{"future":true}`), TargetProviders: []string{"rd"}}, owner)
	if err != nil {
		t.Fatal(err)
	}
	if k.ID == 0 || k.Scope != ScopeTitle || k.Slot != AutoSlot || k.Revision != 1 || k.Profile != "4K" ||
		string(k.Monitor) != `{"future":true}` || !slices.Equal(k.TargetProviders, []string{"rd"}) || !k.CreatedAt.Equal(clock.t) {
		t.Fatalf("added %+v", k)
	}
	if rows, err := s.Bindings(ctx, k.ID); err != nil || len(rows) != 1 || rows[0].HoldID != 0 || rows[0].TitleKey != title {
		t.Fatalf("initial title row %+v: %v", rows, err)
	}
	// A repeat with matching settings is idempotent.
	again, err := s.Add(ctx, k, owner)
	if err != nil || again.ID != k.ID || again.Revision != k.Revision {
		t.Fatalf("second add %+v %v", again, err)
	}
	for _, change := range []func(*Keep){
		func(k *Keep) { k.Profile = "other" },
		func(k *Keep) { k.Monitor = json.RawMessage(`{"future":false}`) },
		func(k *Keep) { k.TargetProviders = []string{"other"} },
	} {
		changed := k
		change(&changed)
		if _, err := s.Add(ctx, changed, Reason{Reason: "list"}); !errors.Is(err, ErrAlreadyKept) {
			t.Fatalf("add with changed settings: %v", err)
		}
	}
	if rs, _ := s.Reasons(ctx, k.ID); len(rs) != 1 {
		t.Fatalf("reasons %+v", rs)
	}
	// Another slot is another keep.
	other, err := s.Add(ctx, Keep{TitleKey: title, Slot: "4k-hdr"}, owner)
	if err != nil || other.ID == k.ID {
		t.Fatalf("other slot %+v %v", other, err)
	}
	conflict := k
	conflict.Slot = other.Slot
	if _, err := s.Update(ctx, conflict); !errors.Is(err, ErrSlotConflict) {
		t.Fatalf("update to occupied slot: %v", err)
	}

	clock.t = clock.t.Add(time.Minute)
	k.Profile = "HD"
	updated, err := s.Update(ctx, k)
	if err != nil || updated.Revision != 2 {
		t.Fatalf("update %+v %v", updated, err)
	}
	got, err := s.Get(ctx, k.ID)
	if err != nil || got.Profile != "HD" || got.Revision != 2 || !got.UpdatedAt.Equal(clock.t) {
		t.Fatalf("read back %+v %v", got, err)
	}
	if found, err := s.Find(ctx, title, ScopeTitle, AutoSlot); err != nil || found.ID != k.ID {
		t.Fatalf("find %+v %v", found, err)
	}
	if list, err := s.List(ctx); err != nil || len(list) != 2 {
		t.Fatalf("list %d %v", len(list), err)
	}
}

// A writer holding an older revision is refused and changes nothing.
func TestStaleRevisionRejected(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	k, err := s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner)
	if err != nil {
		t.Fatal(err)
	}
	first := k
	first.Profile = "HD"
	if _, err := s.Update(ctx, first); err != nil {
		t.Fatal(err)
	}
	second := k // still revision 1
	second.Profile = "SD"
	if _, err := s.Update(ctx, second); !errors.Is(err, ErrStale) {
		t.Fatalf("stale keep write: %v, want ErrStale", err)
	}
	if got, _ := s.Get(ctx, k.ID); got.Profile != "HD" || got.Revision != 2 {
		t.Fatalf("after the stale write %+v", got)
	}
	missing := k
	missing.ID = 999
	if _, err := s.Update(ctx, missing); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing keep write: %v, want ErrNotFound", err)
	}

	j, err := s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd})
	if err != nil {
		t.Fatal(err)
	}
	running := j
	running.OwnerNode, running.LeaseUntil = "local", s.now().Add(time.Hour)
	running.Status, running.Outcome, running.Adds, running.Tried = JobRunning, JobLooking, 1, 2
	if running, err = s.UpdateJob(ctx, running); err != nil || running.Revision != 2 {
		t.Fatalf("job update %+v %v", running, err)
	}
	j.Status = JobCancelled // revision 1: an Unkeep that read the job before it ran
	if _, err := s.UpdateJob(ctx, j); !errors.Is(err, ErrStale) {
		t.Fatalf("stale job write: %v, want ErrStale", err)
	}
	if got, _ := s.Job(ctx, j.ID); got.Status != JobRunning || got.Adds != 1 || got.Tried != 2 {
		t.Fatalf("after the stale job write %+v", got)
	}
}

func TestHoldsBindingsRoutesRoundTrip(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	film, err := s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner)
	if err != nil {
		t.Fatal(err)
	}
	hdr, err := s.Add(ctx, Keep{TitleKey: core.MovieKey(1), Slot: "hdr"}, owner)
	if err != nil {
		t.Fatal(err)
	}
	h, err := s.PutHold(ctx, Hold{ReleaseID: "rel-1", Protocol: "torrent", ContentKey: "ABCDEF", Name: "Film.2160p"})
	if err != nil || h.ID == 0 || h.ContentKey != "abcdef" {
		t.Fatalf("hold %+v %v", h, err)
	}
	// The same release again keeps its id; a later verification sticks,
	// an empty name does not erase the stored one.
	verified := clock.t.Add(time.Hour)
	again, err := s.PutHold(ctx, Hold{ReleaseID: "rel-1", Protocol: "torrent", ContentKey: "abcdef", VaultKey: "vk", VerifiedAt: verified})
	if err != nil || again.ID != h.ID || again.Name != "Film.2160p" || again.VaultKey != "vk" || !again.VerifiedAt.Equal(verified) {
		t.Fatalf("hold again %+v %v", again, err)
	}
	// One release fills two versions.
	for _, k := range []Keep{film, hdr} {
		if err := s.Bind(ctx, Binding{Revision: 1, KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, HoldID: h.ID, FilePath: "/Film.mkv", FileSize: 9, BoundBy: BoundByAdd}); err != nil {
			t.Fatal(err)
		}
	}
	bs, err := s.Bindings(ctx, hdr.ID)
	if err != nil || len(bs) != 1 || bs[0].HoldID != h.ID || bs[0].FilePath != "/Film.mkv" || bs[0].BoundBy != BoundByAdd || !bs[0].BoundAt.Equal(clock.t) {
		t.Fatalf("bindings %+v %v", bs, err)
	}
	// Rebinding replaces the choice.
	h2, err := s.PutHold(ctx, Hold{ReleaseID: "rel-2", Protocol: "torrent", ContentKey: "rel-2"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Bind(ctx, Binding{Revision: bs[0].Revision, KeepID: hdr.ID, KeepRevision: hdr.Revision, TitleKey: hdr.TitleKey, HoldID: h2.ID, BoundBy: BoundByDelivery}); err != nil {
		t.Fatal(err)
	}
	if bs, _ := s.Bindings(ctx, hdr.ID); len(bs) != 1 || bs[0].HoldID != h2.ID {
		t.Fatalf("rebound %+v", bs)
	}

	seen := clock.t.Add(-time.Minute)
	for _, r := range []Route{
		{HoldID: h.ID, AccountFP: "account", ProviderID: "rd", ItemID: "T1", Origin: OriginAdded, Status: RoutePresent, SeenAt: seen},
		{HoldID: h.ID, AccountFP: "account", ProviderID: "pm", Origin: OriginServed, Status: RouteCached},
	} {
		if err := s.PutRoute(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	rs, err := s.AllRoutes(ctx, h.ID)
	if err != nil || len(rs) != 2 || rs[1].ProviderID != "rd" || rs[1].Status != RoutePresent || rs[1].Misses != 0 || !rs[1].SeenAt.Equal(seen) || rs[0].Origin != OriginServed {
		t.Fatalf("routes %+v %v", rs, err)
	}

	if _, err := s.AccountRead(ctx, "ad", "account"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown account read: %v", err)
	}
}

// Unkeep removes rows only: the last reason takes the keep, its bindings
// and jobs. Holds with routes or other bindings survive.
func TestRemoveReason(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	a, err := s.Add(ctx, Keep{TitleKey: core.ShowKey(1), Scope: ScopeShow}, owner)
	if err != nil {
		t.Fatal(err)
	}
	if a, err = s.Add(ctx, Keep{TitleKey: core.ShowKey(1), Scope: ScopeShow}, Reason{Reason: "list", Source: "top-250"}); err != nil {
		t.Fatal(err)
	}
	b, err := s.Add(ctx, Keep{TitleKey: core.MovieKey(1), Slot: "hdr"}, owner)
	if err != nil {
		t.Fatal(err)
	}
	shared, err := s.PutHold(ctx, Hold{ReleaseID: "shared", Protocol: "torrent", ContentKey: "shared"})
	if err != nil {
		t.Fatal(err)
	}
	own, err := s.PutHold(ctx, Hold{ReleaseID: "own", Protocol: "torrent", ContentKey: "own"})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Bind(ctx, Binding{Revision: 1, KeepID: a.ID, KeepRevision: a.Revision, TitleKey: core.EpisodeKey(1, 1, 1), HoldID: own.ID, BoundBy: BoundByAdd}); err != nil {
		t.Fatal(err)
	}
	if err := s.Bind(ctx, Binding{Revision: 1, KeepID: a.ID, KeepRevision: a.Revision, TitleKey: core.EpisodeKey(1, 1, 2), HoldID: shared.ID, BoundBy: BoundByAdd}); err != nil {
		t.Fatal(err)
	}
	if err := s.Bind(ctx, Binding{Revision: 1, KeepID: b.ID, KeepRevision: b.Revision, TitleKey: b.TitleKey, HoldID: shared.ID, BoundBy: BoundByMatch}); err != nil {
		t.Fatal(err)
	}
	if err := s.PutRoute(ctx, Route{HoldID: own.ID, AccountFP: "account", ProviderID: "rd", ItemID: "X", Origin: OriginAdded, Status: RoutePresent}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddJob(ctx, Job{TitleKey: core.EpisodeKey(1, 1, 1), KeepID: a.ID, Kind: JobAdd, Batch: "b1"}); err != nil {
		t.Fatal(err)
	}

	if removed, err := s.RemoveReason(ctx, a.ID, owner); err != nil || removed {
		t.Fatalf("one reason of two: removed=%v %v", removed, err)
	}
	if removed, err := s.RemoveReason(ctx, a.ID, Reason{Reason: "list", Source: "top-250"}); err != nil || !removed {
		t.Fatalf("last reason: removed=%v %v", removed, err)
	}
	if _, err := s.Get(ctx, a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("keep after its last reason: %v", err)
	}
	count := func(q string, args ...any) int {
		var n int
		if err := db.QueryRowContext(ctx, q, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := count(`SELECT COUNT(*) FROM keep_jobs`); n != 0 {
		t.Fatalf("%d jobs left", n)
	}
	if n := count(`SELECT COUNT(*) FROM keep_bindings WHERE keep_id=?`, a.ID); n != 0 {
		t.Fatalf("%d bindings left", n)
	}
	if _, err := s.Hold(ctx, own.ID); err != nil {
		t.Fatalf("lost account record: %v", err)
	}
	if routes := must(s.AllRoutes(ctx, own.ID)); len(routes) != 1 || routes[0].ItemID != "X" {
		t.Fatal(routes)
	}
	if _, err := s.Hold(ctx, shared.ID); err != nil {
		t.Fatalf("shared hold removed: %v", err)
	}
}

func TestJobsQueueAndProgress(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	var jobs []Job
	for i := range 4 {
		k, err := s.Add(ctx, Keep{TitleKey: core.MovieKey(int64(i + 1))}, owner)
		if err != nil {
			t.Fatal(err)
		}
		j, err := s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd, Batch: "press-1"})
		if err != nil {
			t.Fatal(err)
		}
		jobs = append(jobs, j)
	}
	set := func(j Job, status JobStatus, adds int, until time.Time) Job {
		j.Status, j.Adds, j.WaitUntil = status, adds, until
		if status == JobRunning {
			j.OwnerNode, j.LeaseUntil = "local", clock.t.Add(time.Hour)
		}
		j, err := s.UpdateJob(ctx, j)
		if err != nil {
			t.Fatal(err)
		}
		return j
	}
	set(jobs[0], JobDone, 1, time.Time{})
	set(jobs[1], JobFailed, 5, time.Time{})
	parked := set(jobs[2], JobParked, 2, clock.t.Add(time.Minute))
	set(jobs[3], JobRunning, 0, time.Time{})

	if p, err := s.BatchProgress(ctx, "press-1"); err != nil || p != (Progress{Total: 4, Finished: 2, Adds: 8}) {
		t.Fatalf("progress %+v %v", p, err)
	}
	due, err := s.DueJobs(ctx, 10)
	if err != nil || len(due) != 0 {
		t.Fatalf("due before the wait ends %+v %v", due, err)
	}
	// A restart: the running job is queued again; the wait ends.
	if n, err := s.Requeue(ctx, "local"); err != nil || n != 1 {
		t.Fatalf("requeue %d %v", n, err)
	}
	set(parked, JobParked, 2, clock.t.Add(-time.Minute))
	due, err = s.DueJobs(ctx, 10)
	// Earliest deadline first: the requeued job is due from the epoch.
	if err != nil || len(due) != 2 || due[0].ID != jobs[3].ID || due[1].ID != jobs[2].ID || due[0].Status != JobQueued {
		t.Fatalf("due after restart %+v %v", due, err)
	}
	if js, err := s.Jobs(ctx, jobs[2].KeepID); err != nil || len(js) != 1 || js[0].Adds != 2 {
		t.Fatalf("jobs of a keep %+v %v", js, err)
	}
}

// The state shown in listings round-trips as text.
func TestStateNames(t *testing.T) {
	for _, s := range []State{{Kind: Ready}, {Kind: NotHeld, Detail: Downloading}, {Kind: NeedsYou, Need: NeedGoneFromAccount}} {
		if s.String() == "" || s.String() == "unknown" {
			t.Fatalf("%+v has no name", s)
		}
	}
}

// Version 2 adds a job's coverage: known Keep refusal kinds, sorted, each
// once. Rows from before it read as covering everything.
func TestJobCoverage(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	var n int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE component='keep' AND version=2`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("keep migration 2 recorded %d times: %v", n, err)
	}
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	if j.Coverage != "" {
		t.Fatalf("new job coverage %q", j.Coverage)
	}
	j.Coverage = core.KeepCoverageSignedOut + "," + core.KeepCoverageTunnel
	j = must(s.UpdateJob(ctx, j))
	if got := must(s.Job(ctx, j.ID)); got.Coverage != "signed-out,tunnel" {
		t.Fatalf("stored coverage %q", got.Coverage)
	}
	for _, bad := range []string{"tunnel,signed-out", "tunnel,tunnel", "tracker.example", "signed-out,", " tunnel"} {
		j.Coverage = bad
		if _, err := s.UpdateJob(ctx, j); err == nil {
			t.Errorf("accepted coverage %q", bad)
		}
		if _, err := s.AddJob(ctx, Job{KeepID: k.ID, TitleKey: k.TitleKey, Kind: JobAdd, Coverage: bad}); err == nil {
			t.Errorf("added job with coverage %q", bad)
		}
	}
}
