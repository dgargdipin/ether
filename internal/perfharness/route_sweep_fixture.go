package perfharness

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func sweepDiscoverString(variable, field string) func(map[string]string, []byte) {
	return func(vars map[string]string, body []byte) {
		var response map[string]json.RawMessage
		var value string
		if json.Unmarshal(body, &response) == nil && json.Unmarshal(response[field], &value) == nil && value != "" {
			vars[variable] = value
		}
	}
}

// SweepStudio is assigned to the sweep's released movie fixture.
const SweepStudio = "Sweep Studio"

// SweepVelaTitleRow is the stocked Home title row visited by the sweep.
const SweepVelaTitleRow = "rmatmovi0"

const plexMovieSectionHubs = "/hubs/sections/{movieSection}?count=12&includeMeta=1&excludeFields=summary&includeLibraryPlaylists=1"

func sweepFixtureSteps(client Client) []Step {
	switch client.Surface {
	case "console":
		return []Step{
			{Name: "sweep console movie", Method: http.MethodPost, Path: "/catalog/browse?type=movie&sort=title&limit=24", Discover: func(vars map[string]string, body []byte) {
				values := map[string]string{}
				discoverConsoleKey(values, body)
				setOnce(vars, "consoleMovieKey", values["consoleKey"])
			}},
			{Name: "sweep console show", Method: http.MethodPost, Path: "/catalog/browse?type=show&sort=title&limit=24", Discover: discoverConsoleKey},
			{Name: "sweep console libraries", Method: http.MethodPost, Path: "/libraries/list", Discover: discoverPluginLibrary},
			{Name: "sweep console plugin item", Method: http.MethodPost, Path: "/libraries/{pluginLibrary}/items?limit=24", Discover: discoverMatrixConsoleItem},
			{Name: "sweep collection handle", Method: http.MethodPost, Path: "/collections/list", Discover: func(vars map[string]string, body []byte) {
				var response struct {
					Collections []struct{ ID, Name string }
				}
				if json.Unmarshal(body, &response) == nil {
					for _, item := range response.Collections {
						if item.Name == "Fixture collection 001" {
							setOnce(vars, "sweepCollection", item.ID)
							break
						}
					}
				}
			}},
			{Name: "sweep owner session", Method: http.MethodPost, Path: "/auth/local", Body: `{"username":"{username}","password":"{password}"}`, Discover: sweepDiscoverString("sweepOwner", "token")},
			{Name: "sweep portal contact", Method: http.MethodPut, Path: "/me/contact-info", Body: `{"email":"viewer@example.com"}`, Headers: sweepPortalHeader},
		}
	case "jellyfin", "emby":
		scratchApp := "RouteSweepScratch-" + client.Name
		return []Step{
			{Name: "sweep create scratch API key", Method: http.MethodPost, Path: "/Auth/Keys?App=" + scratchApp, OwnerOnly: true},
			{Name: "sweep reveal scratch API key", Path: "/Auth/Keys", Discover: discoverMatrixMBKey(scratchApp), OwnerOnly: true},
			{Name: "sweep playlist handle", Path: "/Items?IncludeItemTypes=Playlist&Limit=1", Discover: discoverMBItem("matrixPlaylist", "Playlist")},
			{Name: "sweep playlist entry", Path: "/Playlists/{matrixPlaylist}/Items?Limit=1", Discover: discoverMatrixMBPlaylistEntry},
			sweepQuickConnect(),
		}
	case "plex":
		return []Step{
			{Name: "sweep movie studio", Path: "/library/metadata/" + core.MovieKey(SweepAnchorMovie).String(), Discover: discoverSweepPlexStudio},
			{Name: "sweep named movie collection",
				Path: "/library/sections/{movieSection}/collection?title=Fixture+collection+001&X-Plex-Container-Size=1",
				Discover: func(vars map[string]string, body []byte) {
					// A directory's first entry can change with the number
					// of built-ins, authored lists and franchises in scope.
					// Both sides must use the same authored collection.
					delete(vars, "collectionKey")
					delete(vars, "collectionId")
					discoverPlexItem("collectionKey", "collection")(vars, body)
					setOnce(vars, "collectionId", vars["collectionKey"])
				}},
			sweepPlexHistoryDiscovery(core.MovieKey(SweepAnchorMovie)),
			sweepPlexHubDiscovery(),
		}
	case "vela":
		return []Step{
			{Name: "sweep Vela cast", Path: "/titles/" + ids.RatingKeyGUID(core.MovieKey(SweepAnchorMovie)), Discover: discoverMatrixVelaMovie},
			{Name: "sweep playlists", Path: "/playlists?limit=24", Discover: discoverMatrixVelaID("velaPlaylist")},
			{Name: "sweep playlist entry", Path: "/playlists/{velaPlaylist}?limit=24", Discover: discoverMatrixVelaEntry},
			{Name: "sweep collection handle", Path: "/libraries/{movieLibrary}/collections?limit=1", Discover: discoverMatrixVelaCollection},
			{Name: "sweep rows", Path: "/rows?limit=24", Discover: discoverSweepVelaRows},
		}
	}
	return nil
}

// discoverSweepPlexStudio reads the studio from the anchor movie's detail,
// as a client following a title's studio does. The section's "By Studio"
// directory is capped to the busiest studios, and at 10x the fixture's
// studio, whose titles stay the same at both sizes, is not among them.
// A studio's directory key is its name; percent-encoded spaces work in both
// the facet path and a query. A miss leaves the parameter unset, so the
// sweep reports it instead of measuring another studio's escaped name.
func discoverSweepPlexStudio(vars map[string]string, body []byte) {
	delete(vars, "studio")
	var response struct {
		MediaContainer struct {
			Metadata []struct {
				Studio string `json:"studio"`
			}
		}
	}
	if json.Unmarshal(body, &response) != nil || len(response.MediaContainer.Metadata) != 1 {
		return
	}
	if studio := response.MediaContainer.Metadata[0].Studio; studio == SweepStudio {
		vars["studio"] = url.PathEscape(studio)
	}
}

func discoverSweepVelaRows(vars map[string]string, body []byte) {
	discoverMatrixVelaRows(vars, body)
	delete(vars, "velaHomeRow")
	var response struct {
		Items []struct {
			ID, Key string
			Items   []struct {
				Kind         string
				ReceiptToken string
			}
		}
	}
	if json.Unmarshal(body, &response) != nil {
		return
	}
	for _, row := range response.Items {
		if row.Key != SweepVelaTitleRow || row.ID == "" {
			continue
		}
		for _, item := range row.Items {
			if item.Kind == "title" && item.ReceiptToken != "" {
				vars["velaHomeRow"] = url.PathEscape(row.ID)
				return
			}
		}
	}
}

func sweepVelaScratchSignIn() Step {
	step := *vela().SignIn
	step.Name = "sweep scratch sign-in"
	step.Body = strings.ReplaceAll(step.Body, "etherperf-vela-{username}", "etherperf-vela-{username}-scratch")
	step.Discover = discoverMatrixVelaScratchGrant
	return step
}

func sweepPlexHistoryDiscovery(movie core.RatingKey) Step {
	return Step{Name: "sweep Plex history", Path: "/status/sessions/history/all?type=1&metadataItemID=" + movie.String() + "&X-Plex-Container-Size=1",
		OwnerOnly: true, Discover: func(vars map[string]string, body []byte) {
			delete(vars, "plexHistory")
			discoverMatrixPlexField("Metadata", "historyKey", "plexHistory")(vars, body)
		}}
}

func sweepPlexHubDiscovery() Step {
	return Step{Name: "sweep movie hub handles", Path: "/hubs/sections/{movieSection}?count=12&includeMeta=1&excludeFields=summary&includeLibraryPlaylists=1",
		Discover: DiscoverStockedPlexHub}
}

// DiscoverStockedPlexHub follows the movie section's newest-titles shelf to
// its "more" pages: Recently Added, or New Releases when the section's
// final layout leaves Recently Added out (the sweep fixture's does). Both
// are fixed shelves, stocked at both sizes, whose pages grow with the
// library; a data-named shelf (a genre, a person) can differ between sizes.
func DiscoverStockedPlexHub(vars map[string]string, body []byte) {
	discoverMovieHubPages(vars, body, false)
}

// DiscoverFullPlexHubPages selects a section shelf for Mode 1's two full
// pages. The ordinary sweep also accepts a nonempty partial second page.
func DiscoverFullPlexHubPages(vars map[string]string, body []byte) {
	// A Home fallback or a previous pass cannot stand in for this Movies
	// response. Rediscover both links together and leave them unset on a miss.
	delete(vars, "hubMore")
	delete(vars, "hubMoreP2")
	discoverMovieHubPages(vars, body, true)
}

func discoverMovieHubPages(vars map[string]string, body []byte, full bool) {
	var response struct {
		MediaContainer struct {
			Hub []struct {
				Key   string `json:"key"`
				ID    string `json:"hubIdentifier"`
				More  bool   `json:"more"`
				Total int    `json:"totalSize"`
			}
		}
	}
	if json.Unmarshal(body, &response) != nil {
		return
	}
	var more *url.URL
	rank := 0
	for _, hub := range response.MediaContainer.Hub {
		if strings.HasPrefix(hub.ID, "movie.toprated.genre.") {
			setOnce(vars, "movieGenreHub", url.PathEscape(hub.ID))
		}
		if !hub.More || !strings.HasPrefix(hub.Key, "/") {
			continue
		}
		link, err := url.Parse(hub.Key)
		if err != nil || link.Host != "" {
			continue
		}
		id, _, _ := strings.Cut(hub.ID, "@")
		shelf := 0
		switch {
		case full && hub.Total >= 48 && strings.HasPrefix(link.Path, "/library/collections/") && strings.HasSuffix(link.Path, "/children"):
			// Mode 1 stocks a native collection on the Movies tab.
			shelf = 4
		case full && id == "movie.acclaimed" && hub.Total >= 48:
			// New Releases is capped at 40. Follow the actual advertised
			// link for a stable movie shelf that can fill both pages.
			shelf = 3
		case id == "movie.recentlyadded."+vars["movieSection"]:
			shelf = 2
		case !full && id == "movie.newreleases":
			shelf = 1
		}
		if shelf > rank {
			more, rank = link, shelf
		}
	}
	if more == nil {
		return
	}
	for _, page := range []struct{ variable, start string }{{"hubMore", "0"}, {"hubMoreP2", "24"}} {
		query := more.Query()
		query.Set("X-Plex-Container-Start", page.start)
		query.Set("X-Plex-Container-Size", "24")
		more.RawQuery = query.Encode()
		// Global Home may already have discovered a shorter, unrelated shelf.
		// Replace both pages with links from the same movie section shelf.
		vars[page.variable] = more.String()
	}
}

type sweepSectionEvidence struct {
	JSON    bool
	Hubs    int
	Partial bool
}

func readSweepSectionEvidence(body []byte, partial bool) sweepSectionEvidence {
	var page struct {
		MediaContainer struct {
			Hub []json.RawMessage
		}
	}
	if json.Unmarshal(body, &page) != nil {
		return sweepSectionEvidence{Partial: partial}
	}
	return sweepSectionEvidence{JSON: true, Hubs: len(page.MediaContainer.Hub), Partial: partial}
}

// Fixture-backed reads must exercise the populated route, including the
// second hub page. Leave ordinary sweep status and body checks in place.
func sweepFixtureContract(request sweepRequest) Step {
	step := request.step
	switch {
	case request.restricted && request.key.Surface == "plex" && request.key.Method == http.MethodGet &&
		step.Path == plexMovieSectionHubs && (request.client.Name == "plex-web" || request.client.Name == "plex-android"):
		step.ExpectedStatus = http.StatusOK
		step.requiredSectionHubs = 3
	case step.Path == "{hubMore}" || step.Path == "{hubMoreP2}" ||
		strings.Contains(step.Path, "{studio}"):
		step.ExpectedStatus = http.StatusOK
		if sweepMethod(step) == http.MethodGet {
			step.Accept = func(body []byte) bool {
				var page struct {
					MediaContainer struct {
						Metadata []json.RawMessage
					}
				}
				return json.Unmarshal(body, &page) == nil && len(page.MediaContainer.Metadata) > 0
			}
		}
	case strings.Contains(step.Path, "{velaPageCollection}") ||
		strings.Contains(step.Path, "{velaHomeRow}") ||
		strings.Contains(step.Path, "{plexHistory}"):
		step.ExpectedStatus = http.StatusOK
	}
	return step
}

// Use the same producers as the client matrix, but run them immediately
// before each dependent sample on its restored worker.
func sweepClientFixtureSteps(request sweepRequest, vars map[string]string) []Step {
	path := request.step.Path
	switch request.key.Surface {
	case "plex":
		switch {
		case request.key.Method == http.MethodDelete && strings.Contains(path, "{plexHistory}"):
			delete(vars, "plexHistory")
			// The snapshot includes an owner history entry for this movie.
			// Every DELETE gets its own restored copy of the entry.
			return []Step{sweepPlexHistoryDiscovery(core.MovieKey(SweepAnchorMovie))}
		case strings.Contains(path, "{matrixPlexPlaylist"):
			delete(vars, "matrixPlexPlaylist")
			delete(vars, "matrixPlexPlaylistArt")
			delete(vars, "matrixPlexPlaylistItem")
			steps := sweepNamedFixtureSteps(request.client, "scratch playlist create")
			if strings.Contains(path, "{matrixPlexPlaylistItem}") {
				steps = append(steps, sweepNamedFixtureSteps(request.client, "scratch playlist item IDs")...)
			}
			return steps
		case strings.Contains(path, "{hubMore"), strings.Contains(path, "{movieGenreHub}"):
			delete(vars, "hubMore")
			delete(vars, "hubMoreP2")
			delete(vars, "movieGenreHub")
			discover := sweepPlexHubDiscovery()
			firstPaint := discover
			firstPaint.Name = "sweep prime movie hubs"
			firstPaint.Discover = nil
			return []Step{firstPaint, discover}
		}
	case "vela":
		if strings.Contains(path, "{velaEntry}") {
			// Move and remove run on separate restored workers. Discover
			// the second entry on the worker that will edit the playlist.
			delete(vars, "velaPlaylist")
			delete(vars, "velaEntry")
			return sweepNamedFixtureSteps(request.client, "scratch playlist create", "scratch playlist add entry", "scratch playlist detail")
		}
		if request.key.Method != http.MethodPost {
			break
		}
		switch path {
		case "/auth/device/approve":
			return sweepNamedFixtureSteps(request.client, "begin device login")
		case "/auth/device/poll":
			return sweepNamedFixtureSteps(request.client, "begin device login", "approve device login")
		case "/auth/quick-connect/approve":
			return sweepNamedFixtureSteps(request.client, "begin Quick Connect")
		case "/auth/quick-connect/poll":
			return sweepNamedFixtureSteps(request.client, "begin Quick Connect", "approve Quick Connect")
		case "/auth/refresh", "/auth/revoke":
			delete(vars, "velaScratchAccess")
			delete(vars, "velaScratchRefresh")
			return []Step{sweepVelaScratchSignIn()}
		}
	case "jellyfin", "emby":
		if strings.Contains(path, "{matrixPlaylistEntry}") {
			// The first saved playlist can be empty. Stock two entries so
			// moving the first to position one changes the order.
			delete(vars, "matrixPlaylist")
			delete(vars, "matrixPlaylistEntry")
			return sweepNamedFixtureSteps(request.client, "fixture POST create playlist", "fixture POST add playlist item", "fixture GET playlist items")
		}
		for _, method := range []string{http.MethodPost, http.MethodDelete} {
			variable := "matrixMB" + method
			if strings.Contains(path, "{"+variable+"}") {
				delete(vars, variable)
				return sweepNamedFixtureSteps(request.client, "fixture create viewer "+method)
			}
		}
		return sweepMediaBrowserPrerequisites(request, vars)
	}
	return nil
}

func sweepNamedFixtureSteps(client Client, names ...string) []Step {
	steps := make([]Step, 0, len(names))
	for _, name := range names {
		for _, step := range client.Steps {
			if step.Name == name {
				steps = append(steps, step)
				break
			}
		}
	}
	return steps
}

// MediaBrowser mutations are measured independently, on a freshly started
// worker. Recreate the prerequisites there and leave their work out of the
// measured request's trace.
func sweepMediaBrowserPrerequisites(request sweepRequest, vars map[string]string) []Step {
	if request.key.Surface != "jellyfin" && request.key.Surface != "emby" {
		return nil
	}
	path, _, _ := strings.Cut(request.step.Path, "?")
	switch path {
	case "/QuickConnect/Connect", "/QuickConnect/Authorize", "/Users/AuthenticateWithQuickConnect", "/Sessions/Logout":
		delete(vars, "quickConnectCode")
		delete(vars, "quickConnectSecret")
		steps := matrixMBQuickConnectSteps()
		switch path {
		case "/QuickConnect/Connect", "/QuickConnect/Authorize":
			if !strings.Contains(request.step.Path, "{quickConnect") {
				return nil // Other poll shapes use their own fixture.
			}
			return steps[:1]
		case "/Users/AuthenticateWithQuickConnect":
			return steps[:3]
		default:
			delete(vars, "mbQuickConnectToken")
			return steps[:4]
		}
	}
	action, sync := strings.CutPrefix(path, "/SyncPlay/")
	if !sync || request.key.Method != http.MethodPost {
		return nil
	}
	steps := matrixJellyfinPartySetup()
	switch action {
	case "New", "Ping":
		return nil
	case "Join":
		delete(vars, "mbParty")
		return steps
	case "Leave", "SetNewQueue", "SetIgnoreWait", "SetRepeatMode", "SetShuffleMode":
		return steps[:1]
	}
	position := "0"
	if action == "PreviousItem" {
		position = "1"
	}
	return append(steps[:1], Step{Name: "sweep SyncPlay queue", Method: http.MethodPost,
		Path: "/SyncPlay/SetNewQueue", Body: `{"PlayingQueue":["{movieId}","{episodeId}"],"PlayingItemPosition":` + position + `}`})
}

func sweepQuickConnect() Step {
	return Step{Name: "sweep Quick Connect", Method: http.MethodPost, Path: "/QuickConnect/Initiate",
		Discover: sweepDiscoverString("sweepQuickSecret", "Secret")}
}

func sweepPortalHeader(h http.Header, vars map[string]string) {
	h.Del("X-Ether-Admin-Token")
	h.Set("Authorization", "Bearer "+vars["token"])
}

func sweepOwnerHeader(h http.Header, vars map[string]string) {
	h.Del("X-Ether-Admin-Token")
	h.Set("Authorization", "Bearer "+vars["sweepOwner"])
}

func sweepPlexQueue(vars map[string]string) Step {
	return Step{Name: "sweep play queue", Method: http.MethodPost, Discover: func(values map[string]string, body []byte) {
		delete(values, "playQueueID")
		discoverPlayQueue(values, body)
	}, Path: "/playQueues?type=video&uri=" + url.QueryEscape("/library/metadata/"+vars["movieKey"])}
}

func sweepSpecialPath(key MatrixRouteKey) string {
	switch key.Pattern {
	case "/:/progress":
		return "/:/progress?key={movieKey}&identifier=com.plexapp.plugins.library&time=60000&state=paused"
	case "/:/rate":
		return "/:/rate?key={movieKey}&identifier=com.plexapp.plugins.library&rating=7"
	case "/:/scrobble":
		return "/:/scrobble?key={movieKey}&identifier=com.plexapp.plugins.library"
	case "/:/unscrobble":
		return "/:/unscrobble?key={movieKey}&identifier=com.plexapp.plugins.library"
	case "/hubs/items/{identifier}":
		return "/hubs/items/home.continue?X-Plex-Container-Start=0&X-Plex-Container-Size=24"
	case "/ether/api/discovery/overlays/canvas/{key}":
		return "/discovery/overlays/canvas/{consoleMovieKey}?userId={viewerId}"
	case "/ether/api/viewers/{id}/contact-info":
		return "/viewers/{sweepContactViewer}/contact-info"
	case "/ether/api/libraries/{id}/item/{ref}/art/{role}":
		ref := core.NewItemRef("community.example.matrixcatalogue", "music", "track-1")
		return "/libraries/{consoleLiveLibrary}/item/" + url.PathEscape(ref.String()) + "/art/poster"
	case "/playQueues/{pq}":
		return "/playQueues/{playQueueID}"
	case "/status/sessions/history/{history}":
		return "/status/sessions/history/{plexHistory}"
	case "/vela/v0/people/{id}":
		return "/people/{velaPerson}"
	case "/vela/v0/people/{id}/titles":
		return "/people/{velaPerson}/titles?libraryId={movieLibrary}&limit=24"
	case "/ether/api/outbound/connection":
		return "/outbound/connection?route=metadata&host=example.invalid"
	case "/vela/v0/calendar":
		return "/calendar?start=2026-11-28&end=2026-12-05&timezone=UTC"
	case "/vela/v0/libraries/{id}/jump":
		return "/libraries/{movieLibrary}/jump?sort=title&direction=asc"
	case "/vela/v0/collections/{id}/page":
		return "/collections/{velaPageCollection}/page?row={velaCollectionRow}"
	case "/vela/v0/rows/{id}":
		return "/rows/{velaHomeRow}?limit=24"
	}
	if key.Surface == "jellyfin" || key.Surface == "emby" {
		if key.Pattern == "/"+key.Surface+"/QuickConnect/Connect" {
			return "/QuickConnect/Connect?secret={sweepQuickSecret}"
		}
	}
	return ""
}

// prepareSweepRequest restores the worker and discovers any handles specific
// to that cold application. A timing confirmation uses the same preparation
// with a restart that always restores the fixture.
func (r *Runner) prepareSweepRequest(ctx context.Context, worker SweepWorker, viewer Viewer, request sweepRequest, repeat bool) (*session, string, bool, error) {
	prepared := r.session(viewer, request.client)
	s := &session{Viewer: prepared.Viewer, vars: maps.Clone(prepared.vars)}
	queue := request.key.Surface == "plex" && (request.key.Pattern == "/playQueues/{pq}" || strings.HasPrefix(request.step.Path, "/playQueues/{") || strings.Contains(request.step.Path, "{playQueueItemID}"))
	row := request.key.Surface == "vela" && (request.key.Pattern == "/vela/v0/rows/{id}" || strings.HasPrefix(request.step.Path, "/rows/{"))
	quick := strings.HasPrefix(request.step.Path, "/QuickConnect/Connect?") && strings.Contains(request.step.Path, "{sweepQuickSecret}")
	var velaHandle Step
	if request.key.Surface == "vela" {
		path, _, _ := strings.Cut(request.step.Path, "?")
		switch {
		case strings.Contains(request.step.Path, "cursor={collectionsCursor}"):
			delete(s.vars, "collectionsCursor")
			velaHandle = Step{Name: "sweep first collection page", Path: "/libraries/{movieLibrary}/collections?limit=100", Discover: discoverVelaCollectionsCursor}
		case path == "/interactions":
			delete(s.vars, "velaRowReceipt")
			velaHandle = Step{Name: "sweep visible row item", Path: "/rows?limit=24", Discover: discoverMatrixVelaRows}
		}
	}
	prerequisites := sweepClientFixtureSteps(request, s.vars)
	webCode := strings.Contains(request.step.Body, "{mbWebCode}")
	if repeat {
		if queue || quick || row || webCode || velaHandle.Path != "" || slices.ContainsFunc(prerequisites, func(step Step) bool {
			return sweepMethod(step) != http.MethodGet || step.Body != "" || step.Stream != 0
		}) {
			return s, "", false, errors.New("request needs stateful fixture setup")
		}
	}
	_, missing, pathOK := expand(request.step.Path, s.vars)
	var coldErr error
	needsCold := request.skip == "" && (pathOK || queue || row || quick || webCode || velaHandle.Path != "" || len(prerequisites) != 0)
	if needsCold {
		coldErr = worker.Cold(repeat)
	}
	if needsCold && coldErr == nil {
		// These handles refer to memory that is lost on restart.
		handle := velaHandle
		switch {
		case queue:
			delete(s.vars, "playQueueID")
			delete(s.vars, "playQueueItemID")
			handle = sweepPlexQueue(s.vars)
		case quick:
			// Poll secrets expire against the real clock. Start the
			// flow on the clone immediately before measuring it.
			delete(s.vars, "sweepQuickSecret")
			handle = sweepQuickConnect()
		case row:
			handle = Step{Name: "sweep row handle", Path: "/rows?limit=24", Discover: discoverSweepVelaRows}
			delete(s.vars, "velaHomeRow")
			if strings.Contains(request.step.Path, "{matrixVelaRow}") {
				delete(s.vars, "matrixVelaRow")
				delete(s.vars, "matrixVelaRowCursor")
				handle = Step{Name: "sweep bootstrap handle", Path: "/bootstrap", Discover: discoverMatrixVelaRow}
			}
			// Settle the first visit's background work before obtaining
			// the revision-bound handle used by the measured request.
			prime := handle
			prime.Name = "sweep prime row visit"
			prime.Discover = nil
			prerequisites = append(prerequisites, prime)
		}
		if handle.Path != "" {
			prerequisites = append(prerequisites, handle)
		}
		for _, handle := range prerequisites {
			res := r.doAt(ctx, "sweep-setup", request.client, s, handle, worker.Port)
			trace, _, err := worker.Trace(res.Tag)
			switch {
			case res.Skipped != "" || !res.outcome().success() || res.Status < 200 || res.Status >= 300:
				coldErr = fmt.Errorf("%s failed (HTTP %d)", handle.Name, res.Status)
			case repeat && (res.partialHome || res.sweepNoStore || res.retryAfter || res.Status == http.StatusPartialContent):
				coldErr = fmt.Errorf("%s did not return a complete response", handle.Name)
			case err != nil:
				coldErr = fmt.Errorf("%s: %w", handle.Name, err)
			case trace.Tag == "":
				coldErr = fmt.Errorf("%s has no database trace", handle.Name)
			case handle.Path == "/auth/sign-in" && s.vars["velaScratchAccess"] == "":
				coldErr = fmt.Errorf("%s did not return an access grant", handle.Name)
			case trace.Unsettled:
				coldErr = fmt.Errorf("%s background work did not settle", handle.Name)
			}
			if coldErr != nil {
				break
			}
		}
		if coldErr == nil && webCode {
			if worker.IssueWebCode == nil {
				coldErr = errors.New("worker has no web sign-in code issuer")
			} else {
				s.vars["mbWebCode"], coldErr = worker.IssueWebCode(ctx, s.Viewer.ID)
			}
		}
		_, missing, pathOK = expand(request.step.Path, s.vars)
	}
	return s, missing, pathOK, coldErr
}
