// Named protocol scenarios are reference-client test recipes, not shared runtime dispatch.
package perfharness

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

// Budget classes. Every step belongs to one; budgets.go holds the numbers.
const (
	classStatic   = "static"   // identity, system info, capabilities
	classSignIn   = "signin"   // password sign-in through a protocol
	classHome     = "home"     // home screens, hubs, continue watching
	classBrowse   = "browse"   // library listings, section pages, catalogs
	classDetail   = "detail"   // one item, its seasons and episodes
	classSearch   = "search"   // search as you type
	classGuide    = "guide"    // live TV guide grid
	classConsole  = "console"  // owner console pages
	classPlayback = "playback" // playback setup (reported, not gated: needs providers)
)

// step is one request a client makes. Path and Body are templates: {name}
// is replaced from the session's variables; a step whose variables were not
// discovered is reported as skipped rather than guessed.
// searchRowsBound caps the combined candidate and page hydration reads for
// these search requests. A query can fill its bounded candidate window as
// more titles match, so compare against a ceiling independent of library size.
const searchRowsBound = 1500

// showCollectionsRowsBound caps the TV library's Collections tab. The
// fixture's one mixed collection holds only plugin clips, so the tab is
// empty; it once hydrated every clip and its artwork (5,113 + 5,113 rows on
// the small library, ten times that on the large) before the TV section
// discarded them. The tab reads its specs, their counts and the viewer, and
// must not grow with the plugin library or the collection.
const showCollectionsRowsBound = 1000

type Step struct {
	Name  string
	Class string
	// RowsBound, when set, is a hard bound on the rows the step reads,
	// whatever the library's size: a search reads at most its candidate
	// window, so its rows grow with the matches only until the window
	// fills. The gate checks the bound instead of comparing scales.
	RowsBound int
	// WritesBound overrides protocol allowances, including an explicit zero.
	WritesBound         *int64
	ColdHome            bool
	requiredSectionHubs int // exact complete shelf count, with the ordinary cache key
	// Export marks a step whose response is the whole library by design
	// (an IPTV app's VOD list): its work grows with what it renders, so
	// the gate compares work per response byte instead of per request.
	Stream time.Duration // observation window for an intentionally open response
	Export bool
	// ColdLineup runs the first Xtream download, which may have to build its snapshot.
	ColdLineup bool
	Method     string
	// ExpectedStatus asserts an exact status for an exact HTTP status when the scenario names one.
	ExpectedStatus int
	Path           string
	Body           string
	Discover       func(vars map[string]string, body []byte)
	Accept         func(body []byte) bool
	Headers        func(http.Header, map[string]string)
	registeredOnly bool
	sweepVariant   string
	sweepSkip      string
	OwnerOnly      bool // in the matrix, replay this step with the owner account

	// nonOwnerExpectedStatus overrides ExpectedStatus for a signed-in non-owner.
	nonOwnerExpectedStatus int
}

// client is one real client's request sequence against one protocol.
type Client struct {
	Name    string
	Surface string
	// Port offset from the base port (0 main, 1 Jellyfin, 2 Emby, 3 Silo),
	// or SharedPrefix on the main port when the runner shares one port.
	Port         int
	SharedPrefix string
	Prefix       string
	Headers      func(s *session) http.Header
	SignIn       *Step
	Steps        []Step
}

// session is one viewer driving one client.
type session struct {
	Viewer Viewer
	vars   map[string]string
}

var templateVar = regexp.MustCompile(`\{([a-zA-Z0-9_]+)\}`)

// expand fills a template; ok is false when a variable is missing.
func expand(tpl string, vars map[string]string) (string, string, bool) {
	missing := ""
	out := templateVar.ReplaceAllStringFunc(tpl, func(m string) string {
		name := m[1 : len(m)-1]
		v, ok := vars[name]
		if !ok || v == "" {
			if missing == "" {
				missing = name
			}
			return m
		}
		return v
	})
	return out, missing, missing == ""
}

// Infuse's exact field list (captured from Infuse 8 against Jellyfin).
const infuseFields = "DateCreated%2CEtag%2CGenres%2CMediaSources%2CAlternateMediaSources%2COverview%2CParentId%2CPath%2CProviderIds%2CSortName%2CRecursiveItemCount%2CChildCount"

// Clients is every replayed client, in report order.
func Clients() []Client {
	clients := []Client{plexClient("plex-appletv", "Plex for Apple TV", "tvOS", "Apple TV"), plexSecondDevice(), plexClient("plex-android", "Plex for Android (TV)", "Android", "BRAVIA 4K VH21"), plexClient("plex-web", "Plex Web", "Chrome", "Windows"), plexPlayback(),
		infuseJellyfin(), swiftfin(), embySDK(), infuseEmby(), moonfin(), siloAppleTV(), vela(), stremio(), console(), xtream(), mcpClient()}
	for n := range clients {
		addColdHomeSteps(&clients[n])
	}
	return clients
}

// Use the same request and discovery inputs as the reference clients.
func addColdHomeSteps(client *Client) {
	zeroWrites := int64(0)
	var matches func(Step) bool
	switch client.Name {
	case "plex-appletv":
		matches = func(step Step) bool {
			switch step.Name {
			case "/hubs/promoted", "/hubs", "/hubs/promoted bare", "plugin Home", "plugin Recommended", "plugin collection Recommended":
				return true
			}
			return false
		}
	case "console":
		matches = func(step Step) bool { return step.Name == "dashboard" }
	case "infuse-jellyfin", "emby-sdk":
		matches = func(step Step) bool { return step.Class == classHome }
	default:
		return
	}
	steps := make([]Step, 0, len(client.Steps))
	for _, step := range client.Steps {
		if matches(step) {
			cold := step
			cold.Name += " cold Home"
			cold.ColdHome = true
			cold.WritesBound = &zeroWrites
			cold.Discover = nil
			if client.Surface == "plex" {
				cold.Accept = func(body []byte) bool {
					var response struct {
						MediaContainer struct {
							Hubs []struct {
								ID   string `json:"hubIdentifier"`
								Size int    `json:"size"`
							} `json:"Hub"`
						}
					}
					if json.Unmarshal(body, &response) != nil {
						return false
					}
					if strings.HasPrefix(step.Name, "plugin ") {
						var added, genre, numericRange bool
						for _, hub := range response.MediaContainer.Hubs {
							if !strings.HasPrefix(hub.ID, "plugin:") || hub.Size <= 0 {
								continue
							}
							added = added || strings.HasSuffix(hub.ID, ":added")
							genre = genre || strings.Contains(hub.ID, ":facet:genre:")
							numericRange = numericRange || strings.Contains(hub.ID, ":facet:length:") && strings.Contains(hub.ID, "..")
						}
						if step.Name == "plugin collection Recommended" {
							// A collection view has no facet shelves: its
							// presentation drops the kind's facets.
							return added
						}
						return genre && numericRange
					}
					if step.Name == "/hubs" {
						for _, hub := range response.MediaContainer.Hubs {
							if strings.HasPrefix(hub.ID, "home.") && hub.ID != "home.continue" &&
								hub.ID != "home.upnext" && hub.ID != "home.playlists" {
								return true
							}
						}
						return false
					}
					return len(response.MediaContainer.Hubs) > 0
				}
			}
			steps = append(steps, cold)
		}
		steps = append(steps, step)
	}
	client.Steps = steps
}

func plexHeaders(product, platform, device string) func(*session) http.Header {
	return plexDeviceHeaders(product, platform, device, "")
}

// plexDeviceHeaders are plexHeaders for one more device of the same kind:
// suffix makes its client identifier distinct.
func plexDeviceHeaders(product, platform, device, suffix string) func(*session) http.Header {
	return func(s *session) http.Header {
		h := http.Header{}
		h.Set("Accept", "application/json")
		h.Set("X-Plex-Product", product)
		h.Set("X-Plex-Version", "8.40")
		h.Set("X-Plex-Platform", platform)
		h.Set("X-Plex-Platform-Version", "18.0")
		h.Set("X-Plex-Device", device)
		h.Set("X-Plex-Device-Name", "etherperf")
		h.Set("X-Plex-Client-Identifier", "etherperf-"+strings.ReplaceAll(strings.ToLower(product), " ", "-")+"-"+strconv.FormatInt(s.Viewer.ID, 10)+suffix)
		h.Set("X-Plex-Provides", "player,controller")
		// A server that trusts the replaying network (an unclaimed PMS
		// with allowedNetworks) is driven without a token.
		if s.Viewer.PlexToken != "" {
			h.Set("X-Plex-Token", s.Viewer.PlexToken)
		}
		return h
	}
}

// plexSecondDevice is a viewer's second Apple TV, first seen right after
// the first one opened Home: it must be served the viewer's cached Home, not
// a fresh build (a new client identifier is not a new Home).
func plexSecondDevice() Client {
	return Client{Name: "plex-appletv second device", Surface: "plex", Headers: plexDeviceHeaders("Plex for Apple TV", "tvOS", "Apple TV", "-second"), Steps: []Step{
		{Name: "/library/sections", Class: classBrowse, Path: "/library/sections", Discover: discoverPlexSections},
		{Name: "/hubs/promoted", Class: classHome, Path: "/hubs/promoted?contentDirectoryID={movieSection},{showSection}&pinnedContentDirectoryID={movieSection},{showSection}&includeMeta=1&excludeFields=summary&count=12&includeExternalMetadata=1&includeRecentChannels=1"},
		{Name: "/hubs", Class: classHome, Path: "/hubs?count=12&includeMeta=1&excludeFields=summary"},
		{Name: "/hubs/promoted bare", Class: classHome, Path: "/hubs/promoted?count=12"},
	}}
}

func plexClient(name, product, platform, device string) Client {
	page := "&includeCollections=1&includeAdvanced=1&includeMeta=1&excludeFields=summary&X-Plex-Container-Size=60"
	return Client{Name: name, Surface: "plex", Headers: plexHeaders(product, platform, device), Steps: append([]Step{
		{Name: "/identity", Class: classStatic, Path: "/identity"},
		{Name: "/", Class: classStatic, Path: "/"},
		{Name: "/library/sections", Class: classBrowse, Path: "/library/sections", Discover: discoverPlexSections},
		{Name: "/hubs/promoted", Class: classHome, Path: "/hubs/promoted?contentDirectoryID={movieSection},{showSection}&pinnedContentDirectoryID={movieSection},{showSection}&includeMeta=1&excludeFields=summary&count=12&includeExternalMetadata=1&includeRecentChannels=1"},
		// Apple TV and Android TV ask for Home one library at a time.
		{Name: "/hubs/promoted movies directory", Class: classHome, Path: "/hubs/promoted?contentDirectoryID={movieSection}&pinnedContentDirectoryID={movieSection},{showSection}&includeMeta=1&excludeFields=summary&count=12&includeExternalMetadata=1&includeRecentChannels=1"},
		{Name: "/hubs/promoted shows directory", Class: classHome, Path: "/hubs/promoted?contentDirectoryID={showSection}&pinnedContentDirectoryID={movieSection},{showSection}&includeMeta=1&excludeFields=summary&count=12&includeExternalMetadata=1&includeRecentChannels=1"},
		{Name: "/hubs/continueWatching", Class: classHome, Path: "/hubs/continueWatching?count=12&includeMeta=1&excludeFields=summary"},
		{Name: "/hubs", Class: classHome, Path: "/hubs?count=12&includeMeta=1&excludeFields=summary"},
		// The shape production logged for Apple TV and Plex Web's Home.
		{Name: "/hubs/promoted bare", Class: classHome, Path: "/hubs/promoted?count=12"},
		{Name: "/library/onDeck", Class: classHome, Path: "/library/onDeck"},
		{Name: "plugin Home", Class: classHome, Path: "/hubs/promoted?contentDirectoryID={pluginSection}&pinnedContentDirectoryID={pluginSection}&count=12"},
		{Name: "plugin Recommended", Class: classHome, Path: "/hubs/sections/{pluginSection}?count=12"},
		{Name: "plugin collection Recommended", Class: classHome, Path: "/hubs/sections/{pluginCollectionSection}?count=12"},
		{Name: "/hubs/sections/movies", Class: classHome, Path: plexMovieSectionHubs, Discover: discoverPlexHubMore},
		{Name: "/hubs/sections/shows", Class: classHome, Path: "/hubs/sections/{showSection}?count=12&includeMeta=1&excludeFields=summary"},
		{Name: "movies all titleSort p1", Class: classBrowse, Path: "/library/sections/{movieSection}/all?type=1&sort=titleSort&X-Plex-Container-Start=0" + page, Discover: combineDiscover(discoverPlexItem("movieKey", "movie"), discoverPlexItemBatch("movieBatch100", "movie", 100))},
		{Name: "movies all titleSort deep", Class: classBrowse, Path: "/library/sections/{movieSection}/all?type=1&sort=titleSort&X-Plex-Container-Start=6000" + page},
		{Name: "movies all addedAt", Class: classBrowse, Path: "/library/sections/{movieSection}/all?type=1&sort=addedAt:desc&X-Plex-Container-Start=0" + page, Discover: discoverPlexItemBatch("movieBatch100", "movie", 100)},
		{Name: "movies all rating", Class: classBrowse, Path: "/library/sections/{movieSection}/all?type=1&sort=rating:desc&X-Plex-Container-Start=0" + page, Discover: discoverPlexItemBatch("movieBatch100", "movie", 100)},
		{Name: "metadata batch 100", Class: classBrowse, Path: "/library/metadata/{movieBatch100}"},
		{Name: "metadata batch 100 excludeMedia", Class: classBrowse, Path: "/library/metadata/{movieBatch100}?excludeElements=Media,Role,Director,Writer,Producer,Country,Guid,Rating,Image,UltraBlurColors,Location,Similar,Field&excludeFields=summary,tagline"},
		{Name: "movies genre filter list", Class: classBrowse, Path: "/library/sections/{movieSection}/genre?type=1"},
		{Name: "movies jump bar", Class: classBrowse, Path: "/library/sections/{movieSection}/firstCharacter?type=1"},
		{Name: "shows all titleSort p1", Class: classBrowse, Path: "/library/sections/{showSection}/all?type=2&sort=titleSort&X-Plex-Container-Start=0" + page, Discover: discoverPlexItem("showKey", "show")},
		{Name: "shows allLeaves p1", Class: classBrowse, Path: "/library/sections/{showSection}/allLeaves?includeGuids=1&X-Plex-Container-Start=0&X-Plex-Container-Size=100", Discover: discoverPlexItem("episodeKey", "episode")},
		{Name: "shows allLeaves deep", Class: classBrowse, Path: "/library/sections/{showSection}/allLeaves?includeGuids=1&X-Plex-Container-Start=6000&X-Plex-Container-Size=100"},
		{Name: "shows all type=4 p1", Class: classBrowse, Path: "/library/sections/{showSection}/all?type=4&includeGuids=1&X-Plex-Container-Start=0&X-Plex-Container-Size=100"},
		{Name: "shows all type=3 p1", Class: classBrowse, Path: "/library/sections/{showSection}/all?type=3&includeGuids=1&X-Plex-Container-Start=0&X-Plex-Container-Size=100"},
		{Name: "shows allLeaves updatedAt", Class: classBrowse, Path: "/library/sections/{showSection}/allLeaves?includeGuids=1&sort=updatedAt:desc&X-Plex-Container-Start=0&X-Plex-Container-Size=100"},
		{Name: "shows all type=3 updatedAt", Class: classBrowse, Path: "/library/sections/{showSection}/all?type=3&includeGuids=1&sort=updatedAt:desc&X-Plex-Container-Start=0&X-Plex-Container-Size=100"},
		{Name: "movie detail", Class: classDetail, Path: "/library/metadata/{movieKey}?includeExtras=1&includeRelated=1&includeOnDeck=1&includeChapters=1&includeGuids=1&includeMarkers=1&includeConcerts=1&includePreferences=1&includeReviews=1&asyncAugmentMetadata=1"},
		{Name: "show detail", Class: classDetail, Path: "/library/metadata/{showKey}?includeExtras=1&includeRelated=1&includeOnDeck=1&includeChapters=1&includeGuids=1&asyncAugmentMetadata=1"},
		{Name: "show children", Class: classDetail, Path: "/library/metadata/{showKey}/children?excludeAllLeaves=1", Discover: discoverPlexItem("seasonKey", "season")},
		{Name: "season children", Class: classDetail, Path: "/library/metadata/{seasonKey}/children?excludeAllLeaves=1", Discover: discoverPlexItem("episodeKey", "episode")},
		{Name: "episode detail", Class: classDetail, Path: "/library/metadata/{episodeKey}?includeMarkers=1&includeChapters=1&includeExtras=1"},
		{Name: "movie postplay", Class: classDetail, Path: "/hubs/metadata/{movieKey}/postplay"},
		{Name: "episode postplay", Class: classDetail, Path: "/hubs/metadata/{episodeKey}/postplay"},
		{Name: "/hubs/search star", Class: classSearch, RowsBound: searchRowsBound, Path: "/hubs/search?query=star&limit=30&includeCollections=1&includeExternalMedia=1"},
		{Name: "/library/search star", Class: classSearch, Path: "/library/search?query=star&limit=30&searchTypes=movies%2Ctv&includeMetadata=1"},
		{Name: "/hubs/search the", Class: classSearch, Path: "/hubs/search?query=the&limit=30&includeCollections=1"},
		{Name: "/playlists", Class: classBrowse, Path: "/playlists?playlistType=video&includeCollections=1"},
		{Name: "/media/providers", Class: classStatic, Path: "/media/providers"},
		{Name: "/livetv/dvrs", Class: classGuide, Path: "/livetv/dvrs"},
		{Name: "live guide grid 3h", Class: classGuide, Path: "/tv.plex.providers.epg.xmltv:1/grid?type=1&beginsAt%3C={now3h}&endsAt%3E={now}"},
		{Name: "live hubs", Class: classGuide, Path: "/tv.plex.providers.epg.xmltv:1/hubs?count=12"},
	}, plexLibrarySteps(page)...)}
}

type plexSectionDirectory struct {
	Key   string `json:"key"`
	Type  string `json:"type"`
	Title string `json:"title"`
}

func readPlexSections(body []byte) ([]plexSectionDirectory, bool) {
	var c struct {
		MediaContainer *struct {
			Directory []plexSectionDirectory `json:"Directory"`
		} `json:"MediaContainer"`
	}
	if json.Unmarshal(body, &c) != nil || c.MediaContainer == nil {
		return nil, false
	}
	return c.MediaContainer.Directory, true
}

func discoverPlexSections(vars map[string]string, body []byte) {
	sections, ok := readPlexSections(body)
	if !ok {
		return
	}
	for _, d := range sections {
		switch d.Title {
		case "Field Clips":
			setOnce(vars, "pluginSection", d.Key)
			continue
		case "Field Clip Collection":
			setOnce(vars, "pluginCollectionSection", d.Key)
			continue
		}
		switch d.Type {
		case "movie":
			setOnce(vars, "movieSection", d.Key)
		case "show":
			setOnce(vars, "showSection", d.Key)
		}
	}
}

func discoverPlexItem(name, typ string) func(map[string]string, []byte) {
	return func(vars map[string]string, body []byte) {
		var c struct {
			MediaContainer struct {
				Metadata []struct {
					RatingKey string `json:"ratingKey"`
					Type      string `json:"type"`
				} `json:"Metadata"`
			} `json:"MediaContainer"`
		}
		if json.Unmarshal(body, &c) != nil {
			return
		}
		for _, m := range c.MediaContainer.Metadata {
			if m.Type == typ && m.RatingKey != "" {
				setOnce(vars, name, m.RatingKey)
				return
			}
		}
	}
}

func setOnce(vars map[string]string, k, v string) {
	if vars[k] == "" && v != "" {
		vars[k] = v
	}
}

func combineDiscover(fns ...func(map[string]string, []byte)) func(map[string]string, []byte) {
	return func(vars map[string]string, body []byte) {
		for _, fn := range fns {
			if fn != nil {
				fn(vars, body)
			}
		}
	}
}

func appendUniqueBatch(vars map[string]string, name string, values []string, limit int) {
	if limit <= 0 || len(values) == 0 {
		return
	}
	var cur []string
	seen := map[string]bool{}
	if existing := vars[name]; existing != "" {
		for _, p := range strings.Split(existing, ",") {
			if p != "" && !seen[p] {
				seen[p] = true
				cur = append(cur, p)
			}
		}
	}
	for _, v := range values {
		if len(cur) >= limit {
			break
		}
		if v != "" && !seen[v] {
			seen[v] = true
			cur = append(cur, v)
		}
	}
	if len(cur) > 0 {
		vars[name] = strings.Join(cur, ",")
	}
}

func discoverPlexItemBatch(name, typ string, limit int) func(map[string]string, []byte) {
	return func(vars map[string]string, body []byte) {
		var c struct {
			MediaContainer struct {
				Metadata []struct {
					RatingKey string `json:"ratingKey"`
					Type      string `json:"type"`
				} `json:"Metadata"`
			} `json:"MediaContainer"`
		}
		if json.Unmarshal(body, &c) != nil {
			return
		}
		keys := make([]string, 0, len(c.MediaContainer.Metadata))
		for _, m := range c.MediaContainer.Metadata {
			if (typ == "" || m.Type == typ) && m.RatingKey != "" {
				keys = append(keys, m.RatingKey)
			}
		}
		appendUniqueBatch(vars, name, keys, limit)
	}
}

func discoverMBItemBatch(name, typ string, limit int) func(map[string]string, []byte) {
	return func(vars map[string]string, body []byte) {
		var r struct {
			Items []struct {
				ID   string `json:"Id"`
				Type string `json:"Type"`
			} `json:"Items"`
		}
		if json.Unmarshal(body, &r) != nil {
			var list []struct {
				ID   string `json:"Id"`
				Type string `json:"Type"`
			}
			if json.Unmarshal(body, &list) != nil {
				return
			}
			r.Items = list
		}
		ids := make([]string, 0, len(r.Items))
		for _, it := range r.Items {
			if (typ == "" || it.Type == typ) && it.ID != "" {
				ids = append(ids, it.ID)
			}
		}
		appendUniqueBatch(vars, name, ids, limit)
	}
}

func mediaBrowserHeaders(app, version, device string, emby bool) func(*session) http.Header {
	return func(s *session) http.Header {
		h := http.Header{}
		h.Set("Accept", "application/json")
		h.Set("Content-Type", "application/json")
		deviceID := "etherperf-" + strings.ToLower(strings.ReplaceAll(app, " ", "-")) + "-" + strconv.FormatInt(s.Viewer.ID, 10)
		auth := `MediaBrowser Client="` + app + `", Device="` + device + `", DeviceId="` + deviceID + `", Version="` + version + `"`
		if tok := s.vars["token"]; tok != "" {
			auth += `, Token="` + tok + `"`
			if emby {
				h.Set("X-Emby-Token", tok)
			}
		}
		if emby {
			h.Set("X-Emby-Authorization", auth)
		} else {
			h.Set("Authorization", auth)
		}
		h.Set("User-Agent", app+"/"+version)
		return h
	}
}

func mediaBrowserSignIn() *Step {
	return &Step{Name: "AuthenticateByName", Class: classSignIn, Method: http.MethodPost, Path: "/Users/AuthenticateByName",
		Body: `{"Username":"{username}","Pw":"{password}"}`, Discover: func(vars map[string]string, body []byte) {
			var r struct {
				AccessToken string `json:"AccessToken"`
				User        struct {
					ID string `json:"Id"`
				} `json:"User"`
			}
			if json.Unmarshal(body, &r) == nil {
				vars["token"], vars["userId"] = r.AccessToken, r.User.ID
			}
		}}
}

// discoverViews records the movie, show and first personal library ids.
func discoverViews(vars map[string]string, body []byte) {
	var r struct {
		Items []struct {
			ID             string `json:"Id"`
			CollectionType string `json:"CollectionType"`
		} `json:"Items"`
	}
	if json.Unmarshal(body, &r) != nil {
		return
	}
	for _, it := range r.Items {
		// Personal libraries can carry a movies or tvshows collection type
		// too; the library views are the ones without the personal bit.
		n, err := ids.ParseGUID(ids.View, it.ID)
		if err == nil && ids.PersonalView(n) {
			setOnce(vars, "personalView", it.ID)
			continue
		}
		// Libraries beyond the builtins 1 and 2 are plugin (or filter)
		// libraries; record the first so a browse step covers it when one
		// is installed.
		// The Collections (boxsets) folder has its own steps.
		if err == nil && n > 2 && it.CollectionType != "boxsets" {
			setOnce(vars, "pluginView", it.ID)
		}
		switch it.CollectionType {
		case "movies":
			setOnce(vars, "moviesView", it.ID)
		case "tvshows":
			setOnce(vars, "showsView", it.ID)
		default:
			setOnce(vars, "personalView", it.ID)
		}
	}
}

func discoverMBItem(name, typ string) func(map[string]string, []byte) {
	return func(vars map[string]string, body []byte) {
		var r struct {
			Items []struct {
				ID   string `json:"Id"`
				Type string `json:"Type"`
			} `json:"Items"`
		}
		if json.Unmarshal(body, &r) != nil {
			var list []struct {
				ID   string `json:"Id"`
				Type string `json:"Type"`
			}
			if json.Unmarshal(body, &list) != nil {
				return
			}
			r.Items = list
		}
		for _, it := range r.Items {
			if typ == "" || it.Type == typ {
				setOnce(vars, name, it.ID)
				return
			}
		}
	}
}

func infuseJellyfin() Client {
	f := infuseFields
	return Client{Name: "infuse-jellyfin", Surface: "jellyfin", Port: 1, SharedPrefix: "/jellyfin", Headers: mediaBrowserHeaders("Infuse-Library", "8.1", "Apple TV", false), SignIn: mediaBrowserSignIn(), Steps: append([]Step{
		{Name: "/System/Info/Public", Class: classStatic, Path: "/System/Info/Public"},
		{Name: "/Users/{id}", Class: classStatic, Path: "/Users/{userId}?userId={userId}"},
		{Name: "/UserItems/Resume", Class: classHome, Path: "/UserItems/Resume?fields=" + f + "&limit=40&mediaTypes=Video&userId={userId}"},
		{Name: "/Shows/NextUp", Class: classHome, Path: "/Shows/NextUp?fields=" + f + "&limit=20&startIndex=0&userId={userId}"},
		{Name: "/UserViews", Class: classHome, Path: "/UserViews?includeExternalContent=false&userId={userId}", Discover: discoverViews},
		{Name: "/Items/Latest movies", Class: classHome, Path: "/Items/Latest?fields=" + f + "&limit=20&parentId={moviesView}&userId={userId}"},
		{Name: "/Items/Latest shows", Class: classHome, Path: "/Items/Latest?fields=" + f + "&limit=20&parentId={showsView}&userId={userId}"},
		{Name: "/UserViews/GroupingOptions", Class: classStatic, Path: "/UserViews/GroupingOptions?userId={userId}"},
		// Jellyfin lists virtual folders for the owner and denies other signed-in viewers.
		{Name: "/Library/VirtualFolders", Class: classStatic, Path: "/Library/VirtualFolders?userId={userId}", ExpectedStatus: http.StatusOK, nonOwnerExpectedStatus: http.StatusForbidden},
		{Name: "/DisplayPreferences/usersettings", Class: classStatic, Path: "/DisplayPreferences/usersettings?client=emby&userId={userId}"},
		{Name: "movies p1 SortName", Class: classBrowse, Path: "/Items?excludeLocationTypes=Virtual&fields=" + f + "&includeItemTypes=Movie&limit=50&parentId={moviesView}&recursive=true&sortBy=SortName&sortOrder=Ascending&startIndex=0&userId={userId}", Discover: combineDiscover(discoverMBItem("movieId", "Movie"), discoverMBItemBatch("movieIds100", "Movie", 100))},
		{Name: "movies deep SortName", Class: classBrowse, Path: "/Items?excludeLocationTypes=Virtual&fields=" + f + "&includeItemTypes=Movie&limit=50&parentId={moviesView}&recursive=true&sortBy=SortName&sortOrder=Ascending&startIndex=6000&userId={userId}"},
		{Name: "movies p1 DateCreated", Class: classBrowse, Path: "/Items?excludeLocationTypes=Virtual&fields=" + f + "&includeItemTypes=Movie&limit=50&parentId={moviesView}&recursive=true&sortBy=DateCreated%2CSortName&sortOrder=Descending&startIndex=0&userId={userId}"},
		{Name: "series p1 SortName", Class: classBrowse, Path: "/Items?excludeLocationTypes=Virtual&fields=" + f + "&includeItemTypes=Series&limit=50&parentId={showsView}&recursive=true&sortBy=SortName&sortOrder=Ascending&startIndex=0&userId={userId}", Discover: discoverMBItem("seriesId", "Series")},
		{Name: "episodes recursive MediaSources", Class: classBrowse, Path: "/Users/{userId}/Items?IncludeItemTypes=Episode&Recursive=true&Fields=MediaSources&Limit=400"},
		{Name: "personal library p1", Class: classBrowse, Path: "/Items?excludeLocationTypes=Virtual&fields=" + f + "&limit=50&parentId={personalView}&recursive=true&sortBy=SortName&sortOrder=Ascending&startIndex=0&userId={userId}"},
		{Name: "movie detail", Class: classDetail, Path: "/Items/{movieId}?fields=" + f + "&userId={userId}"},
		{Name: "movie LocalTrailers", Class: classDetail, Path: "/Items/{movieId}/LocalTrailers?fields=DateCreated%2CEtag%2CMediaSources%2CAlternateMediaSources%2CParentId%2CPath%2CSortName&userId={userId}"},
		{Name: "movie SpecialFeatures", Class: classDetail, Path: "/Items/{movieId}/SpecialFeatures?fields=DateCreated%2CEtag%2CMediaSources%2CAlternateMediaSources%2CParentId%2CPath%2CSortName&userId={userId}"},
		{Name: "movie MediaSegments", Class: classDetail, Path: "/MediaSegments/{movieId}?userId={userId}"},
		{Name: "series Seasons", Class: classDetail, Path: "/Shows/{seriesId}/Seasons?excludeLocationTypes=Virtual&fields=Genres%2CParentId&limit=200&startIndex=0&userId={userId}", Discover: discoverMBItem("seasonId", "Season")},
		{Name: "season Episodes", Class: classDetail, Path: "/Shows/{seriesId}/Episodes?excludeLocationTypes=Virtual&fields=Etag%2CMediaSources%2CAlternateMediaSources%2CGenres%2COverview%2CParentId%2CProviderIds&seasonId={seasonId}&userId={userId}", Discover: discoverMBItem("episodeId", "Episode")},
		{Name: "episode detail", Class: classDetail, Path: "/Items/{episodeId}?fields=" + f + "&userId={userId}"},
		{Name: "search items star", Class: classSearch, RowsBound: searchRowsBound, Path: "/Items?fields=" + f + "&includeItemTypes=Movie%2CSeries&limit=24&recursive=true&searchTerm=star&userId={userId}"},
		{Name: "search persons", Class: classSearch, Path: "/Persons?imageTypeLimit=1&limit=24&recursive=true&searchTerm=star&userId={userId}"},
		{Name: "movie PlaybackInfo", Class: classPlayback, Method: http.MethodPost, Path: "/Items/{movieId}/PlaybackInfo?userId={userId}", Body: `{}`},
	}, jellyfinLibrarySteps(f)...)}
}

func swiftfin() Client {
	return Client{Name: "swiftfin", Surface: "jellyfin", Port: 1, SharedPrefix: "/jellyfin", Headers: mediaBrowserHeaders("Swiftfin tvOS", "1.3", "Apple TV", false), SignIn: mediaBrowserSignIn(), Steps: []Step{
		{Name: "/Users/{id}/Views", Class: classHome, Path: "/Users/{userId}/Views", Discover: discoverViews},
		{Name: "/Users/{id}/Items/Resume", Class: classHome, Path: "/Users/{userId}/Items/Resume?enableUserData=true&fields=PrimaryImageAspectRatio%2COverview&limit=20&mediaTypes=Video"},
		{Name: "/Shows/NextUp", Class: classHome, Path: "/Shows/NextUp?enableUserData=true&fields=PrimaryImageAspectRatio%2COverview&limit=20&userId={userId}"},
		{Name: "/Users/{id}/Items/Latest", Class: classHome, Path: "/Users/{userId}/Items/Latest?enableUserData=true&fields=PrimaryImageAspectRatio%2COverview&limit=20&parentId={moviesView}"},
		{Name: "recently added (cross-library)", Class: classHome, Path: "/Items?userId={userId}&recursive=true&sortBy=DateCreated&sortOrder=Descending&includeItemTypes=Movie&includeItemTypes=Series&fields=MediaStreams,Genres,Studios&limit=20&enableUserData=true"},
		{Name: "movies p1", Class: classBrowse, Path: "/Users/{userId}/Items?enableUserData=true&fields=PrimaryImageAspectRatio%2COverview&includeItemTypes=Movie&limit=100&parentId={moviesView}&recursive=true&sortBy=SortName&sortOrder=Ascending&startIndex=0", Discover: discoverMBItem("movieId", "Movie")},
		{Name: "movie detail", Class: classDetail, Path: "/Users/{userId}/Items/{movieId}"},
	}}
}

func embySDK() Client {
	return Client{Name: "emby-sdk", Surface: "emby", Port: 2, SharedPrefix: "/emby", Headers: mediaBrowserHeaders("Emby Theater", "4.8", "etherperf", true), SignIn: mediaBrowserSignIn(), Steps: append([]Step{
		{Name: "/System/Info/Public", Class: classStatic, Path: "/System/Info/Public"},
		{Name: "/Users/{id}/Views", Class: classHome, Path: "/Users/{userId}/Views", Discover: discoverViews},
		{Name: "/Users/{id}/Items/Resume", Class: classHome, Path: "/Users/{userId}/Items/Resume?Limit=12&MediaTypes=Video&Fields=PrimaryImageAspectRatio"},
		{Name: "/Shows/NextUp", Class: classHome, Path: "/Shows/NextUp?UserId={userId}&Limit=12&Fields=PrimaryImageAspectRatio"},
		{Name: "/Users/{id}/Items/Latest", Class: classHome, Path: "/Users/{userId}/Items/Latest?ParentId={moviesView}&Limit=16&Fields=PrimaryImageAspectRatio"},
		{Name: "movies p1", Class: classBrowse, Path: "/Users/{userId}/Items?ParentId={moviesView}&Recursive=true&IncludeItemTypes=Movie&SortBy=SortName&SortOrder=Ascending&StartIndex=0&Limit=100&Fields=PrimaryImageAspectRatio%2CBasicSyncInfo%2CProductionYear", Discover: discoverMBItem("movieId", "Movie")},
		{Name: "movies deep", Class: classBrowse, Path: "/Users/{userId}/Items?ParentId={moviesView}&Recursive=true&IncludeItemTypes=Movie&SortBy=SortName&SortOrder=Ascending&StartIndex=6000&Limit=100&Fields=PrimaryImageAspectRatio%2CBasicSyncInfo%2CProductionYear"},
		{Name: "series p1", Class: classBrowse, Path: "/Users/{userId}/Items?ParentId={showsView}&Recursive=true&IncludeItemTypes=Series&SortBy=SortName&SortOrder=Ascending&StartIndex=0&Limit=100", Discover: discoverMBItem("seriesId", "Series")},
		{Name: "movie detail", Class: classDetail, Path: "/Users/{userId}/Items/{movieId}"},
		{Name: "series Seasons", Class: classDetail, Path: "/Shows/{seriesId}/Seasons?UserId={userId}", Discover: discoverMBItem("seasonId", "Season")},
		{Name: "season Episodes", Class: classDetail, Path: "/Shows/{seriesId}/Episodes?SeasonId={seasonId}&UserId={userId}"},
		{Name: "search", Class: classSearch, RowsBound: searchRowsBound, Path: "/Users/{userId}/Items?SearchTerm=star&Recursive=true&IncludeItemTypes=Movie%2CSeries&Limit=24"},
	}, embyLibrarySteps()...)}
}

// moonfin is the Jellyfin TV client that reported the played-episode listing
// (#405): its home screen asks for played episodes sorted by DatePlayed, a
// spotlight filtered on HasBackdrop, and CommunityRating/PremiereDate rows,
// and its Favorites screen asks one IsFavorite listing per IncludeItemTypes
// kind (Movie/Series/BoxSet fast; Episode from the favorites; Person and the
// music kinds empty). The played listing must follow the viewer's watch rows
// and the Episode favorites the viewer's favorite rows, never the library.
func moonfin() Client {
	f := "UserData,SeriesId"
	// Moonfin's Favorites screen asks one request per type (#405); the six
	// non-video kinds must answer empty or cheap, never walk the library.
	fav := "ProductionYear,ImageTags,BackdropImageTags,ParentBackdropItemId,OfficialRating,CommunityRating,CriticRating,RunTimeTicks,UserData,Status,MediaStreams,AlbumPrimaryImageTag,ProviderIds"
	return Client{Name: "moonfin", Surface: "jellyfin", Port: 1, SharedPrefix: "/jellyfin", Headers: mediaBrowserHeaders("Moonfin", "1.0", "Android TV", false), SignIn: mediaBrowserSignIn(), Steps: []Step{
		{Name: "/UserViews", Class: classHome, Path: "/UserViews?userId={userId}", Discover: discoverViews},
		{Name: "played episodes", Class: classHome, Path: "/Items?IncludeItemTypes=Episode&Filters=IsPlayed&Recursive=true&SortBy=DatePlayed&SortOrder=Descending&Limit=100&Fields=" + f + "&userId={userId}"},
		{Name: "favorites Movie", Class: classHome, Path: "/Items?userId={userId}&Recursive=true&Filters=IsFavorite&IncludeItemTypes=Movie&SortBy=SortName&SortOrder=Ascending&StartIndex=0&Limit=30&EnableTotalRecordCount=true&Fields=" + fav},
		{Name: "favorites Series", Class: classHome, Path: "/Items?userId={userId}&Recursive=true&Filters=IsFavorite&IncludeItemTypes=Series&SortBy=SortName&SortOrder=Ascending&StartIndex=0&Limit=30&EnableTotalRecordCount=true&Fields=" + fav},
		{Name: "favorites BoxSet", Class: classHome, Path: "/Items?userId={userId}&Recursive=true&Filters=IsFavorite&IncludeItemTypes=BoxSet&SortBy=SortName&SortOrder=Ascending&StartIndex=0&Limit=30&EnableTotalRecordCount=true&Fields=" + fav},
		{Name: "favorites Episode", Class: classHome, Path: "/Items?userId={userId}&Recursive=true&Filters=IsFavorite&IncludeItemTypes=Episode&SortBy=SortName&SortOrder=Ascending&StartIndex=0&Limit=30&EnableTotalRecordCount=true&Fields=" + fav},
		{Name: "favorites Person", Class: classHome, Path: "/Items?userId={userId}&Recursive=true&Filters=IsFavorite&IncludeItemTypes=Person&SortBy=SortName&SortOrder=Ascending&StartIndex=0&Limit=30&EnableTotalRecordCount=true&Fields=" + fav},
		{Name: "favorites MusicAlbum", Class: classHome, Path: "/Items?userId={userId}&Recursive=true&Filters=IsFavorite&IncludeItemTypes=MusicAlbum&SortBy=SortName&SortOrder=Ascending&StartIndex=0&Limit=30&EnableTotalRecordCount=true&Fields=" + fav},
		{Name: "favorites MusicArtist", Class: classHome, Path: "/Items?userId={userId}&Recursive=true&Filters=IsFavorite&IncludeItemTypes=MusicArtist&SortBy=SortName&SortOrder=Ascending&StartIndex=0&Limit=30&EnableTotalRecordCount=true&Fields=" + fav},
		{Name: "favorites MusicVideo", Class: classHome, Path: "/Items?userId={userId}&Recursive=true&Filters=IsFavorite&IncludeItemTypes=MusicVideo&SortBy=SortName&SortOrder=Ascending&StartIndex=0&Limit=30&EnableTotalRecordCount=true&Fields=" + fav},
		{Name: "favorites Audio", Class: classHome, Path: "/Items?userId={userId}&Recursive=true&Filters=IsFavorite&IncludeItemTypes=Audio&SortBy=SortName&SortOrder=Ascending&StartIndex=0&Limit=30&EnableTotalRecordCount=true&Fields=" + fav},
		{Name: "spotlight HasBackdrop", Class: classHome, Path: "/Items?SortBy=Random&Limit=10&HasBackdrop=true&Recursive=true&IncludeItemTypes=Movie%2CSeries&userId={userId}"},
		{Name: "top CommunityRating", Class: classBrowse, Path: "/Items?SortBy=CommunityRating&Limit=60&Recursive=true&IncludeItemTypes=Movie%2CSeries&Fields=BackdropImageTags&userId={userId}"},
		{Name: "recent PremiereDate", Class: classBrowse, Path: "/Items?SortBy=PremiereDate&Limit=16&Recursive=true&IncludeItemTypes=Movie%2CSeries&userId={userId}"},
	}}
}

func infuseEmby() Client {
	f := infuseFields
	return Client{Name: "infuse-emby", Surface: "emby", Port: 2, SharedPrefix: "/emby", Headers: mediaBrowserHeaders("Infuse-Library", "8.1", "Apple TV", true), SignIn: mediaBrowserSignIn(), Steps: []Step{
		{Name: "/Users/{id}/Views", Class: classHome, Path: "/Users/{userId}/Views", Discover: discoverViews},
		{Name: "/Users/{id}/Items/Resume", Class: classHome, Path: "/Users/{userId}/Items/Resume?fields=" + f + "&limit=40&mediaTypes=Video"},
		{Name: "movies p1 SortName", Class: classBrowse, Path: "/Users/{userId}/Items?excludeLocationTypes=Virtual&fields=" + f + "&includeItemTypes=Movie&limit=50&parentId={moviesView}&recursive=true&sortBy=SortName&sortOrder=Ascending&startIndex=0"},
	}}
}

func siloHeaders(s *session) http.Header {
	h := http.Header{}
	h.Set("Accept", "application/json")
	h.Set("Content-Type", "application/json")
	h.Set("X-Silo-Client", "silo-appletv")
	h.Set("X-Silo-Client-Version", "1.0")
	h.Set("X-Silo-Device-Id", "etherperf-silo-"+strconv.FormatInt(s.Viewer.ID, 10))
	h.Set("X-Silo-Device-Name", "etherperf")
	h.Set("X-Silo-Device-Platform", "tvos")
	// Silo apps send the chosen profile, which is the viewer.
	h.Set("X-Profile-Id", strconv.FormatInt(s.Viewer.ID, 10))
	if tok := s.vars["token"]; tok != "" {
		h.Set("Authorization", "Bearer "+tok)
	}
	return h
}

// discoverSiloContent takes the first title of kind ("movie", "series")
// from a Silo response: its content_id, whatever form the server issues.
// Every Silo detail, watch and state step needs one; a pattern for an older
// ID format matched nothing and the gate skipped them all.
func discoverSiloContent(name, kind string) func(map[string]string, []byte) {
	return func(vars map[string]string, body []byte) {
		var r any
		if json.Unmarshal(body, &r) != nil {
			return
		}
		var walk func(v any) bool
		walk = func(v any) bool {
			switch x := v.(type) {
			case map[string]any:
				if typ, _ := x["type"].(string); typ == kind {
					if id := jsonText(x["content_id"]); id != "" {
						setOnce(vars, name, id)
						return true
					}
				}
				// In key order: map order would pick a different title on
				// each run.
				for _, k := range slices.Sorted(maps.Keys(x)) {
					if walk(x[k]) {
						return true
					}
				}
			case []any:
				for _, c := range x {
					if walk(c) {
						return true
					}
				}
			}
			return false
		}
		walk(r)
	}
}

func discoverRegexp(name string, re *regexp.Regexp) func(map[string]string, []byte) {
	return func(vars map[string]string, body []byte) {
		if m := re.FindSubmatch(body); m != nil {
			setOnce(vars, name, string(m[1]))
		}
	}
}

func discoverSiloLibraries(vars map[string]string, body []byte) {
	var r any
	if json.Unmarshal(body, &r) != nil {
		return
	}
	var walk func(v any)
	walk = func(v any) {
		switch x := v.(type) {
		case map[string]any:
			id, _ := x["id"]
			typ, _ := x["type"].(string)
			if id != nil {
				idText := jsonText(id)
				switch typ {
				case "movie", "movies":
					setOnce(vars, "movieLibrary", idText)
				case "series", "show", "shows", "tv":
					setOnce(vars, "seriesLibrary", idText)
				}
			}
			for _, c := range x {
				walk(c)
			}
		case []any:
			for _, c := range x {
				walk(c)
			}
		}
	}
	walk(r)
}

func jsonText(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		return strconv.FormatInt(int64(x), 10)
	}
	return ""
}

func siloAppleTV() Client {
	img := "backdrop_width=2688&image_size=medium&logo_width=1760"
	return Client{Name: "silo-appletv", Surface: "silo", Port: 3, SharedPrefix: "/silo", Headers: siloHeaders,
		SignIn: &Step{Name: "auth/login", Class: classSignIn, Method: http.MethodPost, Path: "/api/v2/auth/login", Body: `{"username":"{username}","password":"{password}"}`,
			Discover: func(vars map[string]string, body []byte) {
				var r struct {
					AccessToken string `json:"access_token"`
				}
				if json.Unmarshal(body, &r) == nil {
					vars["token"] = r.AccessToken
				}
			}},
		Steps: append([]Step{
			{Name: "system/info", Class: classStatic, Path: "/api/v2/system/info"},
			{Name: "account/me", Class: classStatic, Path: "/api/v2/account/me"},
			{Name: "profiles", Class: classStatic, Path: "/api/v2/profiles"},
			{Name: "user/libraries", Class: classHome, Path: "/api/v2/user/libraries", Discover: discoverSiloLibraries},
			{Name: "recommendations/discover", Class: classHome, Path: "/api/v2/recommendations/discover?" + img},
			{Name: "home/sections", Class: classHome, Path: "/api/v2/home/sections?" + img + "&item_limit=20", Discover: discoverSiloContent("movieId", "movie")},
			{Name: "library movies sections", Class: classHome, Path: "/api/v2/library/{movieLibrary}/sections?" + img + "&item_limit=20"},
			{Name: "library series sections", Class: classHome, Path: "/api/v2/library/{seriesLibrary}/sections?" + img + "&item_limit=20"},
			{Name: "catalog movies title", Class: classBrowse, Path: siloMovieTitleCatalog, Discover: combineDiscover(discoverSiloContent("movieId", "movie"), discoverSiloWatchlistMovie)},
			{Name: "catalog series title", Class: classBrowse, Path: "/api/v2/catalog?backdrop_width=2688&library_id={seriesLibrary}&limit=100&match=all&poster_width=520&sort=title&source=query&type=series", Discover: discoverSiloContent("seriesId", "series")},
			{Name: "catalog item movie", Class: classDetail, Path: "/api/v2/catalog/items/{movieId}?backdrop_width=2688&logo_width=1760&photo_width=400&poster_width=920"},
			{Name: "watch movie", Class: classDetail, Path: "/api/v2/watch/{movieId}"},
			{Name: "similar movie", Class: classDetail, Path: "/api/v2/recommendations/similar/{movieId}?backdrop_width=2688&limit=12&poster_width=440"},
			{Name: "series seasons", Class: classDetail, Path: "/api/v2/catalog/series/{seriesId}/seasons?include_artwork=false&poster_width=520"},
			{Name: "series season 1 episodes", Class: classDetail, Path: "/api/v2/catalog/series/{seriesId}/seasons/1/episodes?still_width=720"},
			{Name: "search people", Class: classSearch, Path: "/api/v2/catalog/people?limit=20&media_scope=video_with_episodes&q=star"},
		}, siloLibrarySteps()...)}
}

func velaHeaders(s *session) http.Header {
	h := http.Header{}
	h.Set("Accept", "application/json")
	h.Set("X-Vela-Device-Id", "etherperf-vela-"+s.Viewer.Username)
	h.Set("X-Vela-Device-Name", "etherperf")
	h.Set("X-Vela-Platform", "web")
	if tok := s.vars["token"]; tok != "" {
		h.Set("Authorization", "Bearer "+tok)
	}
	return h
}

func discoverVelaLibraries(vars map[string]string, body []byte) {
	var r struct {
		Items []struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
			Name string `json:"name"`
		} `json:"items"`
	}
	if json.Unmarshal(body, &r) != nil {
		return
	}
	for _, it := range r.Items {
		if it.Name == "Matrix Catalogue" {
			vars["matrixMusicLibrary"] = url.PathEscape(it.ID)
		}
		switch it.Kind {
		case "movies":
			if vars["movieLibrary"] == "" {
				vars["movieLibrary"] = it.ID
			}
		case "shows":
			if vars["seriesLibrary"] == "" {
				vars["seriesLibrary"] = it.ID
			}
		}
	}
}

func discoverVelaCollectionsCursor(vars map[string]string, body []byte) {
	var r struct {
		NextCursor string `json:"nextCursor"`
	}
	if json.Unmarshal(body, &r) == nil && r.NextCursor != "" {
		vars["collectionsCursor"] = url.QueryEscape(r.NextCursor)
	}
}

func vela() Client {
	return Client{
		Name:    "vela",
		Surface: "vela",
		Prefix:  "/vela/v0",
		Headers: velaHeaders,
		SignIn: &Step{
			Name:   "auth/sign-in",
			Class:  classSignIn,
			Method: http.MethodPost,
			Path:   "/auth/sign-in",
			Body:   `{"idempotencyKey":"etherperf-vela-{username}","username":"{username}","password":"{password}","device":{"id":"etherperf-vela-{username}","name":"etherperf","platform":"web"}}`,
			Discover: func(vars map[string]string, body []byte) {
				var r struct {
					AccessToken string `json:"accessToken"`
				}
				if json.Unmarshal(body, &r) == nil {
					vars["token"] = r.AccessToken
				}
			},
		},
		Steps: []Step{
			{Name: "bootstrap", Class: classHome, Path: "/bootstrap"},
			{Name: "libraries", Class: classHome, Path: "/libraries", Discover: discoverVelaLibraries},
			{Name: "library shows rows", Class: classBrowse, Path: "/libraries/{seriesLibrary}/rows?limit=100"},
			{Name: "library movies collections", Class: classBrowse, Path: "/libraries/{movieLibrary}/collections?limit=100", Discover: discoverVelaCollectionsCursor},
			{Name: "library movies collections p2", Class: classBrowse, Path: "/libraries/{movieLibrary}/collections?limit=100&cursor={collectionsCursor}"},
			{Name: "library shows collections", Class: classBrowse, RowsBound: showCollectionsRowsBound, Path: "/libraries/{seriesLibrary}/collections?limit=100"},
		},
	}
}

func discoverStremioCatalogID(variable, typ string) func(map[string]string, []byte) {
	return func(vars map[string]string, body []byte) {
		delete(vars, variable)
		var catalog struct {
			Metas []struct{ ID, Type string }
		}
		if json.Unmarshal(body, &catalog) != nil {
			return
		}
		for _, meta := range catalog.Metas {
			if meta.Type == typ && meta.ID != "" {
				vars[variable] = url.PathEscape(meta.ID)
				return
			}
		}
	}
}

func stremio() Client {
	return Client{Name: "stremio", Surface: "stremio", Prefix: "/stremio/{stremio}", Headers: func(*session) http.Header {
		h := http.Header{}
		h.Set("Accept", "application/json")
		return h
	}, Steps: append([]Step{
		{Name: "manifest", Class: classStatic, Path: "/manifest.json"},
		{Name: "catalog movies", Class: classBrowse, Path: "/catalog/movie/ether-movies.json", Discover: discoverStremioCatalogID("movieMeta", "movie")},
		{Name: "catalog movies skip=1000", Class: classBrowse, Path: "/catalog/movie/ether-movies/skip=1000.json"},
		{Name: "catalog movies genre", Class: classBrowse, Path: "/catalog/movie/ether-movies/genre=Action.json"},
		{Name: "catalog series", Class: classBrowse, Path: "/catalog/series/ether-series.json", Discover: discoverStremioCatalogID("seriesMeta", "series")},
		{Name: "catalog continue", Class: classHome, Path: "/catalog/movie/ether-continue.json"},
		{Name: "catalog recent", Class: classHome, Path: "/catalog/movie/ether-recent.json"},
		{Name: "catalog recommendations", Class: classHome, Path: "/catalog/movie/ether-recommendations.json"},
		{Name: "catalog search", Class: classSearch, RowsBound: searchRowsBound, Path: "/catalog/movie/ether-movies/search=star.json"},
		{Name: "meta movie", Class: classDetail, Path: "/meta/movie/{movieMeta}.json"},
		{Name: "meta series", Class: classDetail, Path: "/meta/series/{seriesMeta}.json"},
	}, stremioLibrarySteps()...)}
}

func console() Client {
	return Client{Name: "console", Surface: "console", Prefix: "/ether/api", Headers: func(s *session) http.Header {
		h := http.Header{}
		h.Set("X-Ether-Request", "1")
		h.Set("Accept", "application/json")
		h.Set("X-Ether-Admin-Token", s.vars["ownerToken"])
		return h
	}, Steps: append([]Step{
		{Name: "bootstrap", Class: classConsole, Path: "/bootstrap"},
		{Name: "dashboard", Class: classConsole, Path: "/dashboard"},
		{Name: "status", Class: classConsole, Path: "/status"},
		{Name: "system/load", Class: classConsole, Path: "/system/load"},
		{Name: "catalog browse movies", Class: classConsole, Method: http.MethodPost, Path: "/catalog/browse?type=movie&offset=0&limit=48"},
		// The console browser pages by keyset cursor; a cursor page costs the
		// same at any depth, and offsets past the first page are refused.
		{Name: "catalog browse title", Class: classConsole, Method: http.MethodPost, Path: "/catalog/browse?type=movie&sort=title&limit=48", Discover: discoverConsoleCursor},
		{Name: "catalog browse deep", Class: classConsole, Method: http.MethodPost, Path: "/catalog/browse?type=movie&sort=title&limit=48&after={consoleCursor}"},
		{Name: "catalog facets genre", Class: classConsole, Method: http.MethodPost, Path: "/catalog/facets?type=movie&facet=genre"},
		{Name: "catalog facets decade", Class: classConsole, Method: http.MethodPost, Path: "/catalog/facets?type=movie&facet=decade"},
		{Name: "catalog search", Class: classConsole, Method: http.MethodPost, Path: "/catalog/search?q=star&limit=20"},
		{Name: "viewers", Class: classConsole, Path: "/viewers"},
		{Name: "insights rows", Class: classConsole, Path: "/insights/rows"},
		{Name: "recommendation performance", Class: classConsole, Path: "/insights/recommendations?days=90"},
		{Name: "recommendation performance by viewer", Class: classConsole, Path: "/insights/recommendations?days=90&viewer=1"},
		{Name: "recommendation row detail", Class: classConsole, Path: "/insights/recommendations/row?days=90&kind=top-10"},
		{Name: "recommendation row detail by viewer", Class: classConsole, Path: "/insights/recommendations/row?days=90&kind=top-10&viewer=1"},
		{Name: "insights activity", Class: classConsole, Path: "/insights/activity"},
		{Name: "collections", Class: classConsole, Method: http.MethodPost, Path: "/collections/list"},
		{Name: "frontends", Class: classConsole, Path: "/frontends"},
		{Name: "pages", Class: classConsole, Path: "/pages"},
		{Name: "page home", Class: classConsole, Path: "/pages/home"},
		{Name: "page home sources", Class: classConsole, Path: "/pages/home/sources"},
	}, consoleLibrarySteps()...)}
}

// Only keeps the clients named in names (all of them when names is empty).
func Only(cs []Client, names []string) []Client {
	if len(names) == 0 {
		return cs
	}
	want := map[string]bool{}
	for _, n := range names {
		want[strings.TrimSpace(n)] = true
	}
	var keep []Client
	for _, c := range cs {
		if want[c.Name] {
			keep = append(keep, c)
		}
	}
	return keep
}

// OnlySteps keeps the steps whose name contains one of names (case
// insensitive); clients left with no steps are dropped. Sign-in always runs.
func OnlySteps(cs []Client, names []string) []Client {
	if len(names) == 0 {
		return cs
	}
	var out []Client
	for _, c := range cs {
		var steps []Step
		for _, st := range c.Steps {
			for _, n := range names {
				if n = strings.TrimSpace(n); n != "" && strings.Contains(strings.ToLower(st.Name), strings.ToLower(n)) {
					steps = append(steps, st)
					break
				}
			}
		}
		if len(steps) > 0 {
			c.Steps = steps
			out = append(out, c)
		}
	}
	return out
}

// queryEscape is used for credentials placed in a path.
func queryEscape(s string) string { return url.PathEscape(s) }
