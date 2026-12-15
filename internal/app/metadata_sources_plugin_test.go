package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

type toggleTestPluginMetadataSource struct {
	id         core.MetadataSourceID
	name       string
	mediaTypes []core.MediaType
	orders     []string
	enabled    atomic.Bool
}

func (s *toggleTestPluginMetadataSource) ID() core.MetadataSourceID    { return s.id }
func (s *toggleTestPluginMetadataSource) Name() string                 { return s.name }
func (s *toggleTestPluginMetadataSource) Enabled() bool                { return s.enabled.Load() }
func (s *toggleTestPluginMetadataSource) Configured() bool             { return s.enabled.Load() }
func (s *toggleTestPluginMetadataSource) MediaTypes() []core.MediaType { return s.mediaTypes }
func (s *toggleTestPluginMetadataSource) Capabilities() core.MetadataCaps {
	var movies, shows bool
	for _, typ := range s.mediaTypes {
		switch typ {
		case core.TypeMovie:
			movies = true
		case core.TypeShow:
			shows = true
		}
	}
	return core.MetadataCaps{Movies: movies, Shows: shows, EpisodeOrders: s.orders}
}
func (*toggleTestPluginMetadataSource) Search(context.Context, core.MetadataSearch) ([]core.MetadataHit, error) {
	return nil, core.ErrUnsupported
}
func (*toggleTestPluginMetadataSource) Lookup(context.Context, core.ProviderRef) (*core.Title, error) {
	return nil, core.ErrUnsupported
}
func (*toggleTestPluginMetadataSource) Seasons(context.Context, core.ProviderRef, core.EpisodeOrder) ([]core.SeasonSummary, error) {
	return nil, core.ErrUnsupported
}
func (*toggleTestPluginMetadataSource) Episodes(context.Context, core.ProviderRef, core.EpisodeOrder, int) ([]core.EpisodeDetail, error) {
	return nil, core.ErrUnsupported
}
func (*toggleTestPluginMetadataSource) FindByExternal(context.Context, core.IDs, core.MediaType) ([]core.ProviderRef, error) {
	return nil, core.ErrUnsupported
}
func (*toggleTestPluginMetadataSource) Images(context.Context, core.ProviderRef) (core.Artwork, error) {
	return core.Artwork{}, core.ErrUnsupported
}
func (*toggleTestPluginMetadataSource) Person(context.Context, core.ProviderRef) (*core.Person, error) {
	return nil, core.ErrUnsupported
}
func (*toggleTestPluginMetadataSource) Lists(context.Context, core.ListKind, core.MediaType, int) ([]core.MetadataHit, error) {
	return nil, core.ErrUnsupported
}

func TestPluginMetadataSourceLibraryKindValidationAndFallback(t *testing.T) {
	a := setupTestApp(t, true)

	showOnly := &toggleTestPluginMetadataSource{
		id:         "plugin:community.anidb",
		name:       "AniDB",
		mediaTypes: []core.MediaType{core.TypeShow},
		orders:     []string{core.OrderAbsolute},
	}
	showOnly.enabled.Store(true)
	a.metadataSources.Register(showOnly)

	dual := &toggleTestPluginMetadataSource{
		id:         "plugin:community.cinema",
		name:       "Cinema Archive",
		mediaTypes: []core.MediaType{core.TypeMovie, core.TypeShow},
		orders:     []string{core.OrderAired},
	}
	dual.enabled.Store(true)
	a.metadataSources.Register(dual)

	disabled := &toggleTestPluginMetadataSource{
		id:         "plugin:community.disabled",
		name:       "Disabled Source",
		mediaTypes: []core.MediaType{core.TypeShow},
		orders:     []string{core.OrderAired},
	}
	a.metadataSources.Register(disabled)

	c := &librariesConsole{app: a}
	h := c.handler()
	call := func(method, path, body string) *httptest.ResponseRecorder {
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, path, strings.NewReader(body))
		} else {
			r = httptest.NewRequest(method, path, nil)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}

	// Movie library rejects a show-only plugin metadata source.
	if w := call("POST", "/", `{"name":"Anime Films","mediaType":"movie","metadataSource":"plugin:community.anidb"}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid_metadata_source") {
		t.Fatalf("movie library picking show-only plugin: got %d %s", w.Code, w.Body.String())
	}

	// Disabled plugin metadata source is rejected even when mediaType matches.
	if w := call("POST", "/", `{"name":"Anime Shows","mediaType":"show","metadataSource":"plugin:community.disabled"}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid_metadata_source") {
		t.Fatalf("show library picking disabled plugin: got %d %s", w.Code, w.Body.String())
	}

	// Untyped (mixed) collection library rejects a single-kind plugin source, accepts a movie+show source.
	if a.validLibraryMetadataSource("", "plugin:community.anidb") {
		t.Fatal("mixed collection library accepted show-only plugin source")
	}
	if !a.validLibraryMetadataSource("", "plugin:community.cinema") {
		t.Fatal("mixed collection library rejected movie+show plugin source")
	}

	// Compatible show library creation succeeds and picks the plugin's declared episode order.
	created := call("POST", "/", `{"name":"Anime Shows","mediaType":"show","metadataSource":"plugin:community.anidb"}`)
	if created.Code != http.StatusCreated {
		t.Fatalf("create show library with compatible plugin source: %d %s", created.Code, created.Body.String())
	}
	var dto libraryDTO
	if err := json.Unmarshal(created.Body.Bytes(), &dto); err != nil {
		t.Fatal(err)
	}
	if dto.MetadataSource != "plugin:community.anidb" {
		t.Fatalf("saved metadataSource = %q", dto.MetadataSource)
	}
	if order := a.episodeOrderForLibrary(dto.Library); order.LibraryDefault != (core.EpisodeOrder{Source: "plugin:community.anidb", Kind: core.OrderAbsolute}) {
		t.Fatalf("episodeOrderForLibrary = %+v", order)
	}

	// PATCH on a movie library rejects patching metadataSource to a show-only plugin.
	movieCreated := call("POST", "/", `{"name":"Cinema","mediaType":"movie","metadataSource":"plugin:community.cinema"}`)
	if movieCreated.Code != http.StatusCreated {
		t.Fatalf("create movie library: %d %s", movieCreated.Code, movieCreated.Body.String())
	}
	var movieDTO libraryDTO
	if err := json.Unmarshal(movieCreated.Body.Bytes(), &movieDTO); err != nil {
		t.Fatal(err)
	}
	if w := call("PATCH", "/"+strconv.FormatInt(int64(movieDTO.ID), 10), `{"metadataSource":"plugin:community.anidb"}`); w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid_metadata_source") {
		t.Fatalf("patch movie library to show-only plugin: %d %s", w.Code, w.Body.String())
	}

	// When the selected plugin metadata source is later disabled, metadataSourceForLibrary
	// falls back cleanly to the next configured compatible source.
	showOnly.enabled.Store(false)
	if got := a.metadataSourceForLibrary(dto.Library); got != "plugin:community.cinema" {
		t.Fatalf("fallback after disabling plugin source = %q, want plugin:community.cinema", got)
	}
}
