package vault

import (
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/store"
)

// healthWriteRun is one library with a provider scope, reached either
// directly or through the cluster wrapper, counting the cluster
// notifications and record-dead events its writes cause.
type healthWriteRun struct {
	t        *testing.T
	lib      *library
	s        Store
	rec      *events.Recorder
	notified *atomic.Int32
	key      Key
	sentinel Key
}

func newHealthWriteRun(t *testing.T, clustered bool) *healthWriteRun {
	t.Helper()
	ctx := t.Context()
	bus, rec := events.NewTestBus(t)
	s, err := Open(ctx, Options{Dir: t.TempDir(), DB: store.OpenTest(t), Events: bus})
	if err != nil {
		t.Fatal(err)
	}
	run := &healthWriteRun{t: t, lib: s.(*library), s: s, rec: rec, notified: new(atomic.Int32)}
	run.lib.SetProviderScope("S1")
	if clustered {
		hub := clusterbus.NewHub()
		wrapped, closeCluster := WithCluster(ctx, run.lib, hub.Node("a"), nil, nil)
		t.Cleanup(closeCluster)
		unsubscribe := hub.Node("b").Subscribe("invalidate:vault", func([]byte) { run.notified.Add(1) })
		t.Cleanup(unsubscribe)
		run.s = wrapped
	}
	for i, k := range []*Key{&run.key, &run.sentinel} {
		nzb := strings.ReplaceAll(fixture, "aa@a", fmt.Sprintf("aa%d@a", i))
		if *k, err = s.Put(ctx, PutRequest{NZB: []byte(nzb), Release: core.Release{IndexerID: "ix", ID: fmt.Sprint("r", i), Name: "The.Matrix.1999.2160p.mkv"}}); err != nil {
			t.Fatal(err)
		}
	}
	return run
}

func (run *healthWriteRun) set(h Health, scope string) {
	run.t.Helper()
	if _, err := run.lib.DB.ExecContext(run.t.Context(), `UPDATE vault_releases SET health=?,health_at=7,outcome_scope=? WHERE key=?`, h, scope, run.key); err != nil {
		run.t.Fatal(err)
	}
	run.notified.Store(0)
	run.rec.Reset()
}

func (run *healthWriteRun) state() string {
	run.t.Helper()
	var h Health
	var at int64
	var scope string
	if err := run.lib.DB.QueryRowContext(run.t.Context(), `SELECT health,health_at,outcome_scope FROM vault_releases WHERE key=?`, run.key).Scan(&h, &at, &scope); err != nil {
		run.t.Fatal(err)
	}
	if at == 7 {
		return fmt.Sprintf("%d/%s unchanged", h, scope)
	}
	return fmt.Sprintf("%d/%s", h, scope)
}

// deadEvents counts the record-dead events for the key: a Dead written to
// the sentinel afterwards marks the end of what the write published.
func (run *healthWriteRun) deadEvents() int {
	run.t.Helper()
	if err := run.lib.MarkHealth(run.t.Context(), run.sentinel, HealthDead); err != nil {
		run.t.Fatal(err)
	}
	run.rec.WaitForFunc(run.t, "sentinel dead", func(ev events.Envelope) bool {
		if ev.Type != events.EventVaultRecordDead { // the sentinel's stored event decodes too
			return false
		}
		p, err := events.DecodePayload[events.VaultRecordDeadPayload](ev)
		return err == nil && p.VaultKey == string(run.sentinel)
	}, 5*time.Second)
	n := 0
	for _, ev := range run.rec.OfType(events.EventVaultRecordDead) {
		if p, err := events.DecodePayload[events.VaultRecordDeadPayload](ev); err == nil && p.VaultKey == string(run.key) {
			n++
		}
	}
	return n
}

// Health that is not a scoped article check (playback outcomes, failover,
// debrid checks) never replaces a Dead seen on the current providers,
// whether an article check proved it or playback saw it; a Dead seen on
// other providers or on none is replaced as before. A write that changes
// nothing publishes nothing: no record-dead event, no cluster notification.
func TestOrdinaryHealthKeepsCurrentDead(t *testing.T) {
	dead := func(scope string) string { return fmt.Sprintf("%d/%s unchanged", HealthDead, scope) }
	wrote := func(h Health) string { return fmt.Sprintf("%d/", h) }
	for _, clustered := range []bool{false, true} {
		for _, start := range []struct {
			name, scope string
			kept        bool
		}{
			{"proved here", "S1", true},
			{"seen mid-play here", "p:S1", true},
			{"proved on other providers", "S0", false},
			{"seen mid-play on other providers", "p:S0", false},
			{"no scope", "", false},
		} {
			for _, h := range []Health{HealthOK, HealthIncomplete, HealthFailed, HealthDead} {
				name := fmt.Sprintf("clustered=%v/%s/write %d", clustered, start.name, h)
				t.Run(name, func(t *testing.T) {
					run := newHealthWriteRun(t, clustered)
					run.set(HealthDead, start.scope)
					if err := run.s.MarkHealth(t.Context(), run.key, h); err != nil {
						t.Fatal(err)
					}
					want, notify, deadEvents := wrote(h), 1, 0
					if h == HealthDead {
						deadEvents = 1
					}
					if start.kept {
						want, notify, deadEvents = dead(start.scope), 0, 0
					}
					if got := run.state(); got != want {
						t.Fatalf("state %s, want %s", got, want)
					}
					if !clustered {
						notify = 0
					}
					if got := int(run.notified.Load()); got != notify {
						t.Fatalf("%d cluster notifications, want %d", got, notify)
					}
					if got := run.deadEvents(); got != deadEvents {
						t.Fatalf("%d record-dead events, want %d", got, deadEvents)
					}
				})
			}
		}
		t.Run(fmt.Sprintf("clustered=%v/missing record", clustered), func(t *testing.T) {
			run := newHealthWriteRun(t, clustered)
			if err := run.s.MarkHealth(t.Context(), "nzb:absent", HealthOK); !errors.Is(err, ErrNotFound) {
				t.Fatalf("missing record: %v", err)
			}
			if err := MarkHealthyRead(t.Context(), run.s, "nzb:absent"); !errors.Is(err, ErrNotFound) {
				t.Fatalf("healthy read of a missing record: %v", err)
			}
		})
	}
}

// A stream's genuine healthy read clears a Dead seen mid-play, here or on
// other providers, and any Dead not proved here; a Dead an article check
// proved on the current providers stays until a later check.
func TestHealthyReadClearsOnlyUnprovedDead(t *testing.T) {
	for _, clustered := range []bool{false, true} {
		for _, start := range []struct {
			name, scope string
			kept        bool
		}{
			{"proved here", "S1", true},
			{"seen mid-play here", "p:S1", false},
			{"proved on other providers", "S0", false},
			{"seen mid-play on other providers", "p:S0", false},
			{"no scope", "", false},
		} {
			t.Run(fmt.Sprintf("clustered=%v/%s", clustered, start.name), func(t *testing.T) {
				run := newHealthWriteRun(t, clustered)
				run.set(HealthDead, start.scope)
				if err := MarkHealthyRead(t.Context(), run.s, run.key); err != nil {
					t.Fatal(err)
				}
				want, notify := fmt.Sprintf("%d/", HealthOK), 1
				if start.kept {
					want, notify = fmt.Sprintf("%d/%s unchanged", HealthDead, start.scope), 0
				}
				if !clustered {
					notify = 0
				}
				if got := run.state(); got != want {
					t.Fatalf("state %s, want %s", got, want)
				}
				if got := int(run.notified.Load()); got != notify {
					t.Fatalf("%d cluster notifications, want %d", got, notify)
				}
			})
		}
	}
}

// A missing article seen mid-play is tied to the current providers; with no
// providers to name (no scope, or one locked out) it has no scope at all.
func TestPlaybackMissingScope(t *testing.T) {
	for _, tc := range []struct {
		name, scope string
		locked      bool
		want        string
	}{
		{"current providers", "S1", false, "p:S1"},
		{"a provider locked out", "S1", true, ""},
		{"no providers", "", false, ""},
		{"no providers, locked", "", true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := newHealthWriteRun(t, false)
			run.lib.SetProviderScope(tc.scope)
			if err := MarkPlaybackMissing(t.Context(), run.s, run.key, tc.scope, tc.locked); err != nil {
				t.Fatal(err)
			}
			if got, want := run.state(), fmt.Sprintf("%d/%s", HealthDead, tc.want); got != want {
				t.Fatalf("state %s, want %s", got, want)
			}
		})
	}
}
