package admin_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
)

type stubPluginMetadataSource struct {
	id         core.MetadataSourceID
	name       string
	enabled    bool
	mediaTypes []core.MediaType
}

func (s stubPluginMetadataSource) ID() core.MetadataSourceID    { return s.id }
func (s stubPluginMetadataSource) Name() string                 { return s.name }
func (s stubPluginMetadataSource) Enabled() bool                { return s.enabled }
func (s stubPluginMetadataSource) Configured() bool             { return s.enabled }
func (s stubPluginMetadataSource) MediaTypes() []core.MediaType { return s.mediaTypes }
func (s stubPluginMetadataSource) Capabilities() core.MetadataCaps {
	var movies, shows bool
	for _, typ := range s.mediaTypes {
		if typ == core.TypeMovie {
			movies = true
		}
		if typ == core.TypeShow {
			shows = true
		}
	}
	return core.MetadataCaps{Movies: movies, Shows: shows}
}
func (stubPluginMetadataSource) Search(context.Context, core.MetadataSearch) ([]core.MetadataHit, error) {
	return nil, core.ErrUnsupported
}
func (stubPluginMetadataSource) Lookup(context.Context, core.ProviderRef) (*core.Title, error) {
	return nil, core.ErrUnsupported
}
func (stubPluginMetadataSource) Seasons(context.Context, core.ProviderRef, core.EpisodeOrder) ([]core.SeasonSummary, error) {
	return nil, core.ErrUnsupported
}
func (stubPluginMetadataSource) Episodes(context.Context, core.ProviderRef, core.EpisodeOrder, int) ([]core.EpisodeDetail, error) {
	return nil, core.ErrUnsupported
}
func (stubPluginMetadataSource) FindByExternal(context.Context, core.IDs, core.MediaType) ([]core.ProviderRef, error) {
	return nil, core.ErrUnsupported
}
func (stubPluginMetadataSource) Images(context.Context, core.ProviderRef) (core.Artwork, error) {
	return core.Artwork{}, core.ErrUnsupported
}
func (stubPluginMetadataSource) Person(context.Context, core.ProviderRef) (*core.Person, error) {
	return nil, core.ErrUnsupported
}
func (stubPluginMetadataSource) Lists(context.Context, core.ListKind, core.MediaType, int) ([]core.MetadataHit, error) {
	return nil, core.ErrUnsupported
}

func TestMetadataSourcesListsPluginSourcesWithNameAndMediaTypes(t *testing.T) {
	store := newStore(t, func(c *config.Config) { seededConfig(c); c.SetupComplete = true })
	registry := core.NewMetadataSources(
		stubPluginMetadataSource{
			id:         "plugin:community.anidb",
			name:       "AniDB",
			enabled:    true,
			mediaTypes: []core.MediaType{core.TypeShow},
		},
		stubPluginMetadataSource{
			id:         "plugin:community.letterboxd",
			name:       "Letterboxd Archive",
			enabled:    false,
			mediaTypes: []core.MediaType{core.TypeMovie},
		},
	)
	h := admin.NewHandler(admin.Deps{Config: store, IsOwnerToken: storedOwner(store), MetadataSources: registry})

	r := req("GET", "/ether/api/metadata/sources", "")
	r.Header.Set("X-Plex-Token", ownerToken)
	w := serve(h, r)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d: %s", w.Code, w.Body.String())
	}
	var body struct {
		Sources []struct {
			ID         string           `json:"id"`
			Name       string           `json:"name"`
			KeySource  string           `json:"keySource"`
			Enabled    bool             `json:"enabled"`
			Configured bool             `json:"configured"`
			Movies     bool             `json:"movies"`
			Shows      bool             `json:"shows"`
			MediaTypes []core.MediaType `json:"mediaTypes"`
		} `json:"sources"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	byID := map[string]int{}
	for i, s := range body.Sources {
		byID[s.ID] = i
	}
	anidbIdx, ok := byID["plugin:community.anidb"]
	if !ok {
		t.Fatalf("missing plugin:community.anidb in %+v", body.Sources)
	}
	anidb := body.Sources[anidbIdx]
	if anidb.Name != "AniDB" || anidb.KeySource != "none" || !anidb.Enabled || !anidb.Configured || anidb.Movies || !anidb.Shows || len(anidb.MediaTypes) != 1 || anidb.MediaTypes[0] != core.TypeShow {
		t.Fatalf("unexpected anidb card: %+v", anidb)
	}
	lbIdx, ok := byID["plugin:community.letterboxd"]
	if !ok {
		t.Fatalf("missing disabled plugin:community.letterboxd in %+v", body.Sources)
	}
	lb := body.Sources[lbIdx]
	if lb.Name != "Letterboxd Archive" || lb.Enabled || lb.Configured || !lb.Movies || lb.Shows || len(lb.MediaTypes) != 1 || lb.MediaTypes[0] != core.TypeMovie {
		t.Fatalf("unexpected disabled plugin card: %+v", lb)
	}
}
