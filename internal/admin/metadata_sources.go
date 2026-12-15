package admin

import (
	"net/http"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/tmdb"
	"github.com/braedonsaunders/ether/internal/tvdb"
)

type metadataSourceCard struct {
	ID         core.MetadataSourceID `json:"id"`
	Name       string                `json:"name"`
	KeySource  string                `json:"keySource"`
	MediaTypes []core.MediaType      `json:"mediaTypes"`
	HasDefault bool                  `json:"hasDefault,omitempty"`
	Enabled    bool                  `json:"enabled"`
	Configured bool                  `json:"configured"`
	Movies     bool                  `json:"movies"`
	Shows      bool                  `json:"shows"`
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
	tvdbKeySource := tvdb.KeySource(cfg.TVDBKey)
	tvdbHasDefault := tvdbKeySource == tvdb.KeySourceBuiltIn ||
		(tvdbKeySource == tvdb.KeySourceOwner && tvdb.EnvDefaultKey() != "")
	cards := []metadataSourceCard{
		{ID: core.MetadataTMDB, Name: "TMDB", KeySource: tmdbKeySource, Enabled: !cfg.TMDBDisabled, Movies: true, Shows: true},
		{ID: core.MetadataTVDB, Name: "TheTVDB", KeySource: tvdbKeySource, HasDefault: tvdbHasDefault, Enabled: (!cfg.TVDBDisabled || tvdbKeySource == tvdb.KeySourceEnvironment) && tvdbKeySource != tvdb.KeySourceNone, Movies: true, Shows: true},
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
		if source.ID() == core.MetadataTMDB || source.ID() == core.MetadataTVDB {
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
