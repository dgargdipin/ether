package resolver

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/vault"
)

// Without a health checker, the console's check of a release Play refuses
// (its stored copy proved dead on these providers) samples the articles of
// the document it read for that release (policy checked, narrowed to the
// requested episode) with the article verifier, as for any stored record,
// and records the answer; it never answers healthy without a check. With
// neither a checker nor a verifier there is no verdict.
func TestConsoleDeadHereWithoutAHealthChecker(t *testing.T) {
	dead := fmt.Sprintf("%d/S1", vault.HealthDead)
	ok := fmt.Sprintf("%d/", vault.HealthOK)
	for _, path := range []string{"sqlite", "pg"} {
		for _, tc := range []struct {
			name             string
			body             string
			prep             func(v *countingVerifier, rel *core.Release)
			noVerifier       bool
			healthy, blocked bool
			err              string // "" none; else a substring
			state            string
			checks           string // the article ids each check asked for
		}{
			{name: "whole again: cleared", prep: func(v *countingVerifier, _ *core.Release) { v.healthy = true },
				healthy: true, state: ok, checks: "movie1@x,movie2@x"},
			{name: "still missing: stays dead, blocked", blocked: true, state: dead, checks: "movie1@x,movie2@x"},
			{name: "check times out: no verdict", prep: func(v *countingVerifier, _ *core.Release) { v.err = context.DeadlineExceeded },
				state: dead, checks: "movie1@x,movie2@x"},
			{name: "pack: only the requested episode is checked", body: deadHerePackNZB, prep: func(_ *countingVerifier, rel *core.Release) {
				rel.Name = "Show.S01.1080p.WEB-DL"
				rel.Protocol = core.ProtocolUsenet
				rel.Info.FullSeason = true
				rel.Target = &core.ReleaseTarget{Season: 1, Episode: 2, PackID: rel.ID}
			}, blocked: true, state: dead, checks: "gone2a@x,gone2b@x"},
			{name: "no verifier either: no verdict", noVerifier: true, err: "no article check", state: dead},
		} {
			t.Run(path+"/"+tc.name, func(t *testing.T) {
				run := newDeadHereRun(t, path, cmp.Or(tc.body, deadHereNZB))
				run.s.health = nil
				v := &countingVerifier{}
				if !tc.noVerifier {
					run.s.verifier = v
				}
				rel := run.release("dead")
				k := run.grab(rel)
				run.setDead(k, "S1")
				if tc.prep != nil {
					tc.prep(v, &rel)
				}
				hits, ledger := run.hits.Load(), run.ledger()
				res, err := run.check(rel, false)
				switch {
				case tc.err == "" && err != nil:
					t.Fatalf("check: %v", err)
				case tc.err != "" && (err == nil || !strings.Contains(err.Error(), tc.err)):
					t.Fatalf("check: %v, want an error naming %q", err, tc.err)
				}
				if err == nil && (res.Healthy != tc.healthy || res.Blocked != tc.blocked) {
					t.Fatalf("result healthy=%v blocked=%v (%s), want %v and %v", res.Healthy, res.Blocked, res.Reason, tc.healthy, tc.blocked)
				}
				if got := run.state(k); got != tc.state {
					t.Fatalf("record after the check: %s, want %s", got, tc.state)
				}
				if got := strings.Join(v.checks(), " "); got != tc.checks {
					t.Fatalf("checks %q, want %q", got, tc.checks)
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
