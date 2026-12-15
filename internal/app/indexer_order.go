package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/httpjson"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/adapters"
)

// The Indexers page is one list: the owner's indexers and the release
// sources installed plugins contribute, in the one search order the search
// manager fans out in and the resolver breaks ranking ties by. GET
// /indexer-order is that order with the plugin rows the page shows beside
// the owner's config rows; PUT saves a new order (config.SetIndexerOrder).

// indexerOrderPlugin is one plugin source row on the Indexers page.
type indexerOrderPlugin struct {
	ID     string `json:"id"`
	Plugin string `json:"plugin"`
	Name   string `json:"name"`
	// Enabled is whether the source is searched: the plugin is on and its
	// streams role is on.
	Enabled       bool `json:"enabled"`
	PluginEnabled bool `json:"pluginEnabled"`
	// Placed is false for a source the owner never positioned; it is
	// searched after every placed row.
	Placed    bool                 `json:"placed"`
	Priority  int                  `json:"priority"`
	Class     string               `json:"class,omitempty"`
	Abilities []string             `json:"abilities,omitempty"`
	Limits    json.RawMessage      `json:"limits,omitempty"`
	RolesOff  []plugins.Capability `json:"rolesOff"`
	Version   string               `json:"version,omitempty"`
}

type indexerOrderResponse struct {
	// Order is every owner indexer id and plugin source id, searched first
	// to last.
	AnimeOnly []string             `json:"animeOnly,omitempty"`
	Order     []string             `json:"order"`
	Plugins   []indexerOrderPlugin `json:"plugins"`
}

func (a *App) indexerOrderHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "" {
			http.NotFound(w, r)
			return
		}
		switch r.Method {
		case http.MethodGet:
		case http.MethodPut:
			if !a.saveIndexerOrder(w, r) {
				return
			}
		default:
			w.Header().Set("Allow", "GET, PUT")
			writeIndexerOrderError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use GET or PUT")
			return
		}
		recs, err := a.pluginRecords(r)
		if err != nil {
			writeIndexerOrderError(w, http.StatusInternalServerError, "plugins_unavailable", "Plugins are unavailable.")
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		out := indexerOrder(a.cfg.Read(), recs)
		if a.indexers != nil {
			for _, client := range a.indexers.Clients() {
				if client.AnimeOnly(r.Context()) {
					out.AnimeOnly = append(out.AnimeOnly, client.Config().ID)
				}
			}
		}
		httpjson.Write(w, http.StatusOK, out)
	})
}

func (a *App) pluginRecords(r *http.Request) ([]plugins.Record, error) {
	mgr := a.pluginManager()
	if mgr == nil {
		return nil, nil
	}
	return mgr.List(r.Context())
}

// indexerOrder is cfg's one search order over its owner rows and the
// plugin sources in recs, switched-off sources included in place.
func indexerOrder(cfg config.Config, recs []plugins.Record) indexerOrderResponse {
	rows := adapters.OrderSourceRows(cfg.Indexers, adapters.PluginSourceRows(recs, cfg.PluginIndexers, true))
	byID := make(map[string]plugins.Record, len(recs))
	for _, rec := range recs {
		byID[rec.ID] = rec
	}
	out := indexerOrderResponse{Order: make([]string, 0, len(rows)), Plugins: []indexerOrderPlugin{}}
	for _, ix := range rows {
		out.Order = append(out.Order, ix.ID)
		if !ix.IsAddon() {
			continue
		}
		rec := byID[ix.Plugin]
		_, placed := cfg.PluginIndexerPriority(ix.Plugin)
		row := indexerOrderPlugin{
			ID: ix.ID, Plugin: ix.Plugin, Name: ix.Name, Enabled: ix.Enabled, PluginEnabled: rec.Enabled,
			Placed: placed, Priority: ix.Priority, RolesOff: append([]plugins.Capability{}, rec.RolesOff...),
			Version: rec.Manifest.Version,
		}
		if src := rec.Manifest.AddonSource(); src != nil {
			row.Class, row.Abilities, row.Limits = src.Class, src.Abilities, src.Limits
		}
		out.Plugins = append(out.Plugins, row)
	}
	return out
}

// saveIndexerOrder applies a PUT body {"order": [ids…]}. It reports false
// after writing an error response.
func (a *App) saveIndexerOrder(w http.ResponseWriter, r *http.Request) bool {
	var body struct {
		Order []string `json:"order"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil || body.Order == nil {
		writeIndexerOrderError(w, http.StatusBadRequest, "bad_json", "Send the order as {\"order\": [ids]}.")
		return false
	}
	recs, err := a.pluginRecords(r)
	if err != nil {
		writeIndexerOrderError(w, http.StatusInternalServerError, "plugins_unavailable", "Plugins are unavailable.")
		return false
	}
	sources := map[string]bool{}
	for _, row := range adapters.PluginSourceRows(recs, nil, true) {
		sources[row.ID] = true
	}
	var invalid error
	err = a.cfg.Update(func(c *config.Config) error {
		owner := make(map[string]bool, len(c.Indexers))
		for _, ix := range c.Indexers {
			owner[ix.ID] = true
		}
		for _, id := range body.Order {
			if !owner[id] && !sources[id] {
				invalid = errors.New("The list names an indexer that is no longer installed. Reload and try again.")
				return invalid
			}
		}
		if err := c.SetIndexerOrder(body.Order); err != nil {
			invalid = err
			return err
		}
		if len(c.SourceFileLocks().Indexers) > 0 {
			actual := indexerOrder(*c, recs).Order
			if len(actual) < len(body.Order) || !slices.Equal(actual[:len(body.Order)], body.Order) {
				invalid = errors.New("The sources file fixes some priorities. Choose another position or change the file.")
				return invalid
			}
		}
		return nil
	})
	if invalid != nil {
		writeIndexerOrderError(w, http.StatusBadRequest, "invalid_order", strings.TrimSpace(invalid.Error()))
		return false
	}
	if err != nil {
		a.log.Warn("indexer order: save failed", "err", err)
		writeIndexerOrderError(w, http.StatusInternalServerError, "save_failed", "The order could not be saved.")
		return false
	}
	return true
}

func writeIndexerOrderError(w http.ResponseWriter, status int, code, message string) {
	httpjson.Write(w, status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}
