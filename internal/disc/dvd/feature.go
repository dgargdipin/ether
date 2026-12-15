package dvd

import (
	"iter"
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
		feature := MainFeature{Title: titleIndex + 1}
		for cell := range titleCells(d.TitleSets[title.VTS], title.Number) {
			feature.Targets = append(feature.Targets, disc.DVDTarget{
				Title: feature.Title, VTS: title.VTS, PGC: cell.pgc,
				FirstSector: cell.FirstSector, LastSector: cell.LastSector,
			})
			feature.Duration = cell.start + cell.Duration
		}
		if len(feature.Targets) > 0 && feature.Duration > best.Duration {
			best = feature
		}
	}
	return best, len(best.Targets) > 0 && best.Duration > 0
}

// partEntry validates the PTT reference and returns its first playable cell.
func (set *TitleSet) partEntry(part Part) (*PGC, int) {
	pgc := index(set.Chains, part.PGC)
	if pgc == nil {
		return nil, 0
	}
	first := int(index(pgc.Programs, part.Program))
	if first <= 0 || first > len(pgc.Cells) {
		return nil, 0
	}
	cell := pgc.Cells[first-1]
	if cell.LastSector < cell.FirstSector || (cell.angleBlock() && cell.blockMode() != 1) {
		return nil, 0
	}
	return pgc, first
}

type titleCell struct {
	Cell
	pgc, number int
	start       time.Duration
}

// titleCells walks the title's chains in PTT order, from each chain's first
// valid entry. Later chapters in the same chain index the same playback path.
func titleCells(set *TitleSet, local int) iter.Seq[titleCell] {
	return func(yield func(titleCell) bool) {
		if set == nil {
			return
		}
		var start time.Duration
		seen := make(map[int]bool)
		for _, part := range index(set.Parts, local) {
			if seen[part.PGC] {
				continue
			}
			pgc, first := set.partEntry(part)
			if pgc == nil {
				continue
			}
			seen[part.PGC] = true
			for i, cell := range pgc.Cells[first-1:] {
				if cell.LastSector < cell.FirstSector || (cell.angleBlock() && cell.blockMode() != 1) {
					continue
				}
				if !yield(titleCell{Cell: cell, pgc: part.PGC, number: first + i, start: start}) {
					return
				}
				start += cell.Duration
			}
		}
	}
}
