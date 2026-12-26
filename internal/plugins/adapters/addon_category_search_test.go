package adapters_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/kindstream"
	"github.com/braedonsaunders/ether/internal/newznab"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/vault"
	sdk "github.com/braedonsaunders/ether/sdk/go"
)

// A source plugin that declared category 3000 answers a Music
// indexer_search, lists the release's files and opens the chosen file as a
// Range stream on its own network host; an undeclared source plugin is
// never asked (#792).
func TestCategorySearchReachesOnlyDeclaredSourcePlugins(t *testing.T) {
	env := newStreamTestEnv(t)
	ctx := context.Background()
	track := bytes.Repeat([]byte("fLaC-track-bytes-"), 4096)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "02 Sexy Boy.flac", time.Time{}, bytes.NewReader(track))
	}))
	defer srv.Close()
	srvURL, _ := url.Parse(srv.URL)

	var mu sync.Mutex
	var asked []plugins.Request
	declared := installCategorySource(t, env, srvURL.Hostname(), func(_ context.Context, req plugins.Request) (plugins.Response, error) {
		mu.Lock()
		asked = append(asked, req)
		mu.Unlock()
		switch {
		case req.Path == "/ether/search":
			return plugins.Response{Status: 200, Body: json.RawMessage(`{"streams":[
				{"name":"Engine","ether":{"lazy":true,"id":"r1","releaseName":"Air - Moon Safari (1998) [FLAC]","size":300000000}},
				{"name":"Engine","url":"https://cdn.example/plain.flac"}]}`)}, nil
		case req.Path == "/ether/files/r1":
			return plugins.Response{Status: 200, Body: json.RawMessage(`{"files":[{"path":"01 La femme d'argent.flac","size":100},{"path":"02 Sexy Boy.flac","size":90}]}`)}, nil
		case req.Path == "/ether/open/r1" && req.Query["file"] == "02 Sexy Boy.flac":
			return plugins.Response{Status: 200, Body: json.RawMessage(`{"url":"` + srv.URL + `/stream/r1/1"}`)}, nil
		case req.Path == "/ether/open/r1":
			return plugins.Response{Status: 200, Body: json.RawMessage(`{"url":"http://elsewhere.example/stream/r1/0"}`)}, nil
		}
		return plugins.Response{Status: 404}, nil
	})
	undeclared := &streamAddon{}
	env.installSourcePlugin("community.example.titles", "Titles Only", "indexer", "", nil, undeclared.handle)

	kr := adapters.NewKindResolver(adapters.KindResolverDeps{Manager: env.mgr, Indexer: env.sources, Sources: env.sources, Resolver: env.res, Engine: env.media})
	res, err := kr.ResolveSourcesWithResult(ctx, "community.example.music", core.SourceQuery{
		Kind: "indexer_search", Query: "Air Moon Safari", Category: "3000",
		Lookup: &core.SourceLookup{Type: "album", Fields: map[string]string{"artist": "Air", "title": "Moon Safari"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) != 1 {
		t.Fatalf("candidates = %+v, want the one lazy release", res.Candidates)
	}
	cand := res.Candidates[0]
	if cand.PluginRelease == nil || cand.PluginRelease.Plugin != declared.ID || cand.PluginRelease.ID != "r1" || cand.Category != 3000 || cand.Title != "Air - Moon Safari (1998) [FLAC]" {
		t.Fatalf("candidate = %+v", cand)
	}
	if got := undeclared.asked(); len(got) != 0 {
		t.Fatalf("undeclared source plugin was asked %v", got)
	}
	mu.Lock()
	q := asked[0].Query
	mu.Unlock()
	if q["category"] != "3000" || q["query"] != "Air Moon Safari" || q["lookup"] != "album" || q["lookup.artist"] != "Air" {
		t.Fatalf("search query = %v", q)
	}

	files, err := kr.ResolveSources(ctx, "community.example.music", core.SourceQuery{Kind: "release_files", Candidate: &cand})
	if err != nil || len(files) != 1 || len(files[0].Files) != 2 || files[0].Files[1].Path != "02 Sexy Boy.flac" {
		t.Fatalf("release_files = %+v, %v", files, err)
	}

	ms, err := kr.OpenReleaseSource(ctx, core.PlayableSource{ID: "t2", Pattern: "release", MIME: "audio/flac", Release: &core.ReleaseHint{Candidate: &cand, File: "02 Sexy Boy.flac"}})
	if err != nil {
		t.Fatal(err)
	}
	defer ms.Close()
	got := make([]byte, 16)
	if _, err := ms.ReadAt(got, 17); err != nil || ms.Size() != int64(len(track)) || !bytes.Equal(got, track[17:33]) {
		t.Fatalf("read %q size %d err %v", got, ms.Size(), err)
	}

	// The plugin cannot point Ether at a host outside its permissions.
	if _, err := kr.OpenReleaseSource(ctx, core.PlayableSource{ID: "t1", Pattern: "release", Release: &core.ReleaseHint{Candidate: &cand}}); !errors.Is(err, kindstream.ErrHostNotAllowed) {
		t.Fatalf("open on an undeclared host: %v", err)
	}
}

func TestCategorySourceNZBConformance(t *testing.T) {
	ctx := t.Context()
	env := newStreamTestEnvWithVault(t, true)
	var grabs, titleLookups atomic.Int32
	const password = "archive-password"
	const document = `<nzb><file subject="Track01.flac"><groups><group>test</group></groups><segments><segment bytes="100" number="1">category-fixture@test</segment></segments></file></nzb>`
	rec := installCategorySource(t, env, "example.com", func(_ context.Context, req plugins.Request) (plugins.Response, error) {
		switch req.Path {
		case "/ether/search":
			body, err := json.Marshal(sdk.SourceSearchResponse{Streams: []sdk.StreamItem{
				sdk.SourceNZBStream("album-1", "Artist - Album (2024) [FLAC]", password),
			}})
			return plugins.Response{Status: 200, Body: body}, err
		case "/ether/nzb/album-1":
			grabs.Add(1)
			body, err := json.Marshal(document)
			return plugins.Response{Status: 200, Body: body}, err
		default:
			if strings.HasPrefix(req.Path, "/stream/") {
				titleLookups.Add(1)
			}
			return plugins.Response{Status: 404}, nil
		}
	})
	if _, err := env.nzb.Search(ctx, core.SearchRequest{Type: core.TypeMovie, Title: "Fixture", IDs: core.IDs{IMDB: "tt0012349"}}); err != nil {
		t.Fatal(err)
	}
	if titleLookups.Load() != 0 {
		t.Fatal("category-only plugin received a title lookup")
	}

	releases, err := env.nzb.Search(ctx, core.SearchRequest{Title: "Artist Album", Category: "3000"})
	if err != nil || len(releases) != 1 {
		t.Fatalf("category search returned %d releases: %v", len(releases), err)
	}
	rel := releases[0]
	if rel.Protocol != core.ProtocolUsenet || !rel.Password || grabs.Load() != 0 {
		t.Fatal("expected a passworded Usenet release and a deferred grab")
	}
	refs, _ := env.nzb.PluginReleaseReferences(ctx, releases)
	// The same NZB can already belong to another indexer in the vault.
	other := core.Release{ID: "other", IndexerID: "other", Name: rel.Name}
	otherKey, err := env.vault.Put(ctx, vault.PutRequest{Release: other, NZB: []byte(document)})
	if err != nil {
		t.Fatal(err)
	}
	body, permanent, err := env.nzb.RequestPluginNZB(ctx, refs[0], rel)
	if err != nil || permanent == "" || grabs.Load() != 1 {
		t.Fatalf("first request: %d grabs, error %v", grabs.Load(), err)
	}
	parsed, err := nzb.Parse(body)
	if err != nil || parsed.Password() != password {
		t.Fatal("archive password did not reach the vault document")
	}
	if _, name := env.nzb.PluginReleaseIndexer(ctx, core.Release{NZBRef: permanent}); name != rec.Name {
		t.Fatalf("source label = %q, want %q", name, rec.Name)
	}
	// The plugin's NZB lives under its own vault key: the indexer's record
	// never receives the plugin's archive password.
	if stored, err := env.vault.Get(ctx, otherKey); err != nil || stored.Password != "" {
		t.Fatalf("indexer record after the plugin grab: password set %v, error %v", err == nil && stored.Password != "", err)
	}

	env.vault.(vault.Capper).SetCapBytes(1)
	pressure := core.Release{ID: "pressure", IndexerID: "other", Name: "Quota pressure"}
	otherDoc := strings.Replace(document, "category-fixture@test", "quota-pressure@test", 1)
	if _, err := env.vault.Put(ctx, vault.PutRequest{Release: pressure, NZB: []byte(otherDoc)}); err != nil {
		t.Fatal(err)
	}
	// Indexer quota still evicts the indexer's record; the plugin's survives.
	if _, err := env.vault.Entry(ctx, otherKey); !errors.Is(err, vault.ErrNotFound) {
		t.Fatalf("indexer quota kept the indexer record: %v", err)
	}
	if _, _, err := env.nzb.RequestPluginNZB(newznab.WithVaultedPluginNZB(ctx), refs[0], rel); err != nil {
		t.Fatalf("vault-only replay: %v", err)
	}
	if _, err := env.nzb.FetchNZB(ctx, rel); err != nil || grabs.Load() != 1 {
		t.Fatalf("repeat request: %d grabs, error %v", grabs.Load(), err)
	}
}

func installCategorySource(t *testing.T, env *streamTestEnv, host string, handler func(context.Context, plugins.Request) (plugins.Response, error)) plugins.Record {
	t.Helper()
	return installCategoryRuntime(t, env, host, false, handler, map[string]any{"kind": "hosted", "entry": "dist/plugin.js"})
}

func installCategoryRuntime(t *testing.T, env *streamTestEnv, host string, background bool, handler func(context.Context, plugins.Request) (plugins.Response, error), runtime map[string]any) plugins.Record {
	t.Helper()
	const id = "community.example.engine"
	env.mu.Lock()
	env.rts[id] = &fakePluginRuntime{handler: handler}
	env.mu.Unlock()
	search := map[string]any{"categories": []int{3000}, "lookups": []string{"album"}}
	if background {
		search["background"] = true
	}
	raw, _ := json.Marshal(map[string]any{
		"id": id, "version": "1.0.0", "name": "Engine", "types": []string{"movie", "series"},
		"ether": map[string]any{
			"protocol": 1, "kind": "source", "summary": "Finds releases on the owner's engine",
			"capabilities": []string{"stream_source"},
			"runtime":      runtime,
			"permissions":  map[string]any{"network": []string{host}},
			"contributes": map[string]any{"source": map[string]any{
				"class": "indexer", "search": search,
			}},
		},
	})
	prev, err := env.mgr.PreviewInstall(context.Background(), plugins.Source{Kind: "studio", Manifest: raw, Files: map[string][]byte{"dist/plugin.js": []byte("// plugin")}})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := env.mgr.Install(context.Background(), prev, plugins.InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	if rec.Manifest.SourceSearch() == nil {
		t.Fatal("install dropped the search declaration")
	}
	return rec
}

// #1131: a file inside an owner-granted folder answered on a category
// search becomes a candidate a kind can hand back, list and open; a file
// outside the grants is skipped, and revoking the grant makes the handed
// back candidate unavailable instead of opening it.
func TestCategorySearchOffersOwnerFolderFile(t *testing.T) {
	env := newStreamTestEnv(t)
	ctx := context.Background()
	granted := t.TempDir()
	movie := granted + "/Sky.Harbour.2024.1080p.WEB-DL.mkv"
	payload := bytes.Repeat([]byte("folder-movie-"), 2048)
	if err := os.WriteFile(movie, payload, 0o600); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir() + "/Secret.2024.1080p.WEB-DL.mkv"
	if err := os.WriteFile(outside, payload, 0o600); err != nil {
		t.Fatal(err)
	}

	const id = "community.example.folderfilms"
	env.mu.Lock()
	env.rts[id] = &fakePluginRuntime{handler: func(_ context.Context, req plugins.Request) (plugins.Response, error) {
		if req.Path != "/ether/search" {
			return plugins.Response{Status: 404}, nil
		}
		st := func(name string, ether map[string]any) map[string]any {
			return map[string]any{"name": "Folder", "ether": ether}
		}
		body, _ := json.Marshal(map[string]any{"streams": []map[string]any{
			st("granted", map[string]any{"file": movie, "releaseName": "Sky.Harbour.2024.1080p.WEB-DL-GRP", "languages": []string{"en"}}),
			st("outside", map[string]any{"file": outside, "releaseName": "Secret.2024.1080p.WEB-DL-GRP"}),
		}})
		return plugins.Response{Status: 200, Body: body}, nil
	}}
	env.mu.Unlock()
	raw, _ := json.Marshal(map[string]any{
		"id": id, "version": "1.0.0", "name": "Folder Films",
		"ether": map[string]any{
			"protocol": 1, "kind": "source", "summary": "Films the owner keeps in a granted folder",
			"capabilities": []string{"stream_source"},
			"runtime":      map[string]any{"kind": "hosted", "entry": "dist/plugin.js"},
			"permissions":  map[string]any{"folders": "read"},
			"contributes": map[string]any{"source": map[string]any{
				"class": "direct", "search": map[string]any{"categories": []int{2000}},
			}},
		},
	})
	prev, err := env.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: raw, Files: map[string][]byte{"dist/plugin.js": []byte("// plugin")}})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := env.mgr.Install(ctx, prev, plugins.InstallOptions{AcceptAddedPermissions: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := env.mgr.SetGrants(ctx, rec.ID, plugins.Grants{Folders: []string{granted}}); err != nil {
		t.Fatal(err)
	}

	sealer, err := config.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	refs := newznab.NewManager(store.OpenTest(t), nil, newznab.Options{PluginReferences: sealer})
	t.Cleanup(refs.Close)

	kr := adapters.NewKindResolver(adapters.KindResolverDeps{Manager: env.mgr, Indexer: env.sources, Sources: env.sources, PluginNZBs: refs, Resolver: env.res, Engine: env.media})
	res, err := kr.ResolveSourcesWithResult(ctx, "community.example.films", core.SourceQuery{
		Kind: "indexer_search", Query: "Sky Harbour", Category: "2000",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Candidates) != 1 {
		t.Fatalf("candidates = %+v, want only the granted file", res.Candidates)
	}
	cand := res.Candidates[0]
	if cand.PluginRelease == nil || cand.PluginRelease.Plugin != rec.ID || !strings.HasPrefix(cand.PluginRelease.ID, core.PluginFileRefPrefix) {
		t.Fatalf("candidate = %+v", cand)
	}
	// The path never leaves Ether: nothing a caller plugin receives may
	// contain the granted folder or the file's path in it.
	wire, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(wire), granted) || strings.Contains(string(wire), movie) {
		t.Fatalf("candidate payload leaks the folder path: %s", wire)
	}
	// A reference minted for one plugin does not resolve for another.
	rawRef := strings.TrimPrefix(cand.PluginRelease.ID, core.PluginFileRefPrefix)
	if _, err := refs.ResolvePluginFolderFile(ctx, "community.example.other", rawRef); err == nil {
		t.Fatalf("folder reference resolved for the wrong plugin")
	}
	if cand.Size != int64(len(payload)) {
		t.Fatalf("candidate size = %d, want %d", cand.Size, len(payload))
	}

	files, err := kr.ResolveSources(ctx, "community.example.films", core.SourceQuery{Kind: "release_files", Candidate: &cand})
	if err != nil || len(files) != 1 || len(files[0].Files) != 1 || files[0].Files[0].Path != "Sky.Harbour.2024.1080p.WEB-DL.mkv" || files[0].Files[0].Size != int64(len(payload)) {
		t.Fatalf("release_files = %+v, %v", files, err)
	}

	ms, err := kr.OpenReleaseSource(ctx, core.PlayableSource{ID: "m1", Pattern: "release", MIME: "video/x-matroska", Release: &core.ReleaseHint{Candidate: &cand}})
	if err != nil {
		t.Fatal(err)
	}
	got := make([]byte, 16)
	if _, err := ms.ReadAt(got, 5); err != nil || ms.Size() != int64(len(payload)) || !bytes.Equal(got, payload[5:21]) {
		t.Fatalf("read %q size %d err %v", got, ms.Size(), err)
	}
	_ = ms.Close()

	// Normal sources stay as the fallback once the grant is gone: the
	// handed-back candidate reports unavailable, never opens the file.
	if err := env.mgr.SetGrants(ctx, rec.ID, plugins.Grants{Folders: []string{granted}, Revoked: []string{"folders"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := kr.OpenReleaseSource(ctx, core.PlayableSource{ID: "m1", Pattern: "release", Release: &core.ReleaseHint{Candidate: &cand}}); !errors.Is(err, core.ErrSourceUnavailable) {
		t.Fatalf("open after revoke: %v", err)
	}
}

func TestCategorySearchReportsMissingPluginRecord(t *testing.T) {
	env := newStreamTestEnv(t)
	env.nzb.Reload([]config.Indexer{
		{ID: "missing", Name: "Missing Plugin", Kind: config.IndexerKindAddon, Plugin: "community.example.missing", Enabled: true},
	})
	kr := adapters.NewKindResolver(adapters.KindResolverDeps{Manager: env.mgr, Indexer: env.sources, Sources: env.sources})
	res, err := kr.ResolveSourcesWithResult(t.Context(), "community.example.music", core.SourceQuery{
		Kind: "indexer_search", Query: "Air Moon Safari", Category: "3000",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Indexers) != 1 || res.Indexers[0].Status != core.IndexerStatusError || res.Indexers[0].Error != "search_failed" {
		t.Fatalf("sources.resolve indexers = %+v, want error/search_failed", res.Indexers)
	}
}

func TestBackgroundCategorySearchOptIn(t *testing.T) {
	for _, tc := range []struct {
		name    string
		enabled bool
	}{
		{name: "skipped by default"},
		{name: "opted in", enabled: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newStreamTestEnv(t)
			runtime := map[string]any{"kind": "hosted", "entry": "dist/plugin.js"}
			var calls atomic.Int32
			rec := installCategoryRuntime(t, env, "media.example", tc.enabled, func(_ context.Context, req plugins.Request) (plugins.Response, error) {
				if req.Path != "/ether/search" {
					return plugins.Response{Status: 404}, nil
				}
				calls.Add(1)
				return plugins.Response{Status: 200, Body: json.RawMessage(`{"streams":[{"ether":{"lazy":true,"id":"r1","releaseName":"` + req.Query["purpose"] + `","size":300000000}}]}`)}, nil
			}, runtime)
			if rec.Manifest.SourceSearch().Background != tc.enabled {
				t.Fatal("install did not preserve the background opt-in")
			}
			cfg := config.Indexer{Enabled: true, ID: "ix", Name: "Engine", Kind: config.IndexerKindAddon, Plugin: rec.ID, DailyLimit: 100}
			client := newznab.New(cfg, nil, newznab.Options{Backend: env.sources.Backend})
			req := core.SearchRequest{Title: "Air", Category: "3000"}
			ctx := t.Context()
			warm := core.WithUnattendedSearch(core.WithIndexerPurpose(ctx, core.IndexerPurposeWarmup))

			if _, err := client.Search(core.WithCachedIndexerSearch(warm), req); !errors.Is(err, core.ErrForegroundOnly) || calls.Load() != 0 {
				t.Fatalf("explicit cache-only search made %d calls, error %v", calls.Load(), err)
			}
			rows, err := client.Search(warm, req)
			if tc.enabled {
				if err != nil || len(rows) != 1 || rows[0].Name != core.IndexerPurposeWarmup || calls.Load() != 1 {
					t.Fatalf("warm-up returned %v, error %v, with %d calls", rows, err, calls.Load())
				}
				if _, err := client.Search(warm, req); err != nil || calls.Load() != 1 {
					t.Fatalf("repeat warm-up made %d calls, error %v", calls.Load(), err)
				}
			} else if !errors.Is(err, newznab.ErrBackgroundSourcePluginSearch) || calls.Load() != 0 {
				t.Fatalf("background search made %d calls, error %v", calls.Load(), err)
			}
			play := core.WithIndexerPurpose(core.WithExplicitPlay(ctx), core.IndexerPurposePlayback)
			rows, err = client.Search(play, req)
			if err != nil || len(rows) != 1 || rows[0].Name != core.IndexerPurposePlayback {
				t.Fatalf("playback returned %v, error %v", rows, err)
			}
		})
	}
}

func TestKeepCategoryPurpose(t *testing.T) {
	for _, kind := range []string{"remote", "hosted"} {
		t.Run(kind, func(t *testing.T) {
			env := newStreamTestEnv(t)
			runtime := map[string]any{"kind": kind}
			if kind == "hosted" {
				runtime["entry"] = "dist/plugin.js"
			}
			rec := installCategoryRuntime(t, env, "media.example", false, func(_ context.Context, r plugins.Request) (plugins.Response, error) {
				if r.Path != "/ether/search" {
					return plugins.Response{Status: 404}, nil
				}
				return plugins.Response{Status: 200, Body: json.RawMessage(`{"streams":[{"ether":{"lazy":true,"id":"r1","releaseName":"` + r.Query["purpose"] + `","size":300000000}}]}`)}, nil
			}, runtime)
			cfg := config.Indexer{Enabled: true, ID: "ix", Name: "test", Kind: config.IndexerKindAddon, Plugin: rec.ID, DailyLimit: 100}
			c := newznab.New(cfg, nil, newznab.Options{Backend: env.sources.Backend})
			req := core.SearchRequest{Title: "Air", Category: "3000"}
			for _, purpose := range []string{core.IndexerPurposeKeep, core.IndexerPurposePlayback} {
				ctx := core.WithExplicitPlay(t.Context())
				if purpose == core.IndexerPurposeKeep {
					ctx = core.WithKeptBackground(t.Context())
				}
				rows, err := c.Search(core.WithIndexerPurpose(ctx, purpose), req)
				if err != nil || len(rows) != 1 || rows[0].Name != purpose {
					t.Fatalf("%s got %v err %v", purpose, rows, err)
				}
			}
		})
	}
}
