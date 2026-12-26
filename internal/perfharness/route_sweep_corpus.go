package perfharness

import (
	"maps"
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/conform"
	"github.com/braedonsaunders/ether/internal/conform/mediabrowser"
	pms "github.com/braedonsaunders/ether/internal/conform/plex"
)

// sweepCorpora uses the same request definitions that name the checked-in
// captures. Captured IDs are aliases for objects of the same kind in the
// sweep fixture. Response bodies from the reference server are never replayed.
func sweepCorpora(profileDir string, bases []Client) ([]Client, error) {
	var corpus []Client
	for _, base := range bases {
		switch base.Name {
		case "plex-appletv":
			for _, profile := range slices.Sorted(maps.Keys(pms.Clients())) {
				for _, format := range []string{profile, profile + "-json"} {
					corpus = append(corpus, sweepCorpusClient(base, "PMS "+format, format, pms.Corpus()))
				}
			}
		case "infuse-jellyfin", "emby-sdk":
			protocol, err := mediabrowser.Load(base.Surface, filepath.Join(profileDir, base.Surface))
			if err != nil {
				return nil, err
			}
			for _, profile := range slices.Sorted(maps.Keys(protocol.Clients())) {
				corpus = append(corpus, sweepCorpusClient(base, "Capture "+profile, profile+"-json", protocol.Corpus(profile)))
			}
		}
	}
	return corpus, nil
}

var sweepCorpusTemplates = strings.NewReplacer("{{", "{", "}}", "}", "${", "{")

// Captured Infuse references retain their role in the request, including
// collection folders, series and episodes. Other profiles use role names.
var sweepCorpusAliases = map[string]string{
	"section": "movieSection", "personKey": "actorId", "personTagKey": "actorTagKey",
	"user_id": "userId", "item_id": "movieId", "parent_id": "moviesView",
	"media_source_id": "movieId", "quick_connect_secret": "sweepQuickSecret",
	"access_token": "token", "id_1": "userId", "id_2": "moviesView", "id_3": "showsView",
	"id_5": "seriesId", "id_8": "seasonId", "id_4": "episodeId",
	"id_27": "movieId", "id_38": "movieId", "id_42": "movieId", "id_49": "movieId",
	"id_57": "movieId", "id_106": "episodeId", "id_110": "episodeId",
	"id_113": "episodeId", "id_117": "episodeId", "id_121": "episodeId",
}

func sweepCorpusTemplate(value string) string {
	return templateVar.ReplaceAllStringFunc(sweepCorpusTemplates.Replace(value), func(token string) string {
		if alias := sweepCorpusAliases[token[1:len(token)-1]]; alias != "" {
			return "{" + alias + "}"
		}
		return token
	})
}

func sweepCorpusClient(base Client, name, format string, corpus []conform.Request) Client {
	base.Name, base.Steps, base.SignIn = name, nil, nil
	for _, request := range corpus {
		step := Step{
			Name: request.Name, Method: request.Method, Class: classStatic,
			Path: sweepCorpusTemplate(request.Path), Body: sweepCorpusTemplate(string(request.Body)),
			ExpectedStatus: request.ExpectedStatus,
		}
		if request.FixtureOnly {
			step.sweepSkip = "reference capture marks this request fixture-only; its original preconditions are outside the sweep fixture"
		}
		if request.RangeKind != "" {
			step.Name += " (" + request.RangeKind + " range)"
			step.sweepVariant = request.RangeKind
			if request.RangeKind == "captured" {
				step.sweepSkip = "captured byte range requires the exact source file"
			} else if strings.HasPrefix(step.Path, "/Videos/") || strings.HasPrefix(step.Path, "/Audio/") {
				step.sweepSkip = "byte range requires a resolved media source"
			}
		}
		step.Headers = func(h http.Header, vars map[string]string) {
			for key, values := range request.Headers[format] {
				// Keep the fixture session's authentication and device identity
				// where the profile only has a redacted/template value.
				if key == "X-Plex-Token" || key == "X-Emby-Token" {
					continue
				}
				if key == "X-Plex-Client-Identifier" {
					continue
				}
				var bound []string
				for _, value := range values {
					expanded, _, ok := expand(sweepCorpusTemplate(value), vars)
					if ok {
						bound = append(bound, expanded)
					}
				}
				if len(bound) != 0 {
					h[key] = bound
				}
			}
			switch request.RangeKind {
			case "start":
				h.Set("Range", "bytes=0-63")
			case "middle":
				h.Set("Range", "bytes=64-127")
			case "suffix":
				h.Set("Range", "bytes=-64")
			}
		}
		base.Steps = append(base.Steps, step)
	}
	return base
}

func sweepContractSteps(client Client) []Step {
	var paths []string
	var steps []Step
	if client.Name == "infuse-jellyfin" || client.Name == "emby-sdk" {
		steps = append(steps,
			Step{Name: "Quick Connect poll without a secret", Path: "/QuickConnect/Connect", ExpectedStatus: http.StatusBadRequest},
			Step{Name: "Quick Connect poll with an invalid secret", Path: "/QuickConnect/Connect?secret=AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA", ExpectedStatus: http.StatusUnauthorized},
		)
	}
	switch client.Name {
	case "plex-appletv":
		const page = "X-Plex-Container-Start=0&X-Plex-Container-Size=24"
		for _, path := range []string{
			"/hubs/sections/{showSection}?includeMeta=1&count=12",
			"/hubs/sections/{showSection}/continueWatching/items?" + page,
			"/hubs/sections/{showSection}/popular?" + page,
			"/library/sections/{showSection}/onDeck?" + page,
		} {
			steps = append(steps,
				Step{Name: "show section GET " + path, Method: http.MethodGet, Path: path, Class: classHome},
				Step{Name: "show section HEAD " + path, Method: http.MethodHead, Path: path, Class: classHome},
			)
		}
	case "plex-web":
		// Plex Web's Collections tab, plus the section dispatcher leaves
		// and browse/detail requests checked by the PMS and Plex goldens.
		const section = "/library/sections/{movieSection}/"
		paths = []string{
			section + "collections?X-Plex-Container-Size=50",
			section + "collections",
			section + "collections?X-Plex-Container-Start=50&X-Plex-Container-Size=50",
			section + "all?type=1&sort=titleSort&includeMeta=1&X-Plex-Container-Start=0&X-Plex-Container-Size=10",
			section + "all?type=1&sort=titleSort&X-Plex-Container-Start=0&X-Plex-Container-Size=10",
			section + "all?sort=addedAt:asc", section + "all?sort=addedAt:desc", section + "all?sort=updatedAt:desc",
			section + "categories?type=1", section + "firstCharacter?type=1", section + "recommended",
			section + "genre?type=1", section + "year?type=1", section + "decade?type=1",
			section + "studio?type=1", section + "contentRating?type=1",
			section + "country?type=1", section + "label?type=1", section + "sorts?type=1",
			section + "filters?type=1", section + "genre/Action?type=1&X-Plex-Container-Size=50",
			section + "year/{year}?type=1&X-Plex-Container-Size=50",
			section + "decade/{decade}?type=1&X-Plex-Container-Size=50",
			section + "studio/{studio}?type=1&X-Plex-Container-Size=50",
			"/library/sections/{movieSection}?includeDetails=1",
			"/library/sections/{showSection}/all",
			"/hubs/sections/{movieSection}", "/hubs/sections/{showSection}?includeMeta=1&count=12",
			"/library/collections/{collectionKey}/children",
			"/library/metadata/{movieKey}?includeExtras=1&checkFiles=1&asyncAugmentMetadata=1",
			"/library/metadata/{movieKey}?includeExtras=1",
			"/library/metadata/{showKey}?includeChildren=1&includeOnDeck=1",
			"/library/metadata/{showKey}/children", "/library/metadata/{seasonKey}/children",
			"/library/metadata/{showKey}/grandchildren", "/library/metadata/{showKey}/allLeaves",
			"/library/metadata/{movieKey}/related", "/library/metadata/{movieKey}/similar",
			"/playlists", "/playlists/all?playlistType=video", "/playlists/{playlistKey}",
			"/playlists/{playlistKey}/items?X-Plex-Container-Start=0&X-Plex-Container-Size=50",
		}
	case "infuse-jellyfin", "emby-sdk":
		// Retain the filter and pagination shapes asserted by MediaBrowser
		// browse tests. Substitute fixture search data to exercise hydration.
		paths = []string{
			"/Items?IncludeItemTypes=Movie&Fields=SortName&Recursive=true&SortBy=SortName&Limit=50",
			"/Items?Recursive=true&MinCommunityRating=7.5&OfficialRatings=PG-13%7CDE-16&Studios=Sweep%20Studio&MinRuntimeTicks=600000000&SortBy=PremiereDate&SortOrder=Descending",
			"/Items?Recursive=true&IncludeItemTypes=Movie,Series&MinCommunityRating=7.5&Studios=Sweep%20Studio&SearchTerm=Star&StartIndex=24&Limit=24&SortBy=PremiereDate&SortOrder=Descending",
			"/Items?IncludeItemTypes=Playlist&Limit=10",
		}
	case "vela":
		// Calendar, collection detail and library pagination contracts.
		paths = []string{
			"/calendar?timezone=America/Toronto&start=2026-12-02&end=2026-12-09",
			"/libraries/{movieLibrary}/collections?limit=1",
			"/libraries/{movieLibrary}/collections?limit=100&cursor={collectionsCursor}",
			"/libraries/{movieLibrary}/items?limit=24&sort=title&direction=asc",
			"/collections/{velaCollection}?limit=1", "/collections/{velaPageCollection}/page?row={velaCollectionRow}",
		}
	}

	for _, path := range paths {
		steps = append(steps, Step{Name: "client contract " + path, Path: path, Class: classBrowse})
	}
	return steps
}
