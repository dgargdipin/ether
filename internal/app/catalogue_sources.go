package app

import (
	"context"
	"net/http"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/tvdb"
	"slices"
)

type catalogueSource struct {
	Descriptor    *extend.Descriptor     `json:"descriptor,omitempty"`
	Parameters    *core.CollectionSource `json:"parameters,omitempty"`
	IntegrationID string                 `json:"integrationId,omitempty"`
	ID            string                 `json:"id"`
	Logo          string                 `json:"logo,omitempty"`
	LastError     string                 `json:"lastError,omitempty"`
	Name          string                 `json:"name"`
	Owner         string                 `json:"owner"`
	Group         string                 `json:"group"`
	MediaTypes    []string               `json:"mediaTypes"`
	ItemCount     *int                   `json:"itemCount,omitempty"`
	// Listed is how many items the last sync read from the list and
	// Limit the most it could read; Listed reaching Limit means the list
	// was cut off at the plugin's "Titles per list" limit.
	Listed           int                               `json:"listed,omitempty"`
	Limit            int                               `json:"limit,omitempty"`
	Unmatched        int                               `json:"unmatched,omitempty"`
	KindCounts       map[string]catalogueKindCounts    `json:"kindCounts,omitempty"`
	Health           string                            `json:"health"`
	Enabled          bool                              `json:"enabled"`
	PluginID         string                            `json:"pluginId,omitempty"`
	KindKey          string                            `json:"kindKey,omitempty"`
	KindLabel        string                            `json:"kindLabel,omitempty"`
	SearchCategories []int                             `json:"searchCategories,omitempty"`
	Service          *plugins.ContentIntegrationStatus `json:"service,omitempty"`
	Libraries        []catalogueLibrary                `json:"libraries"`
	Selectable       bool                              `json:"selectable,omitempty"`
}
type catalogueLibrary struct {
	ID   core.LibraryID `json:"id"`
	Name string         `json:"name"`
}

// Registry enumeration reads library and plugin declarations only. It never
// fetches remote catalogues or counts title rows on the owner request path.
func (c *librariesConsole) handleCatalogueSources(w http.ResponseWriter, r *http.Request) {
	config := c.app.cfg.Read()
	cfg := config.Catalog
	out := []catalogueSource{
		{ID: libraries.TMDBMoviesSource, Name: "TMDB Movies", Owner: "Built in", Group: "builtin", MediaTypes: []string{"movie"}, Enabled: !cfg.TMDBDisabled, Health: "ok", Libraries: []catalogueLibrary{}},
		{ID: libraries.TMDBShowsSource, Name: "TMDB TV shows", Owner: "Built in", Group: "builtin", MediaTypes: []string{"show"}, Enabled: !cfg.TMDBDisabled, Health: "ok", Libraries: []catalogueLibrary{}},
		{ID: "manual", Name: "Manual titles", Owner: "Built in", Group: "builtin", MediaTypes: []string{"movie"}, Enabled: true, Health: "ok", Libraries: []catalogueLibrary{}},
		{ID: "tvdb", Name: "TheTVDB", Owner: "TheTVDB", Group: "builtin", MediaTypes: []string{"show"}, Enabled: tvdb.Enabled(cfg), Health: "unknown", Libraries: []catalogueLibrary{}},
	}
	includeDisabled := r.URL.Query().Get("includeDisabled") == "true"
	for _, connection := range config.ArrIntegrations {
		if connection.Disabled && !includeDisabled {
			continue
		}
		out = append(out, catalogueSource{
			ID: core.ArrCatalogueSourcePrefix + connection.ID, IntegrationID: connection.ID,
			Name: connection.Brand() + " — " + connection.Name, Owner: connection.Brand(), Group: "arr",
			MediaTypes: []string{connection.MediaType()}, Enabled: !connection.Disabled, Health: "unknown", Libraries: []catalogueLibrary{},
		})
	}
	if vodSources, err := c.app.iptvVODSources(r.Context(), includeDisabled); err == nil {
		for _, src := range vodSources {
			out = append(out, catalogueSource{
				ID:            core.IPTVCatalogueSource(src.ID),
				IntegrationID: src.ID,
				Name:          src.Name,
				Owner:         "IPTV",
				Group:         "iptv",
				MediaTypes:    []string{"movie", "show"},
				Enabled:       src.Enabled,
				Health:        "unknown",
				LastError:     src.Error,
				Libraries:     []catalogueLibrary{},
			})
		}
	}
	if c.app.catalog != nil {
		if movies, shows, err := c.app.catalog.BrowsableSourceCounts(r.Context()); err == nil {
			out[0].ItemCount = &movies
			out[1].ItemCount = &shows
		}
	}
	picker := r.URL.Query().Get("picker") == "true"
	var libs []core.Library
	if c.app.libraries != nil {
		var err error
		if picker {
			// A deleted default is selectable through the ordinary TMDB row.
			// Keep its source ID so a plain create restores the original library.
			for i, builtin := range []struct {
				mediaType core.MediaType
				name      string
			}{{core.TypeMovie, "Movies"}, {core.TypeShow, "TV Shows"}} {
				_, deleted, err := c.app.libraries.DeletedBuiltin(r.Context(), builtin.mediaType)
				if err != nil {
					libError(w, http.StatusInternalServerError, "Could not list libraries")
					return
				}
				if deleted {
					out[i].Name = builtin.name
				}
			}
		}
		libs, err = c.app.libraries.List(r.Context())
		if err != nil {
			libError(w, 500, "Could not list libraries")
			return
		}
	}
	out = append(out, libraryCatalogueSources(libs, picker)...)
	if !picker {
		out = append(out, c.app.iptvAttachedSources(r.Context(), libs, out)...)
	}
	if local := c.app.localMediaService(); local != nil {
		if roots, err := local.ListRoots(r.Context(), 0); err == nil {
			for _, root := range roots {
				out = append(out, catalogueSource{ID: core.FolderSource(root.ID), Name: root.Path, Group: "folder",
					MediaTypes: []string{"movie", "show", string(core.TypeHomeVideo)}, Enabled: true, Health: "ok", Libraries: []catalogueLibrary{}})
			}
		}
	}
	if c.app.pluginsRT != nil && c.app.pluginsRT.mgr != nil {
		librarySources := r.URL.Query().Get("librarySources") == "true"
		recs, err := c.app.pluginsRT.mgr.List(r.Context())
		if err != nil {
			libError(w, 500, "Could not list plugins")
			return
		}
		for _, rec := range recs {
			e := rec.Manifest.EffectiveEther()
			declaresServices := e != nil && len(e.Contributes.Integrations) > 0
			if !rec.Enabled && (!includeDisabled || declaresServices) {
				continue
			}
			if e != nil {
				var services []plugins.ContentIntegrationStatus
				if picker || includeDisabled || librarySources {
					services, err = c.app.pluginsRT.mgr.ContentIntegrationStatuses(r.Context(), rec, r.URL.Query().Get("locale"))
					if err != nil {
						c.app.log.Debug("plugin integrations unavailable", "plugin", rec.ID, "error", err)
					}
				}
				type kindStatus struct {
					lastError string
					health    string
					count     int
					hasTally  bool
					synced    bool
				}
				statusByKind := make(map[string]kindStatus, len(e.Contributes.MediaKinds))
				if c.app.pluginsRT.pluginitems != nil {
					for _, kind := range e.Contributes.MediaKinds {
						ks := kindStatus{health: "unknown"}
						if state, err := c.app.pluginsRT.pluginitems.SyncStateOf(r.Context(), rec.ID, kind.Key); err == nil {
							if state.DeleteGuard != nil {
								ks.lastError = state.DeleteGuard.PlainMessage()
							} else {
								ks.lastError = state.LastError
							}
							ks.synced = !state.LastOK.IsZero()
							if state.LastError != "" || state.DeleteGuard != nil {
								ks.health = "error"
							} else if ks.synced {
								ks.health = "ok"
							}
						}
						for _, lib := range libs {
							if lib.PluginID == rec.ID && lib.KindKey == kind.Key {
								if tally, err := c.app.pluginsRT.pluginitems.LibraryTally(r.Context(), lib.ID); err == nil && len(kind.Levels) > 0 {
									stored := 0
									for _, v := range tally {
										stored += v
									}
									ks.count, _ = kindLibraryCounts(kind, tally, stored)
									ks.hasTally = true
								}
								break
							}
						}
						statusByKind[kind.Key] = ks
					}
				}
				for _, kind := range e.Contributes.MediaKinds {
					label := c.catalogueLabel(r.Context(), rec.ID, kind.Label, rec.Name)
					src := catalogueSource{ID: "plugin:" + rec.ID + ":" + kind.Key, Name: c.catalogueLabel(r.Context(), rec.ID, kind.Label, rec.Name), Owner: rec.Name, Group: "plugin", PluginID: rec.ID, KindKey: kind.Key, KindLabel: label, SearchCategories: kind.SearchCategories, MediaTypes: []string{kind.Key}, Enabled: rec.Enabled, Health: "unknown", Libraries: []catalogueLibrary{}}
					if kind.Library.Name != "" {
						src.Name = c.catalogueLabel(r.Context(), rec.ID, kind.Library.Name, src.Name)
					}
					src.Logo = c.app.pluginsRT.mgr.CatalogueIconURL(r.Context(), rec, kind.Key)
					ks, hasStatus := statusByKind[kind.Key]
					if hasStatus {
						src.LastError, src.Health = ks.lastError, ks.health
						if ks.hasTally {
							count := ks.count
							src.ItemCount = &count
						}
					}
					catalogServicesOnKind := 0
					for _, service := range services {
						if service.Role == "catalog" && slices.Contains(service.MediaKinds, kind.Key) {
							catalogServicesOnKind++
						}
					}
					// Keep one kind row for existing management and indexer controls.
					// In the picker, named catalogue services take its place.
					hasCatalog := catalogServicesOnKind > 0
					if !hasCatalog || !picker && !includeDisabled {
						out = append(out, src)
					}
					for _, service := range services {
						if !slices.Contains(service.MediaKinds, kind.Key) ||
							picker && (service.Role != "catalog" || !service.Enabled) ||
							librarySources && (kind.Library.CatalogueField == "" || service.Role != "catalog") ||
							!picker && !librarySources && service.Local {
							continue
						}
						entry := src
						entry.ID = core.PluginCatalogueSourceID(rec.ID, kind.Key, service.Key)
						entry.SearchCategories = nil
						entry.Selectable = kind.Library.CatalogueField != "" && service.Role == "catalog"
						entry.Name, entry.Logo = service.Label, service.Logo
						if entry.Logo == "" {
							entry.Logo = src.Logo
						}
						entry.Enabled, entry.Health = service.Enabled, service.Health
						if service.Role == "catalog" {
							serviceTallyTotal := 0
							for _, mk := range service.MediaKinds {
								serviceTallyTotal += statusByKind[mk].count
							}
							if catalogServicesOnKind == 1 && ks.hasTally && (serviceTallyTotal > 0 || ks.synced || service.LastSync != nil && (service.ItemCount == nil || *service.ItemCount == 0)) {
								count := ks.count
								entry.ItemCount = &count
							} else if len(service.MediaKinds) == 1 {
								entry.ItemCount = service.ItemCount
							} else {
								entry.ItemCount = nil
							}
						} else {
							entry.ItemCount = service.ItemCount
						}
						entry.LastError = ""
						// The catalogue registry is also used by the picker.
						// Settings and locks belong only to the owner Integrations view.
						if !includeDisabled {
							service.Fields, service.Values, service.Locks = nil, nil, nil
						}
						entry.Service = &service
						out = append(out, entry)
					}
				}
			}
			// Offer exactly the lists the plugin registers as list sources, so
			// every source listed here syncs (resolveCatalogueSource).
			for _, cl := range rec.Manifest.CatalogueLists() {
				cat := cl.Catalog
				typ := "movie"
				if cat.Type == "series" {
					typ = "show"
				}
				name := cat.Name
				if name == "" {
					name = c.catalogueLabel(r.Context(), rec.ID, cl.Label, cat.ID)
				}
				out = append(out, catalogueSource{ID: "stremio:" + rec.ID + ":" + cl.Key, Name: name, Owner: rec.Name, Group: "stremio", PluginID: rec.ID, MediaTypes: []string{typ}, Enabled: rec.Enabled, Logo: c.app.pluginsRT.mgr.CatalogueIconURL(r.Context(), rec, ""), Health: "unknown", Libraries: []catalogueLibrary{}})
			}
		}
	}
	for i := range out {
		if materializedCatalogueSource(out[i].ID) {
			var count int
			var refreshed int64
			var stateErr, kindCountsRaw string
			if err := c.app.db.QueryRowContext(r.Context(), `SELECT item_count,refreshed,last_error,listed,item_limit,kind_counts FROM libraries_catalogue_state WHERE source_id=?`, core.CatalogueSourceStorageKey(out[i].ID)).Scan(&count, &refreshed, &stateErr, &out[i].Listed, &out[i].Limit, &kindCountsRaw); err == nil {
				if stateErr != "" || !core.IsIPTVCatalogueSource(out[i].ID) || out[i].Enabled {
					out[i].LastError = stateErr
				}
				if counts, unmatched := parseCatalogueKindCounts(kindCountsRaw); len(counts) > 0 {
					out[i].KindCounts = counts
					out[i].Unmatched = unmatched
				}
				if refreshed == arrCatalogueSyncing && core.IsArrCatalogueSource(out[i].ID) {
					out[i].Health = "loading"
					if out[i].Listed > 0 {
						out[i].ItemCount = &count
					}
				} else if refreshed > 0 {
					out[i].ItemCount = &count
					out[i].Health = "ok"
				} else if count > 0 {
					out[i].ItemCount = &count
				}
				if out[i].LastError != "" {
					out[i].Health = "error"
				}
			} else if out[i].LastError != "" {
				out[i].Health = "error"
			}
		}
		if out[i].ID == "tvdb" && !out[i].Enabled {
			out[i].Health = "error"
			out[i].LastError = tvdb.ErrKeyRequired.Error()
		}
		for _, lib := range libs {
			if out[i].Group == "plugin" && (out[i].Service == nil || out[i].Service.Role == "catalog" && !out[i].Selectable) && lib.PluginID == out[i].PluginID && lib.KindKey == out[i].KindKey {
				out[i].Libraries = append(out[i].Libraries, catalogueLibrary{lib.ID, lib.Name})
				continue
			}
			for _, id := range lib.Sources {
				if id == out[i].ID {
					out[i].Libraries = append(out[i].Libraries, catalogueLibrary{lib.ID, lib.Name})
					break
				}
			}
		}
	}
	libJSON(w, http.StatusOK, map[string]any{"sources": out, "kinds": libraries.CatalogueKinds()})
}

func (c *librariesConsole) handleCatalogueSourceSync(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("source")
	if core.IsArrCatalogueSource(id) {
		c.app.requestArrSync(w, r, id)
		return
	}
	if core.IsIPTVCatalogueSource(id) {
		c.app.requestIPTVSync(w, r, id)
		return
	}
	if strings.HasPrefix(id, core.ListCatalogueSourcePrefix) {
		if _, _, err := decodeLibrarySource(id); err != nil {
			libError(w, 400, err.Error())
			return
		}
		if err := c.app.queueCatalogueSync(r.Context(), id); err != nil {
			libError(w, 500, "Could not schedule a refresh")
			return
		}
		libJSON(w, http.StatusAccepted, map[string]bool{"running": true})
		return
	}
	if !materializedCatalogueSource(id) {
		libError(w, 400, "This catalogue source cannot be refreshed")
		return
	}
	if _, err := c.app.catalogueSourceType(r.Context(), id); err != nil {
		libError(w, 400, err.Error())
		return
	}
	if c.app.catalog == nil {
		libError(w, 503, "Catalogue unavailable")
		return
	}
	if _, err := c.app.db.ExecContext(r.Context(), `UPDATE libraries_catalogue_state SET refreshed=0 WHERE source_id=?`, id); err != nil {
		libError(w, 500, "Could not refresh source")
		return
	}
	if err := c.app.catalog.BrowseSourceLibrary(withForceCatalogueSync(r.Context()), []string{id}); err != nil {
		libError(w, 502, err.Error())
		return
	}
	// The result says how many titles synced and whether the list was cut
	// off at its limit, so a capped sync is never silent.
	var res struct {
		OK        bool `json:"ok"`
		ItemCount int  `json:"itemCount"`
		Listed    int  `json:"listed"`
		Limit     int  `json:"limit"`
	}
	res.OK = true
	_ = c.app.db.QueryRowContext(r.Context(), `SELECT item_count,listed,item_limit FROM libraries_catalogue_state WHERE source_id=?`, id).Scan(&res.ItemCount, &res.Listed, &res.Limit)
	libJSON(w, 200, res)
}

// Resolve plugin-owned catalogue copy at the owner API boundary; missing
// translations fall back to a readable library/plugin name, never a raw key.
func (c *librariesConsole) catalogueLabel(ctx context.Context, pluginID, value, fallback string) string {
	value = strings.TrimSpace(value)
	if key, ok := strings.CutPrefix(value, "$t:"); ok {
		if c.app.pluginsRT != nil && c.app.pluginsRT.mgr != nil {
			if text, found := c.app.pluginsRT.mgr.ResolveText(ctx, pluginID, key, "en"); found && strings.TrimSpace(text) != "" {
				return text
			}
		}
		return fallback
	}
	if value == "" {
		return fallback
	}
	return value
}
