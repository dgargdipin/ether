package collections

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// Field, op, sort and source vocabularies.
const (
	MediaMovie = "movie"
	MediaShow  = "show"
	MediaMixed = "mixed"

	MatchAll = "all"
	MatchAny = "any"

	RefreshLive   = "live"
	RefreshHourly = "hourly"
	RefreshDaily  = "daily"
	RefreshWeekly = "weekly"
)

var (
	tmdbLists = map[string]bool{
		"trending_day": true, "trending_week": true, "popular": true, "top_rated": true,
		"now_playing": true, "upcoming": true, "airing_today": true, "on_the_air": true,
	}
	sortModes = map[string]bool{
		"popularity": true, "rating": true, "released": true, "title": true, "added": true,
		"random": true, "personal": true, "source": true, "latestEpisode": true, "latestSeasonPremiere": true,
	}
	artworkModes = map[string]bool{"auto": true, "collage": true, "backdrop": true, "tmdb": true, "custom": true}
	personRoles  = map[string]bool{"": true, "cast": true, "director": true, "writer": true, "crew": true}
)

// fieldClass groups rule fields by how they are evaluated.
type fieldClass int

const (
	classTags      fieldClass = iota + 1 // multi-valued names: genre, country, language, contentRating
	classRefs                            // TMDB entities by id or name: keyword, person, studio, network, collection, watchProvider
	classNumber                          // year, decade, rating, votes, popularity, runtime
	classDate                            // released, addedAt, latestEpisode, latestSeasonPremiere
	classBool                            // watched, inProgress (per user)
	classTitle                           // catalogue RatingKey or plugin ItemRef
	classTitleText                       // catalogue title search
)

var ruleFields = map[string]fieldClass{
	"title": classTitle, "titleText": classTitleText, "genre": classTags, "country": classTags, "language": classTags, "contentRating": classTags,
	"keyword": classRefs, "person": classRefs, "studio": classRefs, "network": classRefs,
	"collection": classRefs, "watchProvider": classRefs,
	"year": classNumber, "decade": classNumber, "rating": classNumber, "votes": classNumber,
	"popularity": classNumber, "runtime": classNumber,
	"released": classDate, "addedAt": classDate, "etherAdded": classDate, "displayAddedAt": classDate, "latestEpisode": classDate, "latestSeasonPremiere": classDate,
	"watched": classBool, "inProgress": classBool,
}

var classOps = map[fieldClass]map[string]bool{
	classTags:      {"is": true, "isNot": true, "in": true, "notIn": true},
	classTitleText: {"is": true},
	classTitle:     {"is": true, "isNot": true, "in": true, "notIn": true},
	classRefs:      {"is": true, "isNot": true, "in": true, "notIn": true},
	classNumber:    {"is": true, "isNot": true, "in": true, "notIn": true, "gte": true, "lte": true, "between": true},
	classDate:      {"gte": true, "lte": true, "between": true, "within": true},
	classBool:      {"is": true, "isNot": true},
}

// ValidationError lists the problems with a spec, keyed by field path
// ("name", "sources[1].url", "rules[0].value"). The admin API renders it
// as a 400 with per-field messages.
type ValidationError struct {
	Fields map[string]string
}

func (e *ValidationError) Error() string {
	keys := make([]string, 0, len(e.Fields))
	for k := range e.Fields {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+": "+e.Fields[k])
	}
	return "invalid collection: " + strings.Join(parts, "; ")
}

// InvalidFields exposes the field errors without importing this package.
func (e *ValidationError) InvalidFields() map[string]string { return e.Fields }

func (e *ValidationError) add(field, msg string) {
	if e.Fields == nil {
		e.Fields = map[string]string{}
	}
	if _, ok := e.Fields[field]; !ok {
		e.Fields[field] = msg
	}
}

var accentRe = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// Normalize fills defaults in place: an empty source list means the whole
// catalogue, empty match means "all", and so on. It never fails.
func Normalize(s *core.CollectionSpec) {
	// Normalize only the rule lists. Round-tripping the whole spec would
	// rewrite unrelated fields: zero-value targets marshal as an explicit
	// empty list, which means "nobody".
	for _, rules := range []*[]core.CollectionRule{&s.Rules, &s.Exclude} {
		if raw, err := json.Marshal(*rules); err == nil {
			if fixed, changed := core.NormalizeRuleDocument(raw); changed {
				var out []core.CollectionRule
				if json.Unmarshal(fixed, &out) == nil {
					*rules = out
				}
			}
		}
	}
	// The original Recently Added template explicitly described release/air
	// dates. Other saved addedAt rules were labeled Added to Ether.
	if s.TemplateID == "recently-added" && len(s.Rules) == 1 {
		r := &s.Rules[0]
		if r.Field == "addedAt" && r.Op == "within" && string(r.Value) == `"14d"` {
			s.Rules = slices.Clone(s.Rules)
			s.Rules[0].Field = "displayAddedAt"
		}
	}
	if canonical, ok := canonicalPluginMediaType(s.MediaType); ok {
		s.MediaType = canonical
	} else {
		s.MediaType = core.NormalizeRuleMediaType(s.MediaType)
	}
	s.Name = strings.TrimSpace(s.Name)
	s.Description = strings.TrimSpace(s.Description)
	s.Folder = strings.TrimSpace(s.Folder)
	if s.SortOrder < 0 {
		s.SortOrder = 0
	}
	if s.AddonSync != nil {
		s.AddonSync.AddonID = strings.TrimSpace(s.AddonSync.AddonID)
		s.AddonSync.AddonName = strings.TrimSpace(s.AddonSync.AddonName)
		s.AddonSync.CatalogType = strings.TrimSpace(s.AddonSync.CatalogType)
		s.AddonSync.CatalogID = strings.TrimSpace(s.AddonSync.CatalogID)
		s.AddonSync.CatalogKey = strings.TrimSpace(s.AddonSync.CatalogKey)
		s.AddonSync.ManagedName = strings.TrimSpace(s.AddonSync.ManagedName)
		if s.AddonSync.AddonID == "" || s.AddonSync.CatalogKey == "" {
			s.AddonSync = nil
		}
	}
	if s.MediaType == "" {
		s.MediaType = MediaMovie
	}
	if s.MediaType == "tv" || s.MediaType == "series" {
		s.MediaType = MediaShow
	}
	if len(s.ContentScope) > 0 {
		cleaned := make([]string, 0, len(s.ContentScope))
		for _, scope := range s.ContentScope {
			scope = strings.TrimSpace(scope)
			if canonical, ok := canonicalPluginMediaType(scope); ok {
				cleaned = append(cleaned, canonical)
			} else {
				cleaned = append(cleaned, scope)
			}
		}
		slices.Sort(cleaned)
		s.ContentScope = slices.Compact(cleaned)
		switch {
		case slices.Contains(s.ContentScope, "all"):
			s.ContentScope = []string{"all"}
			s.MediaType = MediaMixed
		case len(s.ContentScope) == 1 && (s.ContentScope[0] == MediaMovie || s.ContentScope[0] == MediaShow || isPluginMediaType(s.ContentScope[0])):
			s.MediaType = s.ContentScope[0]
		case !s.HasLibraryScope():
			s.MediaType = MediaMixed
		}
	}
	if len(s.Sources) == 0 {
		s.Sources = []core.CollectionSource{{Kind: "catalog"}}
	}
	for i := range s.Sources {
		src := &s.Sources[i]
		src.MediaType = core.NormalizeRuleMediaType(src.MediaType)
		src.URL = strings.TrimSpace(src.URL)
		src.List = strings.TrimSpace(src.List)
		src.Label = strings.TrimSpace(src.Label)
		src.Region = strings.ToUpper(strings.TrimSpace(src.Region))
		if src.MediaType == "tv" || src.MediaType == "series" {
			src.MediaType = MediaShow
		}
	}
	if s.Match == "" {
		s.Match = MatchAll
	}
	if s.Rules == nil {
		s.Rules = []core.CollectionRule{}
	}
	if s.Exclude == nil {
		s.Exclude = []core.CollectionRule{}
	}
	if s.Sort == "" {
		s.Sort = "popularity"
		s.SortDesc = true
	}
	if s.Refresh == "" {
		s.Refresh = RefreshDaily
	}
	if s.Artwork.Mode == "" {
		s.Artwork.Mode = "auto"
	}
	s.Artwork.Accent = strings.TrimSpace(s.Artwork.Accent)
	if s.Rotate != nil && s.Rotate.Size <= 0 {
		s.Rotate = nil
	}
	if s.Rotate != nil && s.Rotate.Every == "" {
		s.Rotate.Every = "daily"
	}
}

// Validate checks a normalized spec. It returns a *ValidationError.
func Validate(s *core.CollectionSpec) error { return validateWith(defaultKinds, s, nil) }

func validateWith(reg *KindRegistry, s *core.CollectionSpec, allowMissing map[string]bool) error {
	ve := &ValidationError{}
	if s.WatchOrder {
		validateWatchOrder(ve, s)
	}
	for _, scope := range s.ContentScope {
		if scope == "all" || scope == MediaMovie || scope == MediaShow || isPluginMediaType(scope) {
			continue
		}
		if _, ok := core.ParseCollectionLibraryScope(scope); !ok {
			ve.add("contentScope", "Choose a library or content type.")
		}
	}
	switch s.ReleaseMode {
	case "", "released":
	case "upcoming", "mixed":
		if s.LookaheadDays < 1 || s.LookaheadDays > 366 {
			ve.add("lookaheadDays", "must be between 1 and 366 days")
		}
		if s.LocalOnly || len(s.Sources) != 1 || s.Sources[0].Kind != "catalog" {
			ve.add("sources", "Upcoming collections require the whole catalogue source and TMDB discovery")
		}
	default:
		ve.add("releaseMode", "unknown release mode")
	}
	if s.LocalOnly {
		for _, src := range s.Sources {
			if src.Kind != "catalog" {
				ve.add("localOnly", "Local collections use only the catalogue source")
			}
		}
		for _, r := range append(append([]core.CollectionRule{}, s.Rules...), s.Exclude...) {
			if r.Field == "watchProvider" {
				ve.add("localOnly", "Streaming-provider rules require remote discovery")
			}
		}
	}
	if s.Name == "" {
		ve.add("name", "a name is required")
	} else if len(s.Name) > 120 {
		ve.add("name", "keep the name under 120 characters")
	}
	if len(s.Description) > 2000 {
		ve.add("description", "keep the description under 2000 characters")
	}
	if len(s.Folder) > 80 {
		ve.add("folder", "keep the folder name under 80 characters")
	}
	switch s.MediaType {
	case MediaMovie, MediaShow, MediaMixed:
	default:
		if !isPluginMediaType(s.MediaType) {
			ve.add("mediaType", `must be "movie", "show", "mixed" or a registered content kind`)
		}
	}
	if len(s.Sources) > 25 {
		ve.add("sources", "at most 25 sources")
	}
	for i, src := range s.Sources {
		if strings.HasPrefix(src.Kind, etherRowPrefix) && len(s.Sources) != 1 {
			ve.add("sources", "An Ether row fills this collection on its own")
		}
		if allowMissing[src.Kind] {
			continue
		}
		if !s.WatchOrder || src.Kind != "titles" {
			validateSourceIn(reg, ve, fmt.Sprintf("sources[%d]", i), src)
		}
	}
	if s.Match != MatchAll && s.Match != MatchAny {
		ve.add("match", `must be "all" or "any"`)
	}
	if len(s.Rules)+len(s.Exclude) > 50 {
		ve.add("rules", "at most 50 rules")
	}
	if len(s.ExcludeKeys) > maxExcludedKeys {
		ve.add("excludeKeys", fmt.Sprintf("at most %d removed titles", maxExcludedKeys))
	}
	for _, raw := range s.ExcludeKeys {
		if key, err := core.ParseRatingKey(raw); err != nil || !key.IsTitleKey() {
			ve.add("excludeKeys", "Removed titles must be catalogue titles")
			break
		}
	}
	for i, r := range s.Rules {
		if _, err := compileRule(r); err != nil {
			ve.add(fmt.Sprintf("rules[%d]", i), err.Error())
		}
	}
	for i, r := range s.Exclude {
		if _, err := compileRule(r); err != nil {
			ve.add(fmt.Sprintf("exclude[%d]", i), err.Error())
		}
	}
	if !sortModes[s.Sort] {
		ve.add("sort", "unknown sort "+strconv.Quote(s.Sort))
	}
	if s.Limit < 0 || s.Limit > maxMembers {
		ve.add("limit", fmt.Sprintf("must be between 0 (no limit) and %d", maxMembers))
	}
	switch s.Refresh {
	case RefreshLive, RefreshHourly, RefreshDaily, RefreshWeekly:
	default:
		ve.add("refresh", `must be "live", "hourly", "daily" or "weekly"`)
	}
	if s.Refresh == RefreshLive && hasRemoteListSource(*s) {
		ve.add("refresh", "Add-on list sources refresh in the background (hourly, daily or weekly)")
	}
	if s.Rotate != nil {
		if s.Rotate.Size > 500 {
			ve.add("rotate.size", "rotate at most 500 titles")
		}
		if s.Rotate.Every != "daily" && s.Rotate.Every != "weekly" {
			ve.add("rotate.every", `must be "daily" or "weekly"`)
		}
	}
	if !artworkModes[s.Artwork.Mode] {
		ve.add("artwork.mode", "unknown artwork mode "+strconv.Quote(s.Artwork.Mode))
	}
	if s.Artwork.Accent != "" && !accentRe.MatchString(s.Artwork.Accent) {
		ve.add("artwork.accent", `use a hex colour like "#e50914"`)
	}
	if s.Artwork.Mode == "custom" {
		if !validCustomArt(s.Artwork.URL) {
			ve.add("artwork.url", "use an http(s) image URL or a TMDB image path")
		}
	}
	if len(ve.Fields) > 0 {
		return ve
	}
	return nil
}

func validCustomArt(u string) bool {
	u = strings.TrimSpace(u)
	if u == "" {
		return false
	}
	if strings.HasPrefix(u, "https://") || strings.HasPrefix(u, "http://") {
		return len(u) < 2048
	}
	return ValidTMDBImagePath(u)
}

var tmdbPathRe = regexp.MustCompile(`^/[A-Za-z0-9_\-]{1,128}\.(jpg|jpeg|png|webp|svg)$`)

// ValidTMDBImagePath reports whether p looks like a TMDB image path
// ("/abc123.jpg"). It rejects traversal and anything that is not a single
// file name.
func ValidTMDBImagePath(p string) bool { return tmdbPathRe.MatchString(p) }

func validateSource(ve *ValidationError, path string, src core.CollectionSource) {
	validateSourceIn(defaultKinds, ve, path, src)
}

func validateSourceIn(reg *KindRegistry, ve *ValidationError, path string, src core.CollectionSource) {
	k, ok := reg.Lookup(src.Kind)
	if !ok {
		ve.add(path+".kind", "unknown source "+strconv.Quote(src.Kind))
		return
	}
	k.Validate(ve, path, src)
}

var (
	regionRe        = regexp.MustCompile(`^[A-Z]{2}$`)
	discoverParamRe = regexp.MustCompile(`^[a-z_]+(\.(gte|lte))?$`)
)

// cloneSpec deep-copies a spec through JSON (specs are small).
func cloneSpec(s core.CollectionSpec) core.CollectionSpec {
	b, err := json.Marshal(s)
	if err != nil {
		return s
	}
	var out core.CollectionSpec
	if err := json.Unmarshal(b, &out); err != nil {
		return s
	}
	return out
}
