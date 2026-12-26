package match

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/cluster"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/keep"
	"github.com/braedonsaunders/ether/internal/keep/runner"
	"github.com/braedonsaunders/ether/internal/lane"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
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

const fixtureHash = "0123456789abcdef0123456789abcdef01234567"
const member = "Signal.S01E02.mkv"

var episode = core.Title{Key: core.EpisodeKey(2, 1, 2), Type: core.TypeEpisode, Season: 1, Episode: 2}
var pack = core.Release{ID: "pack", IndexerID: "idx", InfoHash: fixtureHash, Protocol: core.ProtocolTorrent, Name: "Signal.S01.1080p", Target: &core.ReleaseTarget{Season: 1, Episode: 2, PackID: "parent"}}

func file(name string) debrid.KeepFile {
	return debrid.KeepFile{Path: name, Size: 1 << 30, Selected: true}
}
func TestFileFit(t *testing.T) {
	unselected := file(member)
	unselected.Selected = false
	for _, tc := range []struct {
		name  string
		title core.Title
		files []debrid.KeepFile
		want  string
	}{
		{"movie", core.Title{Type: core.TypeMovie}, []debrid.KeepFile{file("notes.txt"), file("Movie.mkv")}, "Movie.mkv"},
		{"episode", episode, []debrid.KeepFile{file(member)}, member},
		{"pack", episode, []debrid.KeepFile{file("Signal.S01E01.mkv"), file(member)}, member},
		{"wrong season", episode, []debrid.KeepFile{file("Signal.S02E02.mkv")}, ""},
		{"unselected", episode, []debrid.KeepFile{unselected, file("Signal.S01E01.mkv")}, ""},
		{"ambiguous", episode, []debrid.KeepFile{file("unknown.mkv")}, ""},
		{"two versions", episode, []debrid.KeepFile{file("A/" + member), file("B/" + member)}, ""},
		{"single season", episode, []debrid.KeepFile{file("Signal.E02.mkv")}, "Signal.E02.mkv"},
		{"duplicate", episode, []debrid.KeepFile{file(member), file(member)}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			release := core.Release{}
			if tc.title.Type == core.TypeEpisode {
				release = pack
			}
			f, _, ok := choose(&tc.title, release, tc.files)
			if ok != (tc.want != "") || ok && f.Path != tc.want {
				t.Fatal(f, ok)
			}
		})
	}
}

func TestMultiSeasonPack(t *testing.T) {
	r := pack
	r.Name = "Signal.S01-S02.1080p"
	for _, season := range []int{1, 2} {
		title := episode
		title.Season = season
		r.Target = &core.ReleaseTarget{Season: season, Episode: 2, PackID: "parent"}
		if _, _, ok := choose(&title, r, []debrid.KeepFile{file("Signal.E02.mkv")}); ok {
			t.Errorf("ambiguous E02 matched season %d", season)
		}
	}
}

func noRemoval(context.Context, string, string, string) (bool, error) { return false, nil }

func fixture(t *testing.T) (Sources, keep.Job) {
	ctx := t.Context()
	db := store.OpenTest(t)
	s := keep.NewStore(db, nil)
	v := must(vault.Open(ctx, vault.Options{Dir: t.TempDir(), DB: db}))
	k := must(s.Add(ctx, keep.Keep{TitleKey: episode.Key, Profile: "HD"}, keep.Reason{Reason: "owner", Source: "1"}))
	j := must(s.AddJob(ctx, keep.Job{KeepID: k.ID, Kind: keep.JobAdd}))
	return Sources{RemovalStarted: noRemoval, Store: s, Vault: v, Title: func(context.Context, core.RatingKey) (*core.Title, error) { return &episode, nil },
		Search:      func(context.Context, *core.Title, string) ([]core.Release, error) { return []core.Release{pack}, nil },
		Inventories: func(context.Context) []debrid.KeepInventory { return nil }}, j
}

func TestOverlap(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	s, j := fixture(t)
	show := must(s.Store.Add(ctx, keep.Keep{TitleKey: core.ShowKey(2), Scope: keep.ScopeShow, Profile: "HD"}, keep.Reason{Reason: "owner"}))
	j2 := must(s.Store.AddJob(ctx, keep.Job{KeepID: show.ID, TitleKey: episode.Key, Kind: keep.JobAdd}))
	// The next title ends leadership after both matching transactions.
	must(s.Store.AddJob(ctx, keep.Job{KeepID: show.ID, TitleKey: core.EpisodeKey(2, 1, 3), Kind: keep.JobAdd}))
	searches, lists, reads := 0, 0, 0
	s.Title = func(ctx context.Context, key core.RatingKey) (*core.Title, error) {
		if key != episode.Key {
			stop()
			return nil, context.Canceled
		}
		return &episode, nil
	}
	checkLane := func(ctx context.Context) {
		if lane.Of(ctx).Lane != lane.BackgroundKept {
			t.Error("wrong lane")
		}
	}
	s.Search = func(ctx context.Context, _ *core.Title, profile string) ([]core.Release, error) {
		checkLane(ctx)
		searches++
		if profile != "HD" {
			t.Error(profile)
		}
		return []core.Release{pack}, nil
	}
	s.Inventories = func(ctx context.Context) []debrid.KeepInventory {
		checkLane(ctx)
		lists++
		return []debrid.KeepInventory{{ProviderID: "one", CredentialFP: "cred", Fingerprint: "a", Err: debrid.ErrListIncomplete, Items: map[string][]debrid.KeepItem{fixtureHash: {{ID: "left"}, {ID: "right"}}},
			Files: func(ctx context.Context, h, id string) ([]debrid.KeepFile, error) {
				checkLane(ctx)
				reads++
				return []debrid.KeepFile{file("Signal.S01E01.mkv"), file(member)}, nil
			}}}
	}
	c := cluster.NewSolo(cluster.Local{Roles: config.NodeRoles{config.RoleServer}, Identity: cluster.Identity{NodeID: "node"}}, nil)
	runner.Runner{Store: s.Store, Cluster: c, NewPass: s.LeaderPass}.Run(ctx)
	ctx = t.Context()
	if searches != 1 || lists != 1 || reads != 2 {
		t.Fatal(searches, lists, reads)
	}
	var hold int64
	for _, job := range []keep.Job{j, j2} {
		got := must(s.Store.Job(ctx, job.ID))
		b := must(s.Store.Bindings(ctx, job.KeepID))[0]
		if got.Status != keep.JobDone || got.Adds != 0 || got.Tried != 1 || b.BoundBy != keep.BoundByMatch || b.FilePath != member || hold != 0 && hold != b.HoldID {
			t.Fatal(got, b)
		}
		hold = b.HoldID
	}
	if len(must(s.Store.AllRoutes(ctx, hold))) != 2 {
		t.Fatal("duplicates collapsed")
	}
	rec := must(s.Vault.Get(ctx, vault.TorrentKey(fixtureHash)))
	if len(rec.Torrent.Files) != 2 || rec.Torrent.InfoHash != fixtureHash {
		t.Fatal(rec)
	}
}

func TestNegativeEvidence(t *testing.T) {
	s, j := fixture(t)
	ctx := t.Context()
	for _, tc := range []struct {
		name string
		inv  debrid.KeepInventory
		want runner.Verdict
	}{
		{"busy", debrid.KeepInventory{ProviderID: "p", Err: core.ErrWaitingForSlot}, runner.Retry},
		{"unknown identity", debrid.KeepInventory{ProviderID: "p"}, runner.AccountUnreadable},
		{"truncated", debrid.KeepInventory{ProviderID: "p", Fingerprint: "f", Err: debrid.ErrListIncomplete}, runner.AccountUnreadable},
		{"pending", debrid.KeepInventory{ProviderID: "p", CredentialFP: "cred", Fingerprint: "f", Items: map[string][]debrid.KeepItem{fixtureHash: {{ID: "x", Pending: true}}}}, runner.Downloading},
		{"no match", debrid.KeepInventory{ProviderID: "p", Fingerprint: "f"}, runner.AwaitingAdd},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{tc.inv} }
			r := s.NewPass().Run(ctx, j)
			if r.Verdict != tc.want || r.Publish != nil {
				t.Fatal(r)
			}
			if tc.want == runner.AwaitingAdd {
				var resume Resume
				check(t, json.Unmarshal([]byte(r.ResumeRelease), &resume))
				if resume.Release != "pack" || resume.Source != "idx" {
					t.Fatal(resume)
				}
			}
		})
	}
	s.Title = func(context.Context, core.RatingKey) (*core.Title, error) {
		future := episode
		future.Released = time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC)
		return &future, nil
	}
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { panic("future search") }
	if r := s.NewPass().Run(ctx, j); r.Verdict != runner.Unreleased || r.ReleaseDate.Year() != 2200 {
		t.Fatal(r)
	}
}

func TestIdentityAndBudget(t *testing.T) {
	ctx := t.Context()
	s, j := fixture(t)
	j = leaseJob(t, s, j)
	current := true
	var items []debrid.KeepItem
	for i := range maxDetails + 1 {
		items = append(items, debrid.KeepItem{ID: fmt.Sprint(i)})
	}
	hits := 0
	s.Inventories = func(context.Context) []debrid.KeepInventory {
		return []debrid.KeepInventory{{ProviderID: "p", CredentialFP: "cred", Fingerprint: "fp", Items: map[string][]debrid.KeepItem{fixtureHash: items},
			Current: func() bool { return current }, Files: func(_ context.Context, h, id string) ([]debrid.KeepFile, error) {
				hits++
				if id == fmt.Sprint(maxDetails) {
					return []debrid.KeepFile{file(member)}, nil
				}
				return []debrid.KeepFile{file("Signal.S01E01.mkv")}, nil
			}}}
	}
	r := s.NewPass().Run(ctx, j)
	if r.Verdict != runner.Retry || hits != maxDetails {
		t.Fatal(r, hits)
	}
	j.ResumeRelease = r.ResumeRelease
	step := s.NewPass()
	got := step.Run(ctx, j)
	if got.Verdict != runner.Matched || hits != maxDetails+1 {
		t.Fatal(got, hits)
	}
	defer got.Release()
	current = false
	if step.Run(ctx, j).Verdict != runner.AccountUnreadable {
		t.Fatal("stale account reuse")
	}
	if err := got.Publish(ctx, s.Store, j); !errors.Is(err, keep.ErrStale) {
		t.Fatal(err)
	}
}

func TestUsenetMember(t *testing.T) {
	s, j := fixture(t)
	ctx := t.Context()
	const raw = `<nzb><file subject="Signal.S01E02.mkv" poster="A"><groups><group>test</group></groups><segments><segment bytes="512" number="1">aa@a</segment></segments></file></nzb>`
	k := must(s.Vault.Put(ctx, vault.PutRequest{Release: core.Release{ID: "parent", IndexerID: "idx"}, NZB: []byte(raw)}))
	check(t, s.Vault.SetLayout(ctx, k, vault.Layout{Members: []vault.Member{{Name: member, Size: 1 << 30, Season: 1, Episode: 2}}}))
	check(t, s.Vault.MarkHealth(ctx, k, vault.HealthOK))
	s.UsenetFingerprint = "server"
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
		r := pack
		r.Protocol = ""
		r.InfoHash = ""
		return []core.Release{r}, nil
	}
	now := must(s.Store.DatabaseTime(ctx))
	for _, tc := range []struct {
		health vault.Health
		age    time.Duration
		want   runner.Verdict
	}{
		{vault.HealthUnknown, time.Minute, runner.Unverified}, {vault.HealthOK, time.Hour, runner.Unverified}, {vault.HealthDead, time.Minute, runner.Unverified}, {vault.HealthOK, time.Minute, runner.Matched},
		// The same result must park after an earlier successful binding.
		{vault.HealthOK, time.Hour, runner.Unverified},
	} {
		s.MemberHealth = func(_ context.Context, key vault.Key, m vault.Member) (vault.Health, time.Time) {
			if key != k || m.Name != member {
				t.Fatal("wrong member")
			}
			return tc.health, now.Add(-tc.age)
		}
		r := s.NewPass().Run(ctx, j)
		if r.Verdict != tc.want {
			t.Fatal(tc, r)
		}
		if r.Verdict == runner.Matched {
			defer r.Release()
			check(t, r.Publish(ctx, s.Store, j))
			b := must(s.Store.Bindings(ctx, j.KeepID))[0]
			h := must(s.Store.Hold(ctx, b.HoldID))
			if h.ContentKey != string(k) || !strings.HasPrefix(h.ContentKey, "nzb:") || h.Protocol != "usenet" {
				t.Fatal(h)
			}
		}
	}
}

func TestVaultEvictionAndRecovery(t *testing.T) {
	ctx := t.Context()
	s, j := fixture(t)
	j = leaseJob(t, s, j)
	s.Vault.(vault.Capper).SetCapBytes(1)
	s.Inventories = func(context.Context) []debrid.KeepInventory {
		return []debrid.KeepInventory{{ProviderID: "p", CredentialFP: "cred", Fingerprint: "fp", Items: map[string][]debrid.KeepItem{fixtureHash: {{ID: "a"}}}, Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
			return []debrid.KeepFile{file(member)}, nil
		}}}
	}
	key := vault.TorrentKey(fixtureHash)
	other := func(c string) {
		must(s.Vault.Put(ctx, vault.PutRequest{Torrent: &vault.Torrent{InfoHash: strings.Repeat(c, 40)}}))
	}
	step := s.NewPass()
	r := step.Run(ctx, j)
	if r.Verdict != runner.Matched {
		t.Fatal(r)
	}
	other("a")
	must(s.Vault.Get(ctx, key))
	check(t, r.Publish(ctx, s.Store, j))
	r.Release()
	other("b")
	must(s.Vault.Get(ctx, key))
	b := must(s.Store.Bindings(ctx, j.KeepID))[0]
	check(t, s.Store.Unbind(ctx, b))
	other("c")
	if _, err := s.Vault.Get(ctx, key); !errors.Is(err, vault.ErrNotFound) {
		t.Fatalf("unbound hold retained %v", err)
	}
	if retry := step.Run(ctx, j); retry.Verdict != runner.Retry {
		t.Fatal("published an evicted descriptor")
	}
	recovered := s.NewPass().Run(ctx, j)
	if recovered.Verdict != runner.Matched {
		t.Fatal(recovered)
	}
	recovered.Release()
	must(s.Vault.Get(ctx, key))
}

func TestProfileAndAccountIsolation(t *testing.T) {
	ctx := t.Context()
	s, j := fixture(t)
	j = leaseJob(t, s, j)
	show := must(s.Store.Add(ctx, keep.Keep{TitleKey: core.ShowKey(2), Scope: keep.ScopeShow, Profile: "4K"}, keep.Reason{Reason: "owner"}))
	other := must(s.Store.AddJob(ctx, keep.Job{KeepID: show.ID, TitleKey: j.TitleKey, Kind: keep.JobAdd}))
	s.Search = func(_ context.Context, _ *core.Title, profile string) ([]core.Release, error) {
		if profile == "HD" {
			return []core.Release{pack}, nil
		}
		return nil, nil
	}
	s.Inventories = func(context.Context) []debrid.KeepInventory {
		var out []debrid.KeepInventory
		for _, fp := range []string{"old", "new"} {
			out = append(out, debrid.KeepInventory{ProviderID: "p", CredentialFP: "cred", Fingerprint: fp, Items: map[string][]debrid.KeepItem{fixtureHash: {{ID: "a"}}},
				Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
					if fp == "old" {
						return []debrid.KeepFile{file("wrong.mkv")}, nil
					}
					return []debrid.KeepFile{file(member)}, nil
				}})
		}
		return out
	}
	step := s.NewPass()
	r := step.Run(ctx, j)
	if r.Verdict != runner.Matched {
		t.Fatal(r)
	}
	defer r.Release()
	if got := step.Run(ctx, other); got.Verdict != runner.AwaitingAdd || got.ResumeRelease != "" {
		t.Fatal("shared across profiles")
	}
	check(t, r.Publish(ctx, s.Store, j))
	routes := must(s.Store.AllRoutes(ctx, must(s.Store.Bindings(ctx, j.KeepID))[0].HoldID))
	if len(routes) != 1 || routes[0].AccountFP != "new" {
		t.Fatal(routes)
	}
}

func TestCandidateContinuation(t *testing.T) {
	ctx := t.Context()
	s, j := fixture(t)
	j = leaseJob(t, s, j)
	releases := make([]core.Release, maxCandidates+1)
	for i := range releases {
		r := pack
		r.ID = fmt.Sprint(i)
		r.InfoHash = fmt.Sprintf("%040x", i+1)
		releases[i] = r
	}
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return releases, nil }
	s.Inventories = func(context.Context) []debrid.KeepInventory {
		return []debrid.KeepInventory{{ProviderID: "p", CredentialFP: "cred", Fingerprint: "fp", Items: map[string][]debrid.KeepItem{releases[maxCandidates].InfoHash: {{ID: "last"}}},
			Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
				return []debrid.KeepFile{file(member)}, nil
			}}}
	}
	first := s.NewPass().Run(ctx, j)
	if first.Verdict != runner.Retry || len(first.Attempts) != maxCandidates {
		t.Fatal(first.Verdict)
	}
	j.ResumeRelease = first.ResumeRelease
	r := s.NewPass().Run(ctx, j)
	if r.Verdict != runner.Matched || len(r.Attempts) != 1 {
		t.Fatal(r)
	}
	r.Release()
	releases[0].ID = "new-best"
	changed := s.NewPass().Run(ctx, j)
	if changed.Verdict != runner.Retry || changed.ResumeRelease == first.ResumeRelease {
		t.Fatal("stale cursor")
	}
}

func TestPickedSource(t *testing.T) {
	ctx := t.Context()
	s, j := fixture(t)
	step := s.NewPass()
	automatic := step.Run(ctx, j)
	if automatic.ResumeRelease == "" {
		t.Fatal("missing automatic candidate")
	}
	j.Reason = keep.ReasonPicked
	if r := step.Run(ctx, j); r.Verdict != runner.Retry {
		t.Fatal("invalid pick reused a cached decision")
	}
	j.ResumeRelease = Resume{Version: 1, Source: "different", Release: pack.ID}.encode()
	if r := step.Run(ctx, j); r.Publish != nil || len(r.Attempts) > 0 {
		t.Fatal("substituted another source")
	}
}

func TestDetailCeiling(t *testing.T) {
	p := Sources{}.NewPass().(*pass)
	a := debrid.KeepInventory{CredentialFP: "cred", Fingerprint: "account", ProviderID: "p", Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
		return []debrid.KeepFile{file(member)}, nil
	}}
	for i := range 1050 {
		b := probes{left: 1, items: sha256.New()}
		must(p.files(t.Context(), a, fixtureHash, fmt.Sprint(i), &b))
	}
	if len(p.details) > 1024 || p.detailBytes > 8<<20 {
		t.Fatal("unbounded detail cache")
	}
}

type missingPayload struct{ vault.Store }

func (missingPayload) Get(context.Context, vault.Key) (*vault.Record, error) {
	return nil, vault.ErrPayloadMissing
}

func TestDescriptorRequiresReadback(t *testing.T) {
	ctx := t.Context()
	s, j := fixture(t)
	s.Inventories = func(context.Context) []debrid.KeepInventory {
		return []debrid.KeepInventory{{ProviderID: "p", CredentialFP: "cred", Fingerprint: "fp", Items: map[string][]debrid.KeepItem{fixtureHash: {{ID: "a"}}}, Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
			return []debrid.KeepFile{file(member)}, nil
		}}}
	}
	s.Vault = missingPayload{s.Vault}
	r := s.NewPass().Run(ctx, j)
	if r.Verdict != runner.Retry || r.Publish != nil || len(r.Attempts) != 1 || r.Attempts[0].Outcome != "missing" {
		t.Fatal(r)
	}
}

func TestSearchErrorCannotClearResume(t *testing.T) {
	s, j := fixture(t)
	j.ResumeRelease = Resume{Version: 1, Source: "idx", Release: "previous"}.encode()
	s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) {
		return []core.Release{pack}, core.ErrSourceUnavailable
	}
	r := s.NewPass().Run(t.Context(), j)
	if r.Verdict != runner.Retry || r.ResumeRelease != "" || r.Publish != nil {
		t.Fatal(r)
	}
}

func TestProbeIdentityChange(t *testing.T) {
	s, j := fixture(t)
	var items []debrid.KeepItem
	for i := range maxDetails + 1 {
		items = append(items, debrid.KeepItem{ID: fmt.Sprint(i)})
	}
	fp := "old"
	s.Inventories = func(context.Context) []debrid.KeepInventory {
		return []debrid.KeepInventory{{ProviderID: "p", CredentialFP: "cred", Fingerprint: fp, Items: map[string][]debrid.KeepItem{fixtureHash: items}, Files: func(context.Context, string, string) ([]debrid.KeepFile, error) {
			return []debrid.KeepFile{file("wrong.mkv")}, nil
		}}}
	}
	r := s.NewPass().Run(t.Context(), j)
	if r.Verdict != runner.Retry || r.ResumeRelease == "" {
		t.Fatal(r)
	}
	j.ResumeRelease = r.ResumeRelease
	fp = "new"
	r = s.NewPass().Run(t.Context(), j)
	if r.Verdict != runner.Retry || r.ResumeRelease == j.ResumeRelease {
		t.Fatal("cursor crossed account change")
	}
}

func TestKeepUnverifiedOrder(t *testing.T) {
	s, j := fixture(t)
	ctx := t.Context()
	const raw = `<nzb><file subject="Signal.S01E02.mkv" poster="A"><groups><group>test</group></groups><segments><segment bytes="512" number="1">aa@a</segment></segments></file></nzb>`
	k := must(s.Vault.Put(ctx, vault.PutRequest{Release: core.Release{ID: "parent", IndexerID: "idx"}, NZB: []byte(raw)}))
	check(t, s.Vault.SetLayout(ctx, k, vault.Layout{Members: []vault.Member{{Name: member, Size: 1 << 30, Season: 1, Episode: 2}}}))
	nzb := pack
	nzb.Protocol, nzb.InfoHash, nzb.ID = core.ProtocolUsenet, "", "nzb"
	for _, tc := range []struct {
		name string
		want runner.Verdict
	}{
		{"slot", runner.Retry}, {"account", runner.AccountUnreadable}, {"budget", runner.Retry}, {"pending", runner.Downloading}, {"search", runner.Retry}, {"alone", runner.Unverified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv := debrid.KeepInventory{ProviderID: "p", Fingerprint: "f"}
			rows := []core.Release{nzb, pack}
			var searchErr error
			switch tc.name {
			case "slot":
				inv.Err = core.ErrWaitingForSlot
			case "account":
				inv.Err = debrid.ErrListIncomplete
			case "pending":
				inv.Items = map[string][]debrid.KeepItem{fixtureHash: {{ID: "queued", Pending: true}}}
			case "budget":
				for i := range maxCandidates {
					r := pack
					r.ID = fmt.Sprint(i)
					rows = append(rows, r)
				}
			case "search":
				searchErr = core.ErrSourceUnavailable
			}
			s.Inventories = func(context.Context) []debrid.KeepInventory { return []debrid.KeepInventory{inv} }
			s.Search = func(context.Context, *core.Title, string) ([]core.Release, error) { return rows, searchErr }
			got := s.NewPass().Run(ctx, j)
			if got.Verdict != tc.want || len(got.Attempts) == 0 || got.Attempts[0].Outcome != "health-unverified" {
				t.Fatalf("got %v want %v first %v", got.Verdict, tc.want, got.Attempts[:min(1, len(got.Attempts))])
			}
			if tc.name == "budget" {
				next := j
				next.ResumeRelease = got.ResumeRelease
				if res := s.NewPass().Run(ctx, next); res.Verdict != runner.Unverified {
					t.Errorf("forgot earlier unverified member: %v", res.Verdict)
				}
			}
		})
	}
}

// Errors that only a change or an owner action can clear are permanent, so
// the job waits with no deadline; other failures keep their retry timer.
func TestPermanentStepErrors(t *testing.T) {
	ctx := t.Context()
	other := core.Title{Key: core.EpisodeKey(2, 1, 3), Type: core.TypeEpisode, Season: 1, Episode: 3}
	for _, tc := range []struct {
		name      string
		edit      func(*Sources, *keep.Job)
		permanent bool
	}{
		{"keep gone", func(_ *Sources, j *keep.Job) { j.KeepID += 1000 }, true},
		{"pick with an unusable identity", func(_ *Sources, j *keep.Job) { j.Reason = keep.ReasonPicked }, true},
		{"title missing from the catalogue", func(s *Sources, _ *keep.Job) {
			s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return nil, core.ErrNotFound }
		}, true},
		{"no title", func(s *Sources, _ *keep.Job) {
			s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return nil, nil }
		}, true},
		{"another title", func(s *Sources, _ *keep.Job) {
			s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return &other, nil }
		}, true},
		{"catalogue unreachable", func(s *Sources, _ *keep.Job) {
			s.Title = func(context.Context, core.RatingKey) (*core.Title, error) { return nil, errors.New("timeout") }
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, j := fixture(t)
			tc.edit(&s, &j)
			r := s.NewPass().Run(ctx, j)
			if r.Err == nil || runner.IsPermanent(r.Err) != tc.permanent {
				t.Fatalf("error %v, permanent %v, want %v", r.Err, runner.IsPermanent(r.Err), tc.permanent)
			}
		})
	}
}
