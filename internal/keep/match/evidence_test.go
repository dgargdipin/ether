package match

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/vault"
)

func TestChooseNumbering(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target *core.ReleaseTarget
		want   string
	}{
		{"absolute", &core.ReleaseTarget{Season: 18, Episode: 749, AbsoluteEpisode: 749}, "[Group] One Piece - 749 (1080p).mkv"},
		{"catalogue", nil, "[Group] One Piece - 749 (1080p).mkv"},
		{"scene", &core.ReleaseTarget{Season: 1, Episode: 750, Aliases: []core.EpisodeNumber{{Season: 18, Episode: 4}}}, "One.Piece.S18E04.1080p.WEB-DL.mkv"},
		{"cour", &core.ReleaseTarget{Season: 1, Episode: 13, Cour: 2, CourEpisode: 1}, "[SubsPlease] Eighty-Six S01 Part 2 - 01 (1080p).mkv"},
		{"daily", &core.ReleaseTarget{Season: 3, Episode: 2, AirDate: "2026-05-22"}, "Daily.Show.2026.05.22.1080p.mkv"},
		{"special", &core.ReleaseTarget{Season: 0, Episode: 5, AddonSpecialEpisode: 9, EpisodeTitle: "The Path of the Ball", ShowTitles: []string{"Haikyu!!"}}, "Haikyu!!.S00E09.The.Path.of.the.Ball.1080p.mkv"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			title := core.Title{Type: core.TypeEpisode, Season: 18, Episode: 749, AbsoluteEpisode: 749}
			if tc.target != nil {
				title.Season, title.Episode, title.AbsoluteEpisode = tc.target.Season, tc.target.Episode, tc.target.AbsoluteEpisode
			}
			fs := []debrid.KeepFile{file("[Group] One Piece - 748 (1080p).mkv"), file(tc.want), file("[Group] One Piece - 750 (1080p).mkv")}
			got, _, ok := choose(&title, core.Release{Target: tc.target}, fs)
			if !ok || got.Path != tc.want {
				t.Fatal(got, ok)
			}
		})
	}
}

func TestPickedDetailContinuation(t *testing.T) {
	s, j := fixture(t)
	j = leaseJob(t, s, j)
	ctx := t.Context()
	j.ResumeRelease = Resume{Version: 1, Source: pack.IndexerID, Release: pack.ID}.encode()
	j.Reason = keep.ReasonPicked
	var items []debrid.KeepItem
	for n := range maxDetails + 1 {
		items = append(items, debrid.KeepItem{ID: fmt.Sprint(n)})
	}
	s.Inventories = func(context.Context) []debrid.KeepInventory {
		return []debrid.KeepInventory{{ProviderID: "p", CredentialFP: "cred", Fingerprint: "f", Items: map[string][]debrid.KeepItem{fixtureHash: items}, Files: func(_ context.Context, _, id string) ([]debrid.KeepFile, error) {
			if id == fmt.Sprint(maxDetails) {
				return []debrid.KeepFile{file(member)}, nil
			}
			return []debrid.KeepFile{file("wrong.mkv")}, nil
		}}}
	}
	first := s.NewPass().Run(ctx, j)
	if first.Verdict != runner.Retry || first.ResumeRelease == "" {
		t.Fatal(first)
	}
	j.ResumeRelease = first.ResumeRelease
	second := s.NewPass().Run(ctx, j)
	if second.Verdict != runner.Matched {
		t.Fatalf("did not advance: %+v", second)
	}
	defer second.Release()
	check(t, second.Publish(ctx, s.Store, j))
	if must(s.Store.Bindings(ctx, j.KeepID))[0].BoundBy != keep.BoundByPick {
		t.Fatal("lost pick")
	}
}

func TestEarlierInventoryChanged(t *testing.T) {
	for _, change := range []string{"rotation", "new item", "pending"} {
		t.Run(change, func(t *testing.T) {
			s, j := fixture(t)
			j = leaseJob(t, s, j)
			ctx := t.Context()
			first := pack
			first.ID = "first"
			first.InfoHash = "1111111111111111111111111111111111111111"
			s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
				return []core.Release{first, pack}, nil
			}
			inv := debrid.KeepInventory{ProviderID: "p", CredentialFP: "cred", Fingerprint: "a", Items: map[string][]debrid.KeepItem{}, Files: func(_ context.Context, h, id string) ([]debrid.KeepFile, error) {
				if h == first.InfoHash {
					return []debrid.KeepFile{file(member)}, nil
				}
				return []debrid.KeepFile{file("wrong.mkv")}, nil
			}}
			for i := range maxDetails + 1 {
				inv.Items[fixtureHash] = append(inv.Items[fixtureHash], debrid.KeepItem{ID: fmt.Sprint(i)})
			}
			s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{inv} }
			got := s.NewPass().Run(ctx, j)
			if got.Verdict != runner.Retry {
				t.Fatal(got)
			}
			j.ResumeRelease = got.ResumeRelease
			if change == "rotation" {
				inv.Fingerprint = "b"
			}
			inv.Items[first.InfoHash] = []debrid.KeepItem{{ID: "now", Pending: change == "pending"}}
			got = s.NewPass().Run(ctx, j)
			if got.Verdict == runner.Retry && got.ResumeRelease != j.ResumeRelease {
				j.ResumeRelease = got.ResumeRelease
				got = s.NewPass().Run(ctx, j)
			}
			if got.Release != nil {
				defer got.Release()
			}
			if change == "pending" {
				if got.Verdict == runner.AwaitingAdd {
					t.Fatal("ignored pending earlier item")
				}
				return
			}
			if got.Verdict != runner.Matched {
				t.Fatal("skipped earlier candidate", got.Verdict)
			}
		})
	}
}

const packNZB = `<nzb><file subject="Signal.S01.mkv" poster="A"><groups><group>test</group></groups><segments><segment bytes="512" number="1">aa@a</segment></segments></file></nzb>`

func TestExcludedNZB(t *testing.T) {
	for _, private := range []bool{false, true} {
		s, j := fixture(t)
		k := must(s.Vault.Put(t.Context(), vault.PutRequest{Release: core.Release{ID: "parent", IndexerID: "idx"}, NZB: []byte(packNZB), Private: private}))
		if !private {
			check(t, s.Vault.MarkHealth(t.Context(), k, vault.HealthDead))
		}
		s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
			r := pack
			r.Protocol = ""
			r.InfoHash = ""
			return []core.Release{r}, nil
		}
		got := s.NewPass().Run(t.Context(), j)
		if got.Verdict != runner.AwaitingAdd || got.Attempts[0].Outcome != "not-held" {
			t.Errorf("private=%v: %+v", private, got)
		}
	}
}

func TestUsenetPackRoutes(t *testing.T) {
	s, j := fixture(t)
	ctx := t.Context()
	k := must(s.Vault.Put(ctx, vault.PutRequest{Release: core.Release{ID: "parent", IndexerID: "idx"}, NZB: []byte(packNZB)}))
	check(t, s.Vault.SetLayout(ctx, k, vault.Layout{Members: []vault.Member{{Name: member, Size: 1 << 30}, {Name: "Signal.S01E03.mkv", Size: 1 << 30}}}))
	s.UsenetFingerprint = "server"
	now := must(s.Store.DatabaseTime(ctx))
	s.MemberHealth = func(context.Context, vault.Key, vault.Member) (vault.Health, time.Time) { return vault.HealthOK, now }
	other := must(s.Store.Add(ctx, keep.Keep{TitleKey: core.EpisodeKey(2, 1, 3), Profile: "HD"}, keep.Reason{Reason: "owner"}))
	for n, job := range []keep.Job{j, must(s.Store.AddJob(ctx, keep.Job{KeepID: other.ID, Kind: keep.JobAdd}))} {
		title := episode
		title.Key = job.TitleKey
		title.Episode = n + 2
		s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &title, nil }
		s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
			return []core.Release{{ID: fmt.Sprint(n), IndexerID: "idx", Target: &core.ReleaseTarget{Season: 1, Episode: n + 2, PackID: "parent"}}}, nil
		}
		r := s.NewPass().Run(ctx, job)
		if r.Verdict != runner.Matched {
			t.Fatal(r)
		}
		defer r.Release()
		check(t, r.Publish(ctx, s.Store, job))
		for _, b := range must(s.Store.Bindings(ctx, job.KeepID)) {
			if h := must(s.Store.Hold(ctx, b.HoldID)); h.Protocol != "usenet" {
				t.Fatalf("pack member stored as protocol %q", h.Protocol)
			}
		}
	}
	page := must(s.Store.Page(ctx, 0, 2, keep.Evidence{Accounts: map[string]string{"usenet": "server"}, Payload: func(keep.Hold, keep.Binding) bool { return true }}))
	if page.Counts[keep.State{Kind: keep.Ready}] != 2 {
		t.Fatal("member coverage overwritten", page.Counts)
	}
}

// There is no interrupted item at a candidate-page boundary. The prefix
// must still detect that an earlier account changed and now has a copy.
func TestRotatedEarlierPage(t *testing.T) {
	s, j := fixture(t)
	j = leaseJob(t, s, j)
	ctx := t.Context()
	rows := make([]core.Release, maxCandidates+1)
	for i := range rows {
		rows[i] = pack
		rows[i].ID = fmt.Sprint(i)
		rows[i].InfoHash = fmt.Sprintf("%040x", i+1)
	}
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return rows, nil }
	inv := debrid.KeepInventory{ProviderID: "p", CredentialFP: "cred", Fingerprint: "old", Items: map[string][]debrid.KeepItem{}, Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
		return []debrid.KeepFile{file(member)}, nil
	}}
	s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{inv} }
	first := s.NewPass().Run(ctx, j)
	if first.Verdict != runner.Retry {
		t.Fatal(first)
	}
	inv.Fingerprint = "new"
	inv.Items[rows[0].InfoHash] = []debrid.KeepItem{{ID: "now"}}
	j.ResumeRelease = first.ResumeRelease
	next := s.NewPass().Run(ctx, j)
	if next.Verdict == runner.Retry {
		j.ResumeRelease = next.ResumeRelease
		next = s.NewPass().Run(ctx, j)
	}
	if next.Verdict != runner.Matched {
		t.Fatal("rotated account skipped", next.Verdict)
	}
	next.Release()
}

func TestUnverifiedMemberWaits(t *testing.T) {
	s, j := fixture(t)
	ctx := t.Context()
	k := must(s.Vault.Put(ctx, vault.PutRequest{Release: core.Release{ID: "parent", IndexerID: "idx"}, NZB: []byte(packNZB)}))
	check(t, s.Vault.SetLayout(ctx, k, vault.Layout{Members: []vault.Member{{Name: member, Size: 1 << 30}}}))
	check(t, s.Vault.MarkHealth(ctx, k, vault.HealthOK))
	s.UsenetFingerprint = "server"
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
		return []core.Release{{ID: "parent", IndexerID: "idx"}}, nil
	}
	r := s.NewPass().Run(ctx, j)
	if r.Verdict != runner.Unverified || r.Publish != nil || r.Attempts[0].Outcome != "health-unverified" {
		t.Fatal(r)
	}
}

// Vault layouts store the first number parsed from the member name. It can
// differ from the catalogue episode in a scene-numbered pack.
func TestUsenetSceneAlias(t *testing.T) {
	s, j := fixture(t)
	ctx := t.Context()
	k := must(s.Vault.Put(ctx, vault.PutRequest{Release: core.Release{ID: "parent", IndexerID: "idx"}, NZB: []byte(packNZB)}))
	check(t, s.Vault.SetLayout(ctx, k, vault.Layout{Members: []vault.Member{{Name: "Signal.S02E04.mkv", Season: 2, Episode: 4, Size: 1 << 30}}}))
	s.UsenetFingerprint = "server"
	at := must(s.Store.DatabaseTime(ctx))
	s.MemberHealth = func(context.Context, vault.Key, vault.Member) (vault.Health, time.Time) { return vault.HealthOK, at }
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
		target := &core.ReleaseTarget{Season: 1, Episode: 2, Aliases: []core.EpisodeNumber{{Season: 2, Episode: 4}}, PackID: "parent"}
		return []core.Release{{ID: "episode", IndexerID: "idx", Target: target}}, nil
	}
	r := s.NewPass().Run(ctx, j)
	if r.Verdict != runner.Matched {
		t.Fatal("parsed member number overrode verified alias", r)
	}
	r.Release()
}

func TestNoListedAccountsWaitsForAdd(t *testing.T) {
	s, j := fixture(t)
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
		rows := make([]core.Release, 81)
		for i := range rows {
			rows[i] = pack
			rows[i].ID = fmt.Sprint(i)
			rows[i].InfoHash = fmt.Sprintf("%040x", i+1)
		}
		return rows, nil
	}
	r := s.NewPass().Run(t.Context(), j)
	best := Resume{Version: 1, Source: pack.IndexerID, Release: "0"}
	if r.Verdict != runner.AwaitingAdd || r.ResumeRelease != best.encode() {
		t.Fatalf("got %v with resume %q", r.Verdict, r.ResumeRelease)
	}
}

func TestBareEpisodeProof(t *testing.T) {
	for _, tc := range []struct {
		release, path string
		want          bool
	}{
		{"Signal.Complete.Series", "E02.mkv", false},
		{"Signal.S01", "Signal.S01-S02/E02.mkv", false},
		{"Signal.S01", "Signal.S01-S02\\E02.mkv", false},
		{"Signal.S02", "E02.mkv", false},
		{"Signal.Complete.Series", "Signal.S01\\E02.mkv", true},
		{"Signal.S01", "E02.mkv", true},
		{"Signal.Complete.Series", "Signal.S01E02.mkv", true},
	} {
		r := pack
		r.Name = tc.release
		_, _, ok := choose(&episode, r, []debrid.KeepFile{file(tc.path)})
		if ok != tc.want {
			t.Errorf("%s / %s: got %v want %v", tc.release, tc.path, ok, tc.want)
		}
	}
}
