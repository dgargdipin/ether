package perfharness

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

func (request sweepRequest) priority() int {
	// Get the reported regression into the streamed results even on runs
	// that time out before the rest of the inventory can be replayed.
	if request.client.Name == "plex-web" && request.step.Path == "/library/sections/{movieSection}/collections?X-Plex-Container-Size=50" {
		return -1
	}
	return staticSweepRank(request.key)
}

func (request sweepRequest) variantName() string {
	switch {
	case request.restricted:
		return request.client.Name + " restricted"
	case request.variant:
		return request.client.Name
	}
	return ""
}

// sweepHomePaths are the Home requests of each surface, relative to the
// client's mount and without the query: Plex Home, section hubs and progress
// shelves; Vela bootstrap and rows; Jellyfin and Emby views, resume, next up
// and latest.
var sweepHomePaths = map[string]*regexp.Regexp{
	"plex":     regexp.MustCompile(`^/(hubs|hubs/promoted|hubs/home/[^/]+|hubs/continueWatching(/.*)?|hubs/items/home\.ether\.started|hubs/sections/[^/]+(/continueWatching/items|/popular)?|library/(sections/[^/]+/)?onDeck)$`),
	"vela":     regexp.MustCompile(`^/(bootstrap|rows(/[^/]+)?)$`),
	"jellyfin": regexp.MustCompile(`(?i)^/(UserViews|Users/[^/]+/Views|UserItems/Resume|Users/[^/]+/Items/Resume|Shows/NextUp|Items/Latest|Users/[^/]+/Items/Latest)$`),
	"emby":     regexp.MustCompile(`(?i)^/(UserViews|Users/[^/]+/Views|UserItems/Resume|Users/[^/]+/Items/Resume|Shows/NextUp|Items/Latest|Users/[^/]+/Items/Latest)$`),
}

// sweepRestrictedSurfaces serve nothing but the viewer's own catalogue:
// every Stremio read (manifest, catalog pages, meta and streams) is
// filtered by the viewer's policy.
var sweepRestrictedSurfaces = map[string]bool{"stremio": true}

func sweepRestrictedRequest(request sweepRequest) bool {
	if sweepRestrictedSurfaces[request.key.Surface] {
		return request.key.Method == http.MethodGet || request.key.Method == http.MethodHead
	}
	return sweepHomeRequest(request) || sweepRestrictedPlexDecision(request)
}

func sweepRestrictedPlexDecision(request sweepRequest) bool {
	if request.key.Surface != "plex" || request.client.Name != "plex-appletv" ||
		(request.key.Method != http.MethodGet && request.key.Method != http.MethodHead) {
		return false
	}
	return request.key.Pattern == plexDecisionFixture ||
		request.key.Pattern == "/{ttype:video|music|audio|subtitles}/:/transcode/universal/decision"
}

const restrictedPlexDecisionMovie = "restrictedPlexDecisionMovie"

func (r *Runner) discoverRestrictedPlexDecision(ctx context.Context, viewer Viewer, client Client) error {
	prepared := r.session(viewer, client)
	delete(prepared.vars, restrictedPlexDecisionMovie)
	discovery := &session{Viewer: prepared.Viewer, vars: maps.Clone(prepared.vars)}
	delete(discovery.vars, "movieSection")
	delete(discovery.vars, "movieKey")
	for _, step := range []Step{
		{Name: "restricted decision section", Path: "/library/sections", Discover: discoverPlexSections},
		{Name: "restricted decision movie", Path: "/library/sections/{movieSection}/all?type=1&sort=titleSort&X-Plex-Container-Start=0&X-Plex-Container-Size=60", Discover: discoverPlexItem("movieKey", "movie")},
	} {
		result := r.do(ctx, "sweep-setup", client, discovery, step)
		if result.Status != http.StatusOK || result.Err != "" {
			return fmt.Errorf("%s discovery for %s failed (HTTP %d)", step.Name, client.Name, result.Status)
		}
	}
	movie := discovery.vars["movieKey"]
	if movie == "" {
		return fmt.Errorf("restricted decision discovery for %s returned no visible movie", client.Name)
	}
	prepared.vars[restrictedPlexDecisionMovie] = movie
	return nil
}

func restrictedPluginHubSection(request sweepRequest) string {
	if !request.restricted || request.key.Surface != "plex" || request.skip != "" ||
		(request.key.Method != http.MethodGet && request.key.Method != http.MethodHead) {
		return ""
	}
	path, _, _ := strings.Cut(request.step.Path, "?")
	switch path {
	case "/hubs/sections/{pluginSection}":
		return "pluginSection"
	case "/hubs/sections/{pluginCollectionSection}":
		return "pluginCollectionSection"
	}
	return ""
}

// Discover section access with the measured viewer. Only the explicit share
// policy can turn an absent owner section into a required denial.
func (r *Runner) prepareRestrictedPluginHubs(ctx context.Context, viewer Viewer, requests []sweepRequest) error {
	discovered := make(map[string][]plexSectionDirectory)
	for i := range requests {
		request := &requests[i]
		variable := restrictedPluginHubSection(*request)
		if variable == "" {
			continue
		}
		client := request.client
		prepared := r.session(viewer, client)
		ownerSection := prepared.vars[variable]
		id, err := strconv.ParseInt(ownerSection, 10, 64)
		if err != nil || id <= 0 {
			return fmt.Errorf("%s: missing owner fixture section %s", client.Name, variable)
		}
		sections, ok := discovered[client.Name]
		if !ok {
			discovery := &session{Viewer: prepared.Viewer, vars: maps.Clone(prepared.vars)}
			res := r.do(ctx, "sweep-setup", client, discovery, Step{
				Name: "restricted plugin section discovery",
				Path: "/library/sections",
				Accept: func(body []byte) bool {
					sections, ok = readPlexSections(body)
					return ok
				},
			})
			if res.Status != http.StatusOK || res.Err != "" {
				return fmt.Errorf("%s: restricted plugin section discovery failed (HTTP %d)", client.Name, res.Status)
			}
			discovered[client.Name] = sections
		}
		visible := slices.ContainsFunc(sections, func(section plexSectionDirectory) bool { return section.Key == ownerSection })
		allowed := len(viewer.AllowedLibraries) == 0 || slices.Contains(viewer.AllowedLibraries, core.LibraryID(id))
		if visible != allowed {
			return fmt.Errorf("%s: restricted viewer section %s (%d) visible=%t, share allows=%t", client.Name, variable, id, visible, allowed)
		}
		if allowed {
			request.step.ExpectedStatus = http.StatusOK
		} else {
			request.step.ExpectedStatus = http.StatusNotFound
			request.step.Name += " (outside viewer share)"
		}
	}
	return nil
}

func sweepHomeRequest(request sweepRequest) bool {
	home := sweepHomePaths[request.key.Surface]
	if home == nil || request.key.Method != http.MethodGet && request.key.Method != http.MethodHead {
		return false
	}
	path, _, _ := strings.Cut(request.key.Pattern, "?")
	path = strings.TrimPrefix(path, request.client.SharedPrefix)
	path = strings.TrimPrefix(path, request.client.Prefix)
	return home.MatchString(path)
}

// sweepRestrictedSession signs the restricted viewer in to client and
// gives it the owner's discovered fixture parameters, keeping its own
// identity and sign-in.
func (r *Runner) sweepRestrictedSession(ctx context.Context, viewer Viewer, client Client, owner *session) (*session, error) {
	s := r.session(viewer, client)
	for k, v := range owner.vars {
		if client.Surface == "stremio" {
			switch k {
			case "movieMeta", "seriesMeta", "stremioPoster", "stremioTicket":
				continue // Restricted discovery must supply its own titles and grants.
			}
		}
		if _, own := s.vars[k]; !own {
			s.vars[k] = v
		}
	}
	if client.SignIn != nil {
		delete(s.vars, "token")
		res := r.do(ctx, "sweep-setup", client, s, *client.SignIn)
		if res.Err != "" || s.vars["token"] == "" {
			return nil, fmt.Errorf("%s %s %s: restricted fixture sign-in failed (HTTP %d)", client.Name, sweepMethod(*client.SignIn), client.SignIn.Path, res.Status)
		}
	}
	if sweepRestrictedSurfaces[client.Surface] {
		// Every read of this surface replays as the restricted viewer, so
		// its titles come from that viewer's own lists: the owner's first
		// title can be one the restricted viewer is not allowed to open.
		for _, step := range client.Steps {
			if step.Discover != nil && sweepMethod(step) == http.MethodGet && step.Stream == 0 {
				r.do(ctx, "sweep-setup", client, s, step)
			}
		}
	}
	return s, nil
}

func (request sweepRequest) variantID() string {
	if !request.variant || (request.step.Body == "" && request.step.sweepSkip == "" && request.step.sweepVariant == "") {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(request.step.Body+"\n"+request.step.sweepSkip+"\n"+request.step.sweepVariant)))
}

func (request sweepRequest) sampleKey(phase string) SweepKey {
	return SweepKey{MatrixRouteKey: request.key, Phase: phase, Client: request.variantName(), Variant: request.variantID()}
}

func (request sweepRequest) phases() []string {
	// A second destructive command would see a library changed by the
	// first. Measure commands once against the original worker clone.
	if request.variant && request.key.Method != http.MethodGet && request.key.Method != http.MethodHead {
		return []string{"cold"}
	}
	return []string{"cold", "warm"}
}

func (request sweepRequest) registration(result Result) MatrixRouteKey {
	if !request.variant {
		return request.key
	}
	method, pattern, _ := strings.Cut(result.Route, " ")
	return MatrixRouteKey{request.key.Surface, method, pattern}
}

func sweepSkip(skips map[MatrixRouteKey]string, key, registered MatrixRouteKey) string {
	for _, candidate := range []MatrixRouteKey{
		registered, key, {key.Surface, "*", registered.Pattern},
	} {
		if reason := skips[candidate]; reason != "" {
			return reason
		}
	}
	if key.Method == http.MethodHead {
		return skips[MatrixRouteKey{key.Surface, http.MethodGet, registered.Pattern}]
	}
	return ""
}

func (r *Runner) sweepClientRequests(client Client, s *session, skips map[MatrixRouteKey]string) []sweepRequest {
	var requests []sweepRequest
	mount := client.SharedPrefix + client.Prefix
	steps := client.Steps
	if client.SignIn != nil {
		steps = append([]Step{*client.SignIn}, steps...)
	}
	for _, step := range steps {
		// Cold and warm are supplied by the sweep itself.
		if step.ColdHome {
			continue
		}
		if step.Headers != nil {
			step.sweepVariant += step.Name
		}
		method := sweepMethod(step)
		key := MatrixRouteKey{client.Surface, method, mount + step.Path}
		relative, _, _ := expand(step.Path, s.vars)
		path, _, _ := strings.Cut(mount+relative, "?")
		regMethod, pattern, matched := strings.Cut(r.matrixRoute(client.Surface, method, path), " ")
		reason := sweepSkip(skips, key, MatrixRouteKey{client.Surface, regMethod, pattern})
		if reason == "" && matched {
			reason = sweepSkip(skips, MatrixRouteKey{client.Surface, method, pattern}, MatrixRouteKey{client.Surface, regMethod, pattern})
		}
		if reason == "" {
			reason = step.sweepSkip
		}
		step.Discover = nil
		requests = append(requests, sweepRequest{key: key, client: client, step: step, skip: reason, variant: true})
	}
	return requests
}
