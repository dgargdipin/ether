package main

import (
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"

	protocol "github.com/braedonsaunders/ether/internal/conform/plex"
	server "github.com/braedonsaunders/ether/internal/frontends/plex"
	"github.com/go-chi/chi/v5"
)

// missingRoutes audits coverage; sample substitutions are used solely for
// route matching, never as request targets or fixture discovery fallbacks.
func missingRoutes() []string {
	paths := []string{}
	template := regexp.MustCompile(`\{\{[^}]+\}\}`)
	for _, p := range protocol.Corpus() {
		path := template.ReplaceAllString(p.Path, "1")
		if u, err := url.Parse(path); err == nil {
			paths = append(paths, u.Path)
		}
	}
	for _, path := range imagePaths() {
		path = template.ReplaceAllString(path, "1")
		if u, err := url.Parse(path); err == nil {
			paths = append(paths, u.Path)
		}
	}
	for _, path := range browsingPaths() {
		path = template.ReplaceAllString(path, "1")
		if u, err := url.Parse(path); err == nil {
			paths = append(paths, u.Path)
		}
	}
	paths = append(paths, "/library/parts/1", "/:/eventsource/notifications", "/:/websocket/notifications", "/:/websockets/notifications", "/:/resources/fixture", "/playQueues/1", "/tv.plex.providers.epg.xmltv:1/metadata/1", "/status/sessions/terminate", "/status/sessions/terminate/player", "/library/parts/1/1/file.mp4", "/library/parts/1/file.mp4", "/video/:/transcode/universal/start.m3u8", "/video/:/transcode/universal/start.mpd", "/video/:/transcode/universal/session/fixture/0/header", "/video/:/transcode/universal/session/fixture/0/0.m4s", "/video/:/transcode/universal/session/fixture/base/index.m3u8", "/video/:/transcode/universal/ping", "/video/:/transcode/universal/stop", "/:/timeline", "/:/scrobble", "/:/progress", "/:/rate", "/:/unscrobble", "/actions/removeFromContinueWatching", "/library/onDeck", "/hubs/continueWatching", "/hubs")
	paths = append(paths, "/livetv/sessions/1", "/livetv/sessions/1/0/index.m3u8", "/livetv/sessions/1/0/program/1/0.ts", "/media/subscriptions/1", "/media/grabbers/operations/1")
	paths = append(paths, "/downloadQueue/1", "/downloadQueue/1/items", "/downloadQueue/1/items/1", "/downloadQueue/1/item/1/decision", "/downloadQueue/1/item/1/media", "/transcode/sessions/1")
	paths = append(paths, "/library/parts/1/indexes/sd", "/library/parts/1/indexes/sd/0", "/library/metadata/1/subtitles", "/library/streams/1", "/video/:/transcode/universal/subtitles")
	paths = append(paths, "/livetv/sessions/1/0/dash/0/header", "/livetv/sessions/1/0/relay/0.ts", "/livetv/sessions/1/0/resource/1")
	// These Plex client routes have no offline PMS
	// capture. Match their concrete paths in the inventory audit.
	paths = append(paths,
		"/hubs/sections/1/manage",
		"/library/sections/1/recommended",
		"/tv.plex.providers.epg.xmltv:1/watchnow/categories/1/channels",
	)
	var missing []string
	for _, route := range server.RouteInventory().Routes {
		if route.Method != http.MethodGet || unprobedRoutes[route.Pattern] != "" {
			continue
		}
		mux := chi.NewRouter()
		mux.Get(route.Pattern, func(http.ResponseWriter, *http.Request) {})
		covered := false
		for _, path := range paths {
			if mux.Match(chi.NewRouteContext(), http.MethodGet, path) {
				covered = true
				break
			}
		}
		if !covered {
			missing = append(missing, route.Pattern)
		}
	}
	sort.Strings(missing)
	return missing
}

// unprobedRoutes are GET routes the offline parity world cannot compare
// byte for byte, each with the reason. They are not counted as covered.
var unprobedRoutes = map[string]string{
	"/hubs/items/home.ether.started": "Ether shelf for reordered Plex TV Continue Watching; no PMS equivalent",
	// The signed Plex Web thumbnail is exercised by
	// internal/app.TestPlexViewerAvatarEndToEndSharedCache.
	"/accounts/avatars/{viewer}/{signature}": "Ether account artwork URL signed with a server key; no PMS equivalent",
	// New in 0.3.34 (record from the Plex apps' guide, #812). The offline
	// parity world has no PMS DVR to compare against; internal/frontends/plex
	// DVR tests cover these.
	"/livetv/dvrs/{dvr}/prefs":       "new in 0.3.34 Plex guide recording; no PMS DVR baseline",
	"/media/subscriptions/scheduled": "new in 0.3.34 Plex guide recording; no PMS DVR baseline",
	"/media/subscriptions/template":  "new in 0.3.34 Plex guide recording; no PMS DVR baseline",
	// The release chooser is an Ether extension, covered by release_choices_test.go.
	"/library/metadata/{key}/ether/releases": "Ether release chooser; no PMS equivalent",
	// New in 0.3.22 (Live TV catch-up library, #812): artwork for an archived
	// airing, an Ether-only route with no PMS equivalent to compare.
	// internal/frontends/plex catch-up tests cover listing and play.
	"/library/catchup/art/{key}/{kind}": "new in 0.3.22 catch-up library; no PMS baseline",
	"/library/metadata/{key}/matches":   "owner-only Fix match search (0.3.22); probing PMS would query its agents for a real library item",
	// New in 0.3.19, so the v0.3.18 parity baseline has no such route to
	// compare. internal/frontends/plex/account_id_consistency_test.go checks
	// the canonical owner id 1 and plex.tv ids for friends and Home users.
	"/accounts/{id}": "new in 0.3.19; no baseline route to compare yet",
	// v0.3.12 TV discovery depends on the owner's imported guides and the
	// current programme window. The offline parity corpus has no matching
	// PMS guide; livetv_discovery_test.go exercises bounded projections.
	"/tv.plex.providers.epg.xmltv:1/hubs/discover":                 "owner guide discovery has no recorded PMS baseline",
	"/tv.plex.providers.epg.xmltv:1/hubs/promoted":                 "owner guide discovery has no recorded PMS baseline",
	"/tv.plex.providers.epg.xmltv:1/hubs/sections/home":            "owner guide discovery has no recorded PMS baseline",
	"/tv.plex.providers.epg.xmltv:1/lineups/dvr/channels/featured": "owner guide featured channels have no recorded PMS baseline",
	"/tv.plex.providers.epg.xmltv:1/sections":                      "owner guide sections have no recorded PMS baseline",
	"/tv.plex.providers.epg.xmltv:1/watchnow/tonight":              "current programme window has no recorded PMS baseline",
	// Themed Live now shelves (beta 5) page through Ether's own Home rows;
	// PMS has no such provider route. internal/frontends/plex
	// TestLiveHomeRowRoute covers the listing and the unknown-row answer.
	"/tv.plex.providers.epg.xmltv:1/home/{row}": "Ether Live now shelf paging; no PMS equivalent",
	"/library/metadata/{key}/theme/{version}":   "theme audio requires an owner-enabled cache and version digest absent from the offline world",
	// These 0.3.26 routes have no offline baseline. The provider search
	// alias and local programme artwork are covered by the Plex frontend's
	// Live TV search and API tests.
	"/tv.plex.providers.epg.xmltv:1/hubs/search":                "new provider search alias; older baselines answer 404",
	"/tv.plex.providers.epg.xmltv:1/artwork/{programme}/{kind}": "new local programme artwork route; older baselines return upstream artwork URLs",
	// Owner-defined guides and genre-filtered channel menus have no recorded
	// PMS baseline. Populated membership and visibility are exercised by
	// internal/frontends/plex/livetv_guides_test.go.
	"/tv.plex.providers.epg.xmltv:1/categories/{category}/channels":    "owner guide category channels have no recorded PMS baseline",
	"/tv.plex.providers.epg.xmltv:1/guides/{guide}/channels":           "owner-defined guides have no recorded PMS baseline",
	"/tv.plex.providers.epg.xmltv:1/watchnow/categories/{category}":    "owner guide category listings have no recorded PMS baseline",
	"/service/ultrablur/colors":                                        "colours come from the artwork palette cache, which the offline world does not warm",
	"/services/ultrablur/colors":                                       "colours come from the artwork palette cache, which the offline world does not warm",
	"/library/parts/{part}/{changestamp}/":                             "PM4K bare changestamp route has no offline parity request",
	"/statistics/resources":                                            "live host CPU and memory samples differ between any two processes",
	"/{ttype:video|music|audio|subtitles}/:/transcode/universal/start": "Plex for Mac's protocol=http conversion streams from a live FFmpeg the offline world does not run",
	"/{ttype:video|music|audio|subtitles}/:/transcode/universal/start.{ext:mkv|mp3|aac|m4a|flac|opus|ogg|wav|mp4}": "PM4K's Matroska and universal audio HTTP streams come from a live FFmpeg the offline world does not run",
	"/subtitles/:/transcode/universal/start": "Plex Web's direct-play subtitle stream is extracted by a live FFmpeg the offline world does not run",
	// New in v0.3 (32e51bfaf): pre-32e51bfaf baselines such as v0.2.58 and main
	// answer 404, and the harness requires every browse fixture to answer 2xx on
	// both sides.
	"/devices/{id}":         "new route in v0.3; pre-32e51bfaf baselines answer 404",
	"/statistics/bandwidth": "new route in v0.3; pre-32e51bfaf baselines answer 404",
	"/statistics/media":     "new route in v0.3; pre-32e51bfaf baselines answer 404",
	// New in v0.3.6; v0.2.58 and main answer 404. Unit tests in internal/plex
	// guard them (metadata_guid_list_test.go, livetv_logo_compat_test.go).
	"/library/metadata/plex:/*":           "new route in v0.3.6 (Infuse Watchlist plex:// identity paths); baselines answer 404",
	"/livetv/logos/{channel}/{signature}": "new route in v0.3.6 (Apple TV guide logos); baselines answer 404 and the signature is an HMAC under a per-node key",
	// New in v0.3.8; v0.2.58 and main answer 404. Unit tests in
	// internal/frontends/plex guard it.
	"/library/metadata/{key}/subscription/modes": "new route in v0.3.8 (Plex for Mac download subscription modes, #365); baselines answer 404",
}

func inventorySummary() string { m := missingRoutes(); return strings.Join(m, ", ") }
