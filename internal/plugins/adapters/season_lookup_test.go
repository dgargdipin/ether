package adapters_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/resolver"
)

const seasonShowIMDB = "tt0903747"

// seasonSource is a fake source plugin: it answers a season lookup (the
// season hint without an episode hint) with every release of season 1, and
// an episode lookup with that episode's releases.
type seasonSource struct {
	mu    sync.Mutex
	calls []string // path?season=&episode=
	group string   // release group, so two sources' names differ
	// failErr, when set, is the season lookup's answer.
	failErr error
	// leading and extra streams are added around the default season answer.
	leading, extra []map[string]any
	// entered, when set, hears each season lookup; release, when set,
	// holds it open until closed.
	entered chan string
	release chan struct{}
	// holdEpisode, when set, holds the first episode lookup instead.
	holdEpisode, heldEpisode bool
	// limited, when set, answers season lookups 429 with this Retry-After.
	limited string
	// stremio installs the source as a plugin that answers as a Stremio
	// add-on (ether.stremio).
	stremio bool
}

func lazyStream(id, name string) map[string]any {
	return map[string]any{"name": "Fixture", "ether": map[string]any{"id": id, "releaseName": name, "size": int64(2_000_000_000), "lazy": true}}
}

func nzbStream(name string) map[string]any {
	return map[string]any{"name": "Fixture", "title": name + "\n💾 9 GB", "nzbUrl": "https://nzb.example/" + name + ".nzb"}
}

func (f *seasonSource) handle(ctx context.Context, req plugins.Request) (plugins.Response, error) {
	season, episode := req.Query["season"], req.Query["episode"]
	f.mu.Lock()
	f.calls = append(f.calls, req.Path+"?season="+season+"&episode="+episode)
	entered, release := f.entered, f.release
	hold := f.holdEpisode && !f.heldEpisode && episode != ""
	if hold {
		f.heldEpisode = true
	}
	f.mu.Unlock()
	if !strings.HasPrefix(req.Path, "/stream/series/") {
		return plugins.Response{Status: 404}, nil
	}
	if hold || episode == "" {
		if entered != nil {
			select {
			case entered <- req.Path:
			case <-ctx.Done():
				return plugins.Response{}, ctx.Err()
			}
		}
		if release != nil {
			select {
			case <-release:
			case <-ctx.Done():
				return plugins.Response{}, ctx.Err()
			}
		}
	}
	g := f.group
	var streams []map[string]any
	if episode == "" {
		if f.failErr != nil {
			return plugins.Response{}, f.failErr
		}
		if f.limited != "" {
			return plugins.Response{Status: 429, Headers: map[string]string{"Retry-After": f.limited}}, nil
		}
	}
	switch {
	case episode == "" && season == "2":
		streams = []map[string]any{nzbStream("Boundary.Bay.S02.1080p.WEB-DL.DDP5.1.H.264-" + g)}
	case episode == "" && season == "1":
		streams = append(slices.Clone(f.leading), []map[string]any{
			lazyStream(g+"s1e1", "Boundary.Bay.S01E01.1080p.WEB-DL.DDP5.1.H.264-"+g),
			lazyStream(g+"s1e2e3", "Boundary.Bay.S01E02-E03.1080p.WEB-DL.DDP5.1.H.264-"+g),
			lazyStream(g+"s2e1", "Boundary.Bay.S02E01.1080p.WEB-DL.DDP5.1.H.264-"+g),
			lazyStream(g+"other", "Harbour.Lights.S01E01.1080p.WEB-DL.DDP5.1.H.264-"+g),
			nzbStream("Boundary.Bay.S01E02.2160p.WEB-DL.DDP5.1.H.265-" + g),
			nzbStream("Boundary.Bay.S01.1080p.WEB-DL.DDP5.1.H.264-" + g),
		}...)
		streams = append(streams, f.extra...)
	case episode != "":
		streams = []map[string]any{lazyStream(g+"ep"+episode, "Boundary.Bay.S01E0"+episode+".720p.WEB-DL.DDP5.1.H.264-"+g)}
		if episode == "2" {
			streams = append(streams, nzbStream("Boundary.Bay.S01E02.2160p.WEB-DL.DDP5.1.H.265-"+g))
		}
	}
	body, _ := json.Marshal(map[string]any{"streams": streams})
	return plugins.Response{Status: 200, Body: body}, nil
}

func (f *seasonSource) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}

func (e *streamTestEnv) installSeasonSource(id, name string, season bool, fake *seasonSource) plugins.Record {
	return e.installSeasonSourceWith(id, name, season, "", fake)
}

func (e *streamTestEnv) installSeasonSourceWith(id, name string, season bool, folders string, fake *seasonSource) plugins.Record {
	e.t.Helper()
	e.mu.Lock()
	e.rts[id] = &fakePluginRuntime{handler: fake.handle}
	e.mu.Unlock()
	src := map[string]any{"class": "indexer"}
	perms := map[string]any{}
	if folders != "" {
		perms["folders"] = folders
	}
	if season {
		src["season"] = true
	}
	ether := map[string]any{
		"protocol": 1, "kind": "source", "summary": "Provides streams for titles",
		"capabilities": []string{"stream_source"},
		"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
		"permissions":  perms,
		"contributes":  map[string]any{"source": src},
	}
	man := map[string]any{"id": id, "version": "1.0.0", "name": name, "ether": ether}
	if fake.stremio {
		ether["stremio"] = true
		man["resources"], man["types"], man["idPrefixes"] = []string{"stream"}, []string{"series"}, []string{"tt"}
	}
	raw, err := json.Marshal(man)
	if err != nil {
		e.t.Fatal(err)
	}
	prev, err := e.mgr.PreviewInstall(context.Background(), plugins.Source{Kind: "studio", Manifest: raw, Files: map[string][]byte{"dist/plugin.js": []byte("// plugin")}})
	if err != nil {
		e.t.Fatal(err)
	}
	rec, err := e.mgr.Install(context.Background(), prev, plugins.InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		e.t.Fatal(err)
	}
	return rec
}

func seasonEpisodes() (*core.Title, []core.Title) {
	show := core.ShowKey(1396)
	season := &core.Title{Key: core.SeasonKey(1396, 1), Type: core.TypeSeason, ShowKey: show, ShowTitle: "Boundary Bay", Title: "Season 1", Season: 1}
	var eps []core.Title
	for n := 1; n <= 3; n++ {
		eps = append(eps, core.Title{
			Key: core.EpisodeKey(1396, 1, n), Type: core.TypeEpisode, Title: "Episode", Season: 1, Episode: n,
			ShowKey: show, ShowTitle: "Boundary Bay", ShowYear: 2020, ShowIDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396},
			Released: time.Date(2020, 3, n, 0, 0, 0, 0, time.UTC), Runtime: 48 * time.Minute,
		})
	}
	return season, eps
}

func releaseNames(rels []core.Release) []string {
	var names []string
	for _, r := range rels {
		names = append(names, r.Name)
	}
	slices.Sort(names)
	return names
}

// rowNames lists each episode row's accepted release names, by episode.
func rowNames(out *resolver.ConsoleSeasonSearch) map[int][]string {
	rows := map[int][]string{}
	for _, ep := range out.Episodes {
		for _, cr := range ep.Releases {
			if !cr.Rejected {
				rows[ep.Episode] = append(rows[ep.Episode], cr.Release.Name)
			}
		}
		slices.Sort(rows[ep.Episode])
	}
	return rows
}

func TestSeasonSourceAnswersTheDrawerOnce(t *testing.T) {
	t.Run("ether", func(t *testing.T) { answersTheDrawerOnce(t, false) })
	// A plugin that answers as a Stremio add-on takes the same season
	// lookup when it declares the flag, and is asked per episode when not.
	t.Run("stremio", func(t *testing.T) { answersTheDrawerOnce(t, true) })
}

func answersTheDrawerOnce(t *testing.T, stremio bool) {
	env := newStreamTestEnv(t)
	ctx := t.Context()
	flagged := &seasonSource{group: "SEA", stremio: stremio}
	plain := &seasonSource{group: "EPI", stremio: stremio}
	env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
	env.installSeasonSource("community.example.episodes", "Episode Source", false, plain)

	observed := map[int][]string{}
	env.mu.Lock()
	env.observe = func(ep *core.Title, rs []core.Release) {
		observed[ep.Episode] = releaseNames(rs)
	}
	env.mu.Unlock()
	season, eps := seasonEpisodes()
	out, err := env.res.SeasonReleases(ctx, season, eps, resolver.SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if out.Partial {
		t.Fatal("drawer marked complete source answers as partial")
	}
	env.mu.Lock()
	env.observe = nil
	env.mu.Unlock()

	// The flagged source is asked once, for the season: no episode calls,
	// and the pack lookup shares that one call.
	if got := flagged.asked(); len(got) != 1 || got[0] != "/stream/series/"+seasonShowIMDB+":1:1.json?season=1&episode=" {
		t.Fatalf("season source calls = %v, want one season lookup", got)
	}
	// A source without the flag is asked per episode, plus the pack lookup.
	plainCalls := plain.asked()
	slices.Sort(plainCalls)
	wantPlain := []string{
		"/stream/series/" + seasonShowIMDB + ":1:1.json?season=1&episode=",
		"/stream/series/" + seasonShowIMDB + ":1:1.json?season=1&episode=1",
		"/stream/series/" + seasonShowIMDB + ":1:2.json?season=1&episode=2",
		"/stream/series/" + seasonShowIMDB + ":1:3.json?season=1&episode=3",
	}
	if !slices.Equal(plainCalls, wantPlain) {
		t.Fatalf("episode source calls = %v, want %v", plainCalls, wantPlain)
	}

	// Each episode release from the season answer lands on the episodes its
	// name names: the range on E02 and E03, nothing from season 2 or from
	// another show.
	rows := rowNames(out)
	packs := []string{"Boundary.Bay.S01.1080p.WEB-DL.DDP5.1.H.264-EPI", "Boundary.Bay.S01.1080p.WEB-DL.DDP5.1.H.264-SEA"}
	want := map[int][]string{
		1: append(slices.Clone(packs), "Boundary.Bay.S01E01.1080p.WEB-DL.DDP5.1.H.264-SEA", "Boundary.Bay.S01E01.720p.WEB-DL.DDP5.1.H.264-EPI"),
		2: append(slices.Clone(packs), "Boundary.Bay.S01E02-E03.1080p.WEB-DL.DDP5.1.H.264-SEA", "Boundary.Bay.S01E02.2160p.WEB-DL.DDP5.1.H.265-EPI", "Boundary.Bay.S01E02.2160p.WEB-DL.DDP5.1.H.265-SEA", "Boundary.Bay.S01E02.720p.WEB-DL.DDP5.1.H.264-EPI"),
		3: append(slices.Clone(packs), "Boundary.Bay.S01E02-E03.1080p.WEB-DL.DDP5.1.H.264-SEA", "Boundary.Bay.S01E03.720p.WEB-DL.DDP5.1.H.264-EPI"),
	}
	for n, names := range want {
		slices.Sort(names)
		if !slices.Equal(rows[n], names) {
			t.Fatalf("E%02d releases = %q, want %q", n, rows[n], names)
		}
	}
	// What the drawer records for Play holds no release placed from the
	// season answer; packs and the other source's episode releases stay.
	for n := 1; n <= 3; n++ {
		var want []string
		for _, name := range rows[n] {
			if !strings.HasSuffix(name, "-SEA") || strings.Contains(name, ".S01.") {
				want = append(want, name)
			}
		}
		if got := observed[n]; !slices.Equal(got, want) {
			t.Fatalf("E%02d recorded %q, want %q", n, got, want)
		}
	}
	// Both sources' packs are found and cover every episode.
	if len(out.Packs) != 2 {
		t.Fatalf("packs = %+v, want one per source", out.Packs)
	}
	for _, p := range out.Packs {
		if len(p.EpisodeReleases) != 3 {
			t.Fatalf("pack %s covers %v, want all three episodes", p.Name, p.EpisodeReleases)
		}
	}

	// Outside the drawer the season answer is not reused: a search for one
	// episode asks the flagged source for that episode only.
	ep2 := eps[1]
	one, err := env.res.SearchReleases(ctx, &ep2, resolver.SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := flagged.asked(); len(got) != 2 || got[1] != "/stream/series/"+seasonShowIMDB+":1:2.json?season=1&episode=2" {
		t.Fatalf("season source calls after an episode search = %v", got)
	}
	// The same release gets the same id from the season answer as from the
	// episode's own lookup, so a pin made in the drawer is what Play finds.
	const uhd = "Boundary.Bay.S01E02.2160p.WEB-DL.DDP5.1.H.265-SEA"
	ids := map[string]string{}
	for _, cr := range out.Episodes[1].Releases {
		ids["drawer"+cr.Release.Name] = cr.Release.ID
	}
	for _, cr := range one.Releases {
		ids["episode"+cr.Release.Name] = cr.Release.ID
	}
	if ids["drawer"+uhd] == "" || ids["drawer"+uhd] != ids["episode"+uhd] {
		t.Fatalf("release ids differ: drawer %q, episode lookup %q", ids["drawer"+uhd], ids["episode"+uhd])
	}

	// A second drawer open makes one season call again, not one per episode.
	if _, err := env.res.SeasonReleases(ctx, season, eps, resolver.SearchOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := flagged.asked(); len(got) != 3 || got[2] != "/stream/series/"+seasonShowIMDB+":1:1.json?season=1&episode=" {
		t.Fatalf("season source calls after a second open = %v", got)
	}
}

func TestSeasonSourceSinglesDoNotCrowdOutPacks(t *testing.T) {
	env := newStreamTestEnv(t)
	flagged := &seasonSource{group: "SEA"}
	for i := 0; i < 250; i++ {
		flagged.leading = append(flagged.leading, lazyStream(fmt.Sprintf("single-%d", i), "Boundary.Bay.S01E01.1080p.WEB-DL.DDP5.1.H.264-SEA"))
	}
	const pack = "Boundary.Bay.S01.1080p.WEB-DL.DDP5.1.H.264-SEA"
	env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
	season, eps := seasonEpisodes()
	out, err := env.res.SeasonReleases(t.Context(), season, eps, resolver.SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range out.Packs {
		if p.Name == pack && len(p.EpisodeReleases) == len(eps) {
			return
		}
	}
	t.Fatalf("pack %q missing after single-episode releases: %v", pack, out.Packs)
}

// A Play for an episode the drawer is filling makes its own episode lookup
// and never waits for the drawer's season call. The fake runtime has no
// hosted instance pool: a hosted plugin limited to one instance still
// serves the two calls one at a time.
func TestSeasonSourcePlayDoesNotWaitForTheSeasonLookup(t *testing.T) {
	env := newStreamTestEnv(t)
	ctx := t.Context()
	flagged := &seasonSource{group: "SEA", entered: make(chan string, 1), release: make(chan struct{})}
	env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
	req := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396}, Title: "Boundary Bay", Year: 2020, Season: 1, Episode: 2}

	var once sync.Once
	letGo := func() { once.Do(func() { close(flagged.release) }) }
	t.Cleanup(letGo)
	drawerDone := make(chan []core.Release, 1)
	go func() {
		rels, _ := env.debIdx.Search(core.WithSeasonLookup(ctx), req)
		drawerDone <- rels
	}()
	select {
	case <-flagged.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the drawer's season lookup never reached the plugin")
	}

	playCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rels, err := env.debIdx.Search(playCtx, req)
	if err != nil {
		t.Fatalf("play search waited for the season lookup: %v", err)
	}
	if got := releaseNames(rels); !slices.Equal(got, []string{"Boundary.Bay.S01E02.2160p.WEB-DL.DDP5.1.H.265-SEA", "Boundary.Bay.S01E02.720p.WEB-DL.DDP5.1.H.264-SEA"}) {
		t.Fatalf("play releases = %q, want the episode lookup's answer", got)
	}
	letGo()
	if got := releaseNames(<-drawerDone); !slices.Equal(got, []string{"Boundary.Bay.S01E02-E03.1080p.WEB-DL.DDP5.1.H.264-SEA", "Boundary.Bay.S01E02.2160p.WEB-DL.DDP5.1.H.265-SEA"}) {
		t.Fatalf("drawer releases = %q, want the season answer's E02 releases", got)
	}
	if got := flagged.asked(); len(got) != 2 || got[1] != "/stream/series/"+seasonShowIMDB+":1:2.json?season=1&episode=2" {
		t.Fatalf("calls = %v, want the season lookup then Play's episode lookup", got)
	}
}

// A failed or timed-out season lookup is one call, charged and counted as
// a failure once, and fails that source's searches in this drawer without
// failing the rows other sources answer. Ether does not fall back to asking
// per episode, and the source is not paused for Play.
func TestSeasonSourceFailedSeasonLookupIsOneCall(t *testing.T) {
	env := newStreamTestEnv(t)
	ctx := t.Context()
	flagged := &seasonSource{group: "SEA", failErr: context.DeadlineExceeded}
	plain := &seasonSource{group: "EPI"}
	rec := env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
	env.installSeasonSource("community.example.episodes", "Episode Source", false, plain)
	var failed atomic.Int32
	t.Cleanup(env.nzb.Subscribe(func(e newznab.Event) {
		if e.Indexer == "Season Source" && e.Kind == "search" && !e.Success {
			failed.Add(1)
		}
	}))

	season, eps := seasonEpisodes()
	out, err := env.res.SeasonReleases(ctx, season, eps, resolver.SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := flagged.asked(); len(got) != 1 {
		t.Fatalf("season source calls = %v, want the one season lookup", got)
	}
	// The searches that read the failed lookup are not failed searches of
	// their own in the source's statistics.
	if n := failed.Load(); n != 1 {
		t.Fatalf("season source recorded %d failed searches, want 1", n)
	}
	for _, st := range env.sources.Stats(ctx) {
		if st.PluginID == rec.ID && st.Searches != 1 {
			t.Fatalf("season source charged %d searches, want 1", st.Searches)
		}
	}
	for _, ep := range out.Episodes {
		for _, cr := range ep.Releases {
			if cr.Release.Indexer == "Season Source" {
				t.Fatalf("E%02d has %s from the failed source", ep.Episode, cr.Release.Name)
			}
		}
		if len(ep.Releases) == 0 {
			t.Fatalf("E%02d lost the other source's releases", ep.Episode)
		}
	}
	// The failure counted once: four searches read it, and three counted
	// failures would pause the source.
	flagged.mu.Lock()
	flagged.failErr = nil
	flagged.mu.Unlock()
	req := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396}, Title: "Boundary Bay", Year: 2020, Season: 1, Episode: 2}
	rels, err := env.debIdx.Search(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if got := flagged.asked(); len(got) != 2 || !slices.Contains(releaseNames(rels), "Boundary.Bay.S01E02.720p.WEB-DL.DDP5.1.H.264-SEA") {
		t.Fatalf("play after a failed season lookup: calls %v, releases %q", got, releaseNames(rels))
	}
}

// Two drawers open at once each make their own season lookup and never take
// each other's rows, so no drawer caches season rows as an episode's answer.
func TestSeasonSourceDrawersDoNotShareRows(t *testing.T) {
	env := newStreamTestEnv(t)
	ctx := t.Context()
	flagged := &seasonSource{group: "SEA", entered: make(chan string, 4), release: make(chan struct{})}
	env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
	var once sync.Once
	letGo := func() { once.Do(func() { close(flagged.release) }) }
	t.Cleanup(letGo)

	season, eps := seasonEpisodes()
	done := make(chan error, 2)
	open := func() {
		_, err := env.res.SeasonReleases(ctx, season, eps, resolver.SearchOptions{})
		done <- err
	}
	go open()
	waitSeason := func(which string) {
		select {
		case <-flagged.entered:
		case <-time.After(10 * time.Second):
			t.Fatalf("the %s drawer made no season lookup of its own", which)
		}
	}
	waitSeason("first")
	go open()
	waitSeason("second")
	letGo()
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	// Neither drawer left E02 cached: a search for it asks the source.
	ep2 := eps[1]
	if _, err := env.res.SearchReleases(ctx, &ep2, resolver.SearchOptions{}); err != nil {
		t.Fatal(err)
	}
	if got := flagged.asked(); len(got) != 3 || got[2] != "/stream/series/"+seasonShowIMDB+":1:2.json?season=1&episode=2" {
		t.Fatalf("calls = %v, want two season lookups then the episode's own", got)
	}
}

// A season answer's stream that plays a file lands on the file's episode
// only, and a file named for another show lands nowhere.
func TestSeasonSourceFileDecidesTheEpisode(t *testing.T) {
	env := newStreamTestEnv(t)
	ctx := t.Context()
	dir := t.TempDir()
	for _, name := range []string{"Boundary.Bay.S01E02.mkv", "Harbour.Lights.S01E02.mkv", "Harbour.Lights.S01E03.mkv", "Boundary.Bay.S01E03.720p.mkv", "S01E03.mkv", "Boundary.Bay.S01E02.WEB.mkv", "Boundary.Bay.S01E02.PCK.mkv"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("video"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const rangeName = "Boundary.Bay.S01E02-E03.2160p.BluRay.REMUX.HEVC-SEA"
	flagged := &seasonSource{group: "SEA", extra: []map[string]any{
		// A range name on a stream that plays the E02 file.
		{"name": "Folder", "ether": map[string]any{"id": "f-e02", "releaseName": rangeName, "file": filepath.Join(dir, "Boundary.Bay.S01E02.mkv")}},
		// Another show's file.
		{"name": "Folder", "ether": map[string]any{"id": "f-other", "file": filepath.Join(dir, "Harbour.Lights.S01E02.mkv")}},
		// Another show's file under this show's release name, and this
		// show's file under another show's release name.
		{"name": "Folder", "ether": map[string]any{"id": "f-masked", "releaseName": "Boundary.Bay.S01E03.1080p.WEB-DL.DDP5.1.H.264-SEA", "file": filepath.Join(dir, "Harbour.Lights.S01E03.mkv")}},
		{"name": "Folder", "ether": map[string]any{"id": "f-reverse", "releaseName": "Harbour.Lights.S01E03.1080p.WEB-DL.DDP5.1.H.264-SEA", "file": filepath.Join(dir, "Boundary.Bay.S01E03.720p.mkv")}},
		// A file named by its episode only names no show.
		{"name": "Folder", "ether": map[string]any{"id": "f-bare", "file": filepath.Join(dir, "S01E03.mkv")}},
		// A range name on a link whose file is E03.
		{"name": "Link", "url": "https://cdn.example/bb-e03.mkv", "behaviorHints": map[string]any{"filename": "Boundary.Bay.S01E03.720p.WEB-DL.mkv"}, "ether": map[string]any{"id": "u-e03", "releaseName": "Boundary.Bay.S01E02-E03.720p.WEB-DL.DDP5.1.H.264-LNK", "size": int64(2_000_000_000)}},
		// This show's E02 file and E02 link under an E03 release name.
		{"name": "Folder", "ether": map[string]any{"id": "f-label", "releaseName": "Boundary.Bay.S01E03.2160p.WEB-DL.DDP5.1.H.265-LBL", "file": filepath.Join(dir, "Boundary.Bay.S01E02.WEB.mkv")}},
		{"name": "Link", "url": "https://cdn.example/bb-e02.mkv", "behaviorHints": map[string]any{"filename": "Boundary.Bay.S01E02.1080p.WEB-DL.mkv"}, "ether": map[string]any{"id": "u-label", "releaseName": "Boundary.Bay.S01E03.1080p.WEB-DL.DDP5.1.H.264-LBL", "size": int64(2_000_000_000)}},
		// This show's E02 file under a season pack's name.
		{"name": "Folder", "ether": map[string]any{"id": "f-pack", "releaseName": "Boundary.Bay.S01.2160p.BluRay.REMUX.HEVC-PCK", "file": filepath.Join(dir, "Boundary.Bay.S01E02.PCK.mkv")}},
		// E02 files in a directory named for E03, in both slash styles.
		{"name": "Link", "url": "https://cdn.example/dir-e02.mkv", "behaviorHints": map[string]any{"filename": "Boundary.Bay.S01E03.1080p/Boundary.Bay.S01E02.1080p.WEB-DL.mkv"}, "ether": map[string]any{"id": "u-dir", "releaseName": "Boundary.Bay.S01E02.1080p.WEB-DL.DDP5.1.H.264-DIR", "size": int64(2_000_000_000)}},
		{"name": "Link", "url": "https://cdn.example/dirw-e02.mkv", "behaviorHints": map[string]any{"filename": `Boundary.Bay.S01E03.720p\Boundary.Bay.S01E02.720p.WEB-DL.mkv`}, "ether": map[string]any{"id": "u-dirw", "releaseName": "Boundary.Bay.S01E02.720p.WEB-DL.DDP5.1.H.264-DIRW", "size": int64(2_000_000_000)}},
		// A dated E02 release whose file names no date.
		{"name": "Link", "url": "https://cdn.example/air-e02.mkv", "behaviorHints": map[string]any{"filename": "S01E02.mkv"}, "ether": map[string]any{"id": "u-air", "releaseName": "Boundary.Bay.S01E02.2020.03.02.1080p.WEB-DL.DDP5.1.H.264-AIR", "size": int64(2_000_000_000)}},
		// An E03 NZB whose filename hint is not a media file.
		{"name": "Fixture", "nzbUrl": "https://nzb.example/bb-e03.nzb", "behaviorHints": map[string]any{"filename": "Boundary.Bay.S01E02.nzb"}, "ether": map[string]any{"id": "n-e03", "releaseName": "Boundary.Bay.S01E03.1080p.WEB-DL.DDP5.1.H.264-NZB", "size": int64(2_000_000_000)}},
	}}
	rec := env.installSeasonSourceWith("community.example.seasons", "Season Source", true, "read", flagged)
	if err := env.mgr.SetGrants(ctx, rec.ID, plugins.Grants{Folders: []string{dir}}); err != nil {
		t.Fatal(err)
	}

	season, eps := seasonEpisodes()
	out, err := env.res.SeasonReleases(ctx, season, eps, resolver.SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	where := map[string][]int{}
	for _, ep := range out.Episodes {
		for _, cr := range ep.Releases {
			if !cr.Rejected {
				where[cr.Release.GUID] = append(where[cr.Release.GUID], ep.Episode)
			}
		}
	}
	var fileE02, bare, packFile string
	for g := range where {
		_, file, ok := strings.Cut(g, ":file:")
		if !ok {
			continue
		}
		switch filepath.Base(file) {
		case "Boundary.Bay.S01E02.mkv":
			fileE02 = g
		case "Boundary.Bay.S01E02.PCK.mkv":
			packFile = g
		case "S01E03.mkv":
			bare = g
		case "Harbour.Lights.S01E02.mkv", "Harbour.Lights.S01E03.mkv", "Boundary.Bay.S01E03.720p.mkv":
			t.Fatalf("%s names another show in its release or file name, yet lands on %v", g, where[g])
		}
	}
	if bare == "" || !slices.Equal(where[bare], []int{3}) {
		t.Fatalf("the plainly named S01E03.mkv lands on %v, want E03; rows %v", where[bare], where)
	}
	if fileE02 == "" || !slices.Equal(where[fileE02], []int{2}) {
		t.Fatalf("the E02 file named as a range lands on %v (guid %q), want E02 only; rows %v", where[fileE02], fileE02, where)
	}
	link := ""
	for _, ep := range out.Episodes {
		for _, cr := range ep.Releases {
			if strings.HasSuffix(cr.Release.Name, "-LNK") {
				link = cr.Release.GUID
			}
		}
	}
	if link == "" || !slices.Equal(where[link], []int{3}) {
		t.Fatalf("the E03 link named as a range lands on %v, want E03 only; rows %v", where[link], where)
	}
	// A file that names another episode than its release name lands on the
	// file's episode, and the row carries that episode.
	labelled := map[string]bool{}
	for _, ep := range out.Episodes {
		for _, cr := range ep.Releases {
			if !strings.HasSuffix(cr.Release.Name, "-LBL") {
				continue
			}
			if cr.Rejected || ep.Episode != 2 || !slices.Equal(cr.Release.Info.Episodes, []int{2}) {
				t.Fatalf("%s (file E02, named E03) on E%02d: rejected %v, episodes %v; want an accepted E02 row", cr.Release.Name, ep.Episode, cr.Rejected, cr.Release.Info.Episodes)
			}
			labelled[cr.Release.Name] = true
		}
	}
	if len(labelled) != 2 {
		t.Fatalf("E02 rows from E03-named streams = %v, want the file and the link", labelled)
	}
	// An E02 file under a pack's name is an E02 row, not a pack.
	if !slices.Equal(where[packFile], []int{2}) {
		t.Fatalf("the E02 file under a pack name lands on %v, want E02; rows %v", where[packFile], where)
	}
	// A name that is not the media file does not relabel a release.
	nzbOn := []int{}
	for _, ep := range out.Episodes {
		for _, cr := range ep.Releases {
			if strings.HasSuffix(cr.Release.Name, "-NZB") && !cr.Rejected {
				nzbOn = append(nzbOn, ep.Episode)
			}
		}
	}
	if !slices.Equal(nzbOn, []int{3}) {
		t.Fatalf("the E03 NZB with an S01E02.nzb filename lands on %v, want E03 only", nzbOn)
	}
	// A file that names no air date keeps the release's.
	var airOn []int
	for _, ep := range out.Episodes {
		for _, cr := range ep.Releases {
			if strings.HasSuffix(cr.Release.Name, "-AIR") && !cr.Rejected {
				airOn = append(airOn, ep.Episode)
				if cr.Release.Info.AirDate != "2020-03-02" {
					t.Fatalf("the dated E02 release with an S01E02.mkv file has air date %q, want 2020-03-02", cr.Release.Info.AirDate)
				}
			}
		}
	}
	if !slices.Equal(airOn, []int{2}) {
		t.Fatalf("the dated E02 release lands on %v, want E02 only", airOn)
	}
	// A filename hint is read by its base name, not its directory.
	for _, suffix := range []string{"-DIR", "-DIRW"} {
		var on []int
		for _, ep := range out.Episodes {
			for _, cr := range ep.Releases {
				if strings.HasSuffix(cr.Release.Name, suffix) && !cr.Rejected {
					on = append(on, ep.Episode)
				}
			}
		}
		if !slices.Equal(on, []int{2}) {
			t.Fatalf("the E02 file in an E03 directory (%s) lands on %v, want E02 only", suffix, on)
		}
	}
}

type seasonCatalog map[core.RatingKey][]core.Title

func (c seasonCatalog) Get(_ context.Context, key core.RatingKey) (*core.Title, error) {
	for _, ts := range c {
		for i := range ts {
			if ts[i].Key == key {
				return &ts[i], nil
			}
		}
	}
	return nil, core.ErrNotFound
}

func (c seasonCatalog) Children(_ context.Context, key core.RatingKey) ([]core.Title, error) {
	return slices.Clone(c[key]), nil
}

// When a flagged source is the only one and its season lookup times out,
// the console reports the timeout as it does for timed-out episode lookups,
// and the one failure is counted once.
func TestSeasonSourceTimeoutReadsAsATimeout(t *testing.T) {
	env := newStreamTestEnv(t)
	flagged := &seasonSource{group: "SEA", failErr: context.DeadlineExceeded}
	env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
	season, eps := seasonEpisodes()
	show := core.Title{Key: season.ShowKey, Type: core.TypeShow, Title: "Boundary Bay", Year: 2020, IDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396}}
	cat := seasonCatalog{0: {show, *season}, season.Key: eps}
	req := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396}, Title: "Boundary Bay", Year: 2020, Season: 1, Episode: 2}

	// A search reading another's timed-out call reads as that timeout.
	lookup := core.WithSeasonLookup(t.Context())
	packReq := req
	packReq.Episode = 0
	_, ownErr := env.debIdx.Search(lookup, packReq)
	_, readErr := env.debIdx.Search(lookup, req)
	if !errors.Is(readErr, context.DeadlineExceeded) || ownErr == nil || readErr.Error() != ownErr.Error() {
		t.Fatalf("shared timeout reads %v, the call's own error is %v", readErr, ownErr)
	}

	rec := httptest.NewRecorder()
	env.res.ConsoleHandler(resolver.ConsoleDeps{Catalog: cat}).ServeHTTP(rec, httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/season?key="+season.Key.String(), nil))
	var body struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	if rec.Code != http.StatusGatewayTimeout || body.Error.Code != "timeout" || body.Error.Message != "the indexers or providers did not answer in time" {
		t.Fatalf("drawer answered %d %+v, want the console's timeout", rec.Code, body.Error)
	}
	if got := flagged.asked(); len(got) != 2 {
		t.Fatalf("calls = %v, want one season lookup each time", got)
	}
	// Counted once each time (two failures; three would pause the source):
	// the next Play still reaches it.
	flagged.mu.Lock()
	flagged.failErr = nil
	flagged.mu.Unlock()
	if _, err := env.debIdx.Search(t.Context(), req); err != nil || len(flagged.asked()) != 3 {
		t.Fatalf("play after the timeout: %v, calls %v", err, flagged.asked())
	}
}

// pausedSeasonSource installs a flagged source alone, pauses it with three
// failed lookups, and moves the clock past the pause, so its next request
// is the probe. It returns the search events the source records.
func pausedSeasonSource(t *testing.T, flagged *seasonSource) (*streamTestEnv, *atomic.Int32) {
	env := newStreamTestEnv(t)
	env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
	var searches atomic.Int32
	t.Cleanup(env.nzb.Subscribe(func(e newznab.Event) {
		if e.Kind == "search" && !e.Cached {
			searches.Add(1)
		}
	}))
	pack := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396}, Title: "Boundary Bay", Year: 2020, Season: 1}
	for range 4 {
		_, _ = env.debIdx.Search(t.Context(), pack)
	}
	if got := flagged.asked(); len(got) != 3 {
		t.Fatalf("calls = %v, want three failed lookups and then the pause", got)
	}
	env.skew.Store(int64(time.Hour))
	searches.Store(0)
	flagged.mu.Lock()
	flagged.entered, flagged.release = make(chan string, 1), make(chan struct{})
	flagged.mu.Unlock()
	return env, &searches
}

func waitForSeasonSource(t *testing.T, entered <-chan string) {
	t.Helper()
	synctest.Wait()
	select {
	case <-entered:
	default:
		t.Fatal("expected the season source to receive the query")
	}
}

// openDrawerOnProbe opens the drawer and holds its season lookup (the
// probe) until every other search of the drawer has reached the source.
func openDrawerOnProbe(t *testing.T, env *streamTestEnv, flagged *seasonSource) (*resolver.ConsoleSeasonSearch, error) {
	season, eps := seasonEpisodes()
	for i := range eps {
		// The bubble's clock starts in 2000: the episodes have aired.
		eps[i].Released = time.Now().AddDate(0, 0, i-30)
	}
	type result struct {
		out *resolver.ConsoleSeasonSearch
		err error
	}
	done := make(chan result, 1)
	go func() {
		out, err := env.res.SeasonReleases(t.Context(), season, eps, resolver.SearchOptions{})
		done <- result{out, err}
	}()
	waitForSeasonSource(t, flagged.entered)
	close(flagged.release)
	r := <-done
	return r.out, r.err
}

// After a pause the drawer's one season lookup is the source's probe. While
// it runs, the pack search and every episode row wait for its answer rather
// than being refused as paused, and none is held by the ramp-up after it.
func TestSeasonSourceProbeAnswersEveryRow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		flagged := &seasonSource{group: "SEA", failErr: context.DeadlineExceeded}
		env, searches := pausedSeasonSource(t, flagged)
		flagged.mu.Lock()
		flagged.failErr = nil
		flagged.mu.Unlock()

		out, err := openDrawerOnProbe(t, env, flagged)
		if err != nil {
			t.Fatal(err)
		}
		if got := flagged.asked(); len(got) != 4 {
			t.Fatalf("calls = %v, want the three failures then one season lookup", got)
		}
		const pack = "Boundary.Bay.S01.1080p.WEB-DL.DDP5.1.H.264-SEA"
		want := map[int][]string{
			1: {pack, "Boundary.Bay.S01E01.1080p.WEB-DL.DDP5.1.H.264-SEA"},
			2: {pack, "Boundary.Bay.S01E02-E03.1080p.WEB-DL.DDP5.1.H.264-SEA", "Boundary.Bay.S01E02.2160p.WEB-DL.DDP5.1.H.265-SEA"},
			3: {pack, "Boundary.Bay.S01E02-E03.1080p.WEB-DL.DDP5.1.H.264-SEA"},
		}
		rows := rowNames(out)
		for n, names := range want {
			slices.Sort(names)
			if !slices.Equal(rows[n], names) {
				t.Fatalf("E%02d releases = %q, want %q", n, rows[n], names)
			}
		}
		if len(out.Packs) != 1 {
			t.Fatalf("packs = %+v, want the season answer's pack", out.Packs)
		}
		if n := searches.Load(); n != 1 {
			t.Fatalf("the drawer recorded %d searches, want the one season lookup", n)
		}
	})
}

// A failed probe pauses the source again and counts once; the rows waiting
// for it read its failure.
func TestSeasonSourceFailedProbePausesAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		flagged := &seasonSource{group: "SEA", failErr: context.DeadlineExceeded}
		env, searches := pausedSeasonSource(t, flagged)

		if _, err := openDrawerOnProbe(t, env, flagged); err == nil {
			t.Fatal("the drawer answered without its only source")
		}
		if got := flagged.asked(); len(got) != 4 {
			t.Fatalf("calls = %v, want the three failures then one season lookup", got)
		}
		if n := searches.Load(); n != 1 {
			t.Fatalf("the drawer recorded %d searches, want the one failed season lookup", n)
		}
		req := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396}, Title: "Boundary Bay", Year: 2020, Season: 1, Episode: 2}
		if _, err := env.debIdx.Search(t.Context(), req); !errors.Is(err, newznab.ErrIndexerPaused) || len(flagged.asked()) != 4 {
			t.Fatalf("search after the failed probe: %v, calls %v; want the source paused", err, flagged.asked())
		}
	})
}

// With the source both paused after failures and paused by a rate limit, a
// search reading the drawer's season request reports what an episode search
// reports: the rate limit, which is checked first.
func TestSeasonSourceBudgetRefusalComesFirst(t *testing.T) {
	env := newStreamTestEnv(t)
	flagged := &seasonSource{group: "SEA", failErr: context.DeadlineExceeded}
	env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
	ctx := t.Context()
	pack := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396}, Title: "Boundary Bay", Year: 2020, Season: 1}
	for range 3 {
		_, _ = env.debIdx.Search(ctx, pack)
	}
	var id, endpoint string
	for _, client := range env.nzb.Clients() {
		if client.Name() == "Season Source" {
			cfg := client.Config()
			id = cfg.ID
			sum := sha256.Sum256([]byte(cfg.URL + "\x00" + cfg.APIKey))
			endpoint = fmt.Sprintf("%x", sum[:12])
			break
		}
	}
	if id == "" {
		t.Fatal("no indexer configured for the source")
	}
	if _, err := env.db.ExecContext(ctx, `INSERT INTO newznab_account_cooldowns(indexer_id, endpoint, retry_at_ns) VALUES (?,?,?)`,
		id, endpoint, time.Now().Add(time.Hour).UnixNano()); err != nil {
		t.Fatal(err)
	}
	req := pack
	req.Episode = 2
	_, want := env.debIdx.Search(ctx, req)
	_, got := env.debIdx.Search(core.WithSeasonLookup(ctx), req)
	if !errors.Is(want, core.ErrBudgetExhausted) || got == nil || got.Error() != want.Error() {
		t.Fatalf("drawer search refused with %v, an episode search with %v", got, want)
	}
	if n := len(flagged.asked()); n != 3 {
		t.Fatalf("calls = %d, want only the three failures", n)
	}
}

// A Play never joins a drawer's search on a flagged source that still asks
// per episode, such as an episode with a second numbering.
func TestSeasonSourcePlayDoesNotJoinADrawerEpisodeLookup(t *testing.T) {
	env := newStreamTestEnv(t)
	ctx := t.Context()
	flagged := &seasonSource{group: "SEA", holdEpisode: true, entered: make(chan string, 1), release: make(chan struct{})}
	env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
	var once sync.Once
	letGo := func() { once.Do(func() { close(flagged.release) }) }
	t.Cleanup(letGo)
	req := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396}, Title: "Boundary Bay", Year: 2020, Season: 1, Episode: 2, AltSeason: 2, AltEpisode: 1}
	drawerDone := make(chan error, 1)
	go func() {
		_, err := env.debIdx.Search(core.WithSeasonLookup(ctx), req)
		drawerDone <- err
	}()
	select {
	case <-flagged.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the drawer's episode lookup never reached the plugin")
	}
	playCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := env.debIdx.Search(playCtx, req); err != nil {
		t.Fatalf("play waited for the drawer's episode lookup: %v", err)
	}
	letGo()
	if err := <-drawerDone; err != nil {
		t.Fatal(err)
	}
	if got := flagged.asked(); len(got) != 4 {
		t.Fatalf("calls = %v, want the drawer's two lookups and Play's own two", got)
	}
}

// A drawer that asks one source for two seasons (a show whose TVDB season
// differs adds a second pack route) after a pause: whichever request is the
// probe, the other asks the source's check only after it settled, so the
// probe's success answers every row and both pack lookups.
func TestSeasonSourceTwoRoutesShareTheProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		flagged := &seasonSource{group: "SEA", failErr: context.DeadlineExceeded}
		env, _ := pausedSeasonSource(t, flagged)
		flagged.mu.Lock()
		flagged.failErr = nil
		flagged.mu.Unlock()

		lookup := core.WithSeasonLookup(t.Context())
		base := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396}, Title: "Boundary Bay", Year: 2020, Season: 1}
		type result struct {
			n    int
			rels []core.Release
			err  error
		}
		done := make(chan result, 4)
		// The drawer's pack search asks the TVDB season 2 route first: that
		// request is the probe.
		packReq := base
		packReq.Episode, packReq.CourTVDBSeason, packReq.CourTVDBEpisode = 2, 2, 1
		go func() {
			rels, err := env.debIdx.SearchRescue(lookup, packReq)
			done <- result{0, rels, err}
		}()
		waitForSeasonSource(t, flagged.entered)
		for n := 1; n <= 3; n++ {
			go func() {
				req := base
				req.Episode = n
				rels, err := env.debIdx.Search(lookup, req)
				done <- result{n, rels, err}
			}()
		}
		synctest.Wait()
		close(flagged.release)
		for range 4 {
			r := <-done
			if r.err != nil || len(r.rels) == 0 {
				t.Fatalf("search %d: %d releases, %v", r.n, len(r.rels), r.err)
			}
			if names := releaseNames(r.rels); r.n == 0 && (!slices.Contains(names, "Boundary.Bay.S01.1080p.WEB-DL.DDP5.1.H.264-SEA") || !slices.Contains(names, "Boundary.Bay.S02.1080p.WEB-DL.DDP5.1.H.264-SEA")) {
				t.Fatalf("pack search found %q, want both seasons' packs", names)
			}
		}
		if got := flagged.asked(); len(got) != 5 {
			t.Fatalf("calls = %v, want the three failures and one call per season route", got)
		}
	})
}

// A file that decides carries its whole episode identity: a cour 2 file
// under a cour 1 release name is not rejected for the name's cour.
func TestSeasonSourceFileCarriesItsCour(t *testing.T) {
	env := newStreamTestEnv(t, func(o *resolver.Options) { o.AnimeCour = courTwoFrom12{} })
	ctx := t.Context()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "S01E12.mkv"), []byte("video"), 0o600); err != nil {
		t.Fatal(err)
	}
	flagged := &seasonSource{group: "SEA", extra: []map[string]any{
		{"name": "Folder", "ether": map[string]any{"id": "f-cour", "releaseName": "Boundary Bay S01 Part 1 - 03 [1080p]", "file": filepath.Join(dir, "S01E12.mkv")}},
	}}
	rec := env.installSeasonSourceWith("community.example.seasons", "Season Source", true, "read", flagged)
	if err := env.mgr.SetGrants(ctx, rec.ID, plugins.Grants{Folders: []string{dir}}); err != nil {
		t.Fatal(err)
	}
	season, eps := seasonEpisodes()
	ep := eps[0]
	ep.Key, ep.Episode, ep.Title = core.EpisodeKey(1396, 1, 12), 12, "Episode 12"
	ep.Language, ep.Genres = "ja", []string{"Animation"}
	out, err := env.res.SeasonReleases(ctx, season, []core.Title{ep}, resolver.SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if rows := rowNames(out); !slices.Contains(rows[12], "Boundary Bay S01 Part 1 - 03 [1080p]") {
		t.Fatalf("the cour 2 E12 file under a cour 1 name is not on E12: %v", rows)
	}
}

// courTwoFrom12 maps season 1 episode 12 onward to cour 2.
type courTwoFrom12 struct{}

func (courTwoFrom12) LookupCour(_ context.Context, req core.SearchRequest) (core.CourMapping, bool, error) {
	if req.Season == 1 && req.Episode >= 12 {
		return core.CourMapping{Cour: 2, Episode: req.Episode - 11}, true, nil
	}
	return core.CourMapping{}, false, nil
}

// When the first of two season routes is answered with a rate limit, the
// limit is recorded before the second route asks: the second is refused
// without a call, and the limit counts once.
func TestSeasonSourceRateLimitBeforeTheNextRoute(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newStreamTestEnv(t)
		flagged := &seasonSource{group: "SEA", limited: "3600", entered: make(chan string, 2), release: make(chan struct{})}
		env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
		var limited atomic.Int32
		t.Cleanup(env.nzb.Subscribe(func(e newznab.Event) {
			if e.Kind == "search" && e.RateLimited {
				limited.Add(1)
			}
		}))
		lookup := core.WithSeasonLookup(t.Context())
		base := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396}, Title: "Boundary Bay", Year: 2020}
		second := make(chan error, 1)
		go func() {
			req := base
			req.Season = 2
			_, err := env.debIdx.Search(lookup, req)
			second <- err
		}()
		waitForSeasonSource(t, flagged.entered)
		first := make(chan error, 1)
		go func() {
			req := base
			req.Season, req.Episode = 1, 2
			_, err := env.debIdx.Search(lookup, req)
			first <- err
		}()
		synctest.Wait()
		close(flagged.release)
		if err := <-second; !errors.Is(err, core.ErrBudgetExhausted) {
			t.Fatalf("the rate-limited route: %v", err)
		}
		if err := <-first; !errors.Is(err, core.ErrBudgetExhausted) {
			t.Fatalf("the route asked after the rate limit: %v, want refused as rate-limited", err)
		}
		if got := flagged.asked(); len(got) != 1 {
			t.Fatalf("calls = %v, want the one rate-limited season lookup", got)
		}
		if n := limited.Load(); n != 1 {
			t.Fatalf("recorded %d rate-limited searches, want 1", n)
		}
	})
}

// A rate-limited season lookup of a plugin that answers as a Stremio add-on
// reaches every search waiting on it once: one call, every episode's search
// refused as rate-limited, and the limit counted once.
func TestSeasonSourceStremioRateLimitReachesEveryEpisode(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		env := newStreamTestEnv(t)
		flagged := &seasonSource{group: "SEA", limited: "3600", stremio: true, entered: make(chan string, 3), release: make(chan struct{})}
		env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
		var limited atomic.Int32
		t.Cleanup(env.nzb.Subscribe(func(e newznab.Event) {
			if e.Kind == "search" && e.RateLimited {
				limited.Add(1)
			}
		}))
		lookup := core.WithSeasonLookup(t.Context())
		errs := make(chan error, 3)
		for ep := 1; ep <= 3; ep++ {
			go func() {
				req := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396}, Title: "Boundary Bay", Year: 2020, Season: 1, Episode: ep}
				_, err := env.debIdx.Search(lookup, req)
				errs <- err
			}()
		}
		waitForSeasonSource(t, flagged.entered)
		close(flagged.release)
		for range 3 {
			if err := <-errs; !errors.Is(err, core.ErrBudgetExhausted) {
				t.Fatalf("an episode search: %v, want refused as rate-limited", err)
			}
		}
		if got := flagged.asked(); len(got) != 1 || got[0] != "/stream/series/"+seasonShowIMDB+":1:1.json?season=1&episode=" {
			t.Fatalf("calls = %v, want the one season lookup", got)
		}
		if n := limited.Load(); n != 1 {
			t.Fatalf("recorded %d rate-limited searches, want 1", n)
		}
	})
}

// A season answer is counted once, with its own result count, even when the
// search that asked for it keeps none of its releases.
func TestSeasonSourceCountsTheSeasonAnswer(t *testing.T) {
	for _, stremio := range []bool{false, true} {
		t.Run(map[bool]string{false: "ether", true: "stremio"}[stremio], func(t *testing.T) {
			env := newStreamTestEnv(t)
			flagged := &seasonSource{group: "SEA", stremio: stremio}
			env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
			var mu sync.Mutex
			var events []newznab.Event
			t.Cleanup(env.nzb.Subscribe(func(e newznab.Event) {
				if e.Kind == "search" {
					mu.Lock()
					events = append(events, e)
					mu.Unlock()
				}
			}))
			lookup := core.WithSeasonLookup(t.Context())
			for _, ep := range []int{9, 2} {
				// E09 asks the season and keeps nothing; E02 reads the answer.
				req := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396}, Title: "Boundary Bay", Year: 2020, Season: 1, Episode: ep}
				if _, err := env.debIdx.Search(lookup, req); err != nil {
					t.Fatal(err)
				}
			}
			if got := flagged.asked(); len(got) != 1 {
				t.Fatalf("calls = %v, want the one season lookup", got)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(events) != 1 || !events[0].Success || events[0].Empty || events[0].Results != 6 {
				t.Fatalf("search events = %+v, want one successful search with the answer's 6 results", events)
			}
		})
	}
}
