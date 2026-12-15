package plex

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

const episodeCountShelfParam = "etherHideEpisodeCount"

func isEpisodeCountShelfLink(path, hub string) bool {
	return path == "/hubs/items" || strings.HasPrefix(path, "/hubs/items/") ||
		path == "/hubs/home/recentlyAdded" || strings.HasSuffix(path, "/continueWatching/items") ||
		strings.HasPrefix(path, "/library/sections/") && (strings.HasSuffix(path, "/recentlyAdded") || strings.HasSuffix(path, "/all")) ||
		strings.HasPrefix(path, "/library/metadata/") && hub != ""
}

func withoutRowEpisodeCounts(items []model.Metadata) []model.Metadata {
	presentation := frontend.RowPresentation{HideEpisodeCount: true}
	out := slices.Clone(items)
	for index := range out {
		item := &out[index]
		if presentation.HidesEpisodeCount(frontend.MediaType(item.Type)) {
			item.LeafCount = nil
			item.ViewedLeafCount = nil
		}
	}
	return out
}

func requiresEpisodeCounts(product string) bool {
	// Plex Web and desktop clients use leafCount for the Mark as Watched
	// action and treat a positive viewedLeafCount without a total as watched.
	switch strings.ToLower(strings.TrimSpace(product)) {
	case "plex web", "plex desktop", "plex for mac", "plex for windows", "plex for linux", "plex htpc":
		return true
	default:
		return false
	}
}

func marshalResponse(v any, pr *Request, fields, elements map[string]bool) ([]byte, error) {
	if mc, ok := v.(*model.MediaContainer); ok && pr.hideUnwatchedEpisodeCounts {
		v = withoutUnwatchedEpisodeCounts(mc)
	}
	if len(fields) > 0 || len(elements) > 0 {
		return model.MarshalWithExclusions(v, pr.Format, fields, elements)
	}
	return model.Marshal(v, pr.Format)
}

// Only copy the response's item tree. Home and other cached data can also
// be read by clients with counts enabled.
func withoutUnwatchedEpisodeCounts(mc *model.MediaContainer) *model.MediaContainer {
	out := *mc
	out.Metadata = posterCountItems(mc.Metadata)
	out.Hub = posterCountHubs(mc.Hub)
	out.SearchResult = slices.Clone(mc.SearchResult)
	for i := range out.SearchResult {
		if item := out.SearchResult[i].Metadata; item != nil {
			copy := posterCountItem(*item)
			out.SearchResult[i].Metadata = &copy
		}
	}
	return &out
}

func posterCountItems(items []model.Metadata) []model.Metadata {
	out := slices.Clone(items)
	for i := range out {
		out[i] = posterCountItem(out[i])
	}
	return out
}

func posterCountHubs(hubs []model.Hub) []model.Hub {
	out := slices.Clone(hubs)
	for i := range out {
		out[i].Metadata = posterCountItems(out[i].Metadata)
	}
	return out
}

func posterCountItem(item model.Metadata) model.Metadata {
	if (item.Type == "show" || item.Type == "season") && item.LeafCount != nil {
		// As in Replex, omitting leafCount suppresses the episode badge.
		// Keep viewedLeafCount for clients that use it for partial progress.
		// Keep both real counts on fully watched items: their difference is
		// already zero, and clients can still check whether they match.
		if item.ViewedLeafCount == nil || *item.ViewedLeafCount < *item.LeafCount {
			item.LeafCount = nil
		}
	}
	if item.Children != nil {
		children := *item.Children
		children.Metadata = posterCountItems(children.Metadata)
		item.Children = &children
	}
	if item.Related != nil {
		related := *item.Related
		related.Hub = posterCountHubs(related.Hub)
		item.Related = &related
	}
	return item
}
