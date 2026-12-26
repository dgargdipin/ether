package resolver

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// countingVerifier answers every article check with healthy and records
// the article ids each check asked for.
type countingVerifier struct {
	mu      sync.Mutex
	healthy bool
	err     error
	asked   []string
}

func (v *countingVerifier) VerifyArticles(_ context.Context, ids []string, _ []string) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.asked = append(v.asked, strings.Join(ids, ","))
	return v.healthy, v.err
}

func (v *countingVerifier) checks() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.asked...)
}

// failingReset is a vault whose health reset fails.
type failingReset struct{ vault.Store }

func (failingReset) ResetReleaseHealth(context.Context, string) ([]vault.Key, error) {
	return nil, errors.New("db down")
}

// The owner's Unblock of a release resets the health of the stored record
// its id names, whatever the verdict and the providers it was seen on, so
// Play no longer refuses it and checks it afresh from the stored copy: no
// download, no indexer request. Nothing else resets it: not a pin, not an
// ordinary health write. A vault failure is the Unblock's error.
func TestUnblockResetsTheStoredRecordsHealth(t *testing.T) {
	ctx := context.Background()
	unknown := fmt.Sprintf("%d//0", vault.HealthUnknown)
	deadHere := fmt.Sprintf("%d/S1/100", vault.HealthDead)
	for _, path := range []string{"sqlite", "pg"} {
		for _, tc := range []struct {
			name    string
			health  vault.Health
			scope   string
			at      int64
			blocked bool
			act     func(run *deadHereRun, rel core.Release) (BlockEntry, error)
			wantErr string // "" none; else the error's text
			want    string // record health/scope/health time afterwards
			source  string // the entry Unblock returns
		}{
			{name: "blocked, dead on these providers", health: vault.HealthDead, scope: "S1", at: 100, blocked: true, want: unknown, source: BlockAuto},
			{name: "no blocklist entry, dead on these providers", health: vault.HealthDead, scope: "S1", at: 100, want: unknown, source: BlockAuto},
			{name: "dead mid-play on these providers", health: vault.HealthDead, scope: "p:S1", at: 100, want: unknown, source: BlockAuto},
			{name: "dead with no scope", health: vault.HealthDead, at: 100, want: unknown, source: BlockAuto},
			{name: "dead on other providers", health: vault.HealthDead, scope: "S0", at: 100, want: unknown, source: BlockAuto},
			{name: "checked healthy", health: vault.HealthOK, at: 100, want: unknown, source: BlockAuto},
			{name: "already reset, nothing blocked or rejected: not found", health: vault.HealthUnknown, wantErr: core.ErrNotFound.Error(), want: unknown},
			{name: "the vault fails", health: vault.HealthDead, scope: "S1", at: 100, blocked: true, act: func(run *deadHereRun, rel core.Release) (BlockEntry, error) {
				run.s.vault = failingReset{run.lib}
				return run.s.Unblock(ctx, rel.ID)
			}, wantErr: "db down", want: deadHere},
			{name: "a pin does not reset it", health: vault.HealthDead, scope: "S1", at: 100, blocked: true, act: func(run *deadHereRun, rel core.Release) (BlockEntry, error) {
				_, err := run.s.Pin(ctx, core.MovieKey(603), "Movie", rel, "")
				return BlockEntry{ReleaseID: rel.ID, Source: BlockAuto}, err
			}, want: deadHere, source: BlockAuto},
			{name: "an ordinary health write does not reset it", health: vault.HealthDead, scope: "S1", at: 100, act: func(run *deadHereRun, rel core.Release) (BlockEntry, error) {
				k, _, _ := run.lib.ByAlias(ctx, "idx1", rel.ID)
				return BlockEntry{ReleaseID: rel.ID, Source: BlockAuto}, run.lib.MarkHealth(ctx, k, vault.HealthUnknown)
			}, want: deadHere, source: BlockAuto},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				run := newDeadHereRun(t, path, deadHereNZB)
				rel := run.release("dead")
				k := run.grab(rel)
				if _, err := run.db.ExecContext(ctx, `UPDATE vault_releases SET health=?,outcome_scope=?,health_at=? WHERE key=?`, tc.health, tc.scope, tc.at, k); err != nil {
					t.Fatal(err)
				}
				if tc.blocked {
					if err := run.s.MarkBad(ctx, rel.ID, "bad"); err != nil {
						t.Fatal(err)
					}
				}
				health := func() string {
					t.Helper()
					var h int
					var scope string
					var at int64
					if err := run.db.QueryRowContext(ctx, `SELECT health,outcome_scope,health_at FROM vault_releases WHERE key=?`, k).Scan(&h, &scope, &at); err != nil {
						t.Fatal(err)
					}
					return fmt.Sprintf("%d/%s/%d", h, scope, at)
				}
				hits, ledger := run.hits.Load(), run.ledger()
				act := tc.act
				if act == nil {
					act = func(run *deadHereRun, rel core.Release) (BlockEntry, error) { return run.s.Unblock(ctx, rel.ID) }
				}
				e, err := act(run, rel)
				switch {
				case tc.wantErr == "" && err != nil:
					t.Fatalf("unblock: %v", err)
				case tc.wantErr != "" && (err == nil || err.Error() != tc.wantErr):
					t.Fatalf("unblock: %v, want %s", err, tc.wantErr)
				case err == nil && (e.ReleaseID != rel.ID || e.Source != tc.source):
					t.Fatalf("entry %+v, want %s from %s", e, rel.ID, tc.source)
				}
				if got := health(); got != tc.want {
					t.Fatalf("record after: %s, want %s", got, tc.want)
				}
				if got := run.hits.Load() - hits; got != 0 {
					t.Fatalf("%d indexer requests", got)
				}
				if got := run.ledger(); got != ledger {
					t.Fatalf("download ledger changed:\n before %s\n after  %s", ledger, got)
				}
			})
		}
	}
}

// Play before and after the owner's Unblock of a release proved dead on
// these providers: refused before, with no check; afterwards the stored
// copy is served without a download and checked afresh.
func TestPlayAfterUnblockChecksTheStoredCopyAfresh(t *testing.T) {
	ctx := context.Background()
	for _, path := range []string{"sqlite", "pg"} {
		for _, healthy := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/healthy=%v", path, healthy), func(t *testing.T) {
				run := newDeadHereRun(t, path, deadHereNZB)
				v := &countingVerifier{healthy: healthy}
				run.s.verifier = v
				rel := run.release("dead")
				k := run.grab(rel)
				run.setDead(k, "S1")
				if err := run.s.MarkBad(ctx, rel.ID, "bad"); err != nil {
					t.Fatal(err)
				}
				hits, ledger := run.hits.Load(), run.ledger()
				if _, err := run.m.FetchNZB(ctx, rel); !errors.Is(err, core.ErrReleaseRejected) {
					t.Fatalf("Play before: %v, want refused", err)
				}
				if err := run.s.verifyVault(ctx, k); !errors.Is(err, core.ErrReleaseRejected) || len(v.checks()) != 0 {
					t.Fatalf("library Play before: %v, %d checks", err, len(v.checks()))
				}
				if _, err := run.s.Unblock(ctx, rel.ID); err != nil {
					t.Fatal(err)
				}
				body, err := run.m.FetchNZB(ctx, rel)
				if err != nil || !strings.Contains(string(body), "movie1@x") {
					t.Fatalf("Play after: %v", err)
				}
				err = run.s.verifyVault(ctx, k)
				if got := v.checks(); len(got) != 1 {
					t.Fatalf("checks after: %q, want one", got)
				}
				want := fmt.Sprintf("%d/", vault.HealthOK)
				if !healthy {
					want = fmt.Sprintf("%d/S1", vault.HealthDead)
				}
				if got := run.state(k); got != want || (err == nil) != healthy {
					t.Fatalf("after the fresh check: %s (%v), want %s", got, err, want)
				}
				if got := run.hits.Load() - hits; got != 0 {
					t.Fatalf("%d indexer requests", got)
				}
				if got := run.ledger(); got != ledger {
					t.Fatalf("download ledger changed:\n before %s\n after  %s", ledger, got)
				}
			})
		}
	}
}
