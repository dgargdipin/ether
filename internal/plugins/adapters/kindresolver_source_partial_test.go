package adapters_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
)

// A kind's own resolve that searches a category source plugin, which may
// answer "incomplete": true. The kind hands back one source per candidate.
type partialKindEnv struct {
	env      *streamTestEnv
	h        *kindTestHarness
	kr       *adapters.KindResolver
	item     core.KindItem
	resolves atomic.Int32
	search   atomic.Pointer[core.SourceQuery]
	// stopOnRows makes a streaming search stop ("stop") or cancel
	// ("cancel") as soon as it has rows.
	stopOnRows string
}

const (
	partialKindPlugin = "community.example.partialkind"
	partialQuery      = "Air Moon Safari"
)

// partialRelease is a lazy release a category source answers for partialQuery.
func partialRelease(id string) string {
	return `{"name":"Engine","ether":{"lazy":true,"id":"` + id + `","releaseName":"Air - Moon Safari (1998) [FLAC ` + id + `]","size":300000000}}`
}

func partialAnswer(flagged bool, ids ...string) string {
	rows := make([]string, len(ids))
	for i, id := range ids {
		rows[i] = partialRelease(id)
	}
	body := `{"streams":[` + strings.Join(rows, ",") + `]`
	if flagged {
		body += `,"incomplete":true`
	}
	return body + `}`
}

// installCategorySourceAs is installCategorySource under another plugin ID.
func installCategorySourceAs(t *testing.T, env *streamTestEnv, id, name string, handler func(context.Context, plugins.Request) (plugins.Response, error)) {
	t.Helper()
	env.mu.Lock()
	env.rts[id] = &fakePluginRuntime{handler: handler}
	env.mu.Unlock()
	raw, _ := json.Marshal(map[string]any{
		"id": id, "version": "1.0.0", "name": name,
		"ether": map[string]any{
			"protocol": 1, "kind": "source", "summary": "Finds releases on the owner's engine",
			"capabilities": []string{"stream_source"},
			"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
			"permissions":  map[string]any{"network": []string{"engine.example"}},
			"contributes": map[string]any{"source": map[string]any{
				"class": "indexer", "search": map[string]any{"categories": []int{3000}, "lookups": []string{"album"}},
			}},
		},
	})
	prev, err := env.mgr.PreviewInstall(context.Background(), plugins.Source{Kind: "studio", Manifest: raw, Files: map[string][]byte{"dist/plugin.js": []byte("// plugin")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.mgr.Install(context.Background(), prev, plugins.InstallOptions{AcceptAddedPermissions: true}); err != nil {
		t.Fatal(err)
	}
}

// scriptedSource answers each category search with the next body in turn
// (the last one repeats); a body "fail" answers 500, and gate, when set,
// holds the answer until it closes.
type scriptedSource struct {
	bodies []string
	asked  atomic.Int32
	gate   chan struct{}
}

func (s *scriptedSource) handle(ctx context.Context, req plugins.Request) (plugins.Response, error) {
	if req.Path != "/ether/search" {
		return plugins.Response{Status: 404}, nil
	}
	n := int(s.asked.Add(1)) - 1
	if s.gate != nil {
		select {
		case <-s.gate:
		case <-ctx.Done():
			return plugins.Response{}, ctx.Err()
		}
	}
	body := s.bodies[min(n, len(s.bodies)-1)]
	if body == "fail" {
		return plugins.Response{Status: 500}, nil
	}
	return plugins.Response{Status: 200, Body: json.RawMessage(body)}, nil
}

func newPartialKindEnv(t *testing.T, preparingWait time.Duration, wrap ...func(*adapters.StreamSources) core.Indexer) *partialKindEnv {
	t.Helper()
	return newPartialKindEnvWithRuntime(t, preparingWait, nil, wrap...)
}

func newPartialKindEnvWithRuntime(t *testing.T, preparingWait time.Duration, remoteFactory func(*partialKindEnv) plugins.RuntimeFactory, wrap ...func(*adapters.StreamSources) core.Indexer) *partialKindEnv {
	t.Helper()
	p := &partialKindEnv{env: newStreamTestEnv(t), h: newKindTestHarness(t, 0, nil)}
	p.search.Store(&core.SourceQuery{Kind: "indexer_search", Query: partialQuery, Category: "3000"})
	var indexer core.Indexer = p.env.sources
	for _, w := range wrap {
		indexer = w(p.env.sources)
	}
	p.kr = adapters.NewKindResolver(adapters.KindResolverDeps{
		Manager:       p.h.mgr,
		Libraries:     p.h.libs,
		Items:         p.h.items,
		Blobs:         p.h.blobs,
		Catalog:       p.h.catalog,
		Indexer:       indexer,
		Resolver:      p.env.res,
		PreparingWait: preparingWait,
	})
	t.Cleanup(p.kr.Close)
	p.h.rt.callContext = func(callCtx context.Context, req plugins.Request) (plugins.Response, error) {
		switch req.Path {
		case "/ether/health":
			return plugins.Response{Status: 200, Body: json.RawMessage(`{"status":"ok"}`)}, nil
		case "/ether/v1/kinds/recordings/resolve":
			p.resolves.Add(1)
			q := *p.search.Load()
			res, err := p.kr.ResolveSourcesWithResult(callCtx, partialKindPlugin, q)
			if err != nil {
				return plugins.Response{}, err
			}
			cands := res.Candidates
			for q.Stream && res.Done != nil && !*res.Done {
				if len(cands) > 0 && p.stopOnRows != "" {
					// Stop on the first rows, leaving the search running
					// or cancelling it.
					if p.stopOnRows == "cancel" {
						if _, err := p.kr.ResolveSourcesWithResult(callCtx, partialKindPlugin, core.SourceQuery{Kind: "indexer_search_cancel", SearchID: res.SearchID}); err != nil {
							return plugins.Response{}, err
						}
					}
					break
				}
				// Each poll hands back the rows that arrived since the last.
				res, err = p.kr.ResolveSourcesWithResult(callCtx, partialKindPlugin, core.SourceQuery{Kind: "indexer_search_results", SearchID: res.SearchID, WaitMS: 200})
				if err != nil {
					return plugins.Response{}, err
				}
				cands = append(cands, res.Candidates...)
			}
			sources := make([]core.PlayableSource, 0, len(cands))
			for i, c := range cands {
				sources = append(sources, core.PlayableSource{
					ID: c.Title, Pattern: "range", MIME: "video/mp4", Size: 13,
					URL: fmt.Sprintf("https://media.example/%d.mp4", i),
				})
			}
			raw, _ := json.Marshal(core.KindResolveResponse{TTLSec: 600, Sources: sources})
			return plugins.Response{Status: 200, Body: raw}, nil
		}
		return plugins.Response{Status: 200, Body: json.RawMessage(`{"items":[]}`)}, nil
	}

	decl := recordingsKindDecl(true)
	levels := decl["levels"].([]map[string]any)
	decl["levels"] = append(levels,
		map[string]any{"key": "video", "label": "Video", "parent": "album", "playable": true, "media": "video", "role": "movie"})
	decl["sync"] = map[string]any{"mode": "push"}
	runtime := map[string]any{"kind": "hosted", "entry": "dist/plugin.js"}
	if remoteFactory != nil {
		runtime = map[string]any{"kind": "remote"}
		p.h.mgr.RegisterRuntime("remote", remoteFactory(p))
		p.h.mgr.SetKindBackends(plugins.KindBackends{
			KindUpsert:           p.h.items.KindUpsert,
			KindItems:            p.h.items.KindItems,
			ResolveSourcesResult: p.kr.ResolveSourcesWithResult,
		})
	}
	installStudioManifest(t, p.h.mgr, map[string]any{
		"id": partialKindPlugin, "version": "1.0.0", "name": "Partial Concerts",
		"ether": map[string]any{
			"protocol":     1,
			"kind":         "content",
			"summary":      "Kind resolve over a partial source answer",
			"runtime":      runtime,
			"capabilities": []string{"catalog_provider", "kind_resolver"},
			"permissions":  map[string]any{"network": []string{"media.example"}, "sources": "search"},
			"strings":      map[string]any{"en": "i18n/en.json"},
			"contributes":  map[string]any{"mediaKinds": []map[string]any{decl}},
		},
	}, map[string][]byte{"i18n/en.json": []byte(`{"lib_name":"Concerts"}`)})
	ctx := context.Background()
	if _, err := p.h.mgr.HostFor(partialKindPlugin).KindUpsert(ctx, "recordings", []core.KindItem{
		{ID: "alb-1", Level: "album", Title: "Concerts"},
		{ID: "video-1", Level: "video", ParentID: "alb-1", Index: 1, Title: "Moon Safari Live", Playable: true},
	}); err != nil {
		t.Fatal(err)
	}
	item, _, err := p.h.items.GetByExternal(ctx, partialKindPlugin, "recordings", "video-1")
	if err != nil {
		t.Fatal(err)
	}
	p.item = item
	return p
}

// sources lists the item's versions through the kind's own resolve and
// returns how many sources it offered (the Auto row is not counted).
func (p *partialKindEnv) sources(t *testing.T) int {
	t.Helper()
	vs, err := p.kr.KindVersions(context.Background(), &core.Viewer{ID: 1, IsOwner: true}, p.item.Key, nil, true)
	if err != nil {
		t.Fatalf("KindVersions: %v", err)
	}
	return max(0, len(vs)-1)
}

func (p *partialKindEnv) negativeSaved(t *testing.T) bool {
	t.Helper()
	_, found, err := p.h.items.GetPartResolution(context.Background(), p.item.Ref, nil)
	if err != nil && !errors.Is(err, core.ErrNotAvailable) {
		t.Fatal(err)
	}
	return found
}

// An empty answer its source flagged incomplete is not "not available yet":
// nothing is kept for 60 seconds, and the next resolve asks the source again
// and gets the row it found since.
func TestKindResolveAsksAgainAfterFlaggedEmptyAnswer(t *testing.T) {
	p := newPartialKindEnv(t, 0)
	src := &scriptedSource{bodies: []string{partialAnswer(true), partialAnswer(false, "r1")}}
	installCategorySourceAs(t, p.env, "community.example.engine", "Engine", src.handle)

	if n := p.sources(t); n != 0 {
		t.Fatalf("first resolve offered %d sources, want none", n)
	}
	if p.negativeSaved(t) {
		t.Fatal("a flagged empty answer was saved as not available")
	}
	if n := p.sources(t); n != 1 {
		t.Fatalf("second resolve offered %d sources, want the new row", n)
	}
	if got := src.asked.Load(); got != 2 {
		t.Fatalf("source asked %d times, want 2", got)
	}
}

// Candidates from a flagged answer are served but not kept: the next resolve
// asks again and returns both rows, not the one it saw first.
func TestKindResolveDoesNotKeepCandidatesFromFlaggedAnswer(t *testing.T) {
	p := newPartialKindEnv(t, 0)
	src := &scriptedSource{bodies: []string{partialAnswer(true, "r1"), partialAnswer(false, "r1", "r2")}}
	installCategorySourceAs(t, p.env, "community.example.engine", "Engine", src.handle)

	if n := p.sources(t); n != 1 {
		t.Fatalf("first resolve offered %d sources, want 1", n)
	}
	if n := p.sources(t); n != 2 {
		t.Fatalf("second resolve offered %d sources, want 2", n)
	}
	if got := p.resolves.Load(); got != 2 {
		t.Fatalf("kind resolved %d times, want 2", got)
	}
	// The complete answer is kept as usual.
	if n := p.sources(t); n != 2 || p.resolves.Load() != 2 {
		t.Fatalf("third resolve offered %d sources after %d resolves, want the kept two", n, p.resolves.Load())
	}
}

// A source that does not answer the category is skipped. Beside a complete
// empty answer that is still "not available yet", not a preparing loop.
func TestKindResolveUnsupportedSkipBesideCompleteEmptyIsNotAvailable(t *testing.T) {
	p := newPartialKindEnv(t, 0)
	src := &scriptedSource{bodies: []string{partialAnswer(false)}}
	installCategorySourceAs(t, p.env, "community.example.engine", "Engine", src.handle)
	titles := &streamAddon{}
	p.env.installSourcePlugin("community.example.titles", "Titles Only", "indexer", "", nil, titles.handle)

	if n := p.sources(t); n != 0 {
		t.Fatalf("resolve offered %d sources, want none", n)
	}
	if !p.negativeSaved(t) {
		t.Fatal("a complete empty answer was not saved as not available")
	}
	if n := p.sources(t); n != 0 || p.resolves.Load() != 1 || src.asked.Load() != 1 {
		t.Fatalf("second resolve: %d sources, %d resolves, source asked %d times; want the kept miss", n, p.resolves.Load(), src.asked.Load())
	}
	if got := titles.asked(); len(got) != 0 {
		t.Fatalf("title-only source was asked %v", got)
	}
}

// A play's resolve that left the source pending and finds a flagged empty
// answer on its next slice (the late continuation) keeps preparing.
func TestKindResolveLateContinuationFlaggedEmptyKeepsPreparing(t *testing.T) {
	p := newPartialKindEnv(t, 1500*time.Millisecond)
	src := &scriptedSource{bodies: []string{partialAnswer(true)}, gate: make(chan struct{})}
	installCategorySourceAs(t, p.env, "community.example.engine", "Engine", src.handle)
	p.search.Store(&core.SourceQuery{Kind: "indexer_search", Query: partialQuery, Category: "3000", TimeoutMS: 50})
	go func() {
		// Answer once the first slice has reported the source pending.
		for p.resolves.Load() < 1 {
			time.Sleep(5 * time.Millisecond)
		}
		time.Sleep(100 * time.Millisecond)
		close(src.gate)
	}()

	ctx := core.WithIndexerPurpose(context.Background(), core.IndexerPurposePlayback)
	_, err := p.kr.OpenKind(ctx, &core.Viewer{ID: 1, IsOwner: true}, p.item.Key, nil)
	if errors.Is(err, core.ErrNotAvailable) || !(errors.Is(err, core.ErrPreparing) || errors.Is(err, core.ErrPrepareSlow)) {
		t.Fatalf("OpenKind error = %v, want preparing", err)
	}
	if p.resolves.Load() < 2 {
		t.Fatalf("kind resolved %d times, want the continuation slice too", p.resolves.Load())
	}
	if p.negativeSaved(t) {
		t.Fatal("a flagged empty continuation was saved as not available")
	}
}

// A streaming search whose terminal poll carries a flagged empty answer is
// not "not available yet" either.
func TestKindResolveStreamingFlaggedEmptyIsNotKept(t *testing.T) {
	p := newPartialKindEnv(t, 0)
	src := &scriptedSource{bodies: []string{partialAnswer(true), partialAnswer(false, "r1")}}
	installCategorySourceAs(t, p.env, "community.example.engine", "Engine", src.handle)
	p.search.Store(&core.SourceQuery{Kind: "indexer_search", Query: partialQuery, Category: "3000", Stream: true})

	if n := p.sources(t); n != 0 {
		t.Fatalf("first resolve offered %d sources, want none", n)
	}
	if p.negativeSaved(t) {
		t.Fatal("a flagged empty streaming answer was saved as not available")
	}
	if n := p.sources(t); n != 1 || src.asked.Load() != 2 {
		t.Fatalf("second resolve offered %d sources after %d asks, want the new row", n, src.asked.Load())
	}
}

// Ether's own early return (firstResults, a slow source left pending) and a
// plainly failed lookup keep the candidates for the next resolve, as before.
func TestKindResolveKeepsCandidatesAfterOwnEarlyReturnOrFailedLookup(t *testing.T) {
	zero := 0
	for _, tc := range []struct {
		name  string
		other *scriptedSource
		query core.SourceQuery
	}{
		{
			name:  "first results",
			other: &scriptedSource{bodies: []string{partialAnswer(false, "r2")}, gate: make(chan struct{})},
			query: core.SourceQuery{Kind: "indexer_search", Query: partialQuery, Category: "3000", FirstResults: true, SettleMS: &zero},
		},
		{
			name:  "failed lookup",
			other: &scriptedSource{bodies: []string{"fail"}},
			query: core.SourceQuery{Kind: "indexer_search", Query: partialQuery, Category: "3000"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := newPartialKindEnv(t, 0)
			if tc.other.gate != nil {
				defer close(tc.other.gate)
			}
			src := &scriptedSource{bodies: []string{partialAnswer(false, "r1")}}
			installCategorySourceAs(t, p.env, "community.example.engine", "Engine", src.handle)
			installCategorySourceAs(t, p.env, "community.example.other", "Other", tc.other.handle)
			q := tc.query
			p.search.Store(&q)

			if n := p.sources(t); n != 1 {
				t.Fatalf("first resolve offered %d sources, want 1", n)
			}
			if n := p.sources(t); n != 1 || p.resolves.Load() != 1 {
				t.Fatalf("second resolve offered %d sources after %d resolves, want the kept candidate", n, p.resolves.Load())
			}
		})
	}
}

// heldArrivals holds the first delivery of rows to a streaming search until
// release closes, as a slow consumer of the first rows would.
type heldArrivals struct {
	*adapters.StreamSources
	held    atomic.Bool
	release chan struct{}
}

func (h *heldArrivals) SearchWith(ctx context.Context, req core.SearchRequest, arrived func([]core.Release)) ([]core.Release, error) {
	return h.StreamSources.SearchWith(ctx, req, func(batch []core.Release) {
		arrived(batch)
		if h.held.CompareAndSwap(false, true) {
			<-h.release
		}
	})
}

// A streaming search that stops or cancels on the first rows of a flagged
// answer already sees that answer's status: the rows are served, not kept.
func TestKindResolveStreamingStopOnFirstRowsDoesNotKeepFlaggedRows(t *testing.T) {
	for _, stop := range []string{"stop", "cancel"} {
		t.Run(stop, func(t *testing.T) {
			held := &heldArrivals{release: make(chan struct{})}
			p := newPartialKindEnv(t, 0, func(s *adapters.StreamSources) core.Indexer {
				held.StreamSources = s
				return held
			})
			t.Cleanup(func() { close(held.release) }) // before the resolver closes
			src := &scriptedSource{bodies: []string{partialAnswer(true, "r1"), partialAnswer(false, "r1", "r2")}}
			installCategorySourceAs(t, p.env, "community.example.engine", "Engine", src.handle)
			p.search.Store(&core.SourceQuery{Kind: "indexer_search", Query: partialQuery, Category: "3000", Stream: true})
			p.stopOnRows = stop

			if n := p.sources(t); n != 1 {
				t.Fatalf("first resolve offered %d sources, want 1", n)
			}
			if n := p.sources(t); n != 2 || src.asked.Load() != 2 {
				t.Fatalf("second resolve offered %d sources after %d asks, want both rows asked again", n, src.asked.Load())
			}
		})
	}
}

// An episode that reads a season answer its source flagged incomplete
// carries the source's partial mark, as the pack search does.
func TestSeasonEpisodeReaderNotesSourcePartial(t *testing.T) {
	env := newStreamTestEnv(t)
	flagged := &seasonSource{group: "SEA"}
	rec := env.installSeasonSource("community.example.seasons", "Season Source", true, flagged)
	on := true
	seasonIncomplete(t, env, rec, flagged, &on)
	b := env.addonBackend(rec, "ix-season")
	ep2 := core.SearchRequest{Type: core.TypeEpisode, IDs: core.IDs{IMDB: seasonShowIMDB, TMDB: 1396}, Title: "Boundary Bay", Year: 2020, Season: 1, Episode: 2}
	ctx, partial := core.WithSourcePartial(core.WithSeasonLookup(t.Context()))
	if _, err := b.Search(ctx, ep2, abNoReserve); err != nil {
		t.Fatal(err)
	}
	if !partial.Load() {
		t.Fatal("episode reading a flagged season answer has no source partial mark")
	}
}
