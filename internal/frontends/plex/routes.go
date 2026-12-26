package plex

import (
	"net/http"
	"net/url"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
	"github.com/braedonsaunders/ether/internal/perftrace"

	"github.com/go-chi/chi/v5"
)

const transcodeTypes = "video|music|audio|subtitles"
const transcodeRoot = "/{ttype:" + transcodeTypes + "}"

func memoizePlexReadPattern(pattern string) bool {
	if strings.HasPrefix(pattern, "/library/parts/") || strings.HasPrefix(pattern, "/library/streams/") {
		return false
	}
	return pattern == "/status/sessions" ||
		strings.HasPrefix(pattern, "/library") ||
		strings.HasPrefix(pattern, "/hubs") ||
		strings.HasPrefix(pattern, "/search") ||
		strings.HasPrefix(pattern, "/playlists") ||
		strings.HasPrefix(pattern, "/playQueues")
}

func validImageElement(element string) bool {
	switch element {
	case "thumb", "art", "poster", "banner", "clearLogo", "logo", "background", "composite", "squareArt":
		return true
	default:
		return false
	}
}

func validSectionSub(sub string) bool {
	switch sub {
	case "all", "allLeaves", "unwatched", "newest", "recentlyAdded", "recentlyViewedShows", "search", "autocomplete",
		"onDeck", "recentlyViewed", "collections", "collection", "folder",
		"genre", "year", "decade", "contentRating", "country", "studio", "firstCharacter", "categories", "label",
		"sorts", "filters", "prefs", "refresh", "analyze", "emptyTrash":
		return true
	default:
		return false
	}
}

func validSectionSubKey(sub, rawKey string) bool {
	switch sub {
	case "genre", "year", "decade", "contentRating", "country", "studio", "firstCharacter", "label":
		return true
	case "query":
		val, err := url.PathUnescape(rawKey)
		if err != nil {
			val = rawKey
		}
		return val == "parse"
	default:
		return false
	}
}

// routeExists reports whether a matched wildcard pattern actually names a
// known Plex endpoint rather than an unknown subpath captured by {sub} or
// {element}.
func (s *Server) routeExists(r *http.Request) bool {
	if elem := chi.URLParam(r, "element"); elem != "" && !validImageElement(elem) {
		return false
	}
	if sub := chi.URLParam(r, "sub"); sub != "" {
		rctx := chi.RouteContext(r.Context())
		if (rctx != nil && rctx.RoutePattern() == "/library/sections/{section}/{sub}/{key}") || chi.URLParam(r, "key") != "" {
			return validSectionSubKey(sub, chi.URLParam(r, "key"))
		}
		return validSectionSub(sub)
	}
	return true
}

func (s *Server) routes() chi.Router {
	return s.routesWithWildcardObserver(nil)
}

func (s *Server) routesWithWildcardObserver(observe func(string)) chi.Router {
	r := chi.NewRouter()
	r.Use(s.recoverer, s.commonHeaders, s.parse, s.requestLog)
	r.NotFound(s.handleUnknown)
	r.MethodNotAllowed(s.handleUnknown)

	bind := func(r chi.Router) (func(string, http.HandlerFunc), func(string, http.HandlerFunc)) {
		// get registers GET and HEAD.
		get := func(pattern string, h http.HandlerFunc) {
			memo := memoizePlexReadPattern(pattern)
			handler := func(w http.ResponseWriter, r *http.Request) {
				perftrace.Route(r, r.Method, pattern)
				if memo && !reqmemo.Active(r.Context()) {
					r = r.WithContext(reqmemo.With(r.Context()))
					w = reqmemo.Writer(r.Context(), w)
					defer reqmemo.End(r.Context())
				}
				perftrace.CataloguePhase(r.Context(), "handler")
				if !s.serveShelfGeneration(w, r) {
					h(w, r)
				}
			}
			r.Get(pattern, handler)
			r.Head(pattern, func(w http.ResponseWriter, r *http.Request) {
				handler(w, r.WithContext(frontend.WithPlaybackProbe(r.Context())))
			})
		}
		any := func(pattern string, h http.HandlerFunc) {
			if observe != nil {
				observe(pattern)
			}
			r.HandleFunc(pattern, func(w http.ResponseWriter, req *http.Request) {
				perftrace.Route(req, "*", pattern)
				h(w, req)
			})
		}
		return get, any
	}

	pubGet, _ := bind(r)
	pubGet("/identity", s.handleIdentity)
	pubGet(accountAvatarPrefix+"{viewer}/{signature}", s.handleAccountAvatar)
	pubGet("/:/resources/*", func(w http.ResponseWriter, r *http.Request) { writeHTTPError(w, http.StatusNotFound) })

	r.Group(func(r chi.Router) {
		r.Use(s.authenticate)
		get, any := bind(r)

		// Server
		get("/", s.handleRoot)
		get("/media/providers", s.handleProviders)
		get("/myplex/account", s.handleMyPlexAccount)
		r.Put("/myplex/refreshReachability", s.ownerOnly(s.handleRefreshReachability))
		get("/servers", s.handleServers)
		get("/clients/profiles", s.handleClientProfiles)
		get("/clients/profiles/", s.handleClientProfiles)
		any("/sync", func(w http.ResponseWriter, r *http.Request) {
			if !s.cfg().OperatorPolicy().AdmitHTTP(w, frontend.OperatorDownloads) {
				return
			}
			s.write(w, r, &struct {
				Size    int    `plex:"size"`
				Content string `plex:"content"`
			}{0, "plugins"})
		})
		get("/clients", s.handleCompanionClients)
		get("/devices", s.ownerOnly(s.handleDevices))
		get("/devices/{id}", s.ownerOnly(s.handleDevice))
		get("/accounts", s.ownerOnly(s.handleAccounts))
		get("/accounts/{id}", s.ownerOnly(s.handleAccount))
		get("/:/prefs", s.ownerOnly(s.handlePrefs))
		r.Put("/:/prefs", s.ownerOnly(s.handlePrefsSet))
		get("/system/agents", s.handleAgents)
		get("/activities", s.handleActivities)
		r.Delete("/activities/{id}", s.ownerOnly(s.handleActivityDelete))
		r.Put("/activities/{id}", s.ownerOnly(func(w http.ResponseWriter, r *http.Request) { writeHTTPError(w, http.StatusBadRequest) }))
		get("/butler", s.ownerOnly(func(w http.ResponseWriter, r *http.Request) { s.writeEmpty(w, r) }))
		any("/butler/{task}", s.ownerOnly(s.handleUnsupportedManagement))
		r.Post("/butler", s.ownerOnly(s.handleUnsupportedManagement))
		r.Delete("/butler", s.ownerOnly(s.handleUnsupportedManagement))
		get("/security/resources", func(w http.ResponseWriter, r *http.Request) { s.writeEmpty(w, r) })
		get("/security/token", s.handleSecurityToken)
		get("/updater/status", s.handleUpdaterStatus)
		r.Put("/updater/check", s.ownerOnly(s.handleUpdaterCheck))
		r.Put("/updater/apply", s.ownerOnly(func(w http.ResponseWriter, r *http.Request) {
			if !s.cfg().OperatorPolicy().AdmitHTTP(w, frontend.OperatorUpdates) {
				return
			}
			writeHTTPError(w, http.StatusBadRequest)
		}))
		get("/:/eventsource/notifications", s.handleEventSource)
		get("/:/websockets/notifications", s.handleWebsocket)
		get("/:/websocket/notifications", s.handleWebsocket)

		// UltraBlur colours: Plex for Apple TV asks for episode stills, which
		// never carry inline colours. Real PMS registers both prefixes.
		get("/service/ultrablur/colors", s.handleUltraBlurColors)
		get("/services/ultrablur/colors", s.handleUltraBlurColors)

		// Library
		get("/library", s.handleLibraryRoot)
		get("/library/", s.handleLibraryRoot)
		get("/library/sections", s.handleSections)
		get("/library/sections/all", s.handleSections)
		get("/library/sections/{section}", s.handleSection)
		get("/library/sections/{section}/recommended", s.handleSectionHubs)
		get("/library/sections/{section}/{sub}", s.handleSectionSub)
		get("/library/sections/{section}/{sub}/{key}", s.handleSectionSubKey)
		r.Put("/library/sections/{section}/all", s.ownerOnly(s.handleMetadataEdit))
		any("/library/sections/{section}/refresh", func(w http.ResponseWriter, r *http.Request) {
			if monitoringOnlyClient(FromContext(r.Context())) {
				if _, ok := s.sectionParam(w, r); !ok {
					return
				}
			}
			s.ownerOnly(s.handleUnsupportedManagement)(w, r)
		})
		get("/library/onDeck", s.handleOnDeck)
		get("/library/recentlyAdded", s.handleRecentlyAdded)
		get("/library/all", s.handleLibraryAll)
		get("/library/search", s.handleLibrarySearch)
		get("/search", s.handleSearch)
		get("/library/metadata/{key}", directLookup(s.handleMetadata))
		r.Put("/library/metadata/{key}", s.ownerOnly(s.handleMetadataEdit))
		get("/library/metadata/{key}/ether/releases", directLookup(s.handleReleaseChoices))
		get("/library/metadata/plex:/*", directLookup(s.handleMetadataGUIDPath))
		r.Delete("/library/metadata/{key}", s.handlePlaylistMetadataRefusal)
		r.Put("/library/metadata/{key}/prefs", s.handlePlaylistMetadataRefusal)
		r.Put("/library/metadata/{key}/analyze", s.handlePlaylistMetadataRefusal)
		r.Put("/library/metadata/{key}/refresh", s.ownerOnly(s.handleMetadataRefresh))
		r.Put("/library/metadata/{key}/match", s.ownerOnly(s.handleMetadataMatch))
		r.Put("/library/metadata/{key}/matches", s.ownerOnly(s.handleMetadataMatch))
		get("/library/metadata/{key}/matches", s.ownerOnly(s.handleMetadataMatch))
		get("/library/metadata/{key}/match", s.handlePlaylistMetadataRefusal)
		get("/library/metadata/{key}/tree", directLookup(s.handleMetadataTree))
		get("/library/metadata/{key}/children", directLookup(s.handleChildren))
		get("/library/metadata/{key}/allLeaves", directLookup(s.handleAllLeaves))
		get("/library/metadata/{key}/grandchildren", directLookup(s.handleAllLeaves))
		get("/library/metadata/{key}/related", s.handleMetadataHubs)
		get("/library/metadata/{key}/similar", s.handleSimilar)
		get("/library/metadata/{key}/onDeck", directLookup(s.handleItemOnDeck))
		get("/library/metadata/{key}/subscription/modes", directLookup(s.handleSubscriptionModes))
		get("/library/metadata/{key}/parent", directLookup(s.handleParent))
		get("/library/metadata/{key}/grandparent", directLookup(s.handleParent))
		get("/library/metadata/{key}/theme/{version}", directLookup(s.handleTheme))
		get("/library/metadata/{key}/extras", s.handlePlaylistExtras)
		r.Post("/library/metadata/{key}/extras", func(w http.ResponseWriter, r *http.Request) { writeHTTPError(w, http.StatusBadRequest) })
		get("/library/metadata/{key}/extras/all", s.handlePlaylistExtras)
		get("/library/metadata/{key}/subtitles", directLookup(s.handleSubtitleSearch))
		r.Put("/library/metadata/{key}/subtitles", s.handleSubtitlePick)
		r.Post("/library/metadata/{key}/subtitles", s.handleSubtitleUpload)
		for _, leaf := range []string{"posters", "arts", "clearLogos", "themes"} {
			get("/library/metadata/{key}/"+leaf, s.handlePlaylistArtworkCandidates)
			if leaf == "posters" {
				r.Post("/library/metadata/{key}/"+leaf, s.handlePosterArtwork)
				r.Put("/library/metadata/{key}/"+leaf, s.handlePosterArtwork)
			} else if leaf == "arts" || leaf == "clearLogos" {
				r.Post("/library/metadata/{key}/"+leaf, s.ownerOnly(s.handleOwnerArtwork))
				r.Put("/library/metadata/{key}/"+leaf, s.ownerOnly(s.handleOwnerArtwork))
			} else {
				r.Post("/library/metadata/{key}/"+leaf, s.handlePlaylistMetadataRefusal)
				r.Put("/library/metadata/{key}/"+leaf, s.handlePlaylistMetadataRefusal)
			}
		}
		r.Put("/library/metadata/{key}/poster", s.handlePosterArtwork)
		r.Put("/library/metadata/{key}/art", s.ownerOnly(s.handleOwnerArtwork))
		r.Post("/library/metadata/{key}/poster", s.handlePosterArtwork)
		r.Post("/library/metadata/{key}/art", s.ownerOnly(s.handleOwnerArtwork))
		get("/library/metadata/{key}/person/{kind}/{identity}", directLookup(s.handlePersonImage))
		get("/library/metadata/{key}/{element}", directLookup(s.handleImage))
		get("/library/metadata/{key}/{element}/{ts}", directLookup(s.handleImage))
		get("/library/people/{id}", s.handleLibraryPerson)
		get("/library/people/{id}/media", s.handleLibraryPersonMedia)
		get("/library/collections", s.handleCollections)
		get("/library/collections/{key}", s.handleCollection)
		get("/library/collections/{key}/children", s.handleCollectionItems)
		get("/library/collections/{key}/items", s.handleCollectionItems)
		for _, leaf := range []string{"posters", "arts", "clearLogos"} {
			r.Post("/library/collections/{key}/"+leaf, s.ownerOnly(s.handleOwnerArtwork))
			r.Put("/library/collections/{key}/"+leaf, s.ownerOnly(s.handleOwnerArtwork))
		}
		get("/library/collections/{key}/{element}/{ts}", s.handleImage)
		get("/photo/:/transcode", s.handlePhotoTranscode)

		// Hubs and search
		any("/player/*", s.handleCompanion)
		get("/hubs", s.handleHubs)
		get("/hubs/promoted", s.handlePromotedHubs)
		get("/hubs/continueWatching", s.handleContinueWatching)
		get("/hubs/continueWatching/items", s.continueWatchingItems(cwGlobal))
		get("/hubs/home/continueWatching", s.continueWatchingItems(cwHome))
		get(movedContinueItemURL, s.continueWatchingItems(cwHome))
		get("/hubs/home/onDeck", s.handleOnDeck)
		get("/hubs/home/recentlyAdded", s.handleRecentlyAdded)
		get("/hubs/items", s.handleHubItems)
		get("/hubs/items/{identifier}", s.handleHubItems)
		get("/hubs/items/*", s.handleHubItems)
		get("/hubs/search", s.handleHubSearch)
		get("/hubs/search/voice", s.handleHubSearch)
		get("/hubs/sections/{section}", s.handleSectionHubs)
		get("/hubs/sections/{section}/manage", s.handleManageSectionHubs)
		get("/hubs/sections/{section}/promoted", s.handlePromotedSectionHubs)
		get("/hubs/sections/{section}/continueWatching/items", s.continueWatchingItems(cwSection))
		get("/hubs/metadata/{key}", s.handleMetadataHubs)
		get("/hubs/metadata/{key}/related", s.handleMetadataHubs)
		get("/hubs/metadata/{key}/postplay", s.handlePostplay)

		// Playlists
		get("/playlists", s.handlePlaylists)
		get("/playlists/all", s.handlePlaylists)
		get("/playlists/sorts", s.handlePlaylistSorts)
		r.Post("/playlists", s.handlePlaylistCreate)
		r.Post("/playlists/upload", s.handlePlaylistUpload)
		get("/playlists/{key}", s.handlePlaylist)
		r.Put("/playlists/{key}", s.handlePlaylistEdit)
		r.Delete("/playlists/{key}", s.handlePlaylistDelete)
		get("/playlists/{key}/items", s.handlePlaylistItems)
		r.Put("/playlists/{key}/items", s.handlePlaylistAdd)
		r.Delete("/playlists/{key}/items", s.handlePlaylistClear)
		r.Delete("/playlists/{key}/items/{item}", s.handlePlaylistRemove)
		r.Put("/playlists/{key}/items/{item}", s.handlePlaylistItemRefusal)
		r.Put("/playlists/{key}/items/{item}/move", s.handlePlaylistMove)
		get("/playlists/{key}/{element}/{ts}", s.handleImage)

		// Play queues
		get("/playQueues", func(w http.ResponseWriter, r *http.Request) {
			if _, present := r.URL.Query()["type"]; present {
				writeHTTPError(w, http.StatusBadRequest)
				return
			}
			s.writeEmpty(w, r)
		})
		r.Post("/playQueues", s.handlePlayQueueCreate)
		get("/playQueues/{pq}", s.handlePlayQueue)
		r.Put("/playQueues/{pq}", s.handlePlayQueueMutate("add"))
		r.Put("/playQueues/{pq}/shuffle", s.handlePlayQueueMutate("shuffle"))
		r.Put("/playQueues/{pq}/unshuffle", s.handlePlayQueueMutate("unshuffle"))
		r.Put("/playQueues/{pq}/reset", s.handlePlayQueueMutate("reset"))
		r.Delete("/playQueues/{pq}/items", s.handlePlayQueueMutate("clear"))
		r.Delete("/playQueues/{pq}/items/{item}", s.handlePlayQueueMutate("remove"))
		r.Put("/playQueues/{pq}/items/{item}/move", s.handlePlayQueueMutate("move"))

		// Watch state
		any("/:/timeline", s.handleTimeline)
		any("/:/progress", s.handleProgress)
		any("/:/scrobble", s.handleScrobble)
		any("/:/unscrobble", s.handleUnscrobble)
		any("/:/rate", s.handleRate)
		any("/actions/removeFromContinueWatching", s.handleRemoveFromContinueWatching)
		get("/status/sessions", s.handleSessions)
		get("/history", func(w http.ResponseWriter, r *http.Request) { s.write(w, r, &model.MediaContainer{Content: "plugins"}) })
		get("/hubs/sections/{section}/popular", s.handleHistoryPopular)
		get("/library/all/top", s.handleHistoryTop)
		get("/library/metadata/{key}/users/top", s.handleHistoryTopUsers)
		get("/status/sessions/history/all", s.handleHistory)
		get("/status/sessions/history/{history}", s.handleHistoryItem)
		r.Delete("/status/sessions/history/{history}", s.handleHistoryItem)
		get("/statistics/bandwidth", s.ownerOnly(s.handleStatisticsBandwidth))
		get("/statistics/resources", s.ownerOnly(s.handleStatisticsResources))
		get("/statistics/media", s.ownerOnly(s.handleStatisticsMedia))
		any("/status/sessions/terminate", s.ownerOnly(s.handleTerminate))
		any("/status/sessions/terminate/player", s.ownerOnly(s.handleTerminate))

		// Playback
		get(transcodeRoot+"/:/transcode/universal/decision", s.handleDecision)
		get(transcodeRoot+"/:/transcode/universal/start.m3u8", s.handleStartHLS)
		get(transcodeRoot+"/:/transcode/universal/start.mpd", s.handleStartDASH)
		get(transcodeRoot+"/:/transcode/universal/start", s.handleStartHTTP)
		get(transcodeRoot+"/:/transcode/universal/start.{ext:mkv|mp3|aac|m4a|flac|opus|ogg|wav|mp4}", s.handleStartHTTP)
		get(transcodeRoot+"/:/transcode/universal/session/{session}/{stream:[0-9]+}/header", s.handleDASHInit)
		get(transcodeRoot+"/:/transcode/universal/session/{session}/{stream:[0-9]+}/{segment}", s.handleDASHSegment)
		get(transcodeRoot+"/:/transcode/universal/session/{session}/*", s.handleTranscodeSession)
		any(transcodeRoot+"/:/transcode/universal/ping", s.handleTranscodePing)
		any(transcodeRoot+"/:/transcode/universal/stop", s.handleTranscodeStop)
		get(transcodeRoot+"/:/transcode/universal/subtitles", s.handleTranscodeSubtitles)
		get("/subtitles/:/transcode/universal/start", s.handleTranscodeSubtitles)
		get("/transcode/sessions", s.handleTranscodeSessions)
		get("/transcode/sessions/{session}", s.handleTranscodeSessionStatus)
		get("/library/parts/{part}/indexes/{index}/{offset}", s.handleIndexFrame)
		get("/library/parts/{part}/indexes/{index}", s.handleIndexBIF)
		get("/library/parts/{part}/{changestamp:[0-9]+}/{file}", s.handlePart)
		// PM4K (Plex for Kodi) drops the "file.<ext>" name before handing the URL
		// to Kodi, so Kodi doesn't scan the "directory" for subtitles. PMS serves
		// the part at the bare changestamp path, so Ether does too.
		get("/library/parts/{part}/{changestamp}/", s.handlePart)
		get("/library/parts/{part}/{file}", s.handlePart)
		get("/library/parts/{part}", s.handlePart)
		r.Put("/library/parts/{part}", s.handlePartSelect)
		r.Post("/library/parts/{part}", s.handlePartSelect)
		get("/library/streams/{stream}", s.handleStream)
		r.Put("/library/streams/{stream}", s.handleStream)
		r.Delete("/library/streams/{stream}", s.ownerOnly(s.handleStream))

		// Downloads (Download Queue API)
		r.Post("/downloadQueue", s.handleDownloadQueueCreate)
		get("/downloadQueue/{queue}", s.handleDownloadQueue)
		r.Post("/downloadQueue/{queue}/add", s.handleDownloadQueueAdd)
		get("/downloadQueue/{queue}/items", s.handleDownloadQueueItems)
		get("/downloadQueue/{queue}/items/{item}", s.handleDownloadQueueItem)
		r.Delete("/downloadQueue/{queue}/items/{item}", s.handleDownloadQueueItemDelete)
		r.Post("/downloadQueue/{queue}/items/{item}/restart", s.handleDownloadQueueItemRestart)
		get("/downloadQueue/{queue}/item/{item}/decision", s.handleDownloadItemDecision)
		get("/downloadQueue/{queue}/item/{item}/media", s.handleDownloadItemMedia)

		get("/library/metadata/{id}/discoveryPoster/{version}", directLookup(s.handleDiscoveryPoster))
		s.registerLiveTVRoutes(r)
	})
	return r
}

// directLookup marks a route that opens one known title by key. Rules the
// owner scoped to discovery hide a title from browsing only; search already
// reaches it, so the page it links to must open too (not 404).
func directLookup(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		h(w, r.WithContext(frontend.WithDirectLookup(r.Context())))
	}
}
