package core

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
	"time"
)

// PluginMediaTypePrefix prefixes plugin content-kind identifiers used in
// CollectionSpec.MediaType, CollectionSpec.ContentScope, and collection-backed
// library creation ("plugin:<plugin_id>:<kind_key>").
const PluginMediaTypePrefix = "plugin:"

// PluginMediaType formats a plugin content-kind identifier ("plugin:<plugin_id>:<kind_key>"),
// returning "" when either component is invalid.
func PluginMediaType(pluginID, kindKey string) MediaType {
	pluginID = strings.TrimSpace(pluginID)
	kindKey = strings.TrimSpace(kindKey)
	if pluginID == "" || kindKey == "" ||
		strings.ContainsAny(pluginID, ":/ \t\r\n") ||
		strings.ContainsAny(kindKey, ":/ \t\r\n") {
		return ""
	}
	return MediaType(PluginMediaTypePrefix + pluginID + ":" + kindKey)
}

// ParsePluginMediaType unpacks a "plugin:<plugin_id>:<kind_key>" identifier.
func ParsePluginMediaType(raw string) (pluginID, kindKey string, ok bool) {
	rest, hasPrefix := strings.CutPrefix(strings.TrimSpace(raw), PluginMediaTypePrefix)
	if !hasPrefix {
		return "", "", false
	}
	pluginID, kindKey, ok = strings.Cut(rest, ":")
	if !ok || pluginID == "" || kindKey == "" ||
		strings.ContainsAny(pluginID, ":/ \t\r\n") ||
		strings.ContainsAny(kindKey, ":/ \t\r\n") {
		return "", "", false
	}
	return pluginID, kindKey, true
}

// MatchesCollectionContentKind matches a movie, show or plugin kind selector.
func MatchesCollectionContentKind(scope string, key RatingKey, typ, kind MediaType) bool {
	switch scope {
	case string(TypeMovie), string(TypeShow):
		return !key.IsPluginKey() && string(typ) == scope
	default:
		pluginID, kindKey, ok := ParsePluginMediaType(scope)
		return ok && kind == PluginMediaType(pluginID, kindKey)
	}
}

// HasUnrestrictedRowContent reports whether a generated row keeps all of
// the content returned by its source.
func (s CollectionSpec) HasUnrestrictedRowContent() bool {
	return s.MediaType == "mixed" && (len(s.ContentScope) == 0 || slices.Contains(s.ContentScope, "all"))
}

// CollectionSpec is an owner-designed collection: candidates gathered from
// Sources, filtered by Rules, sorted and limited. A collection is content
// only; any Recommendations page can show it as a row.
type CollectionSpec struct {
	ID          string `json:"id,omitempty"` // server-assigned
	Name        string `json:"name"`
	SortTitle   string `json:"sortTitle,omitempty"`
	Description string `json:"description,omitempty"`
	WatchOrder  bool   `json:"watchOrder,omitempty"`
	MediaType   string `json:"mediaType"` // "movie" | "show" | "mixed" | "plugin:<plugin_id>:<kind_key>"
	// ContentScope selects a union of catalogue types, plugin kinds, or exact libraries.
	ContentScope []string           `json:"contentScope,omitempty"`
	Sources      []CollectionSource `json:"sources"`
	Match        string             `json:"match"` // "all" | "any"
	Rules        []CollectionRule   `json:"rules"`
	Exclude      []CollectionRule   `json:"exclude"`
	// ExcludeKeys are titles the owner removed from this collection by
	// hand. The build drops them after its sources and rules, so they stay
	// out of every rebuild until the owner restores them.
	ExcludeKeys []string `json:"excludeKeys,omitempty"`
	// Sort: popularity | rating | released | title | added | random | personal | source.
	RankedTop10 bool              `json:"rankedTop10,omitempty"`
	Sort        string            `json:"sort"`
	SortDesc    bool              `json:"sortDesc"`
	Limit       int               `json:"limit"`   // 0 = no limit
	Refresh     string            `json:"refresh"` // live | hourly | daily | weekly
	Rotate      *CollectionRotate `json:"rotate,omitempty"`
	Artwork     CollectionArtwork `json:"artwork"`
	// BrowseInApps shows the collection as a browsable collection in its
	// library's Collections view in every app. Rows are placed on
	// Recommendations pages, never here.
	BrowseInApps   bool   `json:"browseInApps"`
	PreviewOnFocus bool   `json:"previewOnFocus,omitempty"`
	LocalOnly      bool   `json:"localOnly,omitempty"`     // evaluate rules against the local catalogue only; no remote discovery
	ReleaseMode    string `json:"releaseMode,omitempty"`   // released (default), upcoming, or mixed
	LookaheadDays  int    `json:"lookaheadDays,omitempty"` // 1..366 when upcoming is enabled
	TemplateID     string `json:"templateId,omitempty"`
	// Server-maintained.
	UpdatedAt     *time.Time `json:"updatedAt,omitempty"`
	LastBuiltAt   *time.Time `json:"lastBuiltAt,omitempty"`
	ItemCount     int        `json:"itemCount"`
	Updates       string     `json:"updates,omitempty"` // "viewer" or "live" for generated collections
	RowPluginID   string     `json:"rowPluginId,omitempty"`
	RowPluginName string     `json:"rowPluginName,omitempty"`

	// Additive fields beyond the contract (read-only for clients).
	BuiltIn   bool     `json:"builtIn,omitempty"`   // supplied by Ether and protected from deletion
	RatingKey string   `json:"ratingKey,omitempty"` // the Plex ratingKey of the published collection
	Warnings  []string `json:"warnings,omitempty"`  // from the last build
	// OwnerUserID is set for private collections created by a Plex user
	// (core.Collections.CreateSmart); 0 = server-wide.
	OwnerUserID int64 `json:"ownerUserId,omitempty"`
	// Folder optionally groups collections in the console and anchors their
	// display order across frontends (for example, collections imported from a
	// Stremio catalogue add-on).
	Folder string `json:"folder,omitempty"`
	// SortOrder optionally orders collections within a folder or add-on import
	// (1-based; 0 preserves creation order).
	SortOrder int `json:"sortOrder,omitempty"`
	// AddonSync links a collection to the installed Stremio add-on catalogue it
	// was imported from so manifest sync can keep names, order and removal
	// status up to date without overwriting owner customizations.
	AddonSync *CollectionAddonSync `json:"addonSync,omitempty"`
}

// CollectionAddonSync records the add-on catalogue a collection tracks.
type CollectionAddonSync struct {
	AddonID     string `json:"addonId"`
	AddonName   string `json:"addonName,omitempty"`
	CatalogType string `json:"catalogType"`
	CatalogID   string `json:"catalogId"`
	CatalogKey  string `json:"catalogKey"`
	ManagedName string `json:"managedName,omitempty"`
	Removed     bool   `json:"removed,omitempty"`
}

// CollectionSource is one place candidates come from. Kind selects which
// other fields apply:
//
//	catalog                                   the whole browsable catalogue
//	tmdbList        List, MediaType           trending_day|trending_week|popular|top_rated|now_playing|upcoming|airing_today|on_the_air
//	tmdbCollection  ID, Label                 a TMDB franchise
//	tmdbDiscover    Params                    raw /discover parameters (names allowed for ids)
//	tmdbKeyword | tmdbCompany | tmdbNetwork | tmdbPerson   ID, Label (Role for people)
//	watchProvider   ID, Region, Label         what's streaming on a service
//	traktList | letterboxdList | mdblist      URL
//	anilistList                               URL (an AniList anime list; optionally one named list)
//	stevenlu                                  List: movies (default) or a score-filtered variant
//	plugin:<id>/<key>  Params, MaxItems       a plugin's or Stremio add-on's list (catalog)
//	titles          Keys                      hand-picked rating keys or plugin item refs
//
// When ID is 0 the Label is resolved to a TMDB id by name.
type CollectionSource struct {
	Kind      string            `json:"kind"`
	List      string            `json:"list,omitempty"`
	MediaType string            `json:"mediaType,omitempty"`
	ID        int64             `json:"id,omitempty"`
	Label     string            `json:"label,omitempty"`
	Params    map[string]string `json:"params,omitempty"`
	Region    string            `json:"region,omitempty"`
	URL       string            `json:"url,omitempty"`
	Keys      []string          `json:"keys,omitempty"`
	// Role narrows tmdbPerson credits: "cast", "director", "writer",
	// "crew" or "" (every credit). Additive to the contract.
	Role string `json:"role,omitempty"`
	// MaxItems caps how many items a plugin or add-on list source pulls per
	// refresh (1..2000). Additive to the contract.
	MaxItems int `json:"maxItems,omitempty"`
}

// CollectionRule is one condition. Value is typed by Field; Label and Labels
// are display text for ids.
type CollectionRule struct {
	Field  string          `json:"field"`
	Op     string          `json:"op"`
	Value  json.RawMessage `json:"value"`
	Label  string          `json:"label,omitempty"`
	Labels []string        `json:"labels,omitempty"`
}

// CollectionRotate shows a rotating subset of the members.
type CollectionRotate struct {
	Size  int    `json:"size"`
	Every string `json:"every"` // "daily" | "weekly"
}

// CollectionArtwork selects the poster Plex shows for the collection.
type CollectionArtwork struct {
	Mode   string `json:"mode"` // auto | collage | backdrop | tmdb | custom
	URL    string `json:"url,omitempty"`
	Accent string `json:"accent,omitempty"` // "#rrggbb"
}

// CollectionTemplate is a curated starting point in the Collection Studio.
type CollectionTemplate struct {
	ID          string         `json:"id"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Category    string         `json:"category"`
	Tags        []string       `json:"tags,omitempty"`
	Spec        CollectionSpec `json:"spec"`
}

// CollectionPreview is the result of evaluating an unsaved spec.
type CollectionPreview struct {
	MatchedTotal    int                        `json:"matchedTotal,omitempty"`
	Total           int                        `json:"total"`
	Items           []Title                    `json:"items"`
	Warnings        []string                   `json:"warnings"`
	TookMs          int64                      `json:"tookMs"`
	PopularityRange *CollectionPopularityRange `json:"popularityRange,omitempty"`
	// BuildItems is supplied only for a complete comparison with a saved build.
	BuildItems []Title `json:"-"`
}

// CollectionPopularityRange is the middle 80% of positive scores in the catalogue.
type CollectionPopularityRange struct {
	Low  float64 `json:"low"`
	High float64 `json:"high"`
}

// LookupResult is one TMDB entity (person, keyword, company, network,
// collection, watch provider) found by name for the collection builder.
type LookupResult struct {
	ID        int64  `json:"id"`
	Name      string `json:"name"`
	Subtitle  string `json:"subtitle,omitempty"`
	ImagePath string `json:"imagePath,omitempty"` // TMDB image path
}

// ParseCollectionLibraryScope recognizes an exact library selector.
func ParseCollectionLibraryScope(scope string) (LibraryID, bool) {
	raw, ok := strings.CutPrefix(scope, "library:")
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	return LibraryID(id), err == nil && id > 0 && strconv.FormatInt(id, 10) == raw
}

// ContainsLibrary reports whether a collection's declared scope includes a
// library in a console tab. Type-wide selections include custom and plugin
// libraries of that kind. Published tabs also check actual viewer-visible
// membership.
func (s CollectionSpec) ContainsLibrary(library Library) bool {
	libKind := string(library.ContentKind())
	exactToken := "library:" + strconv.FormatInt(int64(library.ID), 10)
	if len(s.ContentScope) == 0 {
		return s.MediaType == "" || s.MediaType == "mixed" || (libKind != "" && s.MediaType == libKind)
	}
	if slices.Contains(s.ContentScope, "all") ||
		slices.Contains(s.ContentScope, exactToken) ||
		(libKind != "" && slices.Contains(s.ContentScope, libKind)) {
		return true
	}
	if IsBuiltinLibrary(library.ID) {
		if !s.HasLibraryScope() {
			return false
		}
		return s.MediaType == "" || s.MediaType == "mixed" || s.MediaType == string(library.MediaType)
	}
	return false
}

// HasLibraryScope reports whether the spec requires exact library membership.
func (s CollectionSpec) HasLibraryScope() bool {
	return slices.ContainsFunc(s.ContentScope, func(scope string) bool {
		_, ok := ParseCollectionLibraryScope(scope)
		return ok
	})
}
