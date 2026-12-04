package dvd

import (
	"time"

	"github.com/braedonsaunders/ether/internal/disc"
)

// MainFeature is the authored title with the longest presentation. Targets
// are its cells in playback order, using the first angle where a block offers
// alternatives. They are the same selections the DVD engine hands to
// Disc.Playback as authored navigation enters each cell.
type MainFeature struct {
	Title    int
	Duration time.Duration
	Targets  []disc.DVDTarget
}

// ResolveMainFeature returns the DVD's main movie according to its IFO title
// map and PGC cell tables. Empty or malformed title references are ignored.
func ResolveMainFeature(d *Disc) (MainFeature, bool) {
	if d == nil {
		return MainFeature{}, false
	}
	var best MainFeature
	for titleIndex, title := range d.Titles {
		set := d.TitleSets[title.VTS]
		if set == nil {
			continue
		}
		parts := index(set.Parts, title.Number)
		seenPGC := make(map[int]bool)
		feature := MainFeature{Title: titleIndex + 1}
		for _, part := range parts {
			if part.PGC <= 0 || seenPGC[part.PGC] {
				continue
			}
			seenPGC[part.PGC] = true
			pgc := index(set.Chains, part.PGC)
			if pgc == nil {
				continue
			}
			for _, cell := range pgc.Cells {
				if cell.angleBlock() && cell.blockMode() != 1 {
					continue
				}
				if cell.LastSector < cell.FirstSector {
					continue
				}
				feature.Targets = append(feature.Targets, disc.DVDTarget{
					Title: titleIndex + 1, VTS: title.VTS, PGC: part.PGC,
					FirstSector: cell.FirstSector, LastSector: cell.LastSector,
				})
				feature.Duration += cell.Duration
			}
		}
		if len(feature.Targets) > 0 && feature.Duration > best.Duration {
			best = feature
		}
	}
	return best, len(best.Targets) > 0 && best.Duration > 0
}
