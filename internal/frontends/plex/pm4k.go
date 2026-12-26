package plex

import (
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

func pm4kClient(pr *Request) bool {
	return pr != nil && (strings.EqualFold(pr.Product, "PM4K") || strings.EqualFold(pr.Product, "Plex for Kodi"))
}

// PM4K merges the container attributes into the Home hub on refresh.
// A numeric key replaces its paging URL, including the shelf token.
// Adapt only the response copy so impressions retain the producer IDs.
func pm4kResponse(path string, mc *model.MediaContainer) *model.MediaContainer {
	if strings.HasPrefix(path, "/library/collections/") && strings.HasSuffix(path, "/children") {
		out := *mc
		out.Key = ""
		return &out
	}
	if len(mc.Hub) == 0 || !(path == "/hubs" || path == "/hubs/promoted" || strings.HasPrefix(path, "/hubs/sections/")) {
		return mc
	}
	out := *mc
	out.Hub = slices.Clone(mc.Hub)
	for i := range out.Hub {
		// PM4K strips the last numeric component before tracking refreshes
		// and scroll positions. Give collection.156 a PMS-style instance
		// suffix so it doesn't collapse to "collection" with every other row.
		h := &out.Hub[i]
		if id, ok := strings.CutPrefix(h.HubIdentifier, "collection."); ok {
			if _, err := strconv.ParseUint(id, 10, 64); err == nil {
				h.HubIdentifier += "." + id
			}
		}
	}
	return &out
}
