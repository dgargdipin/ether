package vault

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
)

// resetRun is a vault whose provider scope is S1, with helpers to store
// records in a given state and read their state back.
type resetRun struct {
	t   *testing.T
	lib *library
}

func newResetRun(t *testing.T) *resetRun {
	t.Helper()
	lib, _ := openRejectedTest(t)
	lib.SetProviderScope("S1")
	return &resetRun{t: t, lib: lib}
}

// put stores a distinct playable upload named name under rel and sets its
// state; dead is the row's dead value.
func (run *resetRun) put(name string, rel core.Release, h Health, scope string, healthAt int64, dead int) Key {
	run.t.Helper()
	body := strings.ReplaceAll(strings.ReplaceAll(goodNZB, "g1@x", name+"1@x"), "g2@x", name+"2@x")
	k, err := run.lib.Put(run.t.Context(), PutRequest{Release: rel, NZB: []byte(body)})
	if err != nil {
		run.t.Fatal(err)
	}
	run.set(k, h, scope, healthAt, dead)
	return k
}

func (run *resetRun) set(k Key, h Health, scope string, healthAt int64, dead int) {
	run.t.Helper()
	if _, err := run.lib.DB.ExecContext(run.t.Context(), `UPDATE vault_releases SET health=?,outcome_scope=?,health_at=?,dead=? WHERE key=?`, h, scope, healthAt, dead, k); err != nil {
		run.t.Fatal(err)
	}
}

// state is everything the reset may or may not change on a record.
func (run *resetRun) state(k Key) string {
	run.t.Helper()
	return run.health(k) + " " + run.rest(k)
}

// rest is what the reset never changes: the record's dead state, its use
// counts and its aliases.
func (run *resetRun) rest(k Key) string {
	run.t.Helper()
	var dead int
	var uses, last int64
	if err := run.lib.DB.QueryRowContext(run.t.Context(), `SELECT dead,uses,last_used FROM vault_releases WHERE key=?`, k).
		Scan(&dead, &uses, &last); err != nil {
		run.t.Fatal(err)
	}
	rows, err := run.lib.DB.QueryContext(run.t.Context(), `SELECT indexer_id,release_id FROM vault_aliases WHERE key=? ORDER BY indexer_id,release_id`, k)
	if err != nil {
		run.t.Fatal(err)
	}
	defer rows.Close()
	var aliases []string
	for rows.Next() {
		var ix, id string
		if err := rows.Scan(&ix, &id); err != nil {
			run.t.Fatal(err)
		}
		aliases = append(aliases, ix+"/"+id)
	}
	return fmt.Sprintf("dead=%d uses=%d last=%d aliases=%v", dead, uses, last, aliases)
}

// health is the part of state the reset changes.
func (run *resetRun) health(k Key) string {
	run.t.Helper()
	var h int
	var scope string
	var at int64
	if err := run.lib.DB.QueryRowContext(run.t.Context(), `SELECT health,outcome_scope,health_at FROM vault_releases WHERE key=?`, k).Scan(&h, &scope, &at); err != nil {
		run.t.Fatal(err)
	}
	return fmt.Sprintf("%d/%s/%d", h, scope, at)
}

var resetState = fmt.Sprintf("%d//0", HealthUnknown)

// The owner's Unblock resets the health of every live record an alias with
// the release id names, under any indexer and whatever the verdict and the
// providers it was seen on: health unknown, no health time, no scope.
// Removed, evicted and rejected records, records the id does not name,
// aliases, payloads and use counts are left alone. A record already reset
// is not changed again.
func TestResetReleaseHealth(t *testing.T) {
	ctx := context.Background()
	t.Run("what is reset and what stays", func(t *testing.T) {
		run := newResetRun(t)
		r1 := func(ix string) core.Release { return core.Release{IndexerID: ix, ID: "r1", Name: "Movie.2020.1080p"} }
		reset := map[string]Key{
			"dead here":           run.put("a", r1("idx1"), HealthDead, "S1", 100, 0),
			"dead mid-play here":  run.put("b", r1("idx2"), HealthDead, "p:S1", 100, 0),
			"dead unscoped":       run.put("c", r1("idx3"), HealthDead, "", 100, 0),
			"dead elsewhere":      run.put("d", r1("idx4"), HealthDead, "S0", 100, 0),
			"ok":                  run.put("e", r1("idx5"), HealthOK, "", 100, 0),
			"unknown with a time": run.put("f", r1("idx6"), HealthUnknown, "", 100, 0),
		}
		// One upload listed by two indexers under the same id: one record.
		shared := run.put("s", r1("idx7"), HealthDead, "S1", 100, 0)
		if again := run.put("s", r1("idx8"), HealthDead, "S1", 100, 0); again != shared {
			t.Fatalf("the shared upload has two records: %s %s", shared, again)
		}
		reset["shared"] = shared
		stays := map[string]Key{
			"already reset": run.put("g", r1("idx9"), HealthUnknown, "", 0, 0),
			"removed":       run.put("h", r1("idxa"), HealthDead, "S1", 100, 1),
			"evicted":       run.put("i", r1("idxb"), HealthDead, "S1", 100, 2),
			"another id":    run.put("j", core.Release{IndexerID: "idx1", ID: "zzz", Name: "Movie.2020.1080p"}, HealthDead, "S1", 100, 0),
		}
		rk, err := putKeepingRejected(ctx, run.lib, PutRequest{Release: r1("idxc"), NZB: []byte(executableNZB)})
		if rk == "" || err == nil {
			t.Fatalf("rejected put: %q %v", rk, err)
		}
		stays["rejected"] = rk
		before := map[Key]string{}
		for _, k := range append(slices.Collect(maps.Values(reset)), slices.Collect(maps.Values(stays))...) {
			before[k] = run.state(k)
		}
		rest := map[Key]string{}
		for _, k := range reset {
			rest[k] = run.rest(k)
		}
		gen := run.lib.searchProbeGen.Load()
		keys, err := run.lib.ResetReleaseHealth(ctx, "r1")
		if err != nil {
			t.Fatal(err)
		}
		want := slices.Sorted(maps.Values(reset))
		if !slices.Equal(keys, want) {
			t.Fatalf("reset %v, want %v", keys, want)
		}
		for name, k := range reset {
			if got := run.health(k); got != resetState {
				t.Fatalf("%s: %s, want %s", name, got, resetState)
			}
			// Only the health changed: aliases, payload, uses and dead stay.
			if got := run.rest(k); got != rest[k] {
				t.Fatalf("%s: %s, was %s", name, got, rest[k])
			}
			if _, err := run.lib.Get(ctx, k); err != nil {
				t.Fatalf("%s: payload: %v", name, err)
			}
		}
		for name, k := range stays {
			if got := run.state(k); got != before[k] {
				t.Fatalf("%s changed: %s, was %s", name, got, before[k])
			}
		}
		if run.lib.searchProbeGen.Load() == gen {
			t.Fatal("search health not invalidated")
		}
		// Again: nothing left to reset, nothing invalidated.
		gen = run.lib.searchProbeGen.Load()
		if keys, err := run.lib.ResetReleaseHealth(ctx, "r1"); err != nil || len(keys) != 0 {
			t.Fatalf("again: %v %v", keys, err)
		}
		if run.lib.searchProbeGen.Load() != gen {
			t.Fatal("a reset that changed nothing invalidated search health")
		}
		if keys, err := run.lib.ResetReleaseHealth(ctx, ""); err != nil || len(keys) != 0 {
			t.Fatalf("empty id: %v %v", keys, err)
		}
	})

	t.Run("pack and episode", func(t *testing.T) {
		run := newResetRun(t)
		ep := core.Release{IndexerID: "idx1", ID: "ep1", Name: "Show.S01.1080p", Target: &core.ReleaseTarget{Season: 1, Episode: 1, PackID: "pack1"}}
		k := run.put("p", ep, HealthDead, "S1", 100, 0)
		for _, tc := range []struct {
			id    string
			reset bool
		}{
			{"ep2", false}, // an episode the vault never stored: names nothing
			{"pack1", true},
			{"ep1", true},
		} {
			run.set(k, HealthDead, "S1", 100, 0)
			keys, err := run.lib.ResetReleaseHealth(ctx, tc.id)
			if err != nil {
				t.Fatal(err)
			}
			got, want := run.health(k), fmt.Sprintf("%d/S1/100", HealthDead)
			if tc.reset {
				want = resetState
			}
			if got != want || (len(keys) == 1) != tc.reset {
				t.Fatalf("%s: %s %v, want %s", tc.id, got, keys, want)
			}
		}
	})

	t.Run("library ID without an alias", func(t *testing.T) {
		run := newResetRun(t)
		k := run.put("library", core.Release{Name: "Movie.2020.1080p"}, HealthDead, "S1", 100, 0)
		keys, err := run.lib.ResetReleaseHealth(ctx, "vault-"+string(k))
		if err != nil || !slices.Equal(keys, []Key{k}) {
			t.Fatalf("reset: %v %v, want %s", keys, err, k)
		}
		if got := run.health(k); got != resetState {
			t.Fatalf("health: %s, want %s", got, resetState)
		}
	})

	// A check that read the record before the reset cannot store its old
	// verdict over it.
	t.Run("a check that began before the reset", func(t *testing.T) {
		run := newResetRun(t)
		k := run.put("a", core.Release{IndexerID: "idx1", ID: "r1", Name: "Movie.2020.1080p"}, HealthDead, "S0", 100, 0)
		e, err := run.lib.Entry(ctx, k)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := run.lib.ResetReleaseHealth(ctx, "r1"); err != nil {
			t.Fatal(err)
		}
		for _, h := range []Health{HealthDead, HealthOK} {
			if stored, err := run.lib.MarkCheckedHealthIfUnchanged(ctx, e, h, "S1"); err != nil || stored {
				t.Fatalf("old check stored %d: %v %v", h, stored, err)
			}
		}
		if got := run.health(k); got != resetState {
			t.Fatalf("after the old check: %s", got)
		}
	})

	t.Run("through the clustered store", func(t *testing.T) {
		run := newResetRun(t)
		a := run.put("a", core.Release{IndexerID: "idx1", ID: "r1", Name: "Movie.2020.1080p"}, HealthDead, "S1", 100, 0)
		b := run.put("b", core.Release{IndexerID: "idx2", ID: "r1", Name: "Movie.2020.1080p"}, HealthOK, "", 100, 0)
		hub := clusterbus.NewHub()
		wrapped, closeCluster := WithCluster(ctx, run.lib, hub.Node("a"), nil, nil)
		defer closeCluster()
		var notified atomic.Int32
		defer hub.Node("b").Subscribe("invalidate:vault", func([]byte) { notified.Add(1) })()
		r, ok := wrapped.(HealthReset)
		if !ok {
			t.Fatal("the clustered store cannot reset health")
		}
		keys, err := r.ResetReleaseHealth(ctx, "r1")
		if err != nil || !slices.Equal(keys, slices.Sorted(slices.Values([]Key{a, b}))) {
			t.Fatalf("reset: %v %v", keys, err)
		}
		if n := notified.Load(); n != 2 {
			t.Fatalf("%d peer notifications, want 2", n)
		}
		if keys, err := r.ResetReleaseHealth(ctx, "r1"); err != nil || len(keys) != 0 {
			t.Fatalf("again: %v %v", keys, err)
		}
		run.set(a, HealthDead, "S1", 100, 0)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		if _, err := r.ResetReleaseHealth(cancelled, "r1"); err == nil {
			t.Fatal("no error from a failed reset")
		}
		if n := notified.Load(); n != 2 {
			t.Fatalf("%d peer notifications after a no-op and a failure, want 2", n)
		}

		k := run.put("library", core.Release{Name: "Movie.2020.1080p"}, HealthDead, "S1", 100, 0)
		keys, err = r.ResetReleaseHealth(ctx, "vault-"+string(k))
		if err != nil || !slices.Equal(keys, []Key{k}) {
			t.Fatalf("reset library ID: %v %v, want %s", keys, err, k)
		}
		if n := notified.Load(); n != 3 {
			t.Fatalf("%d peer notifications after a library ID reset, want 3", n)
		}
	})
}
