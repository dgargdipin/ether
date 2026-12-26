package match

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

var executionTime = time.Unix(1900000000, 0).UTC()

func leaseJob(t *testing.T, s Sources, j keep.Job) keep.Job {
	j.Status, j.OwnerNode, j.LeaseUntil = keep.JobRunning, "node", must(s.Store.DatabaseTime(t.Context())).Add(time.Hour)
	j.WaitUntil = time.Time{}
	return must(s.Store.UpdateJob(t.Context(), j))
}

func execution(t *testing.T) (Sources, keep.Job) {
	s, j := fixture(t)
	s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return executionTime, nil })
	s.InstallID = "local"
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return rankedRows(3), nil }
	s.Inventories = func(context.Context) []debrid.KeepInventory {
		return []debrid.KeepInventory{{ProviderID: "one", Kind: "realdebrid", Fingerprint: "account", CredentialFP: "cred", Files: func(_ context.Context, _, id string) ([]debrid.KeepFile, error) {
			if id != "item" {
				t.Fatalf("wrong item %q", id)
			}
			return []debrid.KeepFile{file(member)}, nil
		}}}
	}
	s.Claim = func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
		return debrid.KeepClaim{}, false, nil
	}
	s.RemovalStarted = func(context.Context, string, string, string) (bool, error) { return false, nil }
	return s, leaseJob(t, s, j)
}

func authorize(ctx context.Context, id string, q debrid.KeepAdd) error {
	return q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, CredentialFP: "cred", InfoHash: q.Release.InfoHash, Purpose: q.Purpose, ClaimID: "claim", CachedOnly: !q.Download})
}

func settle(t *testing.T, s Sources, j keep.Job, r runner.Result) keep.Job {
	t.Helper()
	if r.Release != nil {
		defer r.Release()
	}
	if r.Settle == nil || r.Publish != nil {
		t.Fatalf("expected settlement, got %+v", r)
	}
	must(s.Store.SettleDispatch(t.Context(), keep.Settler{Node: j.OwnerNode, Owner: j}, *r.Settle, runner.Continuation(r)))
	return must(s.Store.Job(t.Context(), j.ID))
}

func TestExecuteReceipt(t *testing.T) {
	for _, tc := range []struct {
		name    string
		outcome debrid.KeepOutcome
		adds    int
		open    bool
		origin  keep.Origin
	}{
		{"ready", debrid.KeepReady, 1, false, keep.OriginAdded},
		{"partial", debrid.KeepReady, 1, false, keep.OriginMatched},
		{"reuse", debrid.KeepReused, 0, false, ""},
		{"cooldown", debrid.KeepReady, 0, true, ""},
		{"no files", debrid.KeepReady, 0, true, ""},
		{"removing", debrid.KeepReady, 0, true, ""},
		{"denied", debrid.KeepUnsent, 0, false, ""},
		{"refused", debrid.KeepRejected, 1, false, ""},
		{"failed", debrid.KeepFailed, 1, false, ""},
		{"pending", debrid.KeepPending, 1, true, ""},
		{"queue", debrid.KeepPending, 1, true, ""},
		{"selection", debrid.KeepInterrupted, 1, true, ""},
		{"uncertain", debrid.KeepUncertain, 0, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			a := s.Inventories(ctx)[0]
			if tc.name == "cooldown" {
				a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
					return nil, &core.SourceCooldownError{Until: executionTime.Add(time.Hour)}
				}
			}
			if tc.name == "no files" {
				a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) { return nil, debrid.ErrListIncomplete }
			}
			a.Refresh = func(context.Context) debrid.KeepInventory { return a }
			s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
			protected := false
			s.RemovalStarted = func(ctx context.Context, fp, id, hash string) (bool, error) {
				protected = fp == "cred" && id == "item" && hash == rankedHash(0) && must(s.Store.ItemProtected(ctx, keep.ItemRef{ProviderID: "one", InfoHash: rankedHash(0), ClaimID: "claim"}))
				return tc.name == "removing", nil
			}
			calls := 0
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				if id != "one" || q.Purpose != debrid.KeepPurposeNew || q.Download || q.Hinted || q.Backup || q.Sends != calls || q.Release.ID != rankedRows(2)[calls].ID {
					t.Fatalf("unexpected add %+v", q)
				}
				check(t, authorize(ctx, id, q))
				d := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))[0]
				if d.ReleaseID != q.Release.ID || d.ProviderKind != a.Kind || d.ContentKey != q.Release.InfoHash || d.Target == "" || !d.CachedOnly {
					t.Fatal(d)
				}
				calls++
				r := debrid.KeepReceipt{Outcome: tc.outcome, ItemID: "item"}
				if tc.outcome == debrid.KeepUnsent {
					return debrid.KeepReceipt{Outcome: tc.outcome}, debrid.ErrKeepDenied
				}
				if tc.outcome != debrid.KeepReused {
					r.Sent, r.ClaimID, r.Origin, r.Proof = true, "claim", "created", "strong"
				}
				switch tc.name {
				case "partial":
					r.Proof = "partial"
				case "queue":
					r.ItemID, r.QueueID = "", "queued"
				case "uncertain":
					s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return executionTime.Add(12 * time.Second), nil })
					r.ItemID = ""
				case "refused":
					r.ItemID = ""
				case "selection":
					sel := debrid.KeepSelection{ItemID: "item", FileIDs: []string{"1"}}
					check(t, q.AuthorizeSelect(ctx, sel))
					check(t, q.AuthorizeSelect(ctx, sel))
					if !errors.Is(q.AuthorizeSelect(ctx, sel), keep.ErrSelectionsSpent) {
						t.Fatal("third selection")
					}
				}
				return r, nil
			}
			step := s.NewPass()
			got := settle(t, s, j, step.Run(ctx, j))
			rows := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
			if calls != 1 || got.Adds != tc.adds || (len(rows) > 0) != tc.open {
				t.Fatal(got, rows)
			}
			b := must(s.Store.Bindings(ctx, j.KeepID))[0]
			if tc.origin != "" {
				if !protected || got.Status != keep.JobDone || b.FilePath != member || must(s.Store.AllRoutes(ctx, b.HoldID))[0].Origin != tc.origin {
					t.Fatal(got, b, protected)
				}
			} else if b.HoldID != 0 {
				t.Fatal(b)
			}
			switch tc.name {
			case "refused", "failed":
				if !got.WaitUntil.Equal(executionTime) || got.Attempts[0].Outcome != tc.name {
					t.Fatal(got)
				}
				got = leaseJob(t, s, got)
				settle(t, s, got, step.Run(ctx, got))
				if calls != 2 {
					t.Fatal(calls)
				}
			case "pending", "selection", "queue":
				if got.Outcome != keep.JobDownloading || rows[0].State != keep.DispatchPending || tc.name == "queue" && rows[0].QueueID != "queued" || tc.name == "selection" && rows[0].SelectCount != 2 {
					t.Fatal(got, rows)
				}
			case "uncertain":
				if !rows[0].ReadAt.Equal(executionTime.Add(12*time.Second + keep.DispatchReadAfter)) {
					t.Fatal(rows)
				}
			case "cooldown":
				if !got.WaitUntil.Equal(executionTime.Add(time.Hour)) {
					t.Fatal(got)
				}
			case "no files", "removing":
				if !got.WaitUntil.Equal(executionTime.Add(keep.DownloadRecheck)) {
					t.Fatal(got)
				}
			}
		})
	}
}

func TestExecuteChoice(t *testing.T) {
	for _, name := range []string{"off", "alias", "wait", "removed", "credential", "cap", "cap without accounts", "spent", "pick", "terminal", "third", "pending", "reused", "pending inventory", "partial", "budget", "put back", "disabled"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			a := s.Inventories(ctx)[0]
			b := a
			b.ProviderID, b.Fingerprint = "two", "second"
			want, calls := 1, 0
			verdict := runner.Retry
			var wantErr error
			rows := rankedRows(3)
			switch name {
			case "disabled":
				want, verdict = 0, runner.AwaitingAdd
			case "off", "removed":
				want = 2
				wantErr = core.ErrWaitingForSlot
			case "alias":
				b.Fingerprint = a.Fingerprint
				want, wantErr = 2, core.ErrWaitingForSlot
			case "wait":
				wantErr = core.ErrWaitingForSlot
			case "credential":
				wantErr = keep.ErrStale
			case "cap without accounts":
				j.Adds = keep.MaxAdds
				want, verdict = 0, runner.Exhausted
			case "cap":
				j.Adds = keep.MaxAdds - 1
				verdict = runner.Exhausted
			case "spent":
				verdict = runner.Exhausted
			case "pick", "terminal", "third":
				j.Attempts = []keep.Attempt{{ReleaseID: rows[0].ID, Outcome: "refused"}, {ReleaseID: rows[1].ID, Outcome: "not-arrived"}}
				if name == "terminal" {
					j.Attempts = append(j.Attempts, keep.Attempt{ReleaseID: rows[2].ID, Outcome: "no-account"})
				}
				if name == "pick" {
					j.Reason = keep.ReasonPicked
					j.ResumeRelease = Resume{Version: 1, Source: "idx", Release: rows[0].ID}.encode()
				}
				if name != "third" {
					want, verdict = 0, runner.Exhausted
				}
			case "pending":
				verdict = runner.Downloading
			case "pending inventory":
				a.Items = map[string][]debrid.KeepItem{rankedHash(0): {{Pending: true}}}
				want, verdict = 0, runner.Downloading
			case "partial":
				a.Err = debrid.ErrListIncomplete
				want, verdict, wantErr = 0, runner.AccountUnreadable, a.Err
			case "budget":
				s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
					return rankedRows(maxCandidates + 1), nil
				}
				want = 0
			case "put back":
				j.Kind = keep.JobPutBack
				want, verdict = 0, runner.AwaitingAdd
			}
			s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a, b} }
			if name == "cap without accounts" {
				s.Inventories = func(context.Context) []debrid.KeepInventory { return nil }
			}
			if name != "disabled" {
				s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					calls++
					r := debrid.KeepReceipt{Outcome: debrid.KeepUnsent}
					switch name {
					case "off", "alias":
						if id == "one" {
							return r, debrid.ErrKeepAddsOff
						}
					case "removed":
						if id == "one" {
							return r, debrid.ErrNoProvider
						}
					case "credential":
						return r, q.Authorize(ctx, debrid.KeepDispatch{ProviderID: id, InfoHash: q.Release.InfoHash, CredentialFP: "other", ClaimID: "claim", Purpose: q.Purpose})
					case "cap":
						if q.Sends != j.Adds {
							t.Fatal(q.Sends)
						}
						return r, debrid.ErrKeepSendCap
					case "spent":
						return r, keep.ErrSendsSpent
					case "third":
						if q.Release.ID != rows[2].ID {
							t.Fatal(q.Release.ID)
						}
					case "pending":
						r.Outcome = debrid.KeepPending
					case "reused":
						r.Outcome = debrid.KeepReused
					}
					return r, wantErr
				}
			}
			r := s.NewPass().Run(ctx, j)
			if calls != want || r.Verdict != verdict || r.Settle != nil || !errors.Is(r.Err, wantErr) || len(must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))) != 0 {
				t.Fatal(calls, r)
			}
		})
	}
}

func TestExecuteInterruption(t *testing.T) {
	for _, cut := range []string{"before authorization", "before request", "after request", "during files", "before settlement", "stale", "successor"} {
		t.Run(cut, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			var sent []string
			first, cancel := context.WithCancel(ctx)
			defer cancel()
			inventories := s.Inventories
			if cut == "during files" {
				a := s.Inventories(ctx)[0]
				a.Files = func(ctx context.Context, _, _ string) ([]debrid.KeepFile, error) {
					cancel()
					return nil, ctx.Err()
				}
				s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
			}
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				if first.Err() == nil && cut == "before authorization" {
					cancel()
					return debrid.KeepReceipt{}, ctx.Err()
				}
				check(t, authorize(ctx, id, q))
				if cut != "before request" && cut != "successor" || first.Err() != nil {
					sent = append(sent, q.Release.ID)
				}
				if cut == "before settlement" || cut == "during files" {
					return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepReady, ItemID: "item"}, nil
				}
				if cut != "stale" {
					cancel()
				}
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepUncertain}, nil
			}
			r := s.NewPass().Run(first, j)
			if cut == "before settlement" {
				if r.Settle == nil || r.Settle.Publication == nil {
					t.Fatal(r)
				}
				r.Release()
			} else if cut == "stale" {
				old := j
				j = must(s.Store.UpdateJob(ctx, j))
				_, err := s.Store.SettleDispatch(ctx, keep.Settler{Node: j.OwnerNode, Owner: old}, *r.Settle, runner.Continuation(r))
				if !errors.Is(err, keep.ErrStale) {
					t.Fatal(err)
				}
			} else if r.Settle != nil {
				t.Fatal("settlement after cancellation")
			}
			cancel()
			if cut == "before authorization" {
				settle(t, s, j, s.NewPass().Run(ctx, j))
				if len(sent) != 1 {
					t.Fatal(sent)
				}
				return
			}
			rows := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
			if len(rows) != 1 || rows[0].Charged || must(s.Store.Job(ctx, j.ID)).Adds != 0 {
				t.Fatal(rows)
			}
			if cut == "successor" {
				j = leaseJob(t, s, must(s.Store.SupersedeJob(ctx, j, keep.JobRetry)))
			}
			if got := s.NewPass().Run(ctx, j); !errors.Is(got.Err, keep.ErrTitleAddOpen) {
				t.Fatal(got)
			}
			if cut == "successor" {
				return
			}
			// A different leader recovers the lease and looks up the row.
			now := rows[0].ReadAt.Add(time.Hour)
			s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return now, nil })
			must(s.Store.RequeueExpired(ctx))
			read := keep.Reading{State: keep.ReadLookup, At: now, Item: keep.ItemUsable, ItemID: "item"}
			if cut == "before request" {
				read.Item, read.ItemID = keep.ItemAbsent, ""
			}
			in := keep.Settlement{DispatchID: rows[0].ID, Reading: read}
			out := must(s.Store.SettleDispatch(ctx, keep.Settler{Node: "next"}, in, runner.Continuation(runner.Result{})))
			j = must(s.Store.Job(ctx, j.ID))
			j.Status, j.OwnerNode, j.LeaseUntil, j.WaitUntil = keep.JobRunning, "next", now.Add(time.Hour), time.Time{}
			j = must(s.Store.UpdateJob(ctx, j))
			if cut == "before request" {
				settle(t, s, j, s.NewPass().Run(ctx, j))
				if len(sent) != 1 || sent[0] != "r001" {
					t.Fatal(sent)
				}
				return
			}
			if !out.Adopt {
				t.Fatal(out)
			}
			s.InstallID = "next"
			s.Claim = func(_ context.Context, id, install, _, _, _ string) (debrid.KeepClaim, bool, error) {
				if install != "local" {
					t.Fatal(install)
				}
				return debrid.KeepClaim{ClaimID: id, InstallID: install, ItemID: "item", State: "acked", Lane: "keep-add", Origin: "created", Proof: "strong"}, true, nil
			}
			a := inventories(ctx)[0]
			a.Items = map[string][]debrid.KeepItem{rankedHash(0): {{ID: "item"}}}
			s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
			r = s.NewPass().Run(ctx, j)
			if r.Settle == nil || r.Settle.Reading.State != keep.ReadAdoption {
				t.Fatal(r)
			}
			got := settle(t, s, j, r)
			b := must(s.Store.Bindings(ctx, j.KeepID))[0]
			if len(sent) != 1 || got.Adds != 1 || got.Status != keep.JobDone || must(s.Store.AllRoutes(ctx, b.HoldID))[0].Origin != keep.OriginAdded {
				t.Fatal(got, sent)
			}
		})
	}
}

func TestExecuteSiblings(t *testing.T) {
	for _, mode := range []string{"same pass", "restart", "open", "removing", "read error"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			sibling := episode
			sibling.Key, sibling.Episode = core.EpisodeKey(2, 1, 3), 3
			k := must(s.Store.Add(ctx, keep.Keep{TitleKey: sibling.Key, Profile: "HD"}, keep.Reason{Reason: "owner"}))
			second := leaseJob(t, s, must(s.Store.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd})))
			s.Title = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
				if key == sibling.Key {
					return &sibling, nil
				}
				return &episode, nil
			}
			s.Search = func(_ context.Context, title *core.Title, _ string) ([]core.Release, error) {
				r := pack
				r.Target = &core.ReleaseTarget{Season: 1, Episode: title.Episode, PackID: "parent"}
				return []core.Release{r}, nil
			}
			a := s.Inventories(ctx)[0]
			const other = "Signal.S01E03.mkv"
			a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
				return []debrid.KeepFile{file(member), file(other)}, nil
			}
			sent := 0
			a.Refresh = func(ctx context.Context) debrid.KeepInventory { return s.Inventories(ctx)[0] }
			s.Inventories = func(context.Context) []debrid.KeepInventory {
				if sent != 0 && mode != "open" {
					a.Items = map[string][]debrid.KeepItem{fixtureHash: {{ID: "item"}}}
				}
				return []debrid.KeepInventory{a}
			}
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				if err := authorize(ctx, id, q); err != nil {
					return debrid.KeepReceipt{}, err
				}
				sent++
				if mode == "open" {
					return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepUncertain}, nil
				}
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepReady, ItemID: "item", Origin: "created", Proof: "strong", ClaimID: "claim"}, nil
			}
			checks := 0
			s.RemovalStarted = func(context.Context, string, string, string) (bool, error) {
				checks++
				if checks > 1 && mode == "read error" {
					return false, debrid.ErrListIncomplete
				}
				return checks > 1 && mode == "removing", nil
			}
			step := s.NewPass()
			got := settle(t, s, j, step.Run(ctx, j))
			if mode == "restart" {
				step = s.NewPass()
			}
			r := step.Run(ctx, second)
			if r.Release != nil {
				defer r.Release()
			}
			if sent != 1 {
				t.Fatal(sent)
			}
			switch mode {
			case "open":
				if !errors.Is(r.Err, keep.ErrDispatchOpen) {
					t.Fatal(r)
				}
			case "removing", "read error":
				if checks != 2 || r.Err == nil || r.Publish != nil || r.Settle != nil {
					t.Fatal(r)
				}
			default:
				if got.Adds != 1 || checks != 2 || r.Publish == nil {
					t.Fatal(got, r)
				}
				check(t, r.Publish(ctx, s.Store, second))
				b := must(s.Store.Bindings(ctx, k.ID))[0]
				if b.FilePath != other || must(s.Store.Job(ctx, second.ID)).Adds != 0 || must(s.Store.AllRoutes(ctx, b.HoldID))[0].Origin != keep.OriginMatched {
					t.Fatal(b)
				}
			}
		})
	}
}

func TestExecuteSelectionLease(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		check(t, authorize(ctx, id, q))
		j = must(s.Store.UpdateJob(ctx, j))
		sel := debrid.KeepSelection{ItemID: "item", FileIDs: []string{"1"}}
		check(t, q.AuthorizeSelect(ctx, sel))
		k := must(s.Store.Get(ctx, j.KeepID))
		k.Profile = "other"
		must(s.Store.Update(ctx, k))
		if !errors.Is(q.AuthorizeSelect(ctx, sel), keep.ErrStale) {
			t.Fatal("selected after settings changed")
		}
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepInterrupted, ItemID: "item"}, nil
	}
	r := s.NewPass().Run(ctx, j)
	if r.Settle == nil || must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))[0].SelectCount != 1 {
		t.Fatal(r)
	}
}

func TestExecuteAdoption(t *testing.T) {
	for _, name := range []string{"duplicate", "substitute", "credentials", "credentials changed before commit", "private before commit", "removal", "unreadable claim", "missing claim", "pending", "no item"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			a := s.Inventories(ctx)[0]
			currentAccount := true
			a.Current = func() bool { return currentAccount }
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				check(t, authorize(ctx, id, q))
				if name == "no item" {
					return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepUncertain}, nil
				}
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepPending, ItemID: "item"}, nil
			}
			j = leaseJob(t, s, settle(t, s, j, s.NewPass().Run(ctx, j)))
			s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
				t.Fatal("second add")
				return debrid.KeepReceipt{}, nil
			}
			s.Claim = func(context.Context, string, string, string, string, string) (debrid.KeepClaim, bool, error) {
				if name == "unreadable claim" {
					return debrid.KeepClaim{}, false, debrid.ErrListIncomplete
				}
				return debrid.KeepClaim{}, false, nil
			}
			a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
				return []debrid.KeepFile{file(member)}, nil
			}
			items := []debrid.KeepItem{{ID: "item"}}
			switch name {
			case "pending":
				items = nil
			case "duplicate":
				items = append([]debrid.KeepItem{{ID: "other"}}, items...)
			case "substitute":
				items[0].ID = "other"
			case "credentials":
				a.CredentialFP = "changed"
			case "removal":
				s.RemovalStarted = func(context.Context, string, string, string) (bool, error) { return true, nil }
			}
			a.Items = map[string][]debrid.KeepItem{rankedHash(0): items}
			s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
			r := s.NewPass().Run(ctx, j)
			if name == "credentials changed before commit" || name == "private before commit" {
				if r.Settle == nil || r.Settle.Publication == nil {
					t.Fatalf("no settlement to fence: %+v", r)
				}
				defer r.Release()
				if name == "private before commit" {
					core.NotePrivateHashes(ctx, []string{rankedHash(0)})
					t.Cleanup(core.ForgetPrivateHashes)
				} else {
					currentAccount = false
				}
				_, err := s.Store.SettleDispatch(ctx, keep.Settler{Node: j.OwnerNode, Owner: j}, *r.Settle, runner.Continuation(r))
				if !errors.Is(err, keep.ErrStale) || len(must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))) != 1 ||
					must(s.Store.Bindings(ctx, j.KeepID))[0].HoldID != 0 {
					t.Fatalf("stale settlement changed the dispatch or bound the item: %v", err)
				}
				return
			}
			if name == "duplicate" || name == "missing claim" {
				got := settle(t, s, j, r)
				b := must(s.Store.Bindings(ctx, j.KeepID))[0]
				route := must(s.Store.AllRoutes(ctx, b.HoldID))[0]
				if got.Adds != 1 || route.ItemID != "item" || route.Origin != keep.OriginMatched {
					t.Fatal(got, route)
				}
				return
			}
			if r.Release != nil {
				defer r.Release()
			}
			if r.Settle != nil || r.Publish != nil || r.Err == nil && r.Verdict != runner.Downloading {
				t.Fatal(r)
			}
		})
	}
}

func TestExecuteAdoptionRestoresPersistedPrivacy(t *testing.T) {
	ctx := t.Context()
	t.Cleanup(core.ForgetPrivateHashes)
	core.ForgetPrivateHashes()
	s, j := execution(t)
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
		rows := rankedRows(1)
		rows[0].Private = true
		return rows, nil
	}
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		check(t, authorize(ctx, id, q))
		return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepPending, ItemID: "item"}, nil
	}
	j = leaseJob(t, s, settle(t, s, j, s.NewPass().Run(ctx, j)))
	row := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))[0]
	if !row.Private {
		t.Fatal("private dispatch was not persisted")
	}
	core.ForgetPrivateHashes()
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return rankedRows(1), nil }
	a := s.Inventories(ctx)[0]
	a.Items = map[string][]debrid.KeepItem{row.ContentKey: {{ID: "item"}}}
	s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
	r := s.NewPass().Run(ctx, j)
	if r.Settle == nil || r.Settle.Publication == nil {
		t.Fatalf("no private adoption prepared: %+v", r)
	}
	entry := must(s.Vault.Entry(ctx, vault.Key(r.Settle.Publication.Hold.VaultKey)))
	if !entry.Private {
		t.Fatalf("public twin replaced the durable private classification: %+v", entry)
	}
	settle(t, s, j, r)
}

func TestExecuteDownloadRevoked(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	allowed := true
	s.Download = func() bool { return allowed }
	s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		if !q.Download {
			t.Fatal("expected an uncached request")
		}
		allowed = false
		return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, authorize(ctx, id, q)
	}
	r := s.NewPass().Run(ctx, j)
	rows := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))
	if allowed || !errors.Is(r.Err, keep.ErrStale) || r.Verdict != runner.Retry || len(rows) != 0 || r.Settle != nil {
		t.Fatal(r, rows)
	}
}

func TestExecuteFreshChoice(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	s.Download = func() bool { return true }
	calls := 0
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
		rows := rankedRows(2)
		rows[1].Private = true
		return rows[calls:], nil
	}
	s.Add = func(_ context.Context, _ string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
		if q.Download != (calls == 0) || q.Release.ID != rankedRows(2)[calls].ID {
			t.Fatal(q)
		}
		calls++
		return debrid.KeepReceipt{Outcome: debrid.KeepUnsent}, debrid.ErrKeepAddsOff
	}
	step := s.NewPass()
	for range 2 {
		if r := step.Run(ctx, j); r.Verdict != runner.AwaitingAdd {
			t.Fatal(r)
		}
	}
	if calls != 2 {
		t.Fatal(calls)
	}
}

func TestExecuteAdmission(t *testing.T) {
	for _, name := range []string{"marked", "no hash", "budget", "no claim reader", "no protection", "no files", "read only", "expiry unsent", "expiry rejected", "expiry failed"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			a := s.Inventories(ctx)[0]
			calls := 0
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				calls++
				if name == "marked" {
					return debrid.KeepReceipt{}, debrid.ErrAddRefused
				}
				return debrid.KeepReceipt{}, nil
			}
			switch name {
			case "marked":
				for range 256 {
					j.Attempts = append(j.Attempts, keep.Attempt{ReleaseID: "other", Outcome: "not-held"})
				}
				j = must(s.Store.UpdateJob(ctx, j))
			case "no hash":
				s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
					rs := rankedRows(1)
					rs[0].InfoHash = ""
					return rs, nil
				}
			case "budget":
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
				defer cancel()
			case "no claim reader":
				s.Claim = nil
			case "no protection":
				s.RemovalStarted = nil
			case "no files":
				a.Files = nil
			case "read only":
				s.Add = nil
				a.Items = map[string][]debrid.KeepItem{rankedHash(0): {{ID: "item"}}}
				s.RemovalStarted = func(context.Context, string, string, string) (bool, error) { return true, nil }
			case "expiry unsent", "expiry rejected", "expiry failed":
				var cancel context.CancelFunc
				ctx, cancel = context.WithCancel(ctx)
				defer cancel()
				s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
					check(t, authorize(ctx, id, q))
					cancel()
					return debrid.KeepReceipt{Sent: name != "expiry unsent", Outcome: map[string]debrid.KeepOutcome{"expiry unsent": debrid.KeepUnsent, "expiry rejected": debrid.KeepRejected, "expiry failed": debrid.KeepFailed}[name]}, context.DeadlineExceeded
				}
			}
			s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
			r := s.NewPass().Run(ctx, j)
			switch name {
			case "marked":
				next := must(runner.Continuation(r)(j, keep.Settled{Current: true, Decision: keep.DispatchDecision{Action: keep.DispatchRelease}}, executionTime))
				next.OwnerNode = j.OwnerNode
				got := must(s.Store.UpdateJob(ctx, next))
				if calls != 1 || got.Adds != 0 || !terminal(got)["r000"] || got.WaitUntil.After(executionTime) {
					t.Fatalf("calls %d, adds %d, spent %v, wait %v", calls, got.Adds, terminal(got), got.WaitUntil)
				}
			case "no hash":
				if r.Verdict != runner.AwaitingAdd || calls != 0 {
					t.Fatal(r, calls)
				}
			case "expiry unsent", "expiry rejected", "expiry failed":
				got := settle(t, s, j, r)
				if (got.Adds == 0) != (name == "expiry unsent") || len(must(s.Store.TitleDispatches(t.Context(), j.KeepID, j.TitleKey))) != 0 {
					t.Fatal(got)
				}
			default:
				if r.Release != nil {
					defer r.Release()
				}
				if calls != 0 || r.Publish != nil || r.Err == nil {
					t.Fatal(calls, r)
				}
			}
		})
	}
}

func TestExecuteRefresh(t *testing.T) {
	ctx := t.Context()
	s, j := execution(t)
	var listed, refreshed, details [3]int
	s.Inventories = func(context.Context) []debrid.KeepInventory {
		var out []debrid.KeepInventory
		for i, id := range []string{"one", "alias", "other"} {
			listed[i]++
			a := debrid.KeepInventory{ProviderID: id, Kind: "realdebrid", CredentialFP: id, Fingerprint: "shared", Items: map[string][]debrid.KeepItem{rankedHash(0): {{ID: "existing"}}}}
			if i == 2 {
				a.Fingerprint = "other"
			}
			a.Files = func(context.Context, string, string) ([]debrid.KeepFile, error) {
				details[i]++
				return []debrid.KeepFile{file("wrong.mkv")}, nil
			}
			a.Refresh = func(context.Context) debrid.KeepInventory { refreshed[i]++; return a }
			out = append(out, a)
		}
		return out
	}
	s.Add = func(context.Context, string, debrid.KeepAdd) (debrid.KeepReceipt, error) {
		return debrid.KeepReceipt{Sent: true}, nil
	}
	step := s.NewPass()
	for range 2 {
		step.Run(ctx, j)
	}
	if listed != [3]int{1, 1, 1} || refreshed != [3]int{1, 1, 0} || details != [3]int{2, 2, 1} {
		t.Fatal(listed, refreshed, details)
	}
}

func TestExecuteResume(t *testing.T) {
	for _, name := range []string{"own", "retry", "foreign", "spent", "ambiguous"} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			s, j := execution(t)
			if name == "retry" {
				j = leaseJob(t, s, must(s.Store.SupersedeJob(ctx, j, keep.JobRetry)))
			}
			s.Add = func(ctx context.Context, id string, q debrid.KeepAdd) (debrid.KeepReceipt, error) {
				check(t, authorize(ctx, id, q))
				check(t, q.AuthorizeSelect(ctx, debrid.KeepSelection{ItemID: "item", FileIDs: []string{"old"}}))
				return debrid.KeepReceipt{Sent: true, Outcome: debrid.KeepInterrupted, ItemID: "item", ClaimID: "claim", Origin: "created", Proof: "strong"}, nil
			}
			j = settle(t, s, j, s.NewPass().Run(ctx, j))
			row := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))[0]
			s.ResumeSelection = func(context.Context, string, debrid.KeepResume) error {
				t.Fatal("resumed before reconciliation")
				return nil
			}
			j = leaseJob(t, s, j)
			_ = s.NewPass().Run(ctx, j)
			must(s.Store.Requeue(ctx, j.OwnerNode))
			j = must(s.Store.Job(ctx, j.ID))
			readyAt := row.ReadAt
			s.Store.SetDatabaseClock(func(context.Context) (time.Time, error) { return readyAt, nil })
			if name == "spent" {
				must(s.Store.BindSelection(ctx, row.ID, "item", []string{"old"}))
			} else {
				in := keep.Settlement{DispatchID: row.ID, CanResume: true,
					Reading: keep.Reading{State: keep.ReadLookup, At: readyAt, Item: keep.ItemSelect, ItemID: "item"},
					Claim: keep.Claim{State: keep.ClaimAcked, Origin: keep.ClaimOriginCreated, Proof: keep.ClaimProofStrong,
						KeepLane: true, ClaimID: row.ClaimID, InstallID: row.InstallID, ItemID: row.ItemID}}
				out := must(s.Store.SettleDispatch(ctx, keep.Settler{Node: "node"}, in, runner.Continuation(runner.Result{})))
				j = must(s.Store.Job(ctx, j.ID))
				if out.Decision.Action != keep.DispatchResume || j.Status == keep.JobParked && j.WaitUntil.After(readyAt) || j.RetryAt.After(readyAt) {
					t.Fatalf("selection was not handed off: %+v, %+v", out, j)
				}
			}
			j = leaseJob(t, s, j)
			if name == "foreign" {
				s.InstallID = "other"
			}
			a := s.Inventories(ctx)[0]
			a.Items = map[string][]debrid.KeepItem{row.ContentKey: {{ID: "item", Pending: true}}}
			s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{a} }
			called := false
			s.ResumeSelection = func(ctx context.Context, id string, q debrid.KeepResume) error {
				called = true
				if id != row.ProviderID || q.ItemID != row.ItemID || q.ClaimID != row.ClaimID || q.SelectCount != 1 || q.Release.Target == nil || q.Release.Target.Episode != 2 || q.Release.InfoHash != row.ContentKey || q.CredentialFP != row.CredentialFP {
					t.Fatal(q)
				}
				err := q.AuthorizeSelect(ctx, debrid.KeepSelection{ItemID: "item", FileIDs: []string{"new"}})
				if err == nil && name == "ambiguous" {
					*q.Sent = true
					return errors.Join(debrid.ErrTransport, &core.SourceCooldownError{Until: readyAt.Add(time.Hour)})
				}
				return err
			}
			r := s.NewPass().Run(ctx, j)
			d := must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))[0]
			if name == "ambiguous" {
				if !called || r.Settle == nil || d.State != keep.DispatchSelecting || !d.ReadAt.After(readyAt.Add(keep.DispatchReadAfter)) {
					t.Fatalf("ambiguous selection did not leave a recovery record: %+v, %+v", r, d)
				}
				j = settle(t, s, j, r)
				d = must(s.Store.TitleDispatches(ctx, j.KeepID, j.TitleKey))[0]
				if !d.ReadAt.Equal(readyAt.Add(time.Hour)) || j.WaitUntil.Before(d.ReadAt) {
					t.Fatalf("provider retry floor lost: %+v, %+v", d, j)
				}
				return
			}
			if called != (name == "own" || name == "retry") || r.Settle != nil || name == "foreign" && r.Verdict != runner.Unverified ||
				name != "foreign" && r.Verdict != runner.Downloading || called && (d.SelectCount != 2 || d.Selected[0] != "new") {
				t.Fatalf("called %v, result %+v, row %+v", called, r, d)
			}
		})
	}
}

func TestResumeWait(t *testing.T) {
	for _, name := range []string{"unsupported", "off", "malformed", "cooldown", "transport", "sent", "refused after send"} {
		t.Run(name, func(t *testing.T) {
			s, j := execution(t)
			p := s.newPass()
			a := s.Inventories(t.Context())[0]
			a.Refresh = func(context.Context) debrid.KeepInventory { return a }
			other := a
			other.Fingerprint = "other"
			p.loaded = true
			p.accounts = []debrid.KeepInventory{a, other}
			d := keep.Dispatch{ID: "dispatch", ProviderKind: a.Kind, ProviderID: a.ProviderID, AccountFP: a.Fingerprint, InstallID: s.InstallID, ItemID: "item"}
			if name == "unsupported" {
				d.ProviderKind = "torbox"
			}
			if name == "malformed" {
				d.Target = "{"
			}
			until := executionTime.Add(time.Hour)
			p.ResumeSelection = func(_ context.Context, _ string, q debrid.KeepResume) error {
				*q.Sent = name == "sent" || name == "refused after send"
				switch name {
				case "off":
					return debrid.ErrKeepAddsOff
				case "cooldown":
					return &core.SourceCooldownError{Until: until}
				case "transport":
					return debrid.ErrTransport
				case "sent":
					return nil
				case "refused after send":
					return debrid.ErrBlockedFile
				}
				t.Fatal("unexpected selection")
				return nil
			}
			r := p.resume(t.Context(), j, d)
			if !p.loaded || p.reload["other"] || p.reload[a.Fingerprint] != (name == "sent" || name == "refused after send") {
				t.Errorf("inventory reset: %v %v", p.loaded, p.reload)
			}
			switch name {
			case "sent":
				if r.Verdict != runner.Downloading {
					t.Fatal(r)
				}
			case "malformed":
				if !runner.IsPermanent(r.Err) {
					t.Fatal(r)
				}
			case "transport", "cooldown":
				if r.Verdict != runner.Retry || r.Err == nil || name == "cooldown" && !core.SourceRetryAt(r.Err).Equal(until) {
					t.Fatal(r)
				}
			default:
				if r.Verdict != runner.Unverified {
					t.Fatal(r)
				}
			}
		})
	}
}

func TestResumeTransportReportedOnEntry(t *testing.T) {
	s, j := execution(t)
	p := s.newPass()
	p.ResumeSelection = func(context.Context, string, debrid.KeepResume) error {
		return errors.Join(debrid.ErrTransport, errors.New("private detail"))
	}
	d := keep.Dispatch{ID: "dispatch", ProviderKind: "realdebrid", InstallID: s.InstallID}
	var log bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(old)
	j.WaitingSince = executionTime
	for _, outcome := range []keep.JobOutcome{keep.JobDownloading, keep.JobWaiting} {
		j.Outcome = outcome
		if r := p.resume(t.Context(), j, d); r.Verdict != runner.Retry || !errors.Is(r.Err, debrid.ErrTransport) {
			t.Fatal(r)
		}
		if bytes.Count(log.Bytes(), []byte("provider transport failure")) != 1 || bytes.Contains(log.Bytes(), []byte("private detail")) {
			t.Fatalf("previous outcome %s: %s", outcome, log.String())
		}
	}
}
