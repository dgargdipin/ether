package vault

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
)

// ForgetRejected removes each rejected record an alias with the release id
// names, under any indexer, with all its aliases, and nothing else: live,
// removed and quota-evicted records named by the same id, their aliases and
// other rejected records stay. Afterwards no lookup finds the forgotten
// content. A pack's id forgets the pack record; an episode's id the vault
// never stored names nothing.
func TestForgetRejected(t *testing.T) {
	ctx := t.Context()
	doc := func(name string) string { // a distinct executable upload per name
		return strings.ReplaceAll(executableNZB, "e1@x", name+"@x")
	}
	putRejected := func(lib *library, rel core.Release, body string, aliases ...string) Key {
		t.Helper()
		_, err := putKeepingRejected(ctx, lib, PutRequest{Release: rel, NZB: []byte(body), Aliases: aliases})
		var rejected *RejectedError
		if !errors.As(err, &rejected) {
			t.Fatalf("put %s: %v", rel.ID, err)
		}
		return rejected.Key
	}
	putLive := func(lib *library, rel core.Release, body string, dead int) Key {
		t.Helper()
		k, err := lib.Put(ctx, PutRequest{Release: rel, NZB: []byte(body)})
		if err != nil {
			t.Fatal(err)
		}
		if dead != 0 {
			if _, err := lib.DB.ExecContext(ctx, `UPDATE vault_releases SET dead=? WHERE key=?`, dead, k); err != nil {
				t.Fatal(err)
			}
		}
		return k
	}
	aliases := func(lib *library, k Key) string {
		t.Helper()
		rows, err := lib.DB.QueryContext(ctx, `SELECT indexer_id,release_id FROM vault_aliases WHERE key=? ORDER BY indexer_id,release_id`, k)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var ix, id string
			if err := rows.Scan(&ix, &id); err != nil {
				t.Fatal(err)
			}
			out = append(out, ix+"/"+id)
		}
		return strings.Join(out, " ")
	}
	row := func(lib *library, k Key) string {
		t.Helper()
		var dead int
		if err := lib.DB.QueryRowContext(ctx, `SELECT dead FROM vault_releases WHERE key=?`, k).Scan(&dead); err != nil {
			return "gone"
		}
		return fmt.Sprint("dead=", dead)
	}

	t.Run("what goes and what stays", func(t *testing.T) {
		lib, _ := openRejectedTest(t)
		// The upload, rejected on idx1 under r1 (with its link) and listed by
		// idx2 too.
		shared := putRejected(lib, core.Release{IndexerID: "idx1", ID: "r1"}, doc("shared"), "link-a")
		putRejected(lib, core.Release{IndexerID: "idx2", ID: "r2"}, doc("shared"))
		// The same backend id on another indexer names another rejected upload.
		second := putRejected(lib, core.Release{IndexerID: "idx6", ID: "r1"}, doc("second"))
		// A rejected upload r1 does not name.
		unrelated := putRejected(lib, core.Release{IndexerID: "idx1", ID: "zzz"}, doc("unrelated"))
		// Records r1 names that are not rejected.
		live := putLive(lib, core.Release{IndexerID: "idx3", ID: "r1"}, goodNZB, 0)
		removed := putLive(lib, core.Release{IndexerID: "idx4", ID: "r1"}, strings.ReplaceAll(goodNZB, "g1@x", "rm@x"), 1)
		evicted := putLive(lib, core.Release{IndexerID: "idx5", ID: "r1"}, strings.ReplaceAll(goodNZB, "g1@x", "ev@x"), 2)
		keep := map[Key]string{}
		for _, k := range []Key{unrelated, live, removed, evicted} {
			keep[k] = row(lib, k) + " " + aliases(lib, k)
		}
		if got := aliases(lib, shared); got != "idx1/link-a idx1/r1 idx2/r2" {
			t.Fatalf("the shared upload's aliases before: %s", got)
		}
		// The lookups Play's refusal uses find it before.
		if o, found, err := lib.OutcomeByAlias(ctx, "idx2", "r2"); err != nil || !found || o.Key != shared {
			t.Fatalf("OutcomeByAlias before: %+v %v %v", o, found, err)
		}
		if known, found, err := lib.ByAliases(ctx, []Alias{{"idx1", "r1"}}); err != nil || !found || known.Key != shared {
			t.Fatalf("ByAliases before: %+v %v %v", known, found, err)
		}
		out, err := lib.ForgetRejected(ctx, "r1")
		if err != nil {
			t.Fatal(err)
		}
		var forgot []string
		for _, f := range out {
			forgot = append(forgot, fmt.Sprintf("%s:%v", map[Key]string{shared: "shared", second: "second"}[f.Key], f.Aliases))
		}
		if got := strings.Join(forgot, " "); got != fmt.Sprint(map[bool]string{true: "shared:[{idx1 link-a} {idx1 r1} {idx2 r2}] second:[{idx6 r1}]", false: "second:[{idx6 r1}] shared:[{idx1 link-a} {idx1 r1} {idx2 r2}]"}[shared < second]) {
			t.Fatalf("forgot %s", got)
		}
		for _, k := range []Key{shared, second} {
			if got := row(lib, k) + aliases(lib, k); got != "gone" {
				t.Fatalf("a forgotten record left %q", got)
			}
		}
		for k, want := range keep {
			if got := row(lib, k) + " " + aliases(lib, k); got != want {
				t.Fatalf("an untouched record changed: %q, want %q", got, want)
			}
		}
		// No lookup finds the forgotten upload.
		for _, a := range []Alias{{"idx1", "r1"}, {"idx1", "link-a"}, {"idx2", "r2"}, {"idx6", "r1"}} {
			if k, found, err := lib.ByAlias(ctx, a.Indexer, a.ID); err != nil || found {
				t.Fatalf("ByAlias %v: %q %v %v", a, k, found, err)
			}
			if o, found, err := lib.OutcomeByAlias(ctx, a.Indexer, a.ID); err != nil || found {
				t.Fatalf("OutcomeByAlias %v: %+v %v %v", a, o, found, err)
			}
		}
		if known, found, err := lib.ByAliases(ctx, []Alias{{"idx1", "r1"}, {"idx1", "link-a"}, {"idx2", "r2"}}); err != nil || found {
			t.Fatalf("ByAliases: %+v %v %v", known, found, err)
		}
		for _, k := range []Key{shared, second} {
			if _, err := lib.Entry(ctx, k); !errors.Is(err, ErrNotFound) {
				t.Fatalf("Entry: %v", err)
			}
			if _, err := lib.RejectedRecord(ctx, k); err == nil {
				t.Fatal("RejectedRecord still reads the forgotten upload")
			}
			if _, err := lib.Get(ctx, k); err == nil {
				t.Fatal("Get still reads the forgotten upload")
			}
		}
		// Forgetting again finds nothing.
		if out, err := lib.ForgetRejected(ctx, "r1"); err != nil || len(out) != 0 {
			t.Fatalf("again: %v %v", out, err)
		}
		// Rejected again, it is recorded again.
		again := putRejected(lib, core.Release{IndexerID: "idx1", ID: "r1"}, doc("shared"), "link-a")
		if o, found, err := lib.OutcomeByAlias(ctx, "idx1", "r1"); err != nil || !found || o.Key != again {
			t.Fatalf("after a second rejection: %+v %v %v", o, found, err)
		}
	})

	t.Run("pack and episode", func(t *testing.T) {
		lib, _ := openRejectedTest(t)
		ep := core.Release{IndexerID: "idx1", ID: "ep1", Target: &core.ReleaseTarget{Season: 1, Episode: 1, PackID: "pack1"}}
		k := putRejected(lib, ep, doc("pack"))
		if got := aliases(lib, k); got != "idx1/ep1 idx1/pack1" {
			t.Fatalf("aliases %s", got)
		}
		if out, err := lib.ForgetRejected(ctx, "ep2"); err != nil || len(out) != 0 {
			t.Fatalf("an episode id the vault never stored forgot %v (%v)", out, err)
		}
		if out, err := lib.ForgetRejected(ctx, "pack1"); err != nil || len(out) != 1 || out[0].Key != k {
			t.Fatalf("the pack id: %v %v", out, err)
		}
		if got := row(lib, k) + aliases(lib, k); got != "gone" {
			t.Fatalf("the pack record left %q", got)
		}
	})

	t.Run("through the clustered store", func(t *testing.T) {
		lib, _ := openRejectedTest(t)
		k := putRejected(lib, core.Release{IndexerID: "idx1", ID: "r1"}, doc("c"))
		hub := clusterbus.NewHub()
		wrapped, closeCluster := WithCluster(ctx, lib, hub.Node("a"), nil, nil)
		defer closeCluster()
		var notified atomic.Int32
		defer hub.Node("b").Subscribe("invalidate:vault", func([]byte) { notified.Add(1) })()
		f, ok := wrapped.(RejectedForget)
		if !ok {
			t.Fatal("the clustered store cannot forget")
		}
		if out, err := f.ForgetRejected(ctx, "r1"); err != nil || len(out) != 1 || out[0].Key != k {
			t.Fatalf("forget: %v %v", out, err)
		}
		if row(lib, k) != "gone" {
			t.Fatal("not forgotten")
		}
		if n := notified.Load(); n != 1 {
			t.Fatalf("%d peer notifications, want 1", n)
		}
	})
}
