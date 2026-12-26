package match

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
)

func rankedHash(i int) string { return fmt.Sprintf("%040x", i+1) }

func rankedRows(n int) []core.Release {
	rows := make([]core.Release, n)
	for i := range rows {
		r := pack
		r.ID = fmt.Sprintf("r%03d", i)
		r.InfoHash = rankedHash(i)
		rows[i] = r
	}
	return rows
}

func TestRankedResume(t *testing.T) {
	ctx := t.Context()
	for _, n := range []int{10, 140} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			s, j := fixture(t)
			j = leaseJob(t, s, j)
			rows := rankedRows(n)
			var searchErr error
			s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return rows, searchErr }
			items := map[string][]debrid.KeepItem{rankedHash(0): {{ID: "queued", Pending: true}}}
			fail := true
			s.Inventories = func(context.Context) []debrid.KeepInventory {
				return []debrid.KeepInventory{{ProviderID: "p", CredentialFP: "cred", Fingerprint: "fp", Items: items, Files: func(_ context.Context, h, id string) ([]debrid.KeepFile, error) {
					if id == "five" && fail {
						fail = false
						return nil, errors.New("detail unavailable")
					}
					return []debrid.KeepFile{file(member)}, nil
				}}}
			}
			first := s.NewPass().Run(ctx, j)
			if n > maxCandidates {
				if first.Verdict != runner.Retry || first.ResumeRelease == "" {
					t.Fatal(first)
				}
				j.ResumeRelease = first.ResumeRelease
				rows[0].ID = "partial"
				searchErr = &core.SourceCooldownError{Until: time.Unix(2000000000, 0)}
				partial := s.NewPass().Run(ctx, j)
				if partial.Verdict != runner.Retry || partial.ResumeRelease != "" || !errors.Is(partial.Err, searchErr) {
					t.Errorf("partial changed cursor or lost cooldown: %+v", partial)
				}
				rows[0].ID = "r000"
				searchErr = nil
				first = s.NewPass().Run(ctx, j)
			}
			if first.Verdict != runner.Downloading {
				t.Errorf("lost pending: %v", first.Verdict)
			}
			j.ResumeRelease = ""
			items[rankedHash(5)] = []debrid.KeepItem{{ID: "five"}}
			items[rankedHash(n-1)] = []debrid.KeepItem{{ID: "lower"}}
			high := s.NewPass().Run(ctx, j)
			if high.Release != nil {
				high.Release()
			}
			if high.Verdict != runner.AccountUnreadable || high.ResumeRelease != "" || high.Publish != nil {
				t.Errorf("passed failure: %v cursor %s", high.Verdict, high.ResumeRelease)
			}
			j.ResumeRelease = high.ResumeRelease
			got := s.NewPass().Run(ctx, j)
			if got.Release != nil {
				defer got.Release()
			}
			if got.Verdict != runner.Matched || got.Attempts[len(got.Attempts)-1].ReleaseID != "r005" {
				t.Errorf("recovery: %+v", got)
			}
		})
	}
}

func TestInventoryWaitPriority(t *testing.T) {
	until := time.Unix(2000000000, 0)
	for _, reverse := range []bool{false, true} {
		s, j := fixture(t)
		s.Inventories = func(context.Context) []debrid.KeepInventory {
			a := []debrid.KeepInventory{{Err: &core.SourceCooldownError{Until: until}}, {Err: core.ErrWaitingForSlot}, {Err: debrid.ErrListIncomplete}}
			if reverse {
				a[0], a[2] = a[2], a[0]
			}
			return a
		}
		got := s.NewPass().Run(t.Context(), j)
		if got.Verdict != runner.Retry || !errors.Is(got.Err, core.ErrWaitingForSlot) || !core.SourceRetryAt(got.Err).Equal(until) {
			t.Errorf("lost wait: %+v", got)
		}
	}
}

func TestReloadPass(t *testing.T) {
	s, j := fixture(t)
	j = leaseJob(t, s, j)
	generation := "old"
	s.Inventories = func(context.Context) []debrid.KeepInventory {
		fp := generation
		return []debrid.KeepInventory{{ProviderID: "p", CredentialFP: "cred", Fingerprint: fp, Current: func() bool { return fp == generation }, Items: map[string][]debrid.KeepItem{fixtureHash: {{ID: "item"}}}, Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
			return []debrid.KeepFile{file(member)}, nil
		}}}
	}
	ctx := t.Context()
	step := s.NewPass()
	old := step.Run(ctx, j)
	if old.Verdict != runner.Matched {
		t.Fatal(old)
	}
	defer old.Release()
	generation = "new"
	fresh := step.Run(ctx, j)
	if fresh.Verdict != runner.Matched {
		t.Fatal("next job used retired accounts", fresh)
	}
	defer fresh.Release()
	if !errors.Is(old.Publish(ctx, s.Store, j), keep.ErrStale) {
		t.Fatal("published retired account")
	}
	check(t, fresh.Publish(ctx, s.Store, j))
}
