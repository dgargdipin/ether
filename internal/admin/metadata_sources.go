package admin

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/fanart"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/tvdb"
)

type metadataSourceCard struct {
	ID         core.MetadataSourceID `json:"id"`
	Name       string                `json:"name"`
	KeySource  string                `json:"keySource"`
	MediaTypes []core.MediaType      `json:"mediaTypes"`
	HasDefault bool                  `json:"hasDefault,omitempty"`
	// Bundled reports that this build carries a key the owner can turn on.
	Bundled    bool `json:"bundled,omitempty"`
	Enabled    bool `json:"enabled"`
	Configured bool `json:"configured"`
	Movies     bool `json:"movies"`
	Shows      bool `json:"shows"`
}

func metadataCardMediaTypes(movies, shows bool) []core.MediaType {
	out := make([]core.MediaType, 0, 2)
	if movies {
		out = append(out, core.TypeMovie)
	}
	if shows {
		out = append(out, core.TypeShow)
	}
	return out
}

func (h *Handler) handleMetadataSources(w http.ResponseWriter, _ *http.Request) {
	registry := h.deps.MetadataSources
	if registry == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", http.StatusText(http.StatusServiceUnavailable))
		return
	}
	cfg := h.deps.Config.Get().Catalog
	tmdbKeySource := tmdb.KeySource(cfg)
	tvdbKeySource := tvdb.KeySource(cfg)
	// HasDefault is the operator's deployment default, which keeps TheTVDB
	// on. The key a build carries is "built-in" too but waits for the owner.
	tvdbHasDefault := tvdbKeySource != tvdb.KeySourceEnvironment && tvdb.EnvDefaultKey() != ""
	cards := []metadataSourceCard{
		{ID: core.MetadataTMDB, Name: "TMDB", KeySource: tmdbKeySource, Enabled: !cfg.TMDBDisabled, Movies: true, Shows: true},
		{ID: core.MetadataTVDB, Name: "TheTVDB", KeySource: tvdbKeySource, HasDefault: tvdbHasDefault, Bundled: tvdb.HasBundledKey(), Enabled: tvdb.Enabled(cfg), Movies: true, Shows: true},
		{ID: core.MetadataFanart, Name: "Fanart.tv", KeySource: fanart.KeySource(cfg), Enabled: fanart.Enabled(cfg), Movies: false, Shows: false},
	}
	for i := range cards {
		if source := registry.Get(cards[i].ID); source != nil {
			caps := source.Capabilities()
			cards[i].Configured = cards[i].Enabled && source.Configured()
			cards[i].Movies, cards[i].Shows = caps.Movies, caps.Shows
		}
		cards[i].MediaTypes = metadataCardMediaTypes(cards[i].Movies, cards[i].Shows)
	}
	for _, source := range registry.All() {
		if source.ID() == core.MetadataTMDB || source.ID() == core.MetadataTVDB || source.ID() == core.MetadataFanart {
			continue
		}
		caps := source.Capabilities()
		enabled := core.MetadataSourceEnabled(source)
		mediaTypes := core.MetadataSourceMediaTypes(source)
		if mediaTypes == nil {
			mediaTypes = []core.MediaType{}
		}
		cards = append(cards, metadataSourceCard{
			ID:         source.ID(),
			Name:       core.MetadataSourceName(source),
			KeySource:  "none",
			Enabled:    enabled,
			Configured: enabled && source.Configured(),
			Movies:     caps.Movies,
			Shows:      caps.Shows,
			MediaTypes: mediaTypes,
		})
	}
	resp := map[string]any{"sources": cards}
	if endpoints := config.EnvMetadataEndpoints(); len(endpoints) > 0 {
		resp["endpoints"] = endpoints
	}
	writeJSON(w, http.StatusOK, resp)
}
