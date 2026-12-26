package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/admin"
	"github.com/braedonsaunders/ether/internal/blobcache"
	"github.com/braedonsaunders/ether/internal/catalog"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
	"github.com/braedonsaunders/ether/internal/libraries"
	"github.com/braedonsaunders/ether/internal/libraryfilter"
	"github.com/braedonsaunders/ether/internal/localmedia"
	"github.com/braedonsaunders/ether/internal/pluginitems"
	"github.com/braedonsaunders/ether/internal/plugins"
	"github.com/braedonsaunders/ether/internal/plugins/frontendadapter"
	"github.com/braedonsaunders/ether/internal/store"
)

// Owner console API for Libraries (spec §11, slice H). Mounted as the
// "libraries" admin extension, so every route sits behind the owner
// API's LAN, token and CSRF boundaries like the cache extension.
// Shares the long-lived pluginitems/blobcache services built by
// buildPlugins when present, falling back to lazy open in unit tests
// that construct App without pluginsRT.

type librariesConsole struct {
	app              *App
	syncResponseWait time.Duration

	liveMu       sync.Mutex
	liveSessions map[string]consoleLiveSession
}

// libraryHandlers registers the /api/libraries and /api/plugins-setup
// extensions (called from extensionHandlers).
func (a *App) libraryHandlers(m map[string]http.Handler) {
	c := &librariesConsole{app: a}
	m["libraries"] = c.handler()
	m["arr-integrations"] = c.arrIntegrationsHandler()
	m["plugins-setup"] = c.setupHandler()
}

// consoleServices are the plugin item store and plugin media cache the
// library console builds on first use when the plugin runtime does not
// provide them. They belong to the App, so every console handler shares
// one set and App.Close stops their workers.
var errAppClosed = errors.New("the server is shutting down")

type consoleServices struct {
	once  sync.Once
	items *pluginitems.Service
	blobs *blobcache.Cache
	err   error
}

func (c *librariesConsole) services() (*pluginitems.Service, *blobcache.Cache, error) {
	a := c.app
	if a.pluginsRT != nil && a.pluginsRT.pluginitems != nil && a.pluginsRT.blobcache != nil {
		return a.pluginsRT.pluginitems, a.pluginsRT.blobcache, nil
	}
	s := &a.consoleServices
	s.once.Do(func() {
		ctx := context.Background()
		opts := pluginitems.Options{Logger: a.log}
		if a.pluginsRT != nil && a.pluginsRT.mgr != nil {
			opts.Caller = a.pluginsRT.mgr
			opts.Health = a.pluginsRT.mgr
			opts.Jobs = pluginSyncJobTracker{mgr: a.pluginsRT.mgr}
			opts.MaxPluginItemsFor = a.pluginsRT.mgr.MaxPluginItems
		}
		items, err := pluginitems.New(ctx, a.db, opts)
		if err != nil {
			s.err = err
			return
		}
		if !a.lateClosers.add(items.Close) {
			items.Close()
			s.err = errAppClosed
			return
		}
		s.items = items
		s.blobs = a.mediaFiles
		if s.blobs == nil {
			dir := filepath.Join(a.opts.DataDir, "cache", "plugin-media")
			blobs, err := blobcache.Open(dir, blobcache.Options{Unified: true, SweepPeriod: -1})
			if err != nil {
				s.err = err
				return
			}
			if !a.lateClosers.add(func() { _ = blobs.Close() }) {
				_ = blobs.Close()
				s.err = errAppClosed
				return
			}
			s.blobs = blobs
		}
	})
	return s.items, s.blobs, s.err
}

func libJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func libError(w http.ResponseWriter, status int, msg string) {
	libJSON(w, status, map[string]string{"error": msg})
}

func writeSelfLibraryRuleError(w http.ResponseWriter) {
	libJSON(w, http.StatusBadRequest, map[string]string{
		"code":  "self_library_rule",
		"error": "A library cannot use itself in a rule.",
	})
}

func libErrStatus(err error) int {
	switch {
	case errors.Is(err, core.ErrNotFound):
		return http.StatusNotFound
	case errors.Is(err, libraries.ErrInvalid):
		return http.StatusBadRequest
	case errors.Is(err, libraries.ErrBuiltinLibrary):
		return http.StatusConflict
	default:
		return http.StatusInternalServerError
	}
}

func decodeLibBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		libError(w, http.StatusBadRequest, "Invalid request body")
		return false
	}
	return true
}

// kindItemDTO puts Ref and Key back on the wire: core.KindItem hides
// both from plugins (json:"-"), but the owner console needs them.
type kindItemDTO struct {
	core.KindItem
	Ref     string           `json:"ref"`
	Key     int64            `json:"key"`
	PartKey core.RatingKey   `json:"partKey,omitempty"`
	Art     []kindItemArtDTO `json:"art,omitempty"`
}

type kindItemArtDTO struct {
	core.KindArtRef
	ProxyURL string `json:"proxyUrl,omitempty"`
}

func consoleKindItem(item core.KindItem, key []byte, libraryID core.LibraryID) kindItemDTO {
	id := item.Identity()
	out := kindItemDTO{KindItem: item, Ref: string(id.SourceRef), Key: int64(id.MemberKey), PartKey: id.PartKey}
	pluginID := id.SourceRef.Plugin()
	for _, image := range item.Art {
		art := kindItemArtDTO{KindArtRef: image}
		if path := pluginHTTPURL(image.URL); path != "" && pluginID != "" {
			art.ProxyURL = admin.PluginArtworkProxyURL(key, pluginID, path)
		} else if image.BlobRef != "" && libraryID > 0 {
			art.ProxyURL = fmt.Sprintf("/ether/api/libraries/%d/item/%s/art/%s", libraryID, url.PathEscape(item.Ref.String()), url.PathEscape(image.Role))
		}
		out.Art = append(out.Art, art)
	}
	return out
}

func (c *librariesConsole) kindDTOs(items []core.KindItem, libraryID core.LibraryID) []kindItemDTO {
	key := c.app.cfg.DerivedKey(admin.PluginArtworkProxyKey)
	out := make([]kindItemDTO, len(items))
	for i, it := range items {
		out[i] = consoleKindItem(it, key, libraryID)
	}
	return out
}

type libraryAdapterApp struct {
	ID      string `json:"id"`
	Label   string `json:"label"`
	Visible bool   `json:"visible"`
}

func libraryAdapterApps(cfg *config.Config, rec plugins.Record, lib core.Library) []libraryAdapterApp {
	if lib.Source != core.LibraryPlugin || lib.PluginID != rec.ID {
		return nil
	}
	var apps []libraryAdapterApp
	for _, meta := range enabledAdapterMetas(rec) {
		id := string(frontendadapter.AdapterID(rec.ID, meta.Key))
		if cfg.Frontends[id].Enabled && slices.Contains(meta.Libraries, lib.KindKey) {
			apps = append(apps, libraryAdapterApp{ID: id, Label: strings.TrimSpace(meta.Label), Visible: lib.PresentOverrides.AdapterEnabled(id)})
		}
	}
	return apps
}

type libraryDTO struct {
	core.Library
	AdapterApps       []libraryAdapterApp         `json:"adapterApps,omitempty"`
	EffectiveTabs     []core.LibraryTab           `json:"effectiveTabs,omitempty"`
	Presentations     *core.ResolvedPresentations `json:"presentations,omitempty"`
	NoVisibleTitles   bool                        `json:"noVisibleTitles,omitempty"`
	VisibilityPending bool                        `json:"visibilityPending,omitempty"`
	ItemCount         *int                        `json:"itemCount,omitempty"`
	FileCount         *int                        `json:"fileCount,omitempty"`
	ContainerCount    *int                        `json:"containerCount,omitempty"`
	StoredItems       *int                        `json:"storedItems,omitempty"`
	PluginItems       *int                        `json:"pluginItems,omitempty"`
	MaxPluginItems    *int                        `json:"maxPluginItems,omitempty"`
	Sync              *pluginitems.SyncState      `json:"sync,omitempty"`
	Kind              *plugins.MediaKindMeta      `json:"kind,omitempty"`
	Logo              string                      `json:"logo,omitempty"`
	HasVideo          bool                        `json:"hasVideo"`
	PluginName        string                      `json:"pluginName,omitempty"`
}

func consoleKindPresentationInput(decl plugins.MediaKindMeta) libraries.KindPresentationInput {
	levels := make([]libraries.KindPresentationLevel, len(decl.Levels))
	for i, lv := range decl.Levels {
		levels[i] = libraries.KindPresentationLevel{
			Key:       lv.Key,
			Parent:    lv.Parent,
			Media:     lv.Media,
			Role:      lv.Role,
			Playable:  lv.Playable,
			Container: lv.Container,
			Members:   lv.Members,
		}
	}
	return libraries.KindPresentationInput{
		Media:        decl.Media,
		Levels:       levels,
		Present:      decl.Present,
		MetadataOnly: decl.MetadataOnly,
	}
}

func (c *librariesConsole) resolveLibraryPresentations(ctx context.Context, lib core.Library, kind *plugins.MediaKindMeta) core.ResolvedPresentations {
	if !lib.IsPluginBacked() && lib.MediaType == "" {
		return libraries.ResolveLocalFoldersPresentations(lib.Present, lib.PresentOverrides)
	}
	if lib.IsPluginBacked() {
		if kind == nil {
			if items, _, err := c.services(); err == nil && items != nil {
				if rec, err := items.GetKind(ctx, lib.PluginID, lib.KindKey); err == nil {
					decl := rec.Decl
					kind = &decl
				}
			}
		}
		if kind != nil {
			input := consoleKindPresentationInput(*kind)
			overrides := lib.PresentOverrides
			if lib.Source == core.LibraryCollection {
				off := false
				if overrides.Plex == nil && lib.Present.Plex == nil {
					overrides.Plex = &off
				}
				if overrides.MediaBrowser == nil && lib.Present.MediaBrowser == nil {
					overrides.MediaBrowser = &off
				}
				if overrides.Vela == nil && lib.Present.Vela == nil {
					overrides.Vela = &off
				}
				if overrides.Stremio == nil && lib.Present.Stremio == nil {
					overrides.Stremio = &off
				}
				if overrides.Xtream == nil && lib.Present.Xtream == nil {
					overrides.Xtream = &off
				}
				if overrides.Silo == nil && lib.Present.Silo == nil {
					overrides.Silo = &off
				}
			}
			return libraries.ResolveKindPresentations(input, overrides)
		}
		return libraries.ResolveKindPresentations(libraries.KindPresentationInput{
			Present: lib.Present,
		}, lib.PresentOverrides)
	}
	return libraries.ResolveCataloguePresentations(lib.MediaType, lib.Present, lib.PresentOverrides, lib.Source == core.LibraryBuiltin)
}

func (c *librariesConsole) decorate(ctx context.Context, lib core.Library) libraryDTO {
	return c.decorateLocalized(ctx, lib, "en", nil)
}

func localizedConsoleKind(decl plugins.MediaKindMeta, resolve func(string) (string, bool)) plugins.MediaKindMeta {
	label := func(value, fallback string) string {
		value = strings.TrimSpace(value)
		if key, ref := strings.CutPrefix(value, "$t:"); ref {
			value = ""
			if resolve != nil {
				if text, found := resolve(key); found && !strings.HasPrefix(strings.TrimSpace(text), "$t:") {
					value = strings.TrimSpace(text)
				}
			}
		}
		if value == "" {
			return fallback
		}
		return value
	}

	decl.Fields = slices.Clone(decl.Fields)
	for i := range decl.Fields {
		decl.Fields[i].Label = label(decl.Fields[i].Label, "")
	}
	decl.Levels = slices.Clone(decl.Levels)
	for i := range decl.Levels {
		decl.Levels[i].Label = label(decl.Levels[i].Label, "")
		decl.Levels[i].LabelPlural = label(decl.Levels[i].LabelPlural, "")
	}
	return decl
}

// kindLibraryCounts separates titles from the hierarchy that groups them.
func kindLibraryCounts(decl plugins.MediaKindMeta, tally map[string]int, stored int) (int, *int) {
	if len(decl.Levels) == 0 {
		return stored, nil
	}
	root := decl.Levels[0]
	parents := make(map[string]bool)
	for _, level := range decl.Levels {
		if parent := decl.LevelParent(level.Key); parent != "" {
			parents[parent] = true
		}
	}
	if !parents[root.Key] {
		return tally[root.Key], nil
	}
	hasLaunchable := slices.ContainsFunc(decl.Levels, func(level plugins.KindLevel) bool {
		return level.Launchable
	})
	count := 0
	for _, level := range decl.Levels {
		if level.Launchable || !hasLaunchable && !level.Members && !parents[level.Key] {
			count += tally[level.Key]
		}
	}
	containers := tally[root.Key]
	return count, &containers
}

type consolePluginTallies struct {
	levels  map[core.LibraryID]map[string]int
	plugins map[string]int
	sync    map[core.LibraryID]pluginitems.SyncState
}

func (c *librariesConsole) decorateLocalized(ctx context.Context, lib core.Library, locale string, page *consolePluginTallies) libraryDTO {
	// A hide fallback with no Show rule cannot admit a title. Report it
	// immediately, including while catalogue writes invalidate count caches.
	emptyByPolicy := lib.RulesBroken || (lib.VisibilityDefault == "hide" &&
		!slices.ContainsFunc(lib.Rules, func(rule core.LibraryExclusion) bool {
			return rule.Action == "show"
		}))
	dto := libraryDTO{
		Library:         lib,
		EffectiveTabs:   c.effectiveTabs(ctx, lib),
		NoVisibleTitles: emptyByPolicy,
	}
	switch {
	case lib.Source == core.LibraryCollection && lib.IsPluginBacked():
		if items := c.app.pluginItemsStore(); items != nil {
			if rec, err := items.GetKind(ctx, lib.PluginID, lib.KindKey); err == nil {
				decl := localizedConsoleKind(rec.Decl, nil)
				decl.Browse.Facets = nil
				dto.Kind = &decl
			}
		}
		if adapter := c.app.pluginsRT; adapter != nil && adapter.kindCatalog != nil {
			if count, err := adapter.kindCatalog.Count(ctx, lib); err == nil {
				dto.setVisibleCount(count, false)
			}
		}
	case lib.Source == core.LibraryPlugin:
		if items, _, err := c.services(); err == nil && items != nil {
			maxItems := items.MaxItemsFor(lib.PluginID)
			dto.MaxPluginItems = &maxItems
			if page != nil {
				total := page.plugins[lib.PluginID]
				dto.PluginItems = &total
			} else if total, err := items.PluginItemCount(ctx, lib.PluginID); err == nil {
				dto.PluginItems = &total
			}
			if rec, err := items.GetKindByLibrary(ctx, lib.ID); err == nil {
				decl := rec.Decl
				decl.Label = c.catalogueLabel(ctx, lib.PluginID, decl.Label, lib.Name)
				decl.Library.Name = c.catalogueLabel(ctx, lib.PluginID, decl.Library.Name, lib.Name)
				if c.app.pluginsRT != nil {
					decl = localizedConsoleKind(decl, c.app.pluginsRT.mgr.ResolveTextFunc(ctx, lib.PluginID, locale))
				} else {
					decl = localizedConsoleKind(decl, nil)
				}
				dto.Kind = &decl
				var tally map[string]int
				var tallyErr error
				if page != nil {
					tally = page.levels[lib.ID]
				} else {
					tally, tallyErr = items.LibraryTally(ctx, lib.ID)
				}
				if tallyErr == nil {
					stored := 0
					for _, v := range tally {
						stored += v
					}
					dto.StoredItems = &stored
					n, containers := kindLibraryCounts(decl, tally, stored)
					dto.ItemCount, dto.ContainerCount = &n, containers
					var unlisted, pending bool
					var statusErr error
					if stored > 0 {
						unlisted, pending, statusErr = items.UnlistedStatus(ctx, lib.ID)
					}
					if unlisted || pending || statusErr != nil {
						dto.ItemCount, dto.ContainerCount = nil, nil
					}
					switch {
					case n == 0 || emptyByPolicy:
						dto.NoVisibleTitles = true
					case pending:
						dto.VisibilityPending = true
					case statusErr == nil && (unlisted || len(lib.Rules) > 0 || lib.VisibilityDefault == "hide"):
						if len(decl.Levels) > 0 {
							visible, pending, err := items.ConsoleHasVisible(ctx, lib, decl.Levels[0].Key)
							dto.VisibilityPending = pending
							dto.NoVisibleTitles = err == nil && !pending && !visible
						}
					}
				}
				if page != nil && page.sync != nil {
					if st, found := page.sync[lib.ID]; found {
						dto.Sync = &st
					}
				} else if st, err := items.SyncStateOf(ctx, lib.PluginID, lib.KindKey); err == nil {
					dto.Sync = &st
				}
			}
		}
		if c.app.pluginsRT != nil && c.app.pluginsRT.mgr != nil {
			if rec, err := c.app.pluginsRT.mgr.Get(ctx, lib.PluginID); err == nil {
				dto.PluginName = rec.Name
				dto.AdapterApps = libraryAdapterApps(c.app.cfg.Get(), rec, lib)
				dto.Logo = c.app.pluginsRT.mgr.CatalogueIconURL(ctx, rec, lib.KindKey)
			}
		}
	case lib.Source == core.LibraryBuiltin || lib.Source == core.LibraryCatalog || lib.Source == core.LibraryCollection:
		scope := libraryScopeFilter(lib, core.Filter{})
		if lib.HasFolderSources() || lib.FolderOnly() {
			if local := c.app.localMediaService(); local != nil {
				if count, err := local.LibraryFileCount(ctx, lib.ID); err == nil {
					dto.FileCount = &count
				}
				if lib.MediaType == core.TypeHomeVideo {
					if emptyByPolicy {
						dto.setVisibleCount(0, false)
					} else if count, err := local.CountPersonalItems(ctx, lib.ID); err == nil {
						dto.setVisibleCount(count, false)
					}
					break
				}
				if lib.FolderOnly() && !emptyByPolicy && c.app.catalog != nil &&
					c.app.catalog.AllowsLocalTitleRanks(ctx, scope, core.CatalogViewerID(ctx)) {
					if count, err := local.CountMatchedTitles(ctx, lib.ID, scope.Type); err == nil {
						dto.setVisibleCount(count, false)
						break
					}
				}
			}
		}
		if lib.MediaType == core.TypeHomeVideo {
			break
		}
		if emptyByPolicy {
			dto.setVisibleCount(0, false)
			break
		}
		// The listing never counts a library-sized scope on the request: the
		// cached count refreshes in the background, and the count is omitted
		// until the first one completes. A deleted collection counts as empty.
		if c.app.catalog == nil {
			break
		}
		if n, pending, err := c.app.catalog.ConsoleCount(ctx, scope); err != nil {
			if c.app.log != nil {
				c.app.log.Warn("libraries: library could not be counted", "id", int64(lib.ID), "source", lib.Source, "err", err)
			}
		} else {
			dto.setVisibleCount(n, pending)
		}
	}
	resolved := c.resolveLibraryPresentations(ctx, lib, dto.Kind)
	dto.Presentations = &resolved
	dto.HasVideo = !lib.IsPluginBacked() || (resolved.MediaClass == core.MediaClassVideo && !resolved.MetadataOnly)
	if kind := dto.Kind; kind != nil {
		for _, level := range kind.Levels {
			if kind.IsVideoTitleLevel(level.Key) ||
				(level.Playable && level.Media == "" && resolved.MediaClass == core.MediaClassVideo) {
				dto.HasVideo = true
				break
			}
		}
	}
	return dto
}

func (dto *libraryDTO) setVisibleCount(n int, pending bool) {
	dto.VisibilityPending = pending
	dto.NoVisibleTitles = !pending && n == 0
	if !pending || n > 0 {
		dto.ItemCount = &n
	}
}

// libraryScopeFilter applies sources and visible rules to the request. Draft
// previews use the same source pool without applying the saved rules twice.
func libraryScopeFilter(lib core.Library, req core.Filter) core.Filter {
	f := req
	f.LocalOnly = true
	f.CatalogueSources = lib.BrowseSources()
	if lib.Source == core.LibraryCatalog && !lib.ArrBacked() && !lib.FolderOnly() {
		f.ManualLibraryID = lib.ID
	}
	if lib.MediaType == core.TypeHomeVideo {
		// A folder can contain catalogue-matched movies and shows. Keep
		// their native types and scope the lookup to this library's files.
		if f.Type == core.TypeHomeVideo {
			f.Type = ""
		}
		if lib.Source == core.LibraryCatalog && len(f.CatalogueSources) == 0 {
			f.CatalogueSources = []string{core.LocalCatalogueSource(lib.ID)}
		}
	} else if lib.MediaType != "" {
		f.Type = lib.MediaType
	}
	if lib.Source == core.LibraryBuiltin || lib.Source == core.LibraryCatalog || lib.Source == core.LibraryCollection {
		if lib.Source == core.LibraryCollection && lib.CollectionID > 0 {
			// Exactly the collection's titles: a SQL semi-join, so the
			// page reads one statement whatever the collection's size.
			f.CollectionMembers = lib.CollectionID
			f.CatalogueSources = nil
		}
		if core.IsBuiltinLibrary(lib.ID) {
			if f.RuleVisibility == "" {
				if extra := core.BuiltinLibraryExtraRules(lib.Rules); len(extra) > 0 {
					f.ExtraRules = extra
				}
			}
		} else if f.RuleVisibility != "" {
			f.ApplyCanonicalInPreview = true
		} else if len(lib.Rules) > 0 || lib.VisibilityDefault != "" {
			f.ExtraRules = lib.Rules
			f.ExtraFallback = lib.VisibilityDefault
		}
	}
	return f
}

// libraryAccessFilter builds the membership filter for direct access, server-wide
// search, and playback. Unlike libraryScopeFilter, it omits a built-in library's
// library-only hide rules so titles hidden from a built-in library remain
// reachable everywhere else.
func libraryAccessFilter(lib core.Library) core.Filter {
	f := libraryScopeFilter(lib, core.Filter{})
	if core.IsBuiltinLibrary(lib.ID) {
		f.ExtraRules = nil
		f.ExtraFallback = ""
	}
	return f
}

func libraryTitleAccessFilter(lib core.Library, key core.RatingKey) core.Filter {
	f := libraryAccessFilter(lib)
	if lib.ArrBacked() || lib.FolderOnly() {
		switch key.Kind() {
		case core.KindSeason:
			f.Type = core.TypeSeason
		case core.KindEpisode:
			f.Type = core.TypeEpisode
		}
	}
	return f
}

// Batch authorization preserves each downloaded child's own membership.
func (a *App) titlesInLibrary(ctx context.Context, lib core.Library, keys []core.RatingKey) (map[core.RatingKey]bool, error) {
	if lib.IsPluginBacked() {
		return a.pluginTitlesInLibrary(ctx, lib, keys, true)
	}
	if !lib.ArrBacked() && !lib.FolderOnly() {
		return a.catalog.TitlesInFilter(ctx, libraryAccessFilter(lib), keys)
	}
	groups := map[core.KeyKind][]core.RatingKey{}
	for _, key := range keys {
		groups[key.Kind()] = append(groups[key.Kind()], key)
	}
	out := make(map[core.RatingKey]bool, len(keys))
	for _, group := range groups {
		members, err := a.catalog.TitlesInFilter(ctx, libraryTitleAccessFilter(lib, group[0]), group)
		if err != nil {
			return nil, err
		}
		maps.Copy(out, members)
	}
	return out, nil
}

// libraryRecommendationMembers implements personalize.Options.LibraryMembers:
// catalogue, collection, and library-scoped built-in libraries scope their
// section rows to their own titles, checked with the same indexed membership
// SQL as the All browse. A collection of plugin items is checked against its
// plugin items, which the catalogue filter cannot read. Unscoped built-in and
// plugin libraries stay unscoped. The revision is the library's UpdatedAt, so
// editing its sources, rules or collection invalidates cached section
// assemblies.
func (a *App) libraryRecommendationMembers(ctx context.Context, id core.LibraryID, keys []core.RatingKey) (map[core.RatingKey]bool, int64, bool, error) {
	if a.libraries == nil {
		return nil, 0, false, nil
	}
	lib, err := a.libraries.Get(ctx, id)
	if errors.Is(err, core.ErrNotFound) {
		return nil, 0, false, nil
	}
	if err != nil {
		return nil, 0, false, err
	}
	if lib.Source != core.LibraryBuiltin && lib.Source != core.LibraryCatalog && lib.Source != core.LibraryCollection {
		return nil, 0, false, nil
	}
	if lib.Source == core.LibraryCollection && lib.CollectionID <= 0 {
		return map[core.RatingKey]bool{}, lib.UpdatedAt.UnixNano(), true, nil
	}
	if lib.IsPluginBacked() {
		members, err := a.pluginTitlesInLibrary(ctx, lib, keys, true)
		return members, lib.UpdatedAt.UnixNano(), true, err
	}
	if core.IsBuiltinLibrary(lib.ID) && !core.HasLibraryScopedRules(lib.Rules) {
		return nil, 0, false, nil
	}
	if lib.ArrBacked() || lib.FolderOnly() {
		members, err := a.titlesInLibrary(ctx, lib, keys)
		rev := lib.UpdatedAt.UnixNano()
		if a.catalog != nil {
			rev = int64(uint64(rev)*1099511628211 ^ a.catalog.WriteGeneration())
		}
		return members, rev, true, err
	}
	queryKeys := keys
	var remapped bool
	for _, k := range keys {
		if k.Kind() == core.KindSeason || k.Kind() == core.KindEpisode {
			remapped = true
			break
		}
	}
	if remapped {
		seen := make(map[core.RatingKey]struct{}, len(keys))
		queryKeys = make([]core.RatingKey, 0, len(keys))
		for _, k := range keys {
			pk := k
			if k.Kind() == core.KindSeason || k.Kind() == core.KindEpisode {
				pk = core.ShowKey(k.TMDB())
			}
			if _, ok := seen[pk]; !ok {
				seen[pk] = struct{}{}
				queryKeys = append(queryKeys, pk)
			}
		}
	}
	members, err := a.catalog.TitlesInFilter(ctx, libraryScopeFilter(lib, core.Filter{}), queryKeys)
	if err != nil {
		return nil, 0, false, err
	}
	if remapped {
		out := make(map[core.RatingKey]bool, len(keys))
		for _, k := range keys {
			pk := k
			if k.Kind() == core.KindSeason || k.Kind() == core.KindEpisode {
				pk = core.ShowKey(k.TMDB())
			}
			if members[pk] {
				out[k] = true
			}
		}
		members = out
	}
	return members, lib.UpdatedAt.UnixNano(), true, nil
}

func (c *librariesConsole) browseTitles(ctx context.Context, lib core.Library, req core.Filter, q core.BrowseQuery) (core.Page, error) {
	q.Filter = libraryScopeFilter(lib, req)
	if q.Sort == "" {
		q.Sort = core.SortPopularity
		q.Desc = true
	}
	if q.Limit <= 0 {
		q.Limit = 48
	}
	if q.Filter.Query != "" && (lib.Source != core.LibraryBuiltin || core.HasLibraryScopedRules(lib.Rules)) {
		return c.app.catalog.BrowseLibrarySearch(store.WithCatalogueRead(ctx), q)
	}
	return c.app.collections.BrowseTitles(catalog.WithConsoleEvidenceRevision(store.WithCatalogueRead(ctx)), q)
}

func (c *librariesConsole) library(w http.ResponseWriter, r *http.Request) (core.Library, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		libError(w, http.StatusBadRequest, "Invalid library id")
		return core.Library{}, false
	}
	lib, err := c.app.libraries.Get(r.Context(), core.LibraryID(id))
	if err != nil {
		libError(w, libErrStatus(err), "Library not found")
		return core.Library{}, false
	}
	return lib, true
}

// childLibraryChoices tests the same stored rating and membership filters used
// for browsing. An unavailable library stays unselected until the owner checks it.
func (c *librariesConsole) childLibraryChoices(w http.ResponseWriter, r *http.Request) {
	rating := strings.TrimSpace(r.URL.Query().Get("rating"))
	if rating != "" && contentrating.EnforceLevelOf(rating) == contentrating.Unrated {
		libError(w, http.StatusBadRequest, "Invalid rating limit")
		return
	}
	ctx := core.WithLocalResponse(r.Context())
	libs, err := c.app.libraries.List(ctx)
	if err != nil {
		libError(w, http.StatusInternalServerError, "Could not list libraries")
		return
	}
	choices := make(map[core.LibraryID]string, len(libs))
	for _, lib := range libs {
		status := "above"
		fits, err := c.libraryHasTitleWithinRating(ctx, lib, rating)
		switch {
		case err != nil:
			status = "unknown"
		case fits:
			status = "fits"
		}
		choices[lib.ID] = status
	}
	libJSON(w, http.StatusOK, choices)
}

func (c *librariesConsole) libraryHasTitleWithinRating(ctx context.Context, lib core.Library, rating string) (bool, error) {
	if lib.Source == core.LibraryPlugin {
		items, _, err := c.services()
		if err != nil {
			return false, err
		}
		policy, err := items.LibraryPolicy(ctx, lib)
		if err != nil {
			return false, err
		}
		page, err := items.Browse(ctx, pluginitems.BrowseQuery{
			LibraryID: lib.ID, Policy: policy, AnyLevel: true, MaxContentRating: rating, Limit: 1, NoTotal: true,
		})
		return len(page.Items) > 0, err
	}
	page, err := c.browseTitles(ctx, lib, core.Filter{MaxContentRating: rating}, core.BrowseQuery{
		Sort: core.SortKey, Limit: 1, NoTotal: true, CursorPage: true,
	})
	return len(page.Items) > 0, err
}

func (c *librariesConsole) handler() http.Handler {
	mux := &route.Mux{}
	mux.HandleFunc("GET /child-setup", c.childLibraryChoices)
	mux.HandleFunc("GET /pickable", func(w http.ResponseWriter, r *http.Request) {
		libs, err := c.app.libraries.List(r.Context())
		if err != nil {
			libError(w, libErrStatus(err), "Could not list libraries")
			return
		}
		var checkKey core.RatingKey
		if raw := strings.TrimSpace(r.URL.Query().Get("title")); raw != "" {
			if parsed, err := core.ParseRatingKey(raw); err == nil && parsed.IsTitleKey() {
				checkKey = parsed
			}
		}
		type choice struct {
			ID        core.LibraryID `json:"id"`
			Name      string         `json:"name"`
			MediaType core.MediaType `json:"mediaType"`
			ItemCount *int           `json:"itemCount,omitempty"`
			Included  bool           `json:"included,omitempty"`
		}
		out := []choice{}
		for _, lib := range libs {
			if !lib.AcceptsPickedTitles() {
				continue
			}
			ch := choice{
				ID:        lib.ID,
				Name:      lib.Name,
				MediaType: lib.MediaType,
				ItemCount: c.pickableLibraryCount(r.Context(), lib),
			}
			if checkKey != 0 {
				if mem, err := c.app.libraryTitleMembership(r.Context(), lib, []core.RatingKey{checkKey}); err == nil {
					ch.Included = mem[checkKey.String()]
				}
			}
			out = append(out, ch)
		}
		libJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("POST /list", func(w http.ResponseWriter, r *http.Request) {
		libs, err := c.app.libraries.List(r.Context())
		if err != nil {
			libError(w, libErrStatus(err), "Could not list libraries")
			return
		}
		ctx := r.Context()
		var page *consolePluginTallies
		if slices.ContainsFunc(libs, func(lib core.Library) bool { return lib.Source == core.LibraryPlugin }) {
			if items, _, err := c.services(); err == nil && items != nil {
				if levels, plugins, err := items.ConsoleTallies(ctx, libs); err == nil {
					states, _ := items.ConsoleSyncStates(ctx, libs)
					page = &consolePluginTallies{levels: levels, plugins: plugins, sync: states}
				}
			}
		}
		if items := c.app.pluginItemsStore(); items != nil {
			if decorated, err := items.WithConsoleKinds(ctx, libs); err == nil {
				ctx = decorated
			}
		}
		out := make([]libraryDTO, len(libs))
		for i, lib := range libs {
			out[i] = c.decorateLocalized(ctx, lib, "en", page)
		}
		libJSON(w, http.StatusOK, map[string]any{"libraries": out})
	})
	mux.HandleFunc("POST /preview", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Sources           []string                `json:"sources"`
			MediaType         core.MediaType          `json:"mediaType"`
			Rules             []core.LibraryExclusion `json:"rules"`
			VisibilityDefault string                  `json:"visibilityDefault"`
		}
		if !decodeLibBody(w, r, &body) {
			return
		}
		lib := core.Library{Source: core.LibraryCatalog, MediaType: body.MediaType, Sources: body.Sources}
		if err := c.app.validateCatalogueSources(r.Context(), lib, body.Sources); err != nil {
			libError(w, 400, err.Error())
			return
		}
		if _, err := libraryfilter.CompilePolicy(body.Rules, body.VisibilityDefault); err != nil {
			libError(w, 400, err.Error())
			return
		}
		sf := libraryScopeFilter(lib, core.Filter{RuleVisibility: "all"})
		result, err := c.app.catalog.PreviewVisibilityScoped(r.Context(), body.Rules, body.VisibilityDefault, &sf)
		if err != nil {
			libError(w, 500, "Could not preview catalogue")
			return
		}
		libJSON(w, 200, result)
	})
	mux.HandleFunc("POST /{$}", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Sources           []string                `json:"sources"`
			FolderPaths       []string                `json:"folderPaths"`
			MetadataSource    *string                 `json:"metadataSource"`
			Name              string                  `json:"name"`
			Rules             []core.LibraryExclusion `json:"rules"`
			VisibilityDefault string                  `json:"visibilityDefault"`
			// A collection library instead of a filter library: the id of
			// the owner collection whose titles it shows, and the type it
			// is browsed as.
			CollectionID int64               `json:"collectionId"`
			MediaType    core.MediaType      `json:"mediaType"`
			CardShape    *string             `json:"cardShape"`
			Present      *core.Presentations `json:"present"`
			Tabs         *[]core.LibraryTab  `json:"tabs"`
		}
		if !decodeLibBody(w, r, &body) {
			return
		}
		var media core.MediaType
		if !strings.EqualFold(strings.TrimSpace(string(body.MediaType)), "mixed") {
			media = core.MediaType(core.NormalizeRuleMediaType(string(body.MediaType)))
		}
		// Publish new libraries to every fitting app by default when the
		// caller omits present; an explicit empty present object stays
		// console-only.
		var present core.Presentations
		if body.Present != nil {
			present = *body.Present
		} else if pluginID, kindKey, plugin := core.ParsePluginMediaType(string(media)); body.CollectionID > 0 && plugin {
			if items, _, err := c.services(); err == nil && items != nil {
				if rec, err := items.GetKind(r.Context(), pluginID, kindKey); err == nil {
					present = libraries.ResolveKindPresentations(consoleKindPresentationInput(rec.Decl), core.PresentationOverrides{}).Effective
				}
			}
		} else {
			present = libraries.DefaultCataloguePresentations(media)
		}
		var source string
		if _, _, plugin := core.ParsePluginMediaType(string(media)); body.CollectionID > 0 && plugin {
			// Plugin items already carry details from their provider.
		} else if body.MetadataSource == nil {
			source = string(c.app.defaultMetadataSource(media))
		} else {
			source = *body.MetadataSource
			if !c.app.validLibraryMetadataSource(media, source) {
				libJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_metadata_source"})
				return
			}
		}
		options := []libraries.CreateOption{libraries.WithMetadataSource(source)}
		arr := slices.ContainsFunc(body.Sources, core.IsArrCatalogueSource)
		if arr && body.CollectionID > 0 {
			libError(w, 400, "Choose one library source")
			return
		}
		if len(body.Sources) > 0 && body.CollectionID == 0 {
			candidate := core.Library{MediaType: media, Source: core.LibraryCatalog}
			if err := c.app.validateCatalogueSources(r.Context(), candidate, body.Sources); err != nil {
				libError(w, 400, err.Error())
				return
			}
			options = append(options, libraries.WithCatalogueSources(body.Sources))
		}
		var lib core.Library
		var err error
		var attach func(*sql.Tx, core.Library) ([]string, error)
		var rootIDs []int64
		if len(body.FolderPaths) > 0 {
			local := c.app.localMediaService()
			if local == nil || body.CollectionID > 0 {
				libError(w, 400, "Could not add folders")
				return
			}
			attach = func(tx *sql.Tx, lib core.Library) ([]string, error) {
				var sources []string
				var err error
				rootIDs, sources, err = local.AddFolderSources(r.Context(), tx, lib.ID, body.FolderPaths)
				if errors.Is(err, localmedia.ErrInvalid) {
					err = libraries.ErrInvalid
				}
				return sources, err
			}
			if len(body.Sources) == 0 {
				options = append(options, libraries.WithCatalogueSources([]string{}))
			}
		} else if media == core.TypeHomeVideo {
			libError(w, 400, "Choose a folder")
			return
		}
		if arr {
			attachFolders := attach
			attach = func(tx *sql.Tx, lib core.Library) ([]string, error) {
				ctx := r.Context()
				if err := lockArrLibrarySources(ctx, tx); err != nil {
					return nil, err
				}
				version := c.app.cfg.SharedVersion()
				for _, source := range lib.Sources {
					if core.IsArrCatalogueSource(source) {
						if _, ok := c.app.arrConnection(source); !ok {
							return nil, libraries.ErrInvalid
						}
					}
				}
				if err := c.app.checkArrSettingsVersion(ctx, tx, version); err != nil {
					return nil, err
				}
				if attachFolders != nil {
					return attachFolders(tx, lib)
				}
				return lib.Sources, nil
			}
		}
		var restore core.MediaType
		if attach == nil && body.CollectionID == 0 && len(body.Rules) == 0 && strings.TrimSpace(body.Name) != "" &&
			body.CardShape == nil && body.Present == nil && body.Tabs == nil && body.MetadataSource == nil &&
			(body.VisibilityDefault == "" || body.VisibilityDefault == "show") {
			restore, err = c.builtinToRestore(r.Context(), body.Sources)
			if err != nil {
				libError(w, http.StatusInternalServerError, "Could not check for a deleted library")
				return
			}
		}
		if restore != "" {
			// The owner is adding back a built-in Movies or TV Shows
			// library they deleted: the original returns and its
			// tombstone is cleared, not a second copy.
			lib, err = c.app.libraries.RestoreBuiltin(r.Context(), restore)
			if err == nil {
				// Its rules apply to browsing again.
				if err = c.app.refreshLibraryPolicies(r.Context()); err != nil {
					libError(w, http.StatusInternalServerError, "Could not save visibility rules")
					return
				}
			}
		} else if body.CollectionID > 0 {
			if !c.validCollectionLibraryKind(r.Context(), body.CollectionID, media) {
				libError(w, http.StatusBadRequest, "Collection does not contain that content kind")
				return
			}
			lib, err = c.app.libraries.CreateCollection(r.Context(), body.Name, body.CollectionID, media, present, options...)
		} else {
			if arr {
				c.app.arrMu.Lock()
			}
			lib, err = c.app.libraries.CreateWithSources(r.Context(), body.Name, media, body.Rules, body.VisibilityDefault, present, attach, options...)
			if arr {
				c.app.arrMu.Unlock()
			}
		}
		if err != nil {
			if errors.Is(err, libraries.ErrSelfLibraryRule) {
				writeSelfLibraryRuleError(w)
				return
			}
			libError(w, libErrStatus(err), "Could not create the library")
			return
		}
		c.app.kickLocalRoots(r.Context(), rootIDs)
		if body.CardShape != nil {
			if err = c.app.libraries.SetCardShape(r.Context(), lib.ID, *body.CardShape); err != nil {
				_ = c.app.libraries.Delete(r.Context(), lib.ID)
				libError(w, libErrStatus(err), "Could not set card shape")
				return
			}
			lib, _ = c.app.libraries.Get(r.Context(), lib.ID)
		}
		if body.Tabs != nil && len(*body.Tabs) > 0 {
			if _, err = c.app.libraries.SetTabs(r.Context(), lib.ID, *body.Tabs, nil); err != nil {
				_ = c.app.libraries.Delete(r.Context(), lib.ID)
				libError(w, libErrStatus(err), err.Error())
				return
			}
			lib, _ = c.app.libraries.Get(r.Context(), lib.ID)
		}
		if slices.ContainsFunc(lib.Sources, core.IsIPTVCatalogueSource) {
			c.app.syncIPTVCatalogueSourcesNow(r.Context(), lib.Sources)
		}
		if slices.ContainsFunc(lib.Sources, scheduledCatalogueSource) {
			c.app.wakeCatalogueSync()
		}
		c.app.publishLibrarySections()
		if lib.ArrBacked() {
			c.app.catalog.QueueLibraryMembershipRefresh(lib.Sources[0])
		}
		if lib.IsPluginBacked() {
			c.app.publishPluginShelfAdmissionOnSync(context.WithoutCancel(r.Context()), lib.ID)
		}
		libJSON(w, http.StatusCreated, c.decorate(r.Context(), lib))
	})
	mux.HandleFunc("POST /{id}", func(w http.ResponseWriter, r *http.Request) {
		lib, ok := c.library(w, r)
		if !ok {
			return
		}
		// The console sends its selected language as a single language tag.
		locale, _, _ := strings.Cut(r.Header.Get("Accept-Language"), ",")
		locale, _, _ = strings.Cut(locale, ";")
		libJSON(w, http.StatusOK, c.decorateLocalized(r.Context(), lib, strings.TrimSpace(locale), nil))
	})
	mux.HandleFunc("PATCH /{id}", func(w http.ResponseWriter, r *http.Request) {
		lib, ok := c.library(w, r)
		if !ok {
			return
		}
		var body struct {
			CollectionID      *int64                    `json:"collectionId"`
			Sources           *[]string                 `json:"sources"`
			FolderPaths       []string                  `json:"folderPaths"`
			MetadataSource    *string                   `json:"metadataSource"`
			Name              *string                   `json:"name"`
			Hidden            *bool                     `json:"hidden"`
			Sort              *int                      `json:"sort"`
			CardShape         *string                   `json:"cardShape"`
			Present           *core.Presentations       `json:"present"`
			PresentApps       *libraries.AppSwitchPatch `json:"presentApps"`
			Rules             *[]core.LibraryExclusion  `json:"rules"`
			VisibilityDefault *string                   `json:"visibilityDefault"`
			ShowSpecials      *bool                     `json:"showSpecials"`
			QualityProfile    *string                   `json:"qualityProfile"`
			Tabs              *[]core.LibraryTab        `json:"tabs"`
		}
		if !decodeLibBody(w, r, &body) {
			return
		}
		if body.MetadataSource != nil && (lib.Source == core.LibraryPlugin ||
			!c.app.validLibraryMetadataSource(lib.MediaType, *body.MetadataSource)) {
			libJSON(w, http.StatusBadRequest, map[string]string{"code": "invalid_metadata_source"})
			return
		}
		ctx := r.Context()
		svc := c.app.libraries
		if body.PresentApps != nil && len(body.PresentApps.Adapters) > 0 {
			var apps []libraryAdapterApp
			if rt := c.app.pluginsRT; rt != nil && rt.mgr != nil {
				if rec, err := rt.mgr.Get(ctx, lib.PluginID); err == nil {
					apps = libraryAdapterApps(c.app.cfg.Get(), rec, lib)
				}
			}
			for id := range body.PresentApps.Adapters {
				if !slices.ContainsFunc(apps, func(app libraryAdapterApp) bool { return app.ID == id }) {
					libError(w, http.StatusBadRequest, "Adapter is unavailable for this library")
					return
				}
			}
		}
		sectionsChanged := false
		if body.CollectionID != nil {
			if lib.IsPluginBacked() && *body.CollectionID > 0 && !c.validCollectionLibraryKind(ctx, *body.CollectionID, lib.MediaType) {
				libError(w, http.StatusBadRequest, "Collection does not contain that content kind")
				return
			}
			if err := svc.SetCollection(ctx, lib.ID, *body.CollectionID); err != nil {
				libError(w, libErrStatus(err), "Could not update collection")
				return
			}
		}
		if body.Sources != nil {
			if slices.ContainsFunc(lib.Sources, core.IsArrCatalogueSource) || slices.ContainsFunc(*body.Sources, core.IsArrCatalogueSource) {
				libError(w, 400, "This library keeps its original integration source")
				return
			}
			if err := c.app.validateCatalogueSources(ctx, lib, *body.Sources); err != nil {
				libError(w, 400, err.Error())
				return
			}
			var attach func(*sql.Tx) error
			var rootIDs []int64
			if len(body.FolderPaths) > 0 {
				local := c.app.localMediaService()
				if local == nil || c.app.validateFolderLibrary(ctx, lib.ID) != nil {
					libError(w, 400, "Could not add folders")
					return
				}
				attach = func(tx *sql.Tx) error {
					var err error
					rootIDs, _, err = local.AddFolderSources(ctx, tx, lib.ID, body.FolderPaths)
					return err
				}
			}
			if err := svc.EditSources(ctx, lib.ID, *body.Sources, attach); err != nil {
				status := http.StatusInternalServerError
				if errors.Is(err, localmedia.ErrInvalid) || errors.Is(err, libraries.ErrInvalid) {
					status = http.StatusBadRequest
				}
				libError(w, status, "Could not save sources")
				return
			}
			c.app.kickLocalRoots(ctx, rootIDs)
			if c.app.catalog != nil {
				c.app.catalog.CatalogueSourcesChanged()
			}
			if slices.ContainsFunc(*body.Sources, core.IsIPTVCatalogueSource) {
				c.app.syncIPTVCatalogueSourcesNow(ctx, *body.Sources)
			}
			if slices.ContainsFunc(*body.Sources, scheduledCatalogueSource) {
				c.app.wakeCatalogueSync()
			}
		}
		if body.Name != nil {
			if err := svc.Rename(ctx, lib.ID, *body.Name); err != nil {
				libError(w, libErrStatus(err), "Could not rename the library")
				return
			}
			sectionsChanged = true
		}
		if body.Hidden != nil {
			if err := svc.SetHidden(ctx, lib.ID, *body.Hidden); err != nil {
				libError(w, libErrStatus(err), "Could not update the library")
				return
			}
			sectionsChanged = true
		}
		if body.Sort != nil {
			if err := svc.SetSort(ctx, lib.ID, *body.Sort); err != nil {
				libError(w, libErrStatus(err), "Could not reorder the library")
				return
			}
			sectionsChanged = true
		}
		if body.CardShape != nil {
			if err := svc.SetCardShape(ctx, lib.ID, *body.CardShape); err != nil {
				libError(w, libErrStatus(err), "Could not update card shape")
				return
			}
		}
		if body.PresentApps != nil {
			resolved := c.resolveLibraryPresentations(ctx, lib, nil)
			eff, ov, err := libraries.ApplyAppSwitches(resolved, lib.PresentOverrides, *body.PresentApps)
			if err != nil {
				libError(w, libErrStatus(err), strings.TrimPrefix(err.Error(), libraries.ErrInvalid.Error()+": "))
				return
			}
			if err := svc.SetPresentAndOverrides(ctx, lib.ID, eff, ov); err != nil {
				libError(w, libErrStatus(err), "Could not update where the library appears")
				return
			}
			sectionsChanged = true
		} else if body.Present != nil {
			if err := libraries.ValidatePresentations(*body.Present); err != nil {
				libError(w, libErrStatus(err), "Could not update where the library appears")
				return
			}
			resolved := c.resolveLibraryPresentations(ctx, lib, nil)
			eff, ov, err := libraries.OverridesFromLegacyPresent(resolved, lib.PresentOverrides, *body.Present)
			if err != nil {
				libError(w, libErrStatus(err), strings.TrimPrefix(err.Error(), libraries.ErrInvalid.Error()+": "))
				return
			}
			if !lib.IsPluginBacked() {
				eff = *body.Present
			}
			if err := svc.SetPresentAndOverrides(ctx, lib.ID, eff, ov); err != nil {
				libError(w, libErrStatus(err), "Could not update where the library appears")
				return
			}
			sectionsChanged = true
		}
		if body.QualityProfile != nil {
			name := strings.TrimSpace(*body.QualityProfile)
			if name != "" {
				_, valid := core.FindProfile(c.app.cfg.Read().Quality.Profiles, name)
				if lib.Source == core.LibraryPlugin || !valid {
					libError(w, http.StatusBadRequest, "Could not update the quality profile")
					return
				}
			}

			if err := svc.SetQualityProfile(ctx, lib.ID, *body.QualityProfile); err != nil {
				libError(w, libErrStatus(err), "Could not update the quality profile")
				return
			}
		}
		if body.Rules != nil || body.VisibilityDefault != nil || body.ShowSpecials != nil {
			rules := lib.Rules
			if body.Rules != nil {
				rules = *body.Rules
			}
			visDefault := lib.VisibilityDefault
			if body.VisibilityDefault != nil {
				visDefault = *body.VisibilityDefault
			}
			if err := svc.SetRuleSettings(ctx, lib.ID, rules, visDefault, body.ShowSpecials); err != nil {
				if errors.Is(err, libraries.ErrSelfLibraryRule) {
					writeSelfLibraryRuleError(w)
				} else {
					libError(w, libErrStatus(err), "Could not save visibility rules")
				}
				return
			}
			if lib.ID == core.LibraryMovies || lib.ID == core.LibraryShows {
				if err := c.app.refreshLibraryPolicies(ctx); err != nil {
					libError(w, http.StatusBadRequest, err.Error())
					return
				}
			}
		}
		if body.Tabs != nil {
			if len(*body.Tabs) == 0 {
				if err := svc.ResetTabs(ctx, lib.ID); err != nil {
					libError(w, libErrStatus(err), "Could not reset library tabs")
					return
				}
			} else {
				schema := c.pluginTabSchema(ctx, lib)
				if _, err := svc.SetTabs(ctx, lib.ID, *body.Tabs, schema); err != nil {
					libError(w, libErrStatus(err), err.Error())
					return
				}
			}
		}
		if body.MetadataSource != nil {
			if err := svc.SetMetadataSource(ctx, lib.ID, *body.MetadataSource); err != nil {
				libJSON(w, libErrStatus(err), map[string]string{"code": "metadata_source_write_failed"})
				return
			}
		}
		if sectionsChanged {
			c.app.publishLibrarySections()
		}
		fresh, err := svc.Get(ctx, lib.ID)
		if err != nil {
			libError(w, libErrStatus(err), "Library not found")
			return
		}
		if fresh.IsPluginBacked() && (body.CollectionID != nil || body.Rules != nil || body.VisibilityDefault != nil ||
			body.Sources != nil || body.Present != nil || body.PresentApps != nil || body.Hidden != nil) {
			c.app.publishPluginShelfAdmissionOnSync(context.WithoutCancel(ctx), fresh.ID)
		}
		libJSON(w, http.StatusOK, c.decorate(ctx, fresh))
	})
	mux.HandleFunc("DELETE /{id}", func(w http.ResponseWriter, r *http.Request) {
		lib, ok := c.library(w, r)
		if !ok {
			return
		}
		if err := c.app.libraries.Delete(r.Context(), lib.ID); err != nil {
			libError(w, libErrStatus(err), "Could not delete the library")
			return
		}
		c.app.localRunnerMu.Lock()
		runner := c.app.localFilesRunner
		c.app.localRunnerMu.Unlock()
		if runner != nil {
			runner.StopLibrary(lib.ID)
		}

		if lib.ArrBacked() {
			c.app.catalog.QueueLibraryMembershipRefresh(lib.Sources[0])
		}
		c.app.cleanupLibraryQualityRules(lib.ID)
		if lib.Source == core.LibraryPlugin && c.app.pluginsRT != nil && c.app.pluginsRT.pluginitems != nil {
			c.app.pluginsRT.pluginitems.StopKindSync(lib.PluginID, lib.KindKey)
		}
		if err := c.app.refreshLibraryPolicies(r.Context()); err != nil {
			libError(w, http.StatusInternalServerError, "Could not save visibility rules")
			return
		}
		c.app.publishLibrarySections()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /{id}/tabs", c.handleTabsGet)
	mux.HandleFunc("PUT /{id}/tabs", c.handleTabsPut)
	mux.HandleFunc("DELETE /{id}/tabs", c.handleTabsReset)
	mux.HandleFunc("POST /{id}/tabs/preview", c.handleTabsPreview)
	mux.HandleFunc("POST /{id}/live", c.handleLiveList)
	mux.HandleFunc("GET /{id}/live/thumb/{hash}", c.handleLiveThumb)
	mux.HandleFunc("POST /{id}/live/play", c.handleLivePlay)
	mux.HandleFunc("GET /{id}/live/sessions/{session}/index.m3u8", c.handleLiveSessionPlaylist)
	mux.HandleFunc("GET /{id}/live/sessions/{session}/relay/{segment}", c.handleLiveSessionRelay)
	mux.HandleFunc("GET /{id}/live/sessions/{session}/resource/{resource}", c.handleLiveSessionResource)
	mux.HandleFunc("DELETE /{id}/live/sessions/{session}", c.handleLiveSessionStop)
	mux.HandleFunc("POST /{id}/items", c.handleItems)
	mux.HandleFunc("PUT /{id}/titles/{key}", c.handleAddLibraryTitle)
	mux.HandleFunc("DELETE /{id}/titles/{key}", c.handleRemoveLibraryTitle)
	mux.HandleFunc("POST /{id}/titles/membership", c.handleLibraryTitlesMembership)
	mux.HandleFunc("POST /collection-sources", c.handleCollectionSources)
	mux.HandleFunc("GET /catalogue-sources", c.handleCatalogueSources)
	mux.HandleFunc("POST /catalogue-sources/{source}/sync", c.handleCatalogueSourceSync)
	mux.HandleFunc("GET /{id}/facets/{field...}", c.handleFacets)
	mux.HandleFunc("GET /{id}/item/{ref}/match", c.handleMatchGet)
	mux.HandleFunc("PUT /{id}/item/{ref}/match", c.handleMatchPin)
	mux.HandleFunc("DELETE /{id}/item/{ref}/match", c.handleMatchClear)
	mux.HandleFunc("POST /{id}/item/{ref}/match", c.handleMatchRun)
	mux.HandleFunc("GET /{id}/item/{ref}", c.handleItem)
	mux.HandleFunc("GET /{id}/item/{ref}/art/{role}", c.handleItemArtwork)
	mux.HandleFunc("GET /{id}/chapter/{key}", c.handleChapter)
	mux.HandleFunc("POST /{id}/sync", c.handleSync)
	mux.HandleFunc("GET /{id}/cache", c.handleCacheGet)
	mux.HandleFunc("PUT /{id}/cache", c.handleCachePut)
	mux.HandleFunc("POST /{id}/cache/sweep", c.handleCacheSweep)
	mux.HandleFunc("POST /{id}/cache/purge", c.handleCachePurge)
	mux.HandleFunc("GET /{id}/setup", func(w http.ResponseWriter, r *http.Request) {
		lib, ok := c.library(w, r)
		if !ok {
			return
		}
		c.writeSetup(w, r, lib)
	})
	return mux
}

func parseFacets(r *http.Request) map[string][]string {
	out := map[string][]string{}
	for k, vs := range r.URL.Query() {
		if f, ok := strings.CutPrefix(k, "facet."); ok && f != "" {
			for _, v := range vs {
				out[f] = append(out[f], strings.Split(v, ",")...)
			}
		}
	}
	return out
}

func (c *librariesConsole) handleItems(w http.ResponseWriter, r *http.Request) {
	lib, ok := c.library(w, r)
	if !ok {
		return
	}
	p := r.URL.Query()
	limit, _ := strconv.Atoi(p.Get("limit"))
	if lib.IsPluginBacked() {
		items, _, err := c.services()
		if err != nil || items == nil {
			libError(w, http.StatusServiceUnavailable, "Plugin items are unavailable")
			return
		}
		source := lib
		collectionID := lib.CollectionID
		ctx := r.Context()
		if lib.Source == core.LibraryCollection {
			if lib.CollectionID <= 0 {
				libJSON(w, http.StatusOK, map[string]any{"items": []kindItemDTO{}, "total": 0})
				return
			}
			rec, err := items.GetKind(r.Context(), lib.PluginID, lib.KindKey)
			if err != nil {
				libError(w, http.StatusNotFound, "Library not found")
				return
			}
			source, err = c.app.libraries.Get(r.Context(), rec.LibraryID)
			if err != nil {
				libError(w, http.StatusNotFound, "Library not found")
				return
			}
			if parent := core.ItemRef(p.Get("parent")); parent != "" {
				item, _, err := items.GetByRef(r.Context(), parent)
				if err != nil || !c.collectionContainsPluginItem(r.Context(), lib, item.Key) {
					libError(w, http.StatusNotFound, "Item not found")
					return
				}
				collectionID = 0
			}
		}
		rec, _ := items.GetKindByLibrary(ctx, source.ID)
		kindDTOs := func(page []core.KindItem) []kindItemDTO {
			if rec.Decl.MetadataOnly {
				for i := range page {
					page[i].Playable = false
				}
			}
			return c.kindDTOs(page, lib.ID)
		}
		policy, err := items.LibraryPolicy(r.Context(), source)
		if err != nil {
			libError(w, 400, "Invalid filter")
			return
		}
		var scopePolicy *libraryfilter.Filter
		if lib.Source == core.LibraryCollection {
			scopePolicy, err = items.CompilePolicy(ctx, source.ID, lib.Rules, lib.VisibilityDefault)
			if err != nil {
				libError(w, 400, "Invalid filter")
				return
			}
		}
		hidden := false
		if mode := p.Get("ruleVisibility"); mode != "" {
			var specs []core.LibraryExclusion
			if (mode != "hidden" && mode != "shown") || json.Unmarshal([]byte(p.Get("rules")), &specs) != nil {
				libError(w, 400, "Invalid filter")
				return
			}
			policy, err = items.PreviewPolicy(r.Context(), source, specs, p.Get("ruleFallback"))
			if err != nil {
				libError(w, 400, "Invalid filter")
				return
			}
			hidden = mode == "hidden"
		}
		if p.Get("includeUnlisted") != "1" && p.Get("ruleVisibility") == "" {
			policy, err = items.ApplyDiscoveryScope(ctx, source.ID, policy)
			if err != nil {
				libError(w, http.StatusInternalServerError, "Could not read catalogue visibility")
				return
			}
		}
		catalogueLoading, catalogueFailed := false, false
		if lib.Source == core.LibraryPlugin && p.Get("ruleVisibility") == "" && p.Get("cursor") == "" && c.app.pluginsRT != nil && c.app.pluginsRT.mgr != nil && lib.PluginID != "" {
			catalogueLoading, catalogueFailed = c.app.pluginsRT.mgr.PrepareLibraryCatalogues(r.Context(), lib)
		}
		facets := parseFacets(r)
		if q := strings.TrimSpace(p.Get("q")); q != "" {
			if p.Get("ruleVisibility") == "" {
				policy = policy.ForSearch()
			}
			page, err := items.Search(r.Context(), pluginitems.SearchQuery{
				Policy: policy, Hidden: hidden, LibraryID: source.ID, CollectionID: collectionID, ScopePolicy: scopePolicy, Query: q, Level: p.Get("level"), Facets: facets, Limit: limit,
				Sort: p.Get("sort"), Desc: p.Get("desc") == "1", Cursor: p.Get("cursor"),
			})
			if err != nil {
				libError(w, http.StatusInternalServerError, "Search failed")
				return
			}
			libJSON(w, http.StatusOK, map[string]any{
				"items": kindDTOs(page.Items), "total": page.Total, "nextCursor": page.NextCursor,
				"catalogueLoading": catalogueLoading, "catalogueFailed": catalogueFailed,
			})
			return
		}
		page, err := items.Browse(r.Context(), pluginitems.BrowseQuery{
			Policy: policy, Hidden: hidden,
			LibraryID:    source.ID,
			CollectionID: collectionID, ScopePolicy: scopePolicy,
			AnyLevel:  lib.Source == core.LibraryCollection && p.Get("level") == "",
			ParentRef: core.ItemRef(p.Get("parent")),
			Level:     p.Get("level"),
			Sort:      p.Get("sort"),
			Desc:      p.Get("desc") == "1",
			Facets:    facets,
			Cursor:    p.Get("cursor"),
			Limit:     limit,
		})
		if err != nil {
			libError(w, http.StatusBadRequest, "Could not browse this library")
			return
		}
		out := map[string]any{
			"items": kindDTOs(page.Items), "total": page.Total, "nextCursor": page.NextCursor,
			"catalogueLoading": catalogueLoading, "catalogueFailed": catalogueFailed,
		}
		if lib.Source == core.LibraryPlugin && p.Get("ruleVisibility") == "" && p.Get("parent") == "" && len(facets) > 0 && c.app.pluginsRT != nil && c.app.pluginsRT.kindCatalog != nil {
			if c.app.pluginsRT.kindCatalog.MaybeExpand(r.Context(), lib, frontend.ItemQuery{Filter: core.Filter{Facets: facets}}) {
				out["expanding"] = true
			}
		}
		libJSON(w, http.StatusOK, out)
		return
	}
	// Builtin/filter: TMDB titles through the catalogue, scoped.
	var reqFilter core.Filter
	if raw := p.Get("filter"); raw != "" {
		if err := json.Unmarshal([]byte(raw), &reqFilter); err != nil {
			libError(w, http.StatusBadRequest, "Invalid filter")
			return
		}
	}
	if q := strings.TrimSpace(p.Get("q")); q != "" {
		reqFilter.Query = q
	}
	offset, _ := strconv.Atoi(p.Get("offset"))
	sort := core.SortOrder(p.Get("sort"))
	page, err := c.browseTitles(r.Context(), lib, reqFilter, core.BrowseQuery{
		Sort: sort, Desc: p.Get("desc") != "0", Offset: offset, Limit: limit,
	})
	if err != nil {
		libError(w, http.StatusInternalServerError, "Could not browse this library")
		return
	}
	if page.Items == nil {
		page.Items = []core.Title{}
	}
	libJSON(w, http.StatusOK, map[string]any{"items": page.Items, "total": page.Total})
}

// collectionSourceDTO is one collection the New library picker can bind a
// library to: its public id, name, declared mediaType, and the registered
// content kinds actually present in it.
type collectionSourceDTO struct {
	ID         int64            `json:"id"`
	Name       string           `json:"name"`
	MediaType  string           `json:"mediaType"`
	MediaTypes []core.MediaType `json:"mediaTypes"`
	ItemCount  int              `json:"itemCount"`
	BuiltIn    bool             `json:"builtIn,omitempty"`
}

func (c *librariesConsole) validCollectionLibraryKind(ctx context.Context, collectionID int64, media core.MediaType) bool {
	if c.app.collections == nil {
		return libraries.SupportsCatalogueKind(media)
	}
	sp, err := c.app.collections.GetSpec(ctx, strconv.FormatInt(collectionID, 10))
	if err != nil || sp.OwnerUserID != 0 {
		return false
	}
	if libraries.SupportsCatalogueKind(media) && string(media) == sp.MediaType {
		return true
	}
	types, err := c.collectionMemberTypes(ctx, []int64{collectionID})
	return err == nil && slices.Contains(types[collectionID], media)
}

func (c *librariesConsole) collectionMemberTypes(ctx context.Context, specIDs []int64) (map[int64][]core.MediaType, error) {
	out := make(map[int64][]core.MediaType)
	if c.app.catalog != nil {
		var err error
		out, err = c.app.catalog.SharedCollectionMemberTypes(ctx, specIDs)
		if err != nil {
			return nil, err
		}
	}
	items := c.app.pluginItemsStore()
	if items == nil {
		return out, nil
	}
	kinds, err := items.CollectionKindLibraries(ctx, specIDs)
	if err != nil {
		return nil, err
	}
	listed, err := c.app.libraries.List(ctx)
	if err != nil {
		return nil, err
	}
	byID := make(map[core.LibraryID]core.MediaType)
	for _, library := range listed {
		if library.Source == core.LibraryPlugin {
			byID[library.ID] = library.ContentKind()
		}
	}
	for id, libraries := range kinds {
		for _, library := range libraries {
			if kind := byID[library]; kind != "" && !slices.Contains(out[id], kind) {
				out[id] = append(out[id], kind)
			}
		}
	}
	return out, nil
}

// handleCollectionSources lists the owner's collections for the "From a
// collection" step together with the registered content kinds supported by
// collection libraries.
func (c *librariesConsole) handleCollectionSources(w http.ResponseWriter, r *http.Request) {
	kinds := libraries.CatalogueKinds()
	if c.app.collections == nil {
		libJSON(w, http.StatusOK, map[string]any{"collections": []collectionSourceDTO{}, "kinds": kinds})
		return
	}
	specs, err := c.app.collections.ListSpecsLight(r.Context())
	if err != nil {
		libError(w, libErrStatus(err), "Could not list collections")
		return
	}
	var ids []int64
	for _, sp := range specs {
		if id, err := strconv.ParseInt(sp.ID, 10, 64); err == nil && id > 0 {
			ids = append(ids, id)
		}
	}
	memberTypes, err := c.collectionMemberTypes(r.Context(), ids)
	if err != nil {
		libError(w, libErrStatus(err), "Could not list collections")
		return
	}
	if listed, err := c.app.libraries.List(r.Context()); err == nil {
		for _, lib := range listed {
			if lib.Source == core.LibraryPlugin && c.app.isPluginLibraryActiveForCollections(r.Context(), lib) {
				kinds = append(kinds, libraries.CatalogueKind{Key: lib.ContentKind(), Label: lib.Name})
			}
		}
	}
	out := make([]collectionSourceDTO, 0, len(specs))
	for _, sp := range specs {
		id, err := strconv.ParseInt(sp.ID, 10, 64)
		if err != nil || id <= 0 || sp.OwnerUserID != 0 {
			// A built-in collection is addressed by slug and cannot back a
			// typed library; leave it out of the picker.
			continue
		}
		mediaTypes := make([]core.MediaType, 0)
		for _, kind := range kinds {
			if slices.Contains(memberTypes[id], kind.Key) || (libraries.SupportsCatalogueKind(kind.Key) && sp.MediaType == string(kind.Key)) {
				mediaTypes = append(mediaTypes, kind.Key)
			}
		}
		out = append(out, collectionSourceDTO{
			ID: id, Name: sp.Name, MediaType: sp.MediaType, MediaTypes: mediaTypes,
			ItemCount: sp.ItemCount, BuiltIn: sp.BuiltIn,
		})
	}
	libJSON(w, http.StatusOK, map[string]any{"collections": out, "kinds": kinds})
}

func (c *librariesConsole) handleFacets(w http.ResponseWriter, r *http.Request) {
	r = r.WithContext(store.WithCatalogueRead(r.Context()))
	lib, ok := c.library(w, r)
	if !ok {
		return
	}
	field := r.PathValue("field")
	p := r.URL.Query()
	limit, _ := strconv.Atoi(p.Get("limit"))
	if lib.Source == core.LibraryPlugin {
		items, _, err := c.services()
		if err != nil || items == nil {
			libError(w, http.StatusServiceUnavailable, "Plugin items are unavailable")
			return
		}
		q := p.Get("q")
		offset, _ := strconv.Atoi(p.Get("offset"))
		order := p.Get("order")
		includeDeclared := p.Get("declared") == "1" || strings.EqualFold(p.Get("declared"), "true")
		discovery, err := items.ApplyDiscoveryScope(r.Context(), lib.ID, nil)
		if err != nil {
			libError(w, http.StatusInternalServerError, "Could not read catalogue visibility")
			return
		}
		if discovery.HasPluginDiscoveryScope() && !includeDeclared && p.Get("includeUnlisted") != "1" {
			page, err := items.FacetCollections(r.Context(), pluginitems.FacetCollectionsQuery{
				LibraryID: lib.ID, Level: p.Get("level"), Policy: discovery,
				FieldKey: field, Query: q, Offset: offset, Limit: limit, Order: order,
			})
			if err != nil {
				libError(w, http.StatusInternalServerError, "Could not list filter values")
				return
			}
			values := make([]pluginitems.FacetCount, 0, len(page.Items))
			for _, b := range page.Items {
				values = append(values, pluginitems.FacetCount{Value: b.ID, Count: b.Count})
			}
			libJSON(w, http.StatusOK, map[string]any{"field": field, "values": values, "truncated": page.More, "more": page.More})
			return
		}
		if q != "" || offset > 0 || order != "" || includeDeclared {
			if limit <= 0 {
				limit = 40
			}
			page, err := items.FieldValues(r.Context(), pluginitems.FieldValuesQuery{
				LibraryID:       lib.ID,
				Level:           p.Get("level"),
				FieldKey:        field,
				Query:           q,
				Offset:          offset,
				Limit:           limit,
				Order:           order,
				IncludeDeclared: includeDeclared,
			})
			if err != nil {
				libError(w, http.StatusInternalServerError, "Could not list filter values")
				return
			}
			if page.Values == nil {
				page.Values = []pluginitems.FacetCount{}
			}
			libJSON(w, http.StatusOK, map[string]any{
				"field":     field,
				"values":    page.Values,
				"truncated": page.More,
				"more":      page.More,
			})
			return
		}
		if limit <= 0 {
			limit = 500 // the store's ceiling; the response says when a field has more
		}
		page, err := items.Facets(r.Context(), lib.ID, p.Get("level"), field, limit)
		if err != nil {
			libError(w, http.StatusInternalServerError, "Could not list filter values")
			return
		}
		if page.Values == nil {
			page.Values = []pluginitems.FacetCount{}
		}
		libJSON(w, http.StatusOK, map[string]any{"field": field, "values": page.Values, "truncated": page.Truncated})
		return
	}
	t := lib.MediaType
	values, err := c.app.collections.Facets(r.Context(), t, field)
	if err != nil {
		libError(w, http.StatusBadRequest, "Unknown filter")
		return
	}
	if values == nil {
		values = []core.FacetValue{}
	}
	libJSON(w, http.StatusOK, map[string]any{"field": field, "values": values})
}

func (c *librariesConsole) collectionContainsPluginItem(ctx context.Context, lib core.Library, key core.RatingKey) bool {
	if lib.Source != core.LibraryCollection {
		return false
	}
	members, err := c.app.pluginTitlesInLibrary(ctx, lib, []core.RatingKey{key}, true)
	return err == nil && members[key]
}

func (c *librariesConsole) itemRef(w http.ResponseWriter, r *http.Request, lib core.Library) (core.ItemRef, *pluginitems.Service, core.KindItem, core.LibraryID, bool) {
	if !lib.IsPluginBacked() {
		libError(w, http.StatusNotFound, "Only plugin libraries have plugin items")
		return "", nil, core.KindItem{}, 0, false
	}
	ref, err := core.ParseItemRef(r.PathValue("ref"))
	if err != nil {
		libError(w, http.StatusBadRequest, "Invalid item reference")
		return "", nil, core.KindItem{}, 0, false
	}
	items, _, err := c.services()
	if err != nil || items == nil {
		libError(w, http.StatusServiceUnavailable, "Plugin items are unavailable")
		return "", nil, core.KindItem{}, 0, false
	}
	item, libID, err := items.GetByRef(r.Context(), ref)
	if err != nil {
		libError(w, http.StatusNotFound, "Item not found")
		return "", nil, core.KindItem{}, 0, false
	} else if libID != lib.ID && !c.collectionContainsPluginItem(r.Context(), lib, item.Key) {
		libError(w, http.StatusNotFound, "Item not found")
		return "", nil, core.KindItem{}, 0, false
	}
	return ref, items, item, libID, true
}

func (c *librariesConsole) handleItem(w http.ResponseWriter, r *http.Request) {
	lib, ok := c.library(w, r)
	if !ok {
		return
	}
	ref, items, item, origin, ok := c.itemRef(w, r, lib)
	if !ok {
		return
	}
	ctx := r.Context()
	children, _ := items.Browse(ctx, pluginitems.BrowseQuery{
		LibraryID: origin,
		ParentRef: ref,
		Sort:      "index",
		Cursor:    r.URL.Query().Get("cursor"),
		Limit:     48,
	})
	rec, err := items.GetKind(ctx, lib.PluginID, lib.KindKey)
	metadataOnly := err == nil && rec.Decl.MetadataOnly
	matches := []pluginitems.MatchRecord{}
	if metadataOnly {
		item.Playable = false
		for i := range children.Items {
			children.Items[i].Playable = false
		}
	} else if stored, err := items.ListMatches(ctx, ref); err == nil && stored != nil {
		matches = stored
	}
	out := map[string]any{
		"item":     consoleKindItem(item, c.app.cfg.DerivedKey(admin.PluginArtworkProxyKey), lib.ID),
		"children": c.kindDTOs(children.Items, lib.ID),
		"matches":  matches,
	}
	if err == nil {
		out["kind"] = rec.Decl
	}
	if !metadataOnly && item.Unavailable == nil {
		if src, found, err := items.GetResolution(ctx, ref); err == nil && found {
			out["resolution"] = src
		}
	}
	libJSON(w, http.StatusOK, out)
}

func (c *librariesConsole) handleItemArtwork(w http.ResponseWriter, r *http.Request) {
	lib, ok := c.library(w, r)
	if !ok {
		return
	}
	_, _, item, origin, ok := c.itemRef(w, r, lib)
	if !ok {
		return
	}
	for _, art := range item.Art {
		if art.Role != r.PathValue("role") || art.BlobRef == "" {
			continue
		}
		data, ct, err := c.app.readPluginArtworkURL(r.Context(), origin, art.ProjectedPath())
		if err == nil {
			frontendadapter.SetSandboxHeaders(w.Header())
			w.Header().Set("Cache-Control", "private, no-store")
			w.Header().Set("Content-Type", ct)
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_, _ = w.Write(data)
			}
			return
		}
		break
	}
	http.NotFound(w, r)
}

func (c *librariesConsole) handleChapter(w http.ResponseWriter, r *http.Request) {
	lib, ok := c.library(w, r)
	if !ok {
		return
	}
	raw, err := strconv.ParseInt(r.PathValue("key"), 10, 64)
	key := core.RatingKey(raw)
	if err != nil || !key.IsPluginKey() {
		libError(w, http.StatusBadRequest, "Invalid item reference")
		return
	}
	if lib.Source != core.LibraryCollection || !lib.IsPluginBacked() || lib.CollectionID <= 0 {
		libError(w, http.StatusNotFound, "Item not found")
		return
	}
	items, _, err := c.services()
	if err != nil || items == nil {
		libError(w, http.StatusServiceUnavailable, "Plugin items are unavailable")
		return
	}
	ctx := r.Context()
	rec, err := items.GetKind(ctx, lib.PluginID, lib.KindKey)
	if err != nil {
		libError(w, http.StatusNotFound, "Library not found")
		return
	}
	source, err := c.app.libraries.Get(ctx, rec.LibraryID)
	if err != nil {
		libError(w, http.StatusNotFound, "Library not found")
		return
	}
	policy, err := items.LibraryPolicy(ctx, source)
	if err != nil {
		libError(w, http.StatusBadRequest, "Invalid filter")
		return
	}
	scopePolicy, err := items.CompilePolicy(ctx, source.ID, lib.Rules, lib.VisibilityDefault)
	if err != nil {
		libError(w, http.StatusBadRequest, "Invalid filter")
		return
	}
	item, err := items.CollectionPart(ctx, lib.CollectionID, source.ID, key, policy.ForSearch(), scopePolicy)
	if errors.Is(err, core.ErrNotFound) {
		libError(w, http.StatusNotFound, "Item not found")
		return
	}
	if err != nil {
		libError(w, http.StatusInternalServerError, "Plugin items are unavailable")
		return
	}
	libJSON(w, http.StatusOK, map[string]any{"item": consoleKindItem(item, c.app.cfg.DerivedKey(admin.PluginArtworkProxyKey), lib.ID), "kind": rec.Decl})
}

func (c *librariesConsole) handleMatchGet(w http.ResponseWriter, r *http.Request) {
	lib, ok := c.library(w, r)
	if !ok {
		return
	}
	ref, items, _, _, ok := c.itemRef(w, r, lib)
	if !ok {
		return
	}
	matches, err := items.ListMatches(r.Context(), ref)
	if err != nil {
		libError(w, http.StatusInternalServerError, "Could not list matches")
		return
	}
	if matches == nil {
		matches = []pluginitems.MatchRecord{}
	}
	libJSON(w, http.StatusOK, map[string]any{"matches": matches})
}

func (c *librariesConsole) handleMatchPin(w http.ResponseWriter, r *http.Request) {
	lib, ok := c.library(w, r)
	if !ok {
		return
	}
	ref, items, _, _, ok := c.itemRef(w, r, lib)
	if !ok {
		return
	}
	var body struct {
		CandidateRef string   `json:"candidateRef"`
		Reasons      []string `json:"reasons"`
	}
	if !decodeLibBody(w, r, &body) {
		return
	}
	if strings.TrimSpace(body.CandidateRef) == "" {
		libError(w, http.StatusBadRequest, "Pick a match first")
		return
	}
	if err := items.PinMatch(r.Context(), ref, body.CandidateRef, body.Reasons); err != nil {
		libError(w, http.StatusInternalServerError, "Could not save the match")
		return
	}
	c.handleMatchGet(w, r)
}

func (c *librariesConsole) handleMatchClear(w http.ResponseWriter, r *http.Request) {
	lib, ok := c.library(w, r)
	if !ok {
		return
	}
	ref, items, _, _, ok := c.itemRef(w, r, lib)
	if !ok {
		return
	}
	if err := items.ClearManualMatch(r.Context(), ref); err != nil {
		libError(w, http.StatusInternalServerError, "Could not clear the match")
		return
	}
	c.handleMatchGet(w, r)
}

var matchResolveAccept = []string{"range", "download", "container", "release", "file"}

func (c *librariesConsole) handleMatchRun(w http.ResponseWriter, r *http.Request) {
	lib, ok := c.library(w, r)
	if !ok {
		return
	}
	ref, items, _, _, ok := c.itemRef(w, r, lib)
	if !ok {
		return
	}
	if c.app.pluginsRT == nil || c.app.pluginsRT.mgr == nil {
		libError(w, http.StatusServiceUnavailable, "Matching needs the plugin")
		return
	}
	ctx := r.Context()
	item, _, err := items.GetByRef(ctx, ref)
	if err != nil {
		libError(w, http.StatusNotFound, "Item not found")
		return
	}
	if item.Unavailable != nil {
		msg := strings.TrimSpace(item.Unavailable.Detail)
		if msg == "" {
			msg = "This item is currently unavailable"
		}
		libError(w, http.StatusConflict, msg)
		return
	}
	pr, prErr := c.app.pluginsRT.mgr.Get(ctx, lib.PluginID)
	if prErr != nil || !pr.Enabled {
		libError(w, http.StatusServiceUnavailable, "Matching needs the plugin")
		return
	}
	hasResolver := pr.Manifest.HasCapability(plugins.CapKindResolver)
	hasMatcher := pr.Manifest.HasCapability(plugins.CapMatcher)
	if !hasResolver && !hasMatcher {
		libError(w, http.StatusBadGateway, "The plugin could not match this item")
		return
	}
	rec, recErr := items.GetKindByLibrary(ctx, lib.ID)
	if recErr == nil && rec.Decl.MetadataOnly {
		libError(w, http.StatusConflict, "This library contains metadata only.")
		return
	}
	threshold := pluginitems.DefaultMatchThreshold
	if recErr == nil && rec.Decl.Match.ThresholdDefault > 0 {
		threshold = rec.Decl.Match.ThresholdDefault
	}

	var sources []core.PlayableSource
	if hasResolver && recErr == nil && c.app.pluginsRT.kindResolver != nil {
		resolved, rerr := c.app.pluginsRT.kindResolver.ResolveForMatch(ctx, lib, rec, item, matchResolveAccept)
		if rerr != nil {
			switch {
			case errors.Is(rerr, core.ErrPreparing):
				w.Header().Set("Retry-After", strconv.Itoa(core.PreparingRetrySeconds(rerr, 5)))
				libError(w, http.StatusServiceUnavailable, "Matching is still preparing; try again shortly")
				return
			case errors.Is(rerr, core.ErrJobsBusy):
				w.Header().Set("Retry-After", strconv.Itoa(core.JobsBusyRetrySeconds(rerr, 5)))
				libError(w, http.StatusServiceUnavailable, "The plugin is busy preparing other items; try again shortly")
				return
			case errors.Is(rerr, core.ErrNotAvailable):
				// Resolver found no releases/sources right now.
			default:
				if !hasMatcher {
					libError(w, http.StatusBadGateway, "The plugin could not match this item")
					return
				}
			}
		} else {
			sources = resolved
		}
	}

	candidates := sourceCandidatesFromPlayable(sources)
	if hasMatcher {
		_, err := items.MatchItem(ctx, c.app.pluginsRT.mgr, lib.PluginID, lib.KindKey, item, candidates, nil, threshold)
		if err != nil {
			switch {
			case errors.Is(err, core.ErrPreparing):
				w.Header().Set("Retry-After", strconv.Itoa(core.PreparingRetrySeconds(err, 5)))
				libError(w, http.StatusServiceUnavailable, "Matching is still preparing; try again shortly")
				return
			case errors.Is(err, core.ErrJobsBusy):
				w.Header().Set("Retry-After", strconv.Itoa(core.JobsBusyRetrySeconds(err, 5)))
				libError(w, http.StatusServiceUnavailable, "The plugin is busy preparing other items; try again shortly")
				return
			}
			if len(sources) > 0 {
				scores := scoresFromResolvedSources(sources)
				if serr := items.SaveMatches(ctx, ref, lib.PluginID, scores, threshold); serr != nil {
					libError(w, http.StatusInternalServerError, "Could not save matches")
					return
				}
				c.handleMatchGet(w, r)
				return
			}
			libError(w, http.StatusBadGateway, "The plugin could not match this item")
			return
		}
	} else if len(sources) > 0 {
		scores := scoresFromResolvedSources(sources)
		if err := items.SaveMatches(ctx, ref, lib.PluginID, scores, threshold); err != nil {
			libError(w, http.StatusInternalServerError, "Could not save matches")
			return
		}
	}
	c.handleMatchGet(w, r)
}

func sourceCandidatesFromPlayable(sources []core.PlayableSource) []core.SourceCandidate {
	out := make([]core.SourceCandidate, 0, len(sources))
	for _, src := range sources {
		out = append(out, sourceCandidateFromPlayable(src))
	}
	return out
}

func sourceCandidateFromPlayable(src core.PlayableSource) core.SourceCandidate {
	var c core.SourceCandidate
	if src.Release != nil {
		if src.Release.Candidate != nil {
			c = *src.Release.Candidate
		}
		if c.InfoHash == "" {
			c.InfoHash = strings.TrimSpace(src.Release.InfoHash)
		}
		if c.Magnet == "" {
			c.Magnet = strings.TrimSpace(src.Release.Magnet)
		}
		if c.TorrentRef == "" {
			c.TorrentRef = strings.TrimSpace(src.Release.TorrentRef)
		}
		if c.NZBRef == "" {
			c.NZBRef = strings.TrimSpace(src.Release.NZBRef)
		}
		if c.TorrentURL == "" {
			c.TorrentURL = strings.TrimSpace(src.Release.TorrentURL)
		}
		if c.NZBURL == "" {
			c.NZBURL = strings.TrimSpace(src.Release.NZBURL)
		}
		if c.FileIndex == nil && src.Release.FileIndex != nil {
			idx := *src.Release.FileIndex
			c.FileIndex = &idx
		}
		if c.Title == "" {
			c.Title = firstNonEmptyMatchStr(src.Release.File, src.Release.FileHint, src.Label, src.ID)
		}
	} else {
		c.Title = firstNonEmptyMatchStr(src.Label, src.Path, src.URL, src.ID)
	}
	if c.Size <= 0 && src.Size > 0 {
		c.Size = src.Size
	}
	return c
}

func scoresFromResolvedSources(sources []core.PlayableSource) []core.KindMatchScore {
	scores := make([]core.KindMatchScore, 0, len(sources))
	for idx, src := range sources {
		cand := sourceCandidateFromPlayable(src)
		ref := candidateRefForPlayable(src, cand)
		if ref == "" {
			continue
		}
		score := 1.0 - 0.05*float64(idx)
		if score < 0.5 {
			score = 0.5
		}
		var reasons []string
		if label := firstNonEmptyMatchStr(src.Label, cand.Title, src.Pattern); label != "" {
			reasons = []string{label}
		}
		scores = append(scores, core.KindMatchScore{
			CandidateRef: ref,
			Score:        score,
			Reasons:      reasons,
		})
	}
	return scores
}

func candidateRefForPlayable(src core.PlayableSource, c core.SourceCandidate) string {
	switch {
	case c.InfoHash != "":
		return "infohash:" + strings.ToLower(c.InfoHash)
	case c.Magnet != "":
		return "magnet:" + c.Magnet
	case c.TorrentRef != "":
		return "torrentref:" + c.TorrentRef
	case c.NZBRef != "":
		return "nzbref:" + c.NZBRef
	case c.TorrentURL != "":
		return "torrent:" + c.TorrentURL
	case c.NZBURL != "":
		return "nzb:" + c.NZBURL
	case strings.TrimSpace(src.ID) != "":
		return strings.TrimSpace(src.ID)
	case c.Title != "":
		return c.Title
	default:
		return strings.TrimSpace(src.URL)
	}
}

func firstNonEmptyMatchStr(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func (c *librariesConsole) handleSync(w http.ResponseWriter, r *http.Request) {
	lib, ok := c.library(w, r)
	if !ok {
		return
	}
	if lib.Source != core.LibraryPlugin {
		if lib.ArrBacked() {
			c.app.requestArrSync(w, r, lib.Sources[0])
			return
		}
		if len(lib.Sources) == 1 && core.IsIPTVCatalogueSource(lib.Sources[0]) {
			c.app.requestIPTVSync(w, r, lib.Sources[0])
			return
		}
		if len(lib.Sources) > 0 && c.app.catalog != nil {
			var immediate []string
			for _, id := range lib.Sources {
				if core.IsFolderSource(id) {
					continue
				}
				if core.IsIPTVCatalogueSource(id) {
					if err := c.app.triggerIPTVSync(r.Context(), id); err != nil {
						libError(w, 502, err.Error())
						return
					}
					continue
				}
				if scheduledCatalogueSource(id) {
					if err := c.app.queueCatalogueSync(r.Context(), id); err != nil {
						libError(w, 500, "Could not schedule a refresh")
						return
					}
					continue
				}
				immediate = append(immediate, id)
				if _, err := c.app.db.ExecContext(r.Context(), `UPDATE libraries_catalogue_state SET refreshed=0 WHERE source_id=?`, id); err != nil {
					libError(w, 500, "Could not refresh source")
					return
				}
			}
			if len(immediate) == 0 {
				libJSON(w, http.StatusAccepted, map[string]bool{"running": true})
				return
			}
			if err := c.app.catalog.BrowseSourceLibrary(withForceCatalogueSync(r.Context()), immediate); err != nil {
				libError(w, 502, err.Error())
				return
			}
			libJSON(w, 200, map[string]int{"upserted": 0, "deleted": 0, "skipped": 0})
			return
		}
		libError(w, http.StatusConflict, "Only plugin libraries sync from a plugin")
		return
	}
	items, _, err := c.services()
	if err != nil || items == nil {
		libError(w, http.StatusServiceUnavailable, "Plugin items are unavailable")
		return
	}
	var body struct {
		Force        bool `json:"force"`
		FullWalk     bool `json:"fullWalk"`
		KeepExisting bool `json:"keepExisting"`
	}
	if r.Body != nil && r.ContentLength != 0 && !decodeLibBody(w, r, &body) {
		return
	}
	if body.KeepExisting {
		st, err := items.KeepExistingItems(r.Context(), lib.PluginID, lib.KindKey)
		if err != nil {
			libError(w, http.StatusInternalServerError, "Could not update sync state")
			return
		}
		libJSON(w, http.StatusOK, map[string]any{
			"kept":    true,
			"running": false,
			"sync":    st,
		})
		return
	}
	done, alreadyRunning := items.StartManualSync(lib.PluginID, lib.KindKey, pluginitems.SyncOptions{
		Force:    body.Force,
		FullWalk: body.FullWalk,
		Manual:   true,
	})
	if alreadyRunning {
		st, _ := items.SyncStateOf(r.Context(), lib.PluginID, lib.KindKey)
		libJSON(w, http.StatusAccepted, map[string]any{
			"started":        false,
			"alreadyRunning": true,
			"running":        true,
			"sync":           st,
		})
		return
	}
	// Wait briefly so fast syncs (and immediate delete-guard aborts) return
	// their final outcome directly while long syncs return 202 Accepted and
	// report live progress via sync state and plugin Activity jobs.
	wait := c.syncResponseWait
	if wait == 0 {
		wait = 250 * time.Millisecond
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case run := <-done:
		st, _ := items.SyncStateOf(r.Context(), lib.PluginID, lib.KindKey)
		if run.Err != nil {
			var dg *pluginitems.DeleteGuardError
			if errors.As(run.Err, &dg) {
				libJSON(w, http.StatusConflict, map[string]any{
					"error":       dg.PlainMessage(),
					"code":        "delete_guard",
					"deleteGuard": dg.State(),
					"sync":        st,
				})
				return
			}
			msg := strings.TrimSpace(run.Err.Error())
			if msg == "" {
				msg = "Sync failed"
			}
			libJSON(w, http.StatusBadGateway, map[string]any{
				"error": msg,
				"sync":  st,
			})
			return
		}
		libJSON(w, http.StatusOK, map[string]any{
			"upserted":  run.Result.Upserted,
			"deleted":   run.Result.Deleted,
			"skipped":   run.Result.Skipped,
			"protected": run.Result.Protected,
			"running":   false,
			"sync":      st,
		})
	case <-timer.C:
		st, _ := items.SyncStateOf(r.Context(), lib.PluginID, lib.KindKey)
		libJSON(w, http.StatusAccepted, map[string]any{
			"started": true,
			"running": true,
			"sync":    st,
		})
	case <-r.Context().Done():
		return
	}
}

// pluginTextToken is a plugin "$t:key" text reference inside a label.
var pluginTextToken = regexp.MustCompile(`\$t:[A-Za-z0-9_.\-]+`)

type pluginSyncJobTracker struct {
	mgr *plugins.Manager
}

func (t pluginSyncJobTracker) BeginSyncJob(pluginID, kindKey, routePath, label string, cancel context.CancelFunc) pluginitems.SyncJobHandle {
	if t.mgr == nil {
		return nil
	}
	if strings.Contains(label, "$t:") {
		if resolve := t.mgr.ResolveTextFunc(context.Background(), pluginID, ""); resolve != nil {
			label = pluginTextToken.ReplaceAllStringFunc(label, func(tok string) string {
				if text, ok := resolve(strings.TrimPrefix(tok, "$t:")); ok {
					return text
				}
				return tok
			})
		}
	}
	h := t.mgr.BeginHostJob(pluginID, "sync:"+kindKey, routePath, label, kindKey, cancel)
	if h == nil {
		return nil
	}
	return pluginSyncJobHandle{h: h}
}

func (t pluginSyncJobTracker) UpdateSyncJob(pluginID, kindKey, state, code, outcome, errMsg string) {
	if t.mgr == nil {
		return
	}
	t.mgr.UpdateHostJob(pluginID, "sync:"+kindKey, state, code, outcome, errMsg)
}

type pluginSyncJobHandle struct {
	h *plugins.HostJobHandle
}

func (j pluginSyncJobHandle) SetProgress(progress string) {
	j.h.SetProgress(progress)
}

func (j pluginSyncJobHandle) Finish(state, code, outcome, errMsg string, failure *plugins.RouteFailure) {
	j.h.Finish(state, code, outcome, errMsg, failure)
}

// --- per-library blob cache (spec §11 Cache row, §15.5) ---

func (c *librariesConsole) namespace(w http.ResponseWriter, r *http.Request, lib core.Library) (*blobcache.Namespace, bool) {
	if lib.Source != core.LibraryPlugin {
		libError(w, http.StatusNotFound, "Only plugin libraries have a file cache")
		return nil, false
	}
	items, blobs, err := c.services()
	if err != nil || blobs == nil {
		libError(w, http.StatusServiceUnavailable, "The file cache is unavailable")
		return nil, false
	}
	quota := blobcache.Quota{}
	if items != nil {
		if rec, err := items.GetKindByLibrary(r.Context(), lib.ID); err == nil {
			quota.MaxBytes = rec.Decl.Cache.MaxBytes
			if ttl, err := time.ParseDuration(rec.Decl.Cache.TTL); err == nil {
				quota.TTL = ttl
			}
		}
	}
	blobs.BindPluginLibrary(lib.PluginID, lib.Key)
	return blobs.Namespace(lib.Key, quota), true
}

func cacheDTO(lib core.Library, ns *blobcache.Namespace) map[string]any {
	used, blobs := ns.Stats()
	q := ns.Quota()
	return map[string]any{
		"libraryId": int64(lib.ID), "used": used, "blobs": blobs,
		"maxBytes": q.MaxBytes, "ttlSeconds": int64(q.TTL.Seconds()),
	}
}

func (c *librariesConsole) handleCacheGet(w http.ResponseWriter, r *http.Request) {
	lib, ok := c.library(w, r)
	if !ok {
		return
	}
	ns, ok := c.namespace(w, r, lib)
	if !ok {
		return
	}
	_, blobs, _ := c.services()
	out := cacheDTO(lib, ns)
	totalUsed, totalBlobs := blobs.TotalStats()
	out["sharedUsed"] = totalUsed
	out["sharedBlobs"] = totalBlobs
	out["sharedCap"] = blobs.EffectiveSharedCap()
	libJSON(w, http.StatusOK, out)
}

func (c *librariesConsole) handleCachePut(w http.ResponseWriter, r *http.Request) {
	lib, ok := c.library(w, r)
	if !ok {
		return
	}
	ns, ok := c.namespace(w, r, lib)
	if !ok {
		return
	}
	var body struct {
		MaxBytes   int64 `json:"maxBytes"`
		TTLSeconds int64 `json:"ttlSeconds"`
	}
	if !decodeLibBody(w, r, &body) {
		return
	}
	if body.MaxBytes < 0 || body.TTLSeconds < 0 {
		libError(w, http.StatusBadRequest, "Cache limits cannot be negative")
		return
	}
	if err := ns.SetOwnerQuota(blobcache.Quota{MaxBytes: body.MaxBytes, TTL: time.Duration(body.TTLSeconds) * time.Second}); err != nil {
		libError(w, http.StatusInternalServerError, "Could not save library retention settings")
		return
	}
	libJSON(w, http.StatusOK, cacheDTO(lib, ns))
}

func (c *librariesConsole) handleCacheSweep(w http.ResponseWriter, r *http.Request) {
	lib, ok := c.library(w, r)
	if !ok {
		return
	}
	ns, ok := c.namespace(w, r, lib)
	if !ok {
		return
	}
	ns.Sweep(0)
	libJSON(w, http.StatusOK, cacheDTO(lib, ns))
}

func (c *librariesConsole) handleCachePurge(w http.ResponseWriter, r *http.Request) {
	lib, ok := c.library(w, r)
	if !ok {
		return
	}
	ns, ok := c.namespace(w, r, lib)
	if !ok {
		return
	}
	ns.Purge()
	libJSON(w, http.StatusOK, cacheDTO(lib, ns))
}

// --- guided setup (spec §8): library-scoped view + plugin-scoped API ---

type setupStepDTO struct {
	plugins.SetupStep
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

func (c *librariesConsole) setupFor(ctx context.Context, pluginID, locale string) (map[string]any, error) {
	mgr := c.app.pluginsRT.mgr
	rec, err := mgr.Get(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	state, err := mgr.SetupState(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	byStep := map[string]plugins.SetupStepState{}
	for _, st := range state {
		byStep[st.Step] = st
	}
	// The setup view shows the plugin's own "$t:" text resolved, never the
	// raw keys.
	resolveText := func(v string) string {
		key, ok := strings.CutPrefix(strings.TrimSpace(v), "$t:")
		if !ok {
			return v
		}
		if got, ok := mgr.ResolveText(ctx, pluginID, key, locale); ok && strings.TrimSpace(got) != "" {
			return got
		}
		return key
	}
	steps := []setupStepDTO{}
	blockers := []string{}
	var intro, closing string
	if e := rec.Manifest.EffectiveEther(); e != nil && e.Contributes.Setup != nil {
		setup := e.Contributes.Setup
		intro, closing = resolveText(setup.Intro), resolveText(setup.Closing)
		for _, s := range setup.Steps {
			st := byStep[s.Key]
			status := st.Status
			if status == "" {
				status = plugins.SetupPending
			}
			s.Label, s.Hint = resolveText(s.Label), resolveText(s.Hint)
			s.Title, s.Body = resolveText(s.Title), strings.Join(strings.Fields(resolveText(s.Body)), " ")
			s.ActionLabel, s.LinkLabel = resolveText(s.ActionLabel), resolveText(s.LinkLabel)
			s.TestLabel, s.ContinueLabel, s.SkipLabel = resolveText(s.TestLabel), resolveText(s.ContinueLabel), resolveText(s.SkipLabel)
			if s.FieldHelp != nil {
				help := make(map[string]string, len(s.FieldHelp))
				for key, value := range s.FieldHelp {
					help[key] = resolveText(value)
				}
				s.FieldHelp = help
			}
			steps = append(steps, setupStepDTO{SetupStep: s, Status: status, Detail: st.Detail})
			if s.Required && !s.Optional && status != plugins.SetupOK && status != plugins.SetupSkipped {
				blockers = append(blockers, s.Key)
			}
		}
	}
	settings, schema, err := mgr.GetSettings(ctx, pluginID)
	if err != nil {
		return nil, err
	}
	presence := rec.Manifest.IntegrationSettingPresence(settings)
	locks := rec.Manifest.SetupSettingLocks()
	for key := range locks {
		delete(settings, key)
	}
	kinds := []plugins.MediaKindMeta{}
	libraries := []libraryDTO{}
	if e := rec.Manifest.EffectiveEther(); e != nil {
		kinds = append(kinds, e.Contributes.MediaKinds...)
	}
	if libs, err := c.app.libraries.List(ctx); err == nil {
		for _, lib := range libs {
			if lib.Source == core.LibraryPlugin && lib.PluginID == pluginID {
				libraries = append(libraries, c.decorate(ctx, lib))
			}
		}
	}
	if len(schema) > 0 {
		var doc any
		if json.Unmarshal(schema, &doc) == nil {
			doc = resolveSchemaText(doc, resolveText)
			if b, err := json.Marshal(doc); err == nil {
				schema = b
			}
		}
	}
	out := map[string]any{
		"pluginId": pluginID, "pluginName": rec.Name, "steps": steps,
		"blockers": blockers, "settings": settings, "schema": json.RawMessage(schema), "settingLocks": locks,
		"kinds": kinds, "libraries": libraries, "integrationSettingPresence": presence,
	}
	if intro != "" {
		out["intro"] = intro
	}
	if closing != "" {
		out["closing"] = closing
	}
	return out, nil
}

func (c *librariesConsole) writeSetup(w http.ResponseWriter, r *http.Request, lib core.Library) {
	if lib.Source != core.LibraryPlugin || c.app.pluginsRT == nil || c.app.pluginsRT.mgr == nil {
		libError(w, http.StatusNotFound, "This library has no plugin setup")
		return
	}
	out, err := c.setupFor(r.Context(), lib.PluginID, r.URL.Query().Get("locale"))
	if err != nil {
		libError(w, http.StatusNotFound, "Plugin not found")
		return
	}
	libJSON(w, http.StatusOK, out)
}

func (c *librariesConsole) setupHandler() http.Handler {
	mux := &route.Mux{}
	guard := func(w http.ResponseWriter) bool {
		if c.app.pluginsRT == nil || c.app.pluginsRT.mgr == nil {
			libError(w, http.StatusServiceUnavailable, "Plugins are unavailable")
			return false
		}
		return true
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if c.app.pluginsRT == nil || c.app.pluginsRT.mgr == nil {
			libJSON(w, http.StatusOK, map[string]any{"plugins": []any{}})
			return
		}
		recs, err := c.app.pluginsRT.mgr.List(r.Context())
		if err != nil {
			libError(w, http.StatusInternalServerError, "Could not list plugins")
			return
		}
		var libs []core.Library
		if c.app.libraries != nil {
			libs, _ = c.app.libraries.List(r.Context())
		}
		out := []map[string]any{}
		for _, rec := range recs {
			e := rec.Manifest.EffectiveEther()
			if e == nil || len(e.Contributes.MediaKinds) == 0 {
				continue
			}
			pluginLibs := []libraryDTO{}
			for _, lib := range libs {
				if lib.Source == core.LibraryPlugin && lib.PluginID == rec.ID {
					pluginLibs = append(pluginLibs, c.decorate(r.Context(), lib))
				}
			}
			out = append(out, map[string]any{
				"pluginId":   rec.ID,
				"pluginName": rec.Name,
				"summary":    rec.Manifest.Description,
				"kinds":      e.Contributes.MediaKinds,
				"libraries":  pluginLibs,
			})
		}
		libJSON(w, http.StatusOK, map[string]any{"plugins": out})
	})
	mux.HandleFunc("POST /{plugin}/ensure", func(w http.ResponseWriter, r *http.Request) {
		if !guard(w) {
			return
		}
		ctx := r.Context()
		pluginID := r.PathValue("plugin")
		rec, err := c.app.pluginsRT.mgr.Get(ctx, pluginID)
		if err != nil {
			libError(w, http.StatusNotFound, "Plugin not found")
			return
		}
		e := rec.Manifest.EffectiveEther()
		if e == nil || len(e.Contributes.MediaKinds) == 0 {
			libError(w, http.StatusBadRequest, "This plugin does not contribute a library kind")
			return
		}
		items, _, err := c.services()
		if err != nil {
			libError(w, http.StatusInternalServerError, "Plugin items are unavailable")
			return
		}
		selectedKind := r.URL.Query().Get("kind")
		if selectedKind != "" {
			found := false
			for _, decl := range e.Contributes.MediaKinds {
				if decl.Key == selectedKind && decl.HasLibrary() {
					found = true
				}
			}
			if !found {
				libError(w, http.StatusNotFound, "Library kind not found")
				return
			}
		}
		for _, decl := range e.Contributes.MediaKinds {
			if selectedKind != "" && decl.Key != selectedKind {
				continue
			}
			if !decl.HasLibrary() {
				continue
			}
			name := strings.TrimSpace(decl.Library.Name)
			if name == "" {
				name = strings.TrimSpace(decl.Label)
			}
			if name == "" {
				name = rec.Name
			}
			resolved := libraries.ResolveKindPresentations(consoleKindPresentationInput(decl), core.PresentationOverrides{})
			lib, err := c.app.libraries.RestorePluginLibrary(ctx, pluginID, decl.Key, libraries.PluginLibraryDecl{
				Name:    name,
				Present: resolved.Effective,
			})
			if err != nil {
				libError(w, libErrStatus(err), "Could not create plugin library")
				return
			}
			if _, err := items.UpsertKind(ctx, pluginID, lib.ID, decl, false); err != nil {
				libError(w, http.StatusBadRequest, "Could not initialize plugin library kind")
				return
			}
			c.app.publishPluginShelfAdmissionOnSync(context.WithoutCancel(ctx), lib.ID)
		}
		if c.app.pluginsRT.kindCatalog != nil {
			c.app.pluginsRT.kindCatalog.RefreshPlugin(ctx, rec)
		}
		c.app.publishLibrarySections()
		out, err := c.setupFor(ctx, pluginID, r.URL.Query().Get("locale"))
		if err != nil {
			libError(w, http.StatusNotFound, "Plugin not found")
			return
		}
		libJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("GET /{plugin}", func(w http.ResponseWriter, r *http.Request) {
		if !guard(w) {
			return
		}
		out, err := c.setupFor(r.Context(), r.PathValue("plugin"), r.URL.Query().Get("locale"))
		if err != nil {
			libError(w, http.StatusNotFound, "Plugin not found")
			return
		}
		libJSON(w, http.StatusOK, out)
	})
	mux.HandleFunc("PUT /{plugin}/settings", func(w http.ResponseWriter, r *http.Request) {
		if !guard(w) {
			return
		}
		var values map[string]any
		if !decodeLibBody(w, r, &values) {
			return
		}
		fieldErrors, err := c.app.pluginsRT.mgr.ConfigureSetupStep(r.Context(), r.PathValue("plugin"), r.URL.Query().Get("step"), values)
		if err != nil {
			libError(w, http.StatusBadRequest, "Could not save these settings")
			return
		}
		libJSON(w, http.StatusOK, map[string]any{"fieldErrors": fieldErrors})
	})
	mux.HandleFunc("POST /{plugin}/{step}/test", func(w http.ResponseWriter, r *http.Request) {
		if !guard(w) {
			return
		}
		res, err := c.app.pluginsRT.mgr.TestSetupStep(r.Context(), r.PathValue("plugin"), r.PathValue("step"))
		if err != nil {
			libError(w, http.StatusNotFound, "Setup step not found")
			return
		}
		libJSON(w, http.StatusOK, res)
	})
	mux.HandleFunc("POST /{plugin}/{step}/skip", func(w http.ResponseWriter, r *http.Request) {
		if !guard(w) {
			return
		}
		if err := c.app.pluginsRT.mgr.SkipSetupStep(r.Context(), r.PathValue("plugin"), r.PathValue("step")); err != nil {
			libError(w, http.StatusNotFound, "Setup step not found")
			return
		}
		libJSON(w, http.StatusOK, map[string]bool{"ok": true})
	})
	mux.HandleFunc("POST /{plugin}/{step}/action", func(w http.ResponseWriter, r *http.Request) {
		if !guard(w) {
			return
		}
		result, err := c.app.pluginsRT.mgr.RunSetupAction(r.Context(), r.PathValue("plugin"), r.PathValue("step"), r.URL.Query().Get("locale"))
		if err != nil {
			if result.Detail == "" {
				result.Detail = "The action did not work"
			}
			libError(w, http.StatusBadRequest, result.Detail)
			return
		}
		libJSON(w, http.StatusOK, result)
	})
	mux.HandleFunc("POST /{plugin}/{step}/pairing/complete", func(w http.ResponseWriter, r *http.Request) {
		if !guard(w) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		access, _ := admin.RequestAccess(r.Context())
		if !access.Owner {
			libError(w, http.StatusForbidden, "Owner required")
			return
		}
		var body struct {
			ViewerID int64 `json:"viewerId"`
		}
		if !decodeLibBody(w, r, &body) {
			return
		}
		if body.ViewerID <= 0 {
			libError(w, http.StatusBadRequest, "Choose a viewer")
			return
		}
		paired, err := c.app.pluginsRT.mgr.CompleteAdapterSetupPairing(r.Context(), r.PathValue("plugin"), r.PathValue("step"), body.ViewerID)
		if err != nil {
			libError(w, http.StatusBadRequest, "Could not check pairing")
			return
		}
		libJSON(w, http.StatusOK, map[string]bool{"paired": paired})
	})
	mux.HandleFunc("POST /{plugin}/{step}/pairing/start", func(w http.ResponseWriter, r *http.Request) {
		if !guard(w) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		session, err := c.app.pluginsRT.mgr.StartSetupPairing(r.Context(), r.PathValue("plugin"), r.PathValue("step"), r.URL.Query().Get("locale"))
		if err != nil {
			libError(w, http.StatusBadGateway, "Could not get a pairing code")
			return
		}
		libJSON(w, http.StatusOK, session)
	})
	mux.HandleFunc("POST /{plugin}/{step}/pairing/poll", func(w http.ResponseWriter, r *http.Request) {
		if !guard(w) {
			return
		}
		w.Header().Set("Cache-Control", "no-store")
		var body struct {
			Ticket string `json:"ticket"`
		}
		if !decodeLibBody(w, r, &body) {
			return
		}
		result, err := c.app.pluginsRT.mgr.PollSetupPairing(r.Context(), r.PathValue("plugin"), r.PathValue("step"), r.URL.Query().Get("locale"), body.Ticket)
		if err != nil {
			libError(w, http.StatusBadGateway, "Could not check pairing")
			return
		}
		libJSON(w, http.StatusOK, result)
	})
	return mux
}

// resolveSchemaText resolves "$t:" references in a plugin settings schema's
// human text (labels, hints, help, placeholders, option labels).
func resolveSchemaText(v any, resolve func(string) string) any {
	switch t := v.(type) {
	case map[string]any:
		for k, child := range t {
			switch k {
			case "label", "hint", "help", "placeholder", "title", "description":
				if str, ok := child.(string); ok {
					t[k] = resolve(str)
					continue
				}
			}
			t[k] = resolveSchemaText(child, resolve)
		}
		return t
	case []any:
		for i := range t {
			t[i] = resolveSchemaText(t[i], resolve)
		}
		return t
	default:
		return v
	}
}

// builtinToRestore identifies a deleted built-in for a plain, single-source
// create request. Customized requests follow the regular create path.
func (c *librariesConsole) builtinToRestore(ctx context.Context, sources []string) (core.MediaType, error) {
	if len(sources) != 1 {
		return "", nil
	}

	var mt core.MediaType
	switch sources[0] {
	case libraries.TMDBMoviesSource:
		mt = core.TypeMovie
	case libraries.TMDBShowsSource:
		mt = core.TypeShow
	default:
		return "", nil
	}
	if _, deleted, err := c.app.libraries.DeletedBuiltin(ctx, mt); err != nil || !deleted {
		return "", err
	}
	return mt, nil
}
