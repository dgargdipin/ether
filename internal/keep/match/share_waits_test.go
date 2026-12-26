package match

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

// shareRun runs one runner walk over j and returns the stored job and its
// share-wait count. A second title ends the walk.
func shareRun(t *testing.T, s *Sources, j keep.Job) (keep.Job, int) {
	t.Helper()
	ctx := t.Context()
	got := must(s.Store.Job(ctx, j.ID))
	got.RetryAt, got.WaitUntil = time.Time{}, time.Time{}
	check(t, func() error { _, err := s.Store.UpdateJob(ctx, got); return err }())
	walk, stop := context.WithCancel(ctx)
	defer stop()
	s.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
		if key != episode.Key {
			stop()
			return nil, context.Canceled
		}
		return &episode, nil
	}
	c := cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "node"}}, nil)
	runner.Runner{Store: s.Store, Cluster: c, NewPass: s.LeaderPass}.Run(walk)
	got = must(s.Store.Job(ctx, j.ID))
	var r Resume
	if got.ResumeRelease != "" {
		check(t, json.Unmarshal([]byte(got.ResumeRelease), &r))
	}
	return got, r.ShareWaits
}

func shareGap() error {
	return &core.KeepGapError{Until: time.Now().Add(time.Hour), Share: true, Err: core.ErrSourceUnavailable}
}

// Every pass that waits for a spent share counts, whatever cursor it
// keeps; every complete search ends the count, whatever its verdict.
func TestShareWaitsCount(t *testing.T) {
	type pass struct {
		search func([]core.Release) ([]core.Release, error)
		waits  int
		cursor bool // the saved cursor must survive this pass
	}
	many := make([]core.Release, maxCandidates+2)
	for i := range many {
		r := pack
		r.ID = fmt.Sprint(i)
		r.InfoHash = fmt.Sprintf("%040x", i+1)
		many[i] = r
	}
	all := func(rs []core.Release) ([]core.Release, error) { return rs, nil }
	shareLosingFirst := func(rs []core.Release) ([]core.Release, error) { return rs[1:], shareGap() }
	share := func(rs []core.Release) ([]core.Release, error) { return rs, shareGap() }
	// After maxShareWaits a share-limited search counts as complete for
	// settling, but the share is still spent: a pass that does not settle
	// keeps the count, so the next one settles on the sources it has too.
	capped := func(search func([]core.Release) ([]core.Release, error), then ...pass) []pass {
		return append([]pass{{search, 1, false}, {search, 2, false}, {search, 3, false}}, then...)
	}
	for _, tc := range []struct {
		name    string
		rows    []core.Release
		picked  bool
		missing bool // the vault cannot read back a matched copy
		held    bool
		failing bool // the candidate past the cursor is held but unreadable
		unread  bool // the account list cannot be read
		reread  bool // the vault loses the matched copy after the match
		details bool // every candidate is held with other files, past the detail budget
		waited  int  // share waits already counted before the first pass
		passes  []pass
	}{
		// Capped: a changed cursor resets, the first page runs out, then the
		// rest of the list settles with nothing held.
		{name: "capped cursor continues", rows: many, passes: append([]pass{{all, 0, true}}, capped(shareLosingFirst,
			pass{shareLosingFirst, 3, false}, pass{shareLosingFirst, 3, true}, pass{shareLosingFirst, 0, false})...)},
		// Capped: the held candidate's details cannot be read, pass after pass.
		{name: "capped failed read", rows: many, failing: true, passes: append([]pass{{all, 0, true}}, capped(shareLosingFirst,
			pass{shareLosingFirst, 3, false}, pass{shareLosingFirst, 3, false}, pass{shareLosingFirst, 3, false})...)},
		// An unreadable account is an outage of its own and never counts as
		// a share wait, so these start with the count already spent.
		{name: "capped unreadable account", rows: []core.Release{pack}, unread: true, waited: maxShareWaits, passes: []pass{{share, 3, false}, {share, 3, false}}},
		{name: "capped picked unreadable account", rows: []core.Release{pack}, picked: true, unread: true, waited: maxShareWaits, passes: []pass{{share, 3, false}, {share, 3, false}}},
		{name: "capped missing payload", rows: []core.Release{pack}, held: true, missing: true, passes: capped(share, pass{share, 3, false}, pass{share, 3, false})},
		// Capped: the match holds, but its copy is gone when read back. A
		// held match settles at once, so this one starts capped.
		{name: "capped readback missing", rows: []core.Release{pack}, held: true, reread: true, waited: maxShareWaits, passes: []pass{{share, 3, false}, {share, 3, false}}},
		// Capped: the held candidates use up the detail reads of a pass.
		{name: "capped detail budget", rows: many, details: true, passes: capped(share, pass{share, 3, false}, pass{share, 0, false})},
		// Capped and settled: nothing is held, so the add waits; the run ends.
		{name: "capped settles", rows: []core.Release{pack}, passes: capped(share, pass{share, 0, false})},
		{name: "capped picked settles", rows: []core.Release{pack}, picked: true, passes: capped(share, pass{share, 0, false})},
		// A share-limited search that changes the candidates before the
		// saved cursor resets nothing, so it must still count.
		{name: "cursor", rows: many, passes: []pass{{all, 0, false}, {shareLosingFirst, 1, false}, {shareLosingFirst, 2, false}}},
		// A complete search that fails a read past the saved cursor clears
		// the count but keeps the cursor.
		{name: "cursor then failed read", rows: many, failing: true, passes: []pass{{all, 0, true}, {shareLosingFirst, 1, true}, {all, 0, true}}},
		// A complete search that ends in Retry or Downloading clears the count.
		{name: "missing payload", rows: []core.Release{pack}, held: true, missing: true, passes: []pass{
			{func(rs []core.Release) ([]core.Release, error) { return rs, shareGap() }, 1, false}, {all, 0, false}}},
		// A pick whose complete search no longer lists it clears the count.
		{name: "picked", rows: []core.Release{pack}, picked: true, passes: []pass{
			{func(rs []core.Release) ([]core.Release, error) { return rs, shareGap() }, 1, false},
			{func([]core.Release) ([]core.Release, error) { return nil, nil }, 0, false}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, j := fixture(t)
			must(s.Store.AddJob(t.Context(), keep.Job{KeepID: must(s.Store.Add(t.Context(), keep.Keep{TitleKey: core.EpisodeKey(2, 1, 3), Profile: "HD"}, keep.Reason{Reason: "owner"})).ID, Kind: keep.JobAdd}))
			if tc.held {
				s.Inventories = func(context.Context) []debrid.KeepInventory {
					return []debrid.KeepInventory{{ProviderID: "p", CredentialFP: "cred", Fingerprint: "fp", Items: map[string][]debrid.KeepItem{fixtureHash: {{ID: "a"}}}, Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
						return []debrid.KeepFile{file(member)}, nil
					}}}
				}
			}
			if tc.failing {
				s.Inventories = func(context.Context) []debrid.KeepInventory {
					return []debrid.KeepInventory{{ProviderID: "p", CredentialFP: "cred", Fingerprint: "fp", Items: map[string][]debrid.KeepItem{many[maxCandidates].InfoHash: {{ID: "a"}}}, Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
						return nil, core.ErrSourceUnavailable
					}}}
				}
			}
			if tc.unread {
				s.Inventories = func(context.Context) []debrid.KeepInventory {
					return []debrid.KeepInventory{{ProviderID: "p", Err: debrid.ErrListIncomplete}}
				}
			}
			if tc.missing {
				s.Vault = missingPayload{s.Vault}
			}
			if tc.reread {
				s.Vault = readbackMissing{s.Vault}
			}
			if tc.details {
				items := map[string][]debrid.KeepItem{}
				for i, r := range many[:maxDetails+4] {
					items[r.InfoHash] = []debrid.KeepItem{{ID: fmt.Sprint("x", i)}}
				}
				s.Inventories = func(context.Context) []debrid.KeepInventory {
					return []debrid.KeepInventory{{ProviderID: "p", CredentialFP: "cred", Fingerprint: "fp", Items: items, Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
						return []debrid.KeepFile{file("Other.S05E05.mkv")}, nil
					}}}
				}
			}
			if tc.picked || tc.waited > 0 {
				got := must(s.Store.Job(t.Context(), j.ID))
				r := Resume{Version: 1, ShareWaits: tc.waited}
				if tc.picked {
					got.Reason, got.Status = keep.ReasonPicked, keep.JobParked
					r.Source, r.Release = pack.IndexerID, pack.ID
				}
				got.ResumeRelease = r.encode()
				j = must(s.Store.UpdateJob(t.Context(), got))
			}
			for i, p := range tc.passes {
				s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return p.search(tc.rows) }
				got, waits := shareRun(t, &s, j)
				if waits != p.waits {
					t.Fatalf("pass %d: share waits %d, want %d (%s %q %q)", i, waits, p.waits, got.Status, got.Reason, got.ResumeRelease)
				}
				var r Resume
				if p.cursor && (json.Unmarshal([]byte(got.ResumeRelease), &r) != nil || r.Prefix == "" || r.Offset != maxCandidates) {
					t.Fatalf("pass %d: cursor lost: %q", i, got.ResumeRelease)
				}
			}
		})
	}
}

// A decision made because the share waits ran out is not reused for a job
// that has not waited yet.
func TestCappedDecisionNotShared(t *testing.T) {
	s, j := fixture(t)
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
		return []core.Release{pack}, shareGap()
	}
	pass := s.NewPass()
	j.ResumeRelease = Resume{Version: 1, ShareWaits: maxShareWaits}.encode()
	if r := pass.Run(t.Context(), j); r.Err != nil || r.Verdict != runner.AwaitingAdd {
		t.Fatal("capped pass", r.Verdict, r.Err)
	}
	j.ResumeRelease = ""
	r := pass.Run(t.Context(), j)
	var gap *core.KeepGapError
	if !errors.As(r.Err, &gap) || !gap.Share {
		t.Fatal("uncapped job settled on a capped decision", r.Verdict, r.Err)
	}
}

// readbackMissing serves the vault inside the match and loses the copy
// when the decision is read back for publication.
type readbackMissing struct{ vault.Store }

func (v readbackMissing) Get(ctx context.Context, k vault.Key) (*vault.Record, error) {
	if core.SearchCoverageFrom(ctx) == nil {
		return nil, vault.ErrPayloadMissing
	}
	return v.Store.Get(ctx, k)
}
