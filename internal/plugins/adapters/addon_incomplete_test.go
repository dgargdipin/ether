package adapters_test

import (
	"context"
	"encoding/json"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/resolver"
)

func indexerClient(t *testing.T, env *streamTestEnv, name string) *newznab.Client {
	t.Helper()
	for _, cl := range env.nzb.Clients() {
		if cl.Name() == name {
			return cl
		}
	}
	t.Fatalf("no indexer client for %q", name)
	return nil
}

// An answer with a top-level "incomplete": true is shown, notes the search
// incomplete like a failed lookup does, and is not cached, so the next search
// asks again. Any other value of the field changes nothing.
func TestAddonIncompleteAnswerIsShownAndAskedAgain(t *testing.T) {
	const movieStream = `{"name":"Addon","title":"Movie 2014 1080p BluRay x264-GRP","infoHash":"` + abHashA + `"}`
	const episodeStream = `{"name":"Addon","title":"Show S01E02 1080p WEB-DL DDP5 1 H 264-XYZ","infoHash":"` + abHashB + `"}`
	for _, tc := range []struct {
		name       string
		field      string // appended after "streams", empty for none
		rows       bool
		incomplete bool
	}{
		{name: "flagged", field: `,"incomplete":true`, rows: true, incomplete: true},
		{name: "flagged with no rows", field: `,"incomplete":true`, incomplete: true},
		{name: "absent", rows: true},
		{name: "absent with no rows"},
		{name: "false", field: `,"incomplete":false`, rows: true},
		{name: "string", field: `,"incomplete":"true"`, rows: true},
		{name: "number", field: `,"incomplete":1`, rows: true},
		{name: "null", field: `,"incomplete":null`, rows: true},
		{name: "object", field: `,"incomplete":{}`, rows: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Run("source plugin movie", func(t *testing.T) {
				env := newStreamTestEnv(t)
				streams := ""
				if tc.rows {
					streams = movieStream
				}
				fake := &streamAddon{streams: map[string]string{"/stream/movie/tt0816692.json": `{"streams":[` + streams + `]` + tc.field + `}`}}
				rec := env.installSourcePlugin("community.example.partial", "Partial Source", "indexer", "", nil, fake.handle)
				checkIncompleteAnswer(t, indexerClient(t, env, rec.Name), movieRequest(), fake, tc.rows, tc.incomplete)
			})
			t.Run("add-on episode", func(t *testing.T) {
				env := newStreamTestEnv(t)
				streams := ""
				if tc.rows {
					streams = episodeStream
				}
				fake := &streamAddon{streams: map[string]string{"/stream/series/tt0903747:1:2.json": `{"streams":[` + streams + `]` + tc.field + `}`}}
				rec := env.installAddon("https://addon.example/manifest.json", abManifest, fake)
				req := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: "tt0903747"}, Title: "Show", Year: 2008, Season: 1, Episode: 2}
				checkIncompleteAnswer(t, indexerClient(t, env, rec.Name), req, fake, tc.rows, tc.incomplete)
			})
		})
	}
}

func checkIncompleteAnswer(t *testing.T, c *newznab.Client, req core.SearchRequest, fake *streamAddon, rows, incomplete bool) {
	t.Helper()
	ctx, cov := core.WithSearchCoverage(t.Context())
	rels, err := c.Search(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if want := map[bool]int{true: 1}[rows]; len(rels) != want {
		t.Fatalf("releases = %+v, want %d", rels, want)
	}
	if cov.Incomplete() != incomplete {
		t.Fatalf("search incomplete = %v, want %v", cov.Incomplete(), incomplete)
	}
	ctx2, cov2 := core.WithSearchCoverage(t.Context())
	if _, err := c.Search(ctx2, req); err != nil {
		t.Fatal(err)
	}
	// A complete answer is cached; an incomplete one is asked again.
	want := map[bool]int{false: 1, true: 2}[incomplete]
	if got := fake.asked(); len(got) != want {
		t.Fatalf("add-on asked %v, want %d calls", got, want)
	}
	if cov2.Incomplete() != incomplete {
		t.Fatalf("second search incomplete = %v, want %v", cov2.Incomplete(), incomplete)
	}
}

// seasonIncomplete wraps a season source so its season answers carry
// "incomplete": true while on is set.
func seasonIncomplete(t *testing.T, env *streamTestEnv, rec plugins.Record, fake *seasonSource, on *bool) {
	t.Helper()
	env.mu.Lock()
	rt := env.rts[rec.ID]
	env.mu.Unlock()
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.handler = func(ctx context.Context, req plugins.Request) (plugins.Response, error) {
		resp, err := fake.handle(ctx, req)
		fake.mu.Lock()
		flag := *on
		fake.mu.Unlock()
		if err != nil || !flag || req.Query["episode"] != "" || resp.Status != 200 {
			return resp, err
		}
		var body map[string]any
		if err := json.Unmarshal(resp.Body, &body); err != nil {
			t.Error(err)
			return resp, nil
		}
		body["incomplete"] = true
		resp.Body, _ = json.Marshal(body)
		return resp, nil
	}
}

// An incomplete season answer is read by the pack search and every episode
// row of the lookup; the pack searches, which a complete answer leaves
// complete, are noted incomplete.
func TestSeasonSourceIncompleteAnswerMarksEveryReader(t *testing.T) {
	env := newStreamTestEnv(t)
	flagged := &seasonSource{group: "SEA"}
	rec := env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
	on := true
	seasonIncomplete(t, env, rec, flagged, &on)
	b := env.addonBackend(rec, "ix-season")
	pack := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396}, Title: "Boundary Bay", Year: 2020, Season: 1}
	ep2 := pack
	ep2.Episode = 2

	lookup := core.WithSeasonLookup(t.Context())
	packCtx, packCov := core.WithSearchCoverage(lookup)
	rels, err := b.Search(packCtx, pack, abNoReserve)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(releaseNames(rels), "Boundary.Bay.S01.1080p.WEB-DL.DDP5.1.H.264-SEA") {
		t.Fatalf("pack search releases = %q", releaseNames(rels))
	}
	if !packCov.Incomplete() {
		t.Fatal("pack search reading an incomplete season answer is not incomplete")
	}
	// An episode row reads the same answer and shows its rows.
	rels, err = b.Search(lookup, ep2, abNoReserve)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(releaseNames(rels), "Boundary.Bay.S01E02.2160p.WEB-DL.DDP5.1.H.265-SEA") {
		t.Fatalf("episode row releases = %q", releaseNames(rels))
	}
	// A second pack read of the lookup is noted incomplete too.
	packCtx, packCov = core.WithSearchCoverage(lookup)
	if _, err := b.Search(packCtx, pack, abNoReserve); err != nil {
		t.Fatal(err)
	}
	if !packCov.Incomplete() {
		t.Fatal("second pack read of an incomplete season answer is not incomplete")
	}
	if got := flagged.asked(); len(got) != 1 {
		t.Fatalf("season source calls = %v, want the one season lookup", got)
	}

	// The same answer without the flag leaves the pack search complete.
	flagged.mu.Lock()
	on = false
	flagged.mu.Unlock()
	packCtx, packCov = core.WithSearchCoverage(core.WithSeasonLookup(t.Context()))
	if _, err := b.Search(packCtx, pack, abNoReserve); err != nil {
		t.Fatal(err)
	}
	if packCov.Incomplete() {
		t.Fatal("pack search reading a complete season answer is incomplete")
	}
}

// A drawer whose season answer was incomplete shows its rows, and the next
// drawer asks the source again and shows its new answer rather than packs
// kept from the incomplete one.
func TestSeasonSourceIncompleteAnswerIsNotKept(t *testing.T) {
	env := newStreamTestEnv(t)
	ctx := t.Context()
	flagged := &seasonSource{group: "SEA"}
	rec := env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
	on := true
	seasonIncomplete(t, env, rec, flagged, &on)

	season, eps := seasonEpisodes()
	out, err := env.res.SeasonReleases(ctx, season, eps, resolver.SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	rows := rowNames(out)
	if !slices.Contains(rows[2], "Boundary.Bay.S01E02.2160p.WEB-DL.DDP5.1.H.265-SEA") || !slices.Contains(rows[1], "Boundary.Bay.S01.1080p.WEB-DL.DDP5.1.H.264-SEA") {
		t.Fatalf("rows = %v, want the incomplete answer's releases", rows)
	}

	// The source now has the rest of the season.
	const late = "Boundary.Bay.S01.2160p.WEB-DL.DDP5.1.H.265-SEA"
	flagged.mu.Lock()
	on = false
	flagged.extra = []map[string]any{nzbStream(late)}
	flagged.mu.Unlock()
	out, err = env.res.SeasonReleases(ctx, season, eps, resolver.SearchOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if got := flagged.asked(); len(got) != 2 {
		t.Fatalf("season source calls = %v, want one per drawer", got)
	}
	var packs []string
	for _, p := range out.Packs {
		packs = append(packs, p.Name)
	}
	if !slices.Contains(packs, late) {
		t.Fatalf("second drawer packs = %q, want %s from the new answer", packs, late)
	}
}

// A category search answer with "incomplete": true is shown and noted
// incomplete, and not cached: the next search asks again.
func TestCategorySearchIncompleteAnswer(t *testing.T) {
	for _, flagged := range []bool{true, false} {
		env := newStreamTestEnv(t)
		field := ""
		if flagged {
			field = `,"incomplete":true`
		}
		var calls atomic.Int32
		rec := installCategorySource(t, env, "cdn.example", func(_ context.Context, req plugins.Request) (plugins.Response, error) {
			calls.Add(1)
			return plugins.Response{Status: 200, Body: json.RawMessage(`{"streams":[{"name":"Engine","ether":{"lazy":true,"id":"r1","releaseName":"Air - Moon Safari (1998) [FLAC]","size":300000000}}]` + field + `}`)}, nil
		})
		c := indexerClient(t, env, rec.Name)
		req := core.SearchRequest{Title: "Air Moon Safari", Category: "3000"}
		for i := range 2 {
			ctx, cov := core.WithSearchCoverage(t.Context())
			rels, err := c.Search(ctx, req)
			if err != nil {
				t.Fatal(err)
			}
			if len(rels) != 1 || cov.Incomplete() != flagged {
				t.Fatalf("flagged=%v search %d: releases %+v, incomplete %v", flagged, i+1, rels, cov.Incomplete())
			}
		}
		if want := map[bool]int32{false: 1, true: 2}[flagged]; calls.Load() != want {
			t.Fatalf("flagged=%v: source asked %d times, want %d", flagged, calls.Load(), want)
		}
	}
}

// An incomplete answer is not a failure: repeated ones never pause the
// source or count as failed searches.
func TestAddonIncompleteAnswerIsNotAFailure(t *testing.T) {
	env := newStreamTestEnv(t)
	fake := &streamAddon{streams: map[string]string{"/stream/movie/tt0816692.json": `{"streams":[{"name":"Addon","title":"Movie 2014 1080p BluRay x264-GRP","infoHash":"` + abHashA + `"}],"incomplete":true}`}}
	rec := env.installSourcePlugin("community.example.partial", "Partial Source", "indexer", "", nil, fake.handle)
	var failed atomic.Int32
	t.Cleanup(env.nzb.Subscribe(func(e newznab.Event) {
		if e.Indexer == rec.Name && e.Kind == "search" && !e.Success {
			failed.Add(1)
		}
	}))
	c := indexerClient(t, env, rec.Name)
	const n = 6
	for i := range n {
		rels, err := c.Search(t.Context(), movieRequest())
		if err != nil || len(rels) != 1 {
			t.Fatalf("search %d: releases %+v, err %v", i+1, rels, err)
		}
	}
	if got := fake.asked(); len(got) != n {
		t.Fatalf("source asked %d times, want %d", len(got), n)
	}
	if n := failed.Load(); n != 0 {
		t.Fatalf("%d failed searches recorded", n)
	}
	for _, st := range env.sources.Stats(t.Context()) {
		if st.PluginID == rec.ID && st.Failures != 0 {
			t.Fatalf("source charged %d failures", st.Failures)
		}
	}
}
