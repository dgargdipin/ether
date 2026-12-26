package keep

import (
	"database/sql"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestContentIdentity(t *testing.T) {
	s, _, clock := newTestStore(t)
	ctx := t.Context()
	torrent := Hold{ReleaseID: "one", Protocol: core.ProtocolTorrent, ContentKey: "ABC", Name: "first"}
	h := must(s.PutHold(ctx, torrent))
	torrent.ReleaseID, torrent.Name, torrent.ContentKey = "two", "last", "abc"
	again := must(s.PutHold(ctx, torrent))
	if again.ID != h.ID || again.Name != "last" || again.ReleaseID != "two" {
		t.Fatal(again)
	}
	torrent.ContentKey = ""
	if _, err := s.PutHold(ctx, torrent); err == nil {
		t.Fatal("empty key")
	}
	key := core.PreFetchContentIDFor(1<<30, "poster", clock.t)
	pre := must(s.PutHold(ctx, Hold{ContentKey: key, ReleaseID: "one"}))
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	check(t, s.Bind(ctx, Binding{Revision: 1, KeepID: k.ID, KeepRevision: k.Revision, TitleKey: k.TitleKey, HoldID: pre.ID, BoundBy: BoundByMatch}))
	known := must(s.PutHold(ctx, Hold{ReleaseID: "known", ContentKey: "nzb:abc", VaultKey: "payload"}))
	for _, r := range []Route{
		{HoldID: pre.ID, AccountFP: "account", ProviderID: "a", Origin: OriginMatched, Status: RoutePresent, ItemID: "one"},
		{HoldID: known.ID, AccountFP: "account", ProviderID: "a", Origin: OriginAdded, Status: RoutePresent, ItemID: "one"},
		{HoldID: pre.ID, AccountFP: "account", ProviderID: "b", Origin: OriginServed, Status: RouteCached},
		{HoldID: known.ID, AccountFP: "account", ProviderID: "c", Origin: OriginServed, Status: RouteCached},
	} {
		check(t, s.PutRoute(ctx, r))
	}
	merged := must(s.RekeyUsenet(ctx, pre.ID, known.ContentKey))
	routes := must(s.AllRoutes(ctx, known.ID))
	b := must(s.Bindings(ctx, k.ID))[0]
	if merged.ID != known.ID || merged.VaultKey != "payload" || b.HoldID != known.ID || b.Revision != 3 || len(routes) != 3 || routes[0].Origin != OriginMatched {
		t.Fatalf("merge %+v %+v %+v", merged, b, routes)
	}
	if _, err := s.Hold(ctx, pre.ID); !errors.Is(err, ErrNotFound) {
		t.Fatal(err)
	}
	pre = must(s.PutHold(ctx, Hold{ContentKey: key, ReleaseID: "one"}))
	if got := must(s.RekeyUsenet(ctx, pre.ID, "nzb:other")); got.ContentKey != "nzb:other" || got.ID != pre.ID {
		t.Fatal(got)
	}
}

func TestEpisodePublication(t *testing.T) {
	s, db, clock := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.ShowKey(9), Scope: ScopeShow}, owner))
	queue := func(n int) Job {
		return must(s.AddJob(ctx, Job{KeepID: k.ID, TitleKey: core.EpisodeKey(9, 1, n), Kind: JobAdd}))
	}
	one, two, stale := queue(1), queue(2), queue(1)
	s = clock.store(db)
	publish := func(j Job, name string) error {
		return s.Publish(ctx, must(s.Job(ctx, j.ID)), Hold{ReleaseID: name, Name: name, Protocol: "torrent", ContentKey: "abc"}, Route{AccountFP: "account", ProviderID: "rd", ItemID: name, Origin: OriginAdded, Status: RoutePresent}, Binding{BoundBy: BoundByAdd, FilePath: name})
	}
	check(t, publish(one, "first"))
	check(t, publish(two, "second"))
	if err := publish(stale, "overwrite"); !errors.Is(err, ErrStale) {
		t.Fatalf("stale title: %v", err)
	}
	bs := must(s.Bindings(ctx, k.ID))
	if len(bs) != 2 || bs[0].FilePath != "first" || bs[1].FilePath != "second" || bs[0].KeepRevision != k.Revision || bs[0].HoldID != bs[1].HoldID {
		t.Fatal(bs)
	}
	id := bs[0].HoldID
	if must(s.Hold(ctx, id)).Name != "overwrite" || len(must(s.AllRoutes(ctx, id))) != 3 {
		t.Fatal("lost a spent add after stale publication")
	}
	edit := must(s.SupersedeJob(ctx, must(s.Job(ctx, two.ID)), JobRetry))
	k.Profile = "HD"
	k = must(s.Update(ctx, k))
	if err := publish(edit, "old settings"); !errors.Is(err, ErrStale) {
		t.Fatalf("stale keep: %v", err)
	}
	b := must(s.Bindings(ctx, k.ID))[0]
	b.RecentLosses = []time.Time{clock.t}
	b.PutBacks = 1
	check(t, s.UpdateHistory(ctx, b))
	if err := s.UpdateHistory(ctx, b); !errors.Is(err, ErrStale) {
		t.Fatal("stale history", err)
	}
	check(t, s.Unbind(ctx, must(s.Bindings(ctx, k.ID))[0]))
	verify := func(bound bool) {
		bs := must(s.Bindings(ctx, k.ID))
		if len(bs) != 2 || (bs[0].HoldID != 0) != bound || bs[0].PutBacks != 1 || len(bs[0].RecentLosses) != 1 || !bs[0].RecentLosses[0].Equal(clock.t) || len(bs[1].RecentLosses) != 0 || bs[1].PutBacks != 0 {
			t.Fatal(bs)
		}
	}
	verify(false)
	check(t, publish(must(s.SupersedeJob(ctx, must(s.Job(ctx, one.ID)), JobRetry)), "back"))
	verify(true)
}

// Make prior evidence strictly older even when reads share a clock tick.
func ageRoutes(t *testing.T, db *sql.DB) {
	t.Helper()
	_, err := db.ExecContext(t.Context(), `UPDATE keep_routes SET updated_at=1`)
	check(t, err)
}

func TestCompleteRead(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	h := must(s.PutHold(ctx, Hold{ReleaseID: "one", Protocol: "torrent", ContentKey: "abc"}))
	for _, id := range []string{"", "p", "x"} {
		r := Route{HoldID: h.ID, AccountFP: "account", ProviderID: "rd", ItemID: id, Origin: OriginAdded, Status: RoutePending}
		if id == "" {
			r.Origin, r.Status = OriginServed, RouteCached
		}
		check(t, s.PutRoute(ctx, r))
	}
	ageRoutes(t, db)
	a := must(s.StartRead(ctx, "rd", "account"))
	check(t, s.CompleteRead(ctx, a, map[string]RouteStatus{"p": RoutePending, "x": RoutePresent}))
	if err := s.CompleteRead(ctx, a, nil); !errors.Is(err, ErrStale) {
		t.Fatal("replay", err)
	}
	ageRoutes(t, db)
	a = must(s.StartRead(ctx, "rd", "account"))
	if err := s.CompleteRead(ctx, a, map[string]RouteStatus{"p": RouteGone}); err == nil {
		t.Fatal("invalid inventory")
	}
	if got := must(s.AccountRead(ctx, "rd", "account")); got.Generation != 1 || got.Items != 2 {
		t.Fatal(got)
	}
	check(t, s.CompleteRead(ctx, a, nil))
	rs := must(s.Routes(ctx, h.ID, map[string]string{"rd": "account"}))
	if rs[1].Status != RoutePending || rs[2].Status != RoutePresent || rs[1].Misses != 1 || rs[1].SeenGeneration != 1 || StateOf(Input{Bound: true, Payload: true, Routes: []FileRoute{{rs[1].Status, true}}}).Kind == Ready {
		t.Fatal(rs)
	}
	previous := must(s.AccountRead(ctx, "rd", "account")).CompleteAt
	ageRoutes(t, db)
	a = must(s.StartRead(ctx, "rd", "account"))
	check(t, s.CompleteRead(ctx, a, map[string]RouteStatus{"x": RoutePresent}))
	rs = must(s.Routes(ctx, h.ID, map[string]string{"rd": "account"}))
	if rs[0].Misses != 0 || rs[1].Status != RouteGone || rs[1].Misses != 2 || rs[2].Misses != 0 || rs[2].SeenGeneration != 3 {
		t.Fatal(rs)
	}
	if got := must(s.AccountRead(ctx, "rd", "account")); got.Generation != 3 || !got.PreviousCompleteAt.Equal(previous) || got.Items != 1 {
		t.Fatal(got)
	}
}

func TestStoreEnums(t *testing.T) {
	s, _, _ := newTestStore(t)
	ctx := t.Context()
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	if _, err := s.Add(ctx, k, Reason{Reason: "unknown"}); err == nil {
		t.Error("unknown reason")
	}
	j := must(s.AddJob(ctx, Job{KeepID: k.ID, Kind: JobAdd}))
	j.Outcome = "unknown"
	if _, err := s.UpdateJob(ctx, j); err == nil {
		t.Error("unknown outcome")
	}
	j.Outcome, j.Reason = JobNone, "unknown"
	if _, err := s.UpdateJob(ctx, j); err == nil {
		t.Error("unknown job reason")
	}
	h := must(s.PutHold(ctx, Hold{ReleaseID: "one", Protocol: "torrent", ContentKey: "abc"}))
	if err := s.PutRoute(ctx, Route{HoldID: h.ID, AccountFP: "account", ProviderID: "rd", Origin: "unknown", Status: RoutePresent}); err == nil {
		t.Error("unknown origin")
	}
}

func TestReasonIsolation(t *testing.T) {
	s, db, _ := newTestStore(t)
	ctx := t.Context()
	h := must(s.PutHold(ctx, Hold{ReleaseID: "proposal", Protocol: "torrent", ContentKey: "abc"}))
	k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(1)}, owner))
	tx := must(db.BeginTx(ctx, nil))
	defer tx.Rollback()
	if !must(s.WithTx(tx).RemoveReason(ctx, k.ID, owner)) {
		t.Fatal("keep still exists")
	}
	check(t, tx.Rollback())
	if must(s.RemoveReason(ctx, k.ID, Reason{Reason: "list"})) || must(s.Get(ctx, k.ID)).Revision != k.Revision {
		t.Fatal("missing reason changed keep")
	}
	if !must(s.RemoveReason(ctx, k.ID, owner)) {
		t.Fatal("keep still exists")
	}
	if must(s.RemoveReason(ctx, k.ID, owner)) {
		t.Fatal("removed twice")
	}
	if _, err := s.Hold(ctx, h.ID); err != nil {
		t.Fatal("unrelated proposal lost", err)
	}
}

func TestConcurrentReasons(t *testing.T) {
	ctx := t.Context()
	db := store.OpenTest(t)
	if store.DialectOf(db) != store.Postgres {
		// The in-memory fixture has only one connection.
		db = must(store.Open(ctx, t.TempDir()))
		defer db.Close()
	}
	s := fixedStore(db)
	list := Reason{Reason: "list", Source: "list"}
	// A no-op reason change must still serialize on the parent. Probe the
	// lock from a second connection before either transaction commits.
	if store.DialectOf(db) == store.Postgres {
		k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(100)}, owner))
		for _, add := range []bool{false, true} {
			tx := must(db.BeginTx(ctx, nil))
			defer tx.Rollback()
			if add {
				must(s.WithTx(tx).Add(ctx, k, owner))
			} else {
				must(s.WithTx(tx).RemoveReason(ctx, k.ID, list))
			}
			var one int
			err := db.QueryRowContext(ctx, `SELECT 1 FROM keep_titles WHERE id=? FOR UPDATE NOWAIT`, k.ID).Scan(&one)
			var state interface{ SQLState() string }
			if !errors.As(err, &state) || state.SQLState() != "55P03" {
				t.Fatalf("parent unlocked, add=%v: %v", add, err)
			}
			check(t, tx.Rollback())
		}
	}
	for _, add := range []bool{false, true} {
		for i := range 8 {
			k := must(s.Add(ctx, Keep{TitleKey: core.MovieKey(int64(i + 1))}, owner))
			if !add {
				k = must(s.Add(ctx, k, list))
			}
			start := make(chan struct{})
			done := make(chan error, 2)
			go func() { <-start; _, err := s.RemoveReason(ctx, k.ID, owner); done <- err }()
			go func() {
				<-start
				var err error
				if add {
					_, err = s.Add(ctx, k, list)
				} else {
					_, err = s.RemoveReason(ctx, k.ID, list)
				}
				done <- err
			}()
			close(start)
			e1, e2 := <-done, <-done
			check(t, e1)
			check(t, e2)
			got, err := s.Find(ctx, k.TitleKey, k.Scope, k.Slot)
			if add {
				check(t, err)
				if rs := must(s.Reasons(ctx, got.ID)); !slices.Equal(rs, []Reason{list}) {
					t.Fatalf("concurrent add lost: %+v", rs)
				}
			} else if !errors.Is(err, ErrNotFound) {
				t.Fatalf("reasonless keep: %+v, %v", got, err)
			}
		}
	}
}
