package adapters_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
	"github.com/braedonsaunders/ether/internal/plugins/kit"
	"github.com/braedonsaunders/ether/internal/plugins/wasm"
)

const exampleMetadataSourceSVG = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 64 64" width="64" height="64">
  <rect x="6" y="6" width="52" height="52" rx="14" fill="#0f766e"/>
  <circle cx="32" cy="32" r="14" fill="#f8fafc"/>
</svg>`

const exampleMetadataSourceJS = `
const SHOW = {
  id: "anidb-869",
  type: "show",
  ids: { tmdb: 505, imdb: "tt0434665", tvdb: 79525 },
  title: "Monster (Director's Edition)",
  originalTitle: "MONSTER",
  summary: "Dr. Kenzo Tenma pursues the patient he once saved.",
  released: "2004-04-07",
  runtimeMinutes: 24,
  status: "Ended",
  genres: ["Animation", "Drama", "Mystery"],
  studios: ["Madhouse"],
  countries: ["JP"],
  language: "ja",
  rating: 8.9,
  voteCount: 4200,
  posterPath: "/monster-anidb-poster.jpg",
  backdropPath: "/monster-anidb-backdrop.jpg",
  cast: [{ id: "person-1", name: "Hidenobu Kiuchi", role: "Dr. Kenzo Tenma" }]
};

const MOVIE = {
  id: "anidb-101",
  type: "movie",
  ids: { tmdb: 101, imdb: "tt0133093" },
  title: "The Matrix (Archive Cut)",
  summary: "Curated plugin metadata edition.",
  released: "1999-03-31",
  runtimeMinutes: 136,
  genres: ["Action", "Sci-Fi"],
  posterPath: "/matrix-plugin-poster.jpg"
};

globalThis.handle = (req) => {
  const body = req.body || {};
  switch (req.path) {
    case "/ether/health":
      return { status: 200, body: { status: "ok" } };
    case "/ether/configure":
      return { status: 200, body: { ok: true } };
    case "/ether/test":
      return { status: 200, body: { ok: true } };
    case "/ether/metadata/resolve":
      if (body.type === "movie" && (body.id === "anidb-101" || (body.ids && body.ids.tmdb === 101))) {
        return { status: 200, body: { title: MOVIE } };
      }
      if (body.type === "show" && (body.id === "anidb-869" || (body.ids && body.ids.tmdb === 505))) {
        return { status: 200, body: { title: SHOW } };
      }
      return { status: 404, body: { error: { code: "not_found", message: "Not found." } } };
    case "/ether/metadata/lookup":
      if (body.type === "show" && body.id === "anidb-869") {
        return { status: 200, body: { title: SHOW } };
      }
      if (body.type === "movie" && body.id === "anidb-101") {
        return { status: 200, body: { title: MOVIE } };
      }
      return { status: 404, body: { error: { code: "not_found", message: "Not found." } } };
    case "/ether/metadata/find":
      if (body.type === "show" && body.ids && (body.ids.tmdb === 505 || body.ids.imdb === "tt0434665")) {
        return { status: 200, body: { refs: [{ id: "anidb-869", type: "show" }] } };
      }
      if (body.type === "movie" && body.ids && (body.ids.tmdb === 101 || body.ids.imdb === "tt0133093")) {
        return { status: 200, body: { refs: [{ id: "anidb-101", type: "movie" }] } };
      }
      return { status: 200, body: { refs: [] } };
    case "/ether/metadata/search":
      if (body.type === "show" && String(body.title || "").toLowerCase().includes("monster")) {
        return {
          status: 200,
          body: {
            hits: [{
              ref: { id: "anidb-869", type: "show" },
              ids: SHOW.ids,
              title: SHOW.title,
              released: "2004-04-07",
              summary: SHOW.summary,
              posterPath: SHOW.posterPath
            }]
          }
        };
      }
      return { status: 200, body: { hits: [] } };
    case "/ether/metadata/episode-orders":
      if (body.ref && body.ref.id === "anidb-869") {
        return {
          status: 200,
          body: { orders: [{ kind: "group:broadcast-arc", label: "Broadcast Arcs" }] }
        };
      }
      return { status: 200, body: { orders: [] } };
    case "/ether/metadata/seasons":
      if (body.ref && body.ref.id === "anidb-869") {
        const count = body.order && body.order.kind === "dvd" ? 1 : 2;
        const seasons = [{
          ref: { id: "anidb-869-s1", type: "season" },
          season: 1,
          title: "Chapter 1",
          airDate: "2004-04-07",
          episodeCount: 2
        }];
        if (count === 2) {
          seasons.push({
            ref: { id: "anidb-869-s2", type: "season" },
            season: 2,
            title: "Chapter 2",
            airDate: "2004-10-05",
            episodeCount: 1
          });
        }
        return { status: 200, body: { seasons } };
      }
      return { status: 404, body: { error: { code: "not_found", message: "Unknown show." } } };
    case "/ether/metadata/episodes":
      if (body.ref && body.ref.id === "anidb-869" && body.season === 1) {
        const flipped = body.order && body.order.kind === "dvd";
        return {
          status: 200,
          body: {
            episodes: [
              {
                ref: { id: "anidb-869-e1", type: "episode" },
                ids: { tmdb: 95001 },
                season: 1,
                episode: flipped ? 2 : 1,
                absolute: 1,
                airDate: "2004-04-07",
                title: "Herr Dr. Tenma",
                runtimeMinutes: 24
              },
              {
                ref: { id: "anidb-869-e2", type: "episode" },
                ids: { tmdb: 95002 },
                season: 1,
                episode: flipped ? 1 : 2,
                absolute: 2,
                airDate: "2004-04-14",
                title: "Downfall",
                runtimeMinutes: 24
              }
            ]
          }
        };
      }
      if (body.ref && body.ref.id === "anidb-869" && body.season === 2) {
        return {
          status: 200,
          body: {
            episodes: [{
              ref: { id: "anidb-869-e3", type: "episode" },
              ids: { tmdb: 95003 },
              season: 2,
              episode: 1,
              absolute: 3,
              airDate: "2004-10-05",
              title: "Murder Case",
              runtimeMinutes: 24
            }]
          }
        };
      }
      return { status: 200, body: { episodes: [] } };
    case "/ether/metadata/images":
      if (body.id === "anidb-869") {
        return {
          status: 200,
          body: {
            artwork: {
              posters: [{ filePath: "/monster-ja.jpg", width: 1000, height: 1500, language: "ja", voteAverage: 9.1 }],
              backdrops: [{ file_path: "/monster-bg.jpg", width: 1920, height: 1080, iso_639_1: "en", vote_average: 8.5 }]
            }
          }
        };
      }
      return { status: 404, body: { error: { code: "not_found", message: "Not found." } } };
    case "/ether/metadata/person":
      if (body.id === "person-1") {
        return {
          status: 200,
          body: { person: { id: "person-1", name: "Hidenobu Kiuchi", thumbPath: "/kiuchi.jpg" } }
        };
      }
      return { status: 404, body: { error: { code: "not_found", message: "Not found." } } };
    case "/ether/metadata/lists":
      return {
        status: 200,
        body: {
          hits: [{
            ref: { id: "anidb-869", type: body.type || "show" },
            ids: SHOW.ids,
            title: SHOW.title,
            year: 2004
          }]
        }
      };
    default:
      return { status: 404, body: { error: { code: "not_found", message: "Route not handled: " + req.path } } };
  }
};
`

func TestPluginMetadataSourceHostedEndToEnd(t *testing.T) {
	h := newListTestHarness(t)
	ctx := context.Background()

	eng := wasm.NewEngine(slog.New(slog.NewTextHandler(io.Discard, nil)))
	t.Cleanup(func() { _ = eng.Close() })
	h.mgr.RegisterRuntime("hosted", plugins.HostedRuntimeFactory(eng))
	adapters.AttachMetadata(h.mgr, h.cat)
	adapters.AttachMetadataSources(h.mgr, h.cat.MetadataSources())

	const pluginID = "community.anidb.example"
	man := map[string]any{
		"id":      pluginID,
		"version": "1.0.0",
		"name":    "AniDB Archive",
		"ether": map[string]any{
			"protocol":     1,
			"kind":         "extension",
			"summary":      "Full anime and film metadata source for library details and episode orders.",
			"icon":         "icon.svg",
			"capabilities": []string{"metadata"},
			"runtime":      map[string]any{"kind": "hosted", "entry": "plugin.js"},
			"contributes": map[string]any{
				"metadata": map[string]any{
					"types":         []string{"movie", "show"},
					"source":        true,
					"episodeOrders": []string{"aired", "dvd", "group:*"},
					"people":        true,
					"images":        true,
					"search":        true,
					"lists":         true,
				},
			},
		},
	}
	raw, err := json.Marshal(man)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string][]byte{
		"icon.svg":  []byte(exampleMetadataSourceSVG),
		"plugin.js": []byte(exampleMetadataSourceJS),
	}

	rep := kit.Check(ctx, &kit.Package{ManifestRaw: raw, Files: files})
	if !rep.OK {
		t.Fatalf("kit.Check failed for metadata source plugin: %+v", rep.Errors)
	}

	preview, err := h.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: raw, Files: files})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := h.mgr.Install(ctx, preview, plugins.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}

	sourceID := adapters.PluginMetadataSourceID(rec.ID)
	src := h.cat.MetadataSources().Get(sourceID)
	if src == nil || !src.Configured() {
		t.Fatalf("expected registered configured plugin metadata source %q, got %v", sourceID, src)
	}
	if got := core.MetadataSourceName(src); got != "AniDB Archive" {
		t.Fatalf("MetadataSourceName = %q, want AniDB Archive", got)
	}
	if types := core.MetadataSourceMediaTypes(src); len(types) != 2 || types[0] != core.TypeMovie || types[1] != core.TypeShow {
		t.Fatalf("MetadataSourceMediaTypes = %+v", types)
	}

	// Verify direct contract routes: Search, Images, Person, Lists, EpisodeOrders.
	hits, err := src.Search(ctx, core.MetadataSearch{Title: "Monster", Type: core.TypeShow})
	if err != nil || len(hits) != 1 || hits[0].Ref.Source != sourceID || hits[0].Year != 2004 {
		t.Fatalf("Search = %+v, err=%v", hits, err)
	}
	art, err := src.Images(ctx, core.ProviderRef{Source: sourceID, ID: "anidb-869", Type: core.TypeShow})
	if err != nil || len(art.Posters) != 1 || art.Posters[0].ISO639 != "ja" || len(art.Backdrops) != 1 || art.Backdrops[0].FilePath != "/monster-bg.jpg" {
		t.Fatalf("Images = %+v, err=%v", art, err)
	}
	person, err := src.Person(ctx, core.ProviderRef{Source: sourceID, ID: "person-1"})
	if err != nil || person == nil || person.Name != "Hidenobu Kiuchi" {
		t.Fatalf("Person = %+v, err=%v", person, err)
	}
	listHits, err := src.Lists(ctx, core.ListPopular, core.TypeShow, 1)
	if err != nil || len(listHits) != 1 || listHits[0].Ref.Source != sourceID {
		t.Fatalf("Lists = %+v, err=%v", listHits, err)
	}
	dynSrc, ok := src.(core.ShowEpisodeOrdersSource)
	if !ok {
		t.Fatal("expected ShowEpisodeOrdersSource implementation")
	}
	orders, err := dynSrc.EpisodeOrders(ctx, core.ProviderRef{Source: sourceID, ID: "anidb-869", Type: core.TypeShow})
	if err != nil || len(orders) != 1 || orders[0].Kind != "group:broadcast-arc" || orders[0].Label != "Broadcast Arcs" {
		t.Fatalf("EpisodeOrders = %+v, err=%v", orders, err)
	}

	// End-to-end Catalog integration when a library selects the plugin as its "Details from" source.
	if err := h.cat.UpsertDetailedTitle(ctx, core.Title{
		Key:      core.ShowKey(505),
		Type:     core.TypeShow,
		IDs:      core.IDs{TMDB: 505, IMDB: "tt0434665"},
		Title:    "Monster",
		Year:     2004,
		Released: time.Date(2004, 4, 7, 0, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatal(err)
	}
	h.cat.SetMetadataSourceDefault(func(_ context.Context, t *core.Title) (core.MetadataSourceID, error) {
		return sourceID, nil
	})
	h.cat.SetEpisodeOrderDefault(func(_ context.Context, t *core.Title) (catalog.EffectiveEpisodeOrder, error) {
		return catalog.EffectiveEpisodeOrder{
			LibraryID:      2,
			LibraryName:    "Anime",
			LibraryDefault: core.EpisodeOrder{Source: sourceID, Kind: core.OrderAired},
		}, nil
	})

	hydrated, err := h.cat.Get(ctx, core.ShowKey(505))
	if err != nil {
		t.Fatalf("Catalog.Get with plugin metadata source: %v", err)
	}
	if hydrated.Title != "Monster (Director's Edition)" || hydrated.Runtime != 24*time.Minute || len(hydrated.Cast) != 1 {
		t.Fatalf("hydrated show = %+v", hydrated)
	}

	movieHydrated, err := h.cat.Get(ctx, core.MovieKey(101))
	if err != nil || movieHydrated.Title != "The Matrix (Archive Cut)" {
		t.Fatalf("Catalog.Get movie = %+v, err=%v", movieHydrated, err)
	}

	seasons, err := h.cat.Children(ctx, core.ShowKey(505))
	if err != nil || len(seasons) != 2 || seasons[0].Title != "Chapter 1" {
		t.Fatalf("Catalog.Children show = %+v, err=%v", seasons, err)
	}
	episodes, err := h.cat.Children(ctx, seasons[0].Key)
	if err != nil || len(episodes) != 2 || episodes[0].Title != "Herr Dr. Tenma" || episodes[1].Title != "Downfall" {
		t.Fatalf("Catalog.Children season 1 = %+v, err=%v", episodes, err)
	}

	// Switching episode order to plugin DVD order flips episode numbering cleanly.
	if err := h.cat.SetEpisodeOrder(ctx, core.ShowKey(505), core.EpisodeOrder{Source: sourceID, Kind: core.OrderDVD}); err != nil {
		t.Fatalf("SetEpisodeOrder plugin dvd: %v", err)
	}
	dvdSeasons, err := h.cat.Children(ctx, core.ShowKey(505))
	if err != nil || len(dvdSeasons) != 1 {
		t.Fatalf("DVD seasons = %+v, err=%v", dvdSeasons, err)
	}
	dvdEps, err := h.cat.Children(ctx, dvdSeasons[0].Key)
	if err != nil || len(dvdEps) != 2 || dvdEps[0].Title != "Downfall" {
		t.Fatalf("DVD episodes = %+v, err=%v", dvdEps, err)
	}

	// Disabling the plugin keeps the source registered for UI display as disabled/unconfigured,
	// excludes it from Configured(), and lets Catalog serve cached details gracefully.
	if err := h.mgr.SetEnabled(ctx, rec.ID, false); err != nil {
		t.Fatal(err)
	}
	if src.Configured() || core.MetadataSourceEnabled(src) {
		t.Fatal("disabled plugin source still reports configured/enabled")
	}
	if _, err := src.Lookup(ctx, core.ProviderRef{Source: sourceID, ID: "anidb-869", Type: core.TypeShow}); !errors.Is(err, plugins.ErrDisabled) {
		t.Fatalf("disabled Lookup err = %v, want ErrDisabled", err)
	}
	cached, err := h.cat.Get(ctx, core.ShowKey(505))
	if err != nil || cached.Title != "Monster (Director's Edition)" {
		t.Fatalf("Catalog.Get while plugin disabled failed to serve cached title: %+v, err=%v", cached, err)
	}

	// Uninstalling removes the source from core.MetadataSources altogether.
	if err := h.mgr.Remove(ctx, rec.ID, true); err != nil {
		t.Fatal(err)
	}
	if got := h.cat.MetadataSources().Get(sourceID); got != nil {
		t.Fatalf("uninstalled plugin source still registered: %v", got)
	}
}

func TestPluginMetadataSourceHealthBackoffAndFailureFallback(t *testing.T) {
	h := newListTestHarness(t)
	ctx := context.Background()
	h.mgr.RegisterRuntime("hosted", func(plugins.Installed) (plugins.Runtime, error) { return h.rt, nil })
	adapters.AttachMetadataSources(h.mgr, h.cat.MetadataSources())

	man := plugins.Manifest{
		ID:      "community.flaky.meta",
		Version: "1.0.0",
		Name:    "Flaky Metadata",
		Ether: &plugins.EtherBlock{
			Protocol:     1,
			Kind:         plugins.KindExtension,
			Summary:      "Remote metadata source used to verify timeout/backoff and fallback.",
			Capabilities: []plugins.Capability{plugins.CapMetadata},
			Runtime:      plugins.RuntimeDecl{Kind: "hosted", Entry: "plugin.js"},
			Contributes: plugins.Contributes{
				Metadata: &plugins.MetadataMeta{
					Types:  []string{"movie"},
					Source: true,
				},
			},
		},
	}
	raw, _ := json.Marshal(man)
	preview, err := h.mgr.PreviewInstall(ctx, plugins.Source{Kind: "studio", Manifest: raw, Files: map[string][]byte{"plugin.js": []byte("// fake")}})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := h.mgr.Install(ctx, preview, plugins.InstallOptions{})
	if err != nil {
		t.Fatal(err)
	}
	sourceID := adapters.PluginMetadataSourceID(rec.ID)
	src := h.cat.MetadataSources().Get(sourceID)
	if src == nil {
		t.Fatal("plugin source not registered")
	}

	callCount := 0
	h.rt.callContext = func(_ context.Context, req plugins.Request) (plugins.Response, error) {
		callCount++
		return plugins.Response{Status: 503, Body: json.RawMessage(`{"error":"upstream overloaded"}`)}, nil
	}

	// Catalog read with a failing plugin source falls back to cached title instead of failing.
	h.cat.SetMetadataSourceDefault(func(_ context.Context, _ *core.Title) (core.MetadataSourceID, error) {
		return sourceID, nil
	})
	got, err := h.cat.Get(ctx, core.MovieKey(101))
	if err != nil || got.Title != "The Matrix" {
		t.Fatalf("Catalog.Get fallback on plugin 503 = %+v, err=%v", got, err)
	}
	if callCount == 0 {
		t.Fatal("expected plugin source to be attempted")
	}

	// Retryable 503 placed the plugin into NextRetry backoff; normal calls short-circuit
	// with ErrUnavailable without hitting the runtime again.
	afterFirstFailure := callCount
	_, err = src.Lookup(ctx, core.ProviderRef{Source: sourceID, ID: "101", Type: core.TypeMovie})
	if !errors.Is(err, plugins.ErrUnavailable) {
		t.Fatalf("Lookup during backoff err = %v, want ErrUnavailable", err)
	}
	if callCount != afterFirstFailure {
		t.Fatalf("expected fast-fail during NextRetry backoff without runtime call, got %d -> %d", afterFirstFailure, callCount)
	}
}
