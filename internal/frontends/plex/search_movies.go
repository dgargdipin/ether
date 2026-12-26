package plex

import (
	"sort"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

type wireSearchTitle struct {
	metadata *model.Metadata
	score    float64
	position int
}

func uniqueHubSearchTitles(hubs []model.Hub) {
	var rows []wireSearchTitle
	for _, hub := range hubs {
		for i := range hub.Metadata {
			rows = append(rows, wireSearchTitle{metadata: &hub.Metadata[i], score: searchMetadataScore(&hub.Metadata[i])})
		}
	}
	duplicates := duplicateWireSearchTitles(rows)
	at := 0
	for i := range hubs {
		hub := &hubs[i]
		before := len(hub.Metadata)
		hub.Metadata = keepUniqueSearchRows(hub.Metadata, duplicates[at:at+before])
		at += before
		removed := before - len(hub.Metadata)
		hub.Size -= removed
		if removed > 0 && hub.TotalSize != nil {
			hub.TotalSize = model.Ptr(*hub.TotalSize - removed)
		}
	}
}

func searchMetadataScore(md *model.Metadata) float64 {
	score, _ := strconv.ParseFloat(md.Score, 64)
	return score
}

func uniqueSearchRows[T any](rows []T, title func(int, *T) wireSearchTitle) []T {
	candidates := make([]wireSearchTitle, len(rows))
	for i := range rows {
		candidates[i] = title(i, &rows[i])
	}
	return keepUniqueSearchRows(rows, duplicateWireSearchTitles(candidates))
}

// Plex may discover a shared Plex GUID during rendering even for rows with
// unrelated catalogue keys. Keep the highest-scoring row and maintain the
// response order of the survivors.
func duplicateWireSearchTitles(rows []wireSearchTitle) []bool {
	candidates := rows[:0]
	for i, row := range rows {
		if row.metadata != nil && strings.HasPrefix(row.metadata.Key, "/library/metadata/") {
			row.position = i
			candidates = append(candidates, row)
		}
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		if candidates[i].score != candidates[j].score {
			return candidates[i].score > candidates[j].score
		}
		return len(candidates[i].metadata.Media) > len(candidates[j].metadata.Media)
	})
	duplicates := make([]bool, len(rows))
	keys := make(map[string]bool, len(candidates))
	for _, row := range candidates {
		key := row.metadata.RatingKey
		if key == "" {
			key = row.metadata.Key
		}
		duplicates[row.position] = keys[key]
		keys[key] = true
	}
	type typedGUID struct{ typ, guid string }
	guids := make(map[typedGUID]bool, len(candidates))
	for _, row := range candidates {
		if duplicates[row.position] || row.metadata.GUID == "" {
			continue
		}
		key := typedGUID{row.metadata.Type, row.metadata.GUID}
		duplicates[row.position] = guids[key]
		guids[key] = true
	}
	return duplicates
}

func keepUniqueSearchRows[T any](rows []T, duplicates []bool) []T {
	n := 0
	for i := range rows {
		if !duplicates[i] {
			rows[n] = rows[i]
			n++
		}
	}
	clear(rows[n:])
	return rows[:n]
}
