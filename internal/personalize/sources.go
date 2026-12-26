package personalize

import (
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// Row sources that are not engine generators: rows the front ends build
// (Continue Watching on a library page, Recently Added, Live), owner
// collections, plugin shelves, and chart rows built only for a page.
const (
	SourceCollectionCards = "collection-cards"
	SourceNetworks        = "networks"
	SourceCollection      = core.RowSourceCollection // params: collection (public id)
	SourceShelf           = "shelf"                  // params: shelf (a plugin library's declared shelf key)
	SourceSurface         = "surface"                // params: surface ("<pluginID>:<surfaceID>"); a stub Vela draws
	// KindLibraryPlaylists is a library's own playlists: the items of its
	// playlist level (listen libraries).
	KindLibraryPlaylists   = "library-playlists"
	KindUpcoming           = "upcoming"
	KindLive               = "live"
	KindWatchlist          = "watchlist"
	KindRediscover         = "rediscover"
	KindNewlyAvail         = "newly-available"
	KindNewlyAvailMovies   = "newly-available-movies"
	KindNewlyAvailEpisodes = "newly-available-episodes"
	KindYearReview         = "year-in-review"
	KindPluginFacet        = "plugin-facet" // a plugin library's automatic facet candidates
)

// Source picker groups (core.RowSourceInfo.Group).
const (
	groupKeep            = "keep"
	groupTrending        = "trending"
	groupNew             = "new"
	groupForYou          = "foryou"
	groupTop             = "top"
	groupBrowse          = "browse"
	groupYourCollections = "collections"
	groupPlugins         = "plugins"
	groupLive            = "live"
)

var genreSearchKeywords = []string{
	"action", "animation", "anime", extend.T("Comedy").Source, "crime", "documentary", "drama", "family",
	"fantasy", "horror", "mystery", "romance", "science fiction", "sci-fi", "thriller", "western",
}

var (
	paramGenre  = core.RowParam{Key: "genre", Label: "Genre", Type: core.ParamFacetValue, Facet: "genre"}
	paramWindow = core.RowParam{Key: "window", Label: "Window", Type: core.ParamChoice, Default: "week",
		Choices: []core.ParamOption{{Value: "day", Label: "Today"}, {Value: "week", Label: "This week"}}}
	paramAiring = core.RowParam{Key: "window", Label: "Window", Type: core.ParamChoice, Default: "day",
		Choices: []core.ParamOption{{Value: "day", Label: "Today"}, {Value: "week", Label: "This week"}}}
	paramAvailability = core.RowParam{Key: "window", Label: extend.T("Became playable in the last").Source, Type: core.ParamChoice, Default: "2-months",
		Choices: []core.ParamOption{
			{Value: "2-weeks", Label: extend.T("2 weeks").Source},
			{Value: "1-month", Label: extend.T("1 month").Source},
			{Value: "2-months", Label: extend.T("2 months").Source},
			{Value: "3-months", Label: extend.T("3 months").Source},
		}}
)

func paramCount(def int) core.RowParam {
	return core.RowParam{Key: "count", Label: "How many rows", Type: core.ParamCount, Min: 1, Max: 3, Default: strconv.Itoa(def)}
}

// sourceTitles are the designer's plain names for engine kinds whose row
// titles are long or viewer-specific.
var sourceTitles = map[string]string{
	KindContinue:      extend.T("Continue Watching").Source,
	KindTop10:         "Top 10 for You",
	KindTop10Today:    "Top 10 Today",
	KindShowcase:      "Acclaimed in a Genre",
	KindBecause:       "Because You Watched",
	KindPerson:        "More from a Person",
	KindTrending:      "Trending",
	KindNewReleases:   extend.T("New & Noteworthy").Source,
	KindTopRated:      "Top Rated",
	KindAiringToday:   "Airing",
	KindRecentlyAdded: "Recently Added",
	KindPlaylists:     "Your Playlists",
	KindTasteCluster:  extend.T("Favourite Genres and Themes").Source,
	KindEra:           "Best of a Decade",
	KindWorld:         extend.T("Cinema in a Language").Source,
	KindTopGenre:      "Top Rated in a Genre",
	KindBridge:        "Where Two Favourites Meet",
	KindStudio:        "More from a Studio",
	KindNetwork:       "More from a Network",
	KindPopularServer: "Popular on This Server",
}

// sourceGroups place engine kinds in the picker.
var sourceGroups = map[string]string{
	KindContinue: groupKeep, KindUpNext: groupKeep, KindFavorites: groupKeep, KindTraktWatch: groupKeep, KindPlaylists: groupKeep,
	KindTrending: groupTrending, KindPopular: groupTrending, KindTop10Today: groupTrending, KindPopularServer: groupTrending,
	KindNewReleases: groupNew, KindRecentlyAdded: groupNew, KindAiringToday: groupNew, KindNewSeasons: groupNew,
	KindTopRated: groupTop, KindAcclaimed: groupTop, KindTopGenre: groupTop,
	KindShowcase: groupBrowse, KindPerson: groupBrowse, KindStudio: groupBrowse, KindNetwork: groupBrowse, KindEra: groupBrowse, KindWorld: groupBrowse, KindCountry: groupBrowse,
}

// chartKinds draw on TMDB charts and require chart support.
var chartKinds = map[string]bool{KindTrending: true, KindPopular: true, KindTopRated: true, KindNewReleases: true, KindUpcoming: true}

func builtinSources() []core.RowSourceInfo {
	var out []core.RowSourceInfo
	for _, k := range kinds {
		out = append(out, sourceForKind(kindByName[k.kind]))
	}
	for _, source := range rowtext.LiveHomeSources {
		out = append(out, core.RowSourceInfo{Kind: source.Kind, Title: source.Text.Source, Group: groupLive,
			HomeOnly: true, Needs: []string{core.CapLive}, Purpose: core.PurposeLive,
			Personal: source.Kind == core.LiveHomeFavourites || source.Kind == core.LiveHomeForYou})
	}
	extra := []core.RowSourceInfo{
		{Kind: KindPickedByEther, Title: extend.T("Picked by Ether").Source,
			Description: extend.T("Ether chooses a row here for each viewer").Source, Keywords: []string{"automatic", "recommendations", "personalized"}, Group: KindPickedByEther, Personal: true},
		{Kind: KindFeaturedBanner, Title: extend.T("Featured banner").Source,
			Description: extend.T("Featured titles above the rows on Vela Home.").Source,
			Keywords:    []string{"hero", "spotlight", "featured titles"},
			Group:       groupForYou, Personal: true, HomeOnly: true, Apps: []string{"vela"}},
		{Kind: KindUpcoming, Title: "Upcoming", Description: extend.T("Movies coming to cinemas or streaming in the next few months, if any match your filters.").Source, Keywords: []string{"coming soon", "future releases", "premieres"},
			Group: groupNew, Needs: []string{core.CapCharts, core.CapMovies}, Split: true, Params: []core.RowParam{paramGenre}},
		{Kind: KindLive, Title: "Live Now", Description: "What's on your Live TV channels right now.", Keywords: []string{"live tv", "on air", "broadcast"},
			Group: groupLive, HomeOnly: true, Needs: []string{core.CapLive}, Purpose: core.PurposeLive},
		{Kind: KindWatchlist, Title: "Watchlist", Description: "Titles on the viewer’s watchlist.", Keywords: []string{"watch later", "saved titles"},
			Group: groupKeep, Personal: true, Split: true,
			Params: []core.RowParam{{Key: core.WatchlistSplitParam, Label: "Split by availability", Type: core.ParamBool, Default: "false"}}},
		{Kind: KindNewlyAvailMovies, Title: extend.T("Newly available movies").Source, Description: extend.T("Movies that became playable on this server in the time you choose, newest first, if any are still available.").Source, Keywords: []string{"recent arrivals", "new to stream", "newly playable"},
			Group: groupNew, HomeOnly: true, Split: true, Params: []core.RowParam{paramAvailability}},
		{Kind: KindNewlyAvailEpisodes, Title: extend.T("Newly available episodes").Source, Description: extend.T("Episodes that became playable on this server in the time you choose, newest first, if any are still available.").Source, Keywords: []string{extend.T("Episode").Source, extend.T("New episodes").Source, extend.T("Follow").Source, "new to stream"},
			Group: groupNew, Split: true, Params: []core.RowParam{paramAvailability}},
		{Kind: KindRediscover, Title: "Rediscover", Description: "Favourites the viewer hasn't returned to in a long while.", Keywords: []string{"rewatch", "old favorites", "watch again"},
			Group: groupForYou, Personal: true, HomeOnly: true, Split: true},
		{Kind: KindYearReview, Title: "Year in Review", Description: "The viewer's year in titles.", Keywords: []string{"recap", "yearly highlights"},
			Group: groupForYou, Personal: true, HomeOnly: true, Split: true},
		{Kind: SourceCollection, Title: "Collection", Description: extend.T("A collection on this server.").Source, Keywords: []string{"curated list", "custom collection"},
			Group: groupYourCollections, Needs: []string{core.CapCatalogue}, Split: true,
			Params: []core.RowParam{{Key: "collection", Label: "Collection", Type: core.ParamRef, Required: true}}},
		{Kind: SourceNetworks, Title: extend.T("Networks").Source, Group: groupYourCollections,
			HomeOnly: true, Purpose: core.RowPurpose("collection"), Look: core.RowLook{Card: "square"}},
		{Kind: SourceCollectionCards, Title: "Collections", Description: "Show collections as clickable cards.", Keywords: []string{"collection posters", "collection grid"},
			Group: groupYourCollections, HomeOnly: true, Purpose: core.RowPurpose("collection"),
			Look: core.RowLook{Card: "poster"},
			Params: []core.RowParam{
				{Key: "collections", Label: "Collections", Type: core.ParamCollectionList, Max: core.MaxCollectionCards},
				{Key: "match", Label: "Collection name starts with", Type: core.ParamText, Max: 100},
			}},
		{Kind: SourceSurface, Title: "Plugin Row", Description: "A row a plugin draws in Vela (Sports Tonight). Only in Vela.", Keywords: []string{"plugin", "add-on"},
			Group: groupPlugins, HomeOnly: true, Apps: []string{"vela"},
			Params: []core.RowParam{{Key: "surface", Label: "Row", Type: core.ParamRef, Required: true}}},
		{Kind: SourceShelf, Title: "Plugin Shelf", Description: "A shelf this library's plugin declares.", Keywords: []string{"plugin", "add-on", "catalog"},
			Group: groupPlugins, Needs: []string{core.CapShelves}, Split: true,
			Params: []core.RowParam{{Key: "shelf", Label: "Shelf", Type: core.ParamRef, Required: true}}},
		{Kind: KindLibraryPlaylists, Title: "Playlists", Description: "The library's playlists.", Keywords: []string{"queues", "saved lists"},
			Group: groupKeep, Needs: []string{core.CapRole(core.RolePlaylist)}, Split: true,
			Look: core.RowLook{Card: "square"}},
		{Kind: core.RowSourceSeasonal, Title: extend.T("Seasonal").Source,
			Description: extend.T("Movies and shows for the current holiday.").Source,
			Keywords:    []string{"holiday", "season"}, Group: groupYourCollections, HomeOnly: true, Split: true},
	}
	for i := range extra {
		if slices.ContainsFunc(extra[i].Params, func(p core.RowParam) bool { return p.Facet == "genre" }) {
			extra[i].Keywords = append(extra[i].Keywords, genreSearchKeywords...)
		}
	}
	return append(out, extra...)
}

func sourceForKind(k kindInfo) core.RowSourceInfo {
	title := sourceTitles[k.kind]
	if title == "" {
		title = k.title
	}
	group := sourceGroups[k.kind]
	if group == "" {
		group = groupForYou
	}
	info := core.RowSourceInfo{
		Kind: k.kind, Title: title, Description: plainDescription(k.description), Keywords: k.keywords, Group: group,
		Personal: personalBadge(k.kind), Needs: kindNeeds(k), Split: true,
	}
	switch k.kind {
	case KindCountry:
		info.Params = []core.RowParam{countryRowParam()}
		info.Needs = []string{core.CapCatalogue}
	case KindWorld:
		info.Params = []core.RowParam{languageRowParam()}
	case KindTrending:
		info.Params = []core.RowParam{paramWindow, paramGenre}
	case KindPopular, KindTopRated, KindNewReleases:
		info.Params = []core.RowParam{paramGenre}
	case KindAiringToday:
		info.Params = []core.RowParam{paramAiring}
	case KindPlaylists:
		info.Split = false
	case KindContinue:
		info.Split = false
		info.Purpose = core.PurposeContinue
	case KindUpNext:
		info.Split = false
		info.Purpose = core.PurposeNextUp
	case KindTop10, KindTop10Today:
		on := true
		info.Look.Numbered = &on
	}
	if k.kind == KindShowcase || k.kind == KindTopGenre || k.kind == KindTasteCluster ||
		slices.ContainsFunc(info.Params, func(p core.RowParam) bool { return p.Facet == "genre" }) {
		info.Keywords = append(slices.Clone(info.Keywords), genreSearchKeywords...)
	}
	if k.dynamic && k.cap > 1 {
		info.Params = append(info.Params, paramCount(k.cap))
	}
	switch k.kind {
	case KindContinue:
		info.Needs = []string{core.CapProgress}
	case KindRecentlyAdded:
		info.Description = extend.T("For catalog titles, movies use their release date. Shows use the latest aired episode’s date, or the show’s first air date if no episode date is known.").Source
		info.Needs = []string{core.CapAdded}
	case KindAiringToday:
		info.Description = extend.T("Shows with an episode airing today or this week.").Source
	case KindNewSeasons:
		info.Description = extend.T("Shows you’re caught up on that have a recent season you haven’t started, if there are any.").Source
	case KindNewReleases:
		info.Description = extend.T("The newest movies and shows by release date, when enough recent titles match your filters.").Source
		// The newest released titles of any library, plugin libraries too.
		info.Needs = []string{core.CapReleased}
	}
	return info
}

// Scoped copy uses complete messages so translators can inflect the media nouns.
var sourceDescriptionsByMedia = map[string]map[core.MediaType]string{
	KindNewReleases: {
		core.TypeMovie: extend.T("The newest movies by release date, when enough recent titles match your filters.").Source,
		core.TypeShow:  extend.T("The newest shows by release date, when enough recent titles match your filters.").Source,
	},
	KindCountry: {
		core.TypeMovie: extend.T("Movies from the country or region you choose.").Source,
		core.TypeShow:  extend.T("Shows from the country or region you choose.").Source,
	},
}

func sourceDescriptionFor(source core.RowSourceInfo, media core.MediaType) string {
	if description := sourceDescriptionsByMedia[source.Kind][media]; description != "" {
		return description
	}
	return source.Description
}

// kindNeeds derives the library capabilities an engine kind draws on.
func kindNeeds(k kindInfo) []string {
	var needs []string
	if chartKinds[k.kind] || k.kind == KindTop10Today || k.kind == KindAiringToday {
		needs = append(needs, core.CapCharts)
	} else if k.source == core.RowSourceEngine && k.kind != KindPopularServer {
		needs = append(needs, core.CapTaste)
	}
	if k.kind == KindPopularServer {
		needs = append(needs, core.CapPopularity)
	}
	fits := kindFits(k)
	movies, shows := false, false
	for _, f := range fits {
		movies = movies || f == surfMovies
		shows = shows || f == surfShows
	}
	switch {
	case movies && !shows:
		needs = append(needs, core.CapMovies)
	case shows && !movies:
		needs = append(needs, core.CapEpisodes)
	}
	return needs
}

// plainDescription drops designer-internal wording from kind descriptions.
func plainDescription(s string) string {
	for _, cut := range []string{" Pin, schedule or hide this row with Home policies.", " Off by default; add it to a page to use it.", " Off by default: it is usually one or two titles. Add it to a page to use it."} {
		s = strings.ReplaceAll(s, cut, "")
	}
	return s
}

func pluginFacetHub(id string) bool {
	rest, ok := strings.CutPrefix(id, "plugin:")
	if !ok {
		return false
	}
	view, rest, ok := strings.Cut(rest, ":")
	if _, err := strconv.ParseUint(view, 10, 63); err != nil || view == "0" || !ok {
		return false
	}
	if tab, ok := strings.CutPrefix(rest, "tab:"); ok {
		_, rest, _ = strings.Cut(tab, ":")
	}
	field, value, ok := strings.Cut(strings.TrimPrefix(rest, "facet:"), ":")
	return strings.HasPrefix(rest, "facet:") && ok && field != "" && value != ""
}

// sourceOf names the page source a served row comes from: its source
// kind and the parameter that tells rows of that kind apart, when any
// (a collection's id, a shelf's key). Rows built for a page carry their
// row id instead (pageRowID).
func sourceOf(hubID, kind string) (source, param string) {
	switch {
	case strings.HasPrefix(hubID, "library.recent."):
		return KindRecentlyAdded, ""
	case strings.HasPrefix(kind, KindCollectionPrefix):
		return SourceCollection, strings.TrimPrefix(kind, KindCollectionPrefix)
	case strings.HasPrefix(hubID, "plugin:") && strings.Contains(hubID, ":shelf:"):
		return SourceShelf, hubID[strings.LastIndex(hubID, ":shelf:")+len(":shelf:"):]
	case strings.HasPrefix(hubID, "plugin:") && strings.Count(hubID, ":") >= 2:
		// A plugin library's automatic rows: plugin:<view>:<row>.
		rest := hubID[strings.Index(hubID[len("plugin:"):], ":")+len("plugin:")+1:]
		if tab, ok := strings.CutPrefix(rest, "tab:"); ok {
			// A rows tab's own rows: plugin:<view>:tab:<tab>:<row>.
			_, rest, _ = strings.Cut(tab, ":")
		}
		switch {
		case rest == "continue":
			return KindContinue, ""
		case rest == "playlists":
			return KindLibraryPlaylists, ""
		case rest == "added":
			return KindRecentlyAdded, ""
		case rest == "released":
			return KindNewReleases, ""
		case rest == "rating":
			return KindTopRated, ""
		default:
			return KindPluginFacet, ""
		}
	case core.IsLiveHomeSource(hubID):
		return hubID, ""
	case strings.HasPrefix(hubID, "livetv.") || hubID == "live":
		return KindLive, ""
	case strings.HasPrefix(hubID, "watchlist."):
		return KindWatchlist, ""
	case hubID == "availability.movies" || strings.HasPrefix(hubID, "availability.movies."):
		return KindNewlyAvailMovies, ""
	case hubID == "availability.episodes" || strings.HasPrefix(hubID, "availability.episodes."):
		return KindNewlyAvailEpisodes, ""
	case hubID == "discovery.rediscover" || strings.HasPrefix(hubID, "discovery.rediscover."):
		return KindRediscover, ""
	case strings.HasPrefix(hubID, "discovery.review."):
		return KindYearReview, ""
	}
	return kind, ""
}

// sourceInfo describes a page row source: a built-in, or a runtime source
// registered with the engine (a plugin list).
func (e *Engine) sourceInfo(kind string) (core.RowSourceInfo, bool) {
	return e.rowKindRegistry().Source(kind)
}

// SourceInfos lists every row source: the built-ins, then runtime sources.
func (e *Engine) SourceInfos() []core.RowSourceInfo { return e.rowKindRegistry().Sources() }

func isAvailabilityKind(kind string) bool {
	return kind == KindNewlyAvailMovies || kind == KindNewlyAvailEpisodes
}

func isAvailabilityHub(id string) bool {
	kind, _ := sourceOf(id, "")
	return isAvailabilityKind(kind)
}

// tvLibrarySource names discovery rows shared by Home and catalogue TV pages.
func tvLibrarySource(kind string) bool {
	return kind == KindWatchlist || kind == KindNewlyAvailEpisodes
}

// These rows already come from a producer outside the recommendation model.
func isPreparedHomeTitleSource(kind string) bool {
	return isAvailabilityKind(kind) || kind == KindRediscover || kind == KindYearReview
}
