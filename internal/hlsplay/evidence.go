package hlsplay

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

type producerRow struct {
	Session    string     `json:"session"`
	Index      int        `json:"segmentIndex"`
	Generation uint64     `json:"generation"`
	ProducedAt *time.Time `json:"producedAt,omitempty"`
	SHA256     string     `json:"sha256,omitempty"`
}

type ProducerSnapshot struct {
	SHA256            string        `json:"sha256,omitempty"`
	Resolved          []producerRow `json:"resolved,omitempty"`
	UnresolvedIndices []int         `json:"unresolvedIndices,omitempty"`
	Error             string        `json:"error,omitempty"`
}

// Read once. Both the splice check and the runner use this mapping, even if the
// observer continues writing after playback ends.
func (p *player) captureProducerEvidence(r *Report) *ProducerSnapshot {
	snapshot := &ProducerSnapshot{}
	data, err := os.ReadFile(p.c.ProducerEvidence)
	var rows []producerRow
	switch {
	case err != nil:
		snapshot.Error = "producer evidence unavailable"
	case os.WriteFile(filepath.Join(p.c.Output, "producer-evidence.private.json"), data, 0600) != nil:
		snapshot.Error = "could not save producer evidence"
	default:
		sum := sha256.Sum256(data)
		snapshot.SHA256 = hex.EncodeToString(sum[:])
		if json.Unmarshal(data, &rows) != nil || rows == nil {
			snapshot.Error = "could not read producer evidence"
			rows = nil
		}
	}
	byIndex := make(map[int][]producerRow)
	for _, row := range rows {
		if row.Session == r.Session {
			byIndex[row.Index] = append(byIndex[row.Index], row)
		}
	}
	conflict := false
	for i := range r.Segments {
		segment := &r.Segments[i]
		var matches []producerRow
		for _, row := range byIndex[segment.Index] {
			row.SHA256 = strings.ToLower(row.SHA256)
			if row.Generation == 0 || (row.SHA256 != "" && row.SHA256 != segment.SHA256) ||
				(row.ProducedAt != nil && row.ProducedAt.After(segment.ReceivedAt)) {
				continue
			}
			// Repeated identical observations carry the same evidence.
			if !slices.ContainsFunc(matches, func(other producerRow) bool {
				sameTime := row.ProducedAt == nil && other.ProducedAt == nil ||
					row.ProducedAt != nil && other.ProducedAt != nil && row.ProducedAt.Equal(*other.ProducedAt)
				return row.Generation == other.Generation && sameTime && row.SHA256 == other.SHA256
			}) {
				matches = append(matches, row)
			}
		}
		// A hash match identifies the received artifact when other rows only
		// identify the index. Without it, distinct plausible rows are ambiguous.
		if slices.ContainsFunc(matches, func(row producerRow) bool { return row.SHA256 != "" }) {
			matches = slices.DeleteFunc(matches, func(row producerRow) bool { return row.SHA256 == "" })
		}
		if len(matches) != 1 {
			snapshot.UnresolvedIndices = append(snapshot.UnresolvedIndices, segment.Index)
			conflict = conflict || len(matches) > 1
			continue
		}
		segment.Generation = matches[0].Generation
		snapshot.Resolved = append(snapshot.Resolved, matches[0])
	}
	if snapshot.Error == "" && len(snapshot.UnresolvedIndices) > 0 {
		snapshot.Error = "producer evidence is missing for some received segments"
		if conflict {
			snapshot.Error = "producer evidence conflicts for some received segments"
		}
	}
	return snapshot
}
