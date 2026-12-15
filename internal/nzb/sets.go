package nzb

import (
	"path"
	"sort"
	"strings"
)

// Set is the ordered volumes of one archive (RAR, 7z, ZIP or plain split).
type Set struct {
	Kind   Kind
	Family ArchiveFamily
	// Fallback marks another layout of the same naming family and set name.
	Fallback bool
	// Name is the lower-cased set name shared by the volumes
	// ("movie.2024" for movie.2024.part01.rar, "movie.mkv" for movie.mkv.001).
	Name string
	// NewStyle is true for .partNN.rar and .z01+.zip sets.
	NewStyle bool
	// Volumes in order; gaps are listed in Missing. The files' Info is left
	// untouched (a part00/.000 set keeps numbering from -1), so grouping the
	// same files again gives the same result and concurrent callers do not
	// write shared files.
	Volumes []*File
	// Missing lists absent 0-based volume numbers below the highest present.
	Missing []int
	// Duplicates are additional postings for the same volume slots.
	Duplicates     []*File
	hasAllArticles bool
}

// Bytes sums the listed sizes of the set's volumes.
func (s *Set) Bytes() int64 {
	var n int64
	for _, f := range s.Volumes {
		n = addListedBytes(n, f.Bytes())
	}
	return n
}

// Complete reports whether no volume is missing (as far as names tell).
func (s *Set) Complete() bool { return len(s.Missing) == 0 }

// ArchiveFamily describes how a file name identifies archive volume positions.
type ArchiveFamily uint8

const (
	archiveLegacyRAR ArchiveFamily = iota
	archivePartRAR
	archiveStandalone
	archiveNumbered
	archiveWinZip
)

// setKey identifies the legacy naming groups used for segment-count repair.
type setKey struct {
	kind     Kind
	name     string
	newStyle bool
}

type archiveSetKey struct {
	kind   Kind
	name   string
	family ArchiveFamily
}

func archiveFamily(f *File, winZip bool) ArchiveFamily {
	switch f.Info.Kind {
	case KindRAR:
		if f.Info.NewStyle {
			return archivePartRAR
		}
		return archiveLegacyRAR
	case KindZIP:
		if f.Info.NewStyle || (winZip && hasArchiveSuffix(f.Name, ".zip")) {
			return archiveWinZip
		}
		if hasArchiveSuffix(f.Name, ".zip") {
			return archiveStandalone
		}
	case KindSevenZip:
		if hasArchiveSuffix(f.Name, ".7z") {
			return archiveStandalone
		}
	}
	return archiveNumbered
}

func hasArchiveSuffix(name, ext string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(name)), ext)
}

// ArchiveSets groups archive volumes by naming family and orders them.
func (n *NZB) ArchiveSets() []*Set {
	return GroupSets(n.Files)
}

// GroupSets groups archive volumes into ordered sets. Preferred layouts are
// listed largest first, followed by alternate layouts.
func GroupSets(files []*File) []*Set {
	winZip := map[string]bool{}
	for _, f := range files {
		if f.Info.Kind == KindZIP && f.Info.NewStyle {
			winZip[f.Info.SetName] = true
		}
	}
	groups := map[archiveSetKey][]*File{}
	var order []archiveSetKey
	for _, f := range files {
		if !f.Info.Kind.IsArchive() || f.Info.Volume < -1 {
			continue
		}
		k := archiveSetKey{f.Info.Kind, f.Info.SetName, archiveFamily(f, winZip[f.Info.SetName])}
		if _, ok := groups[k]; !ok {
			order = append(order, k)
		}
		groups[k] = append(groups[k], f)
	}
	var sets []*Set
	for _, k := range order {
		layouts := buildLayouts(k, groups[k])
		for i, s := range layouts {
			s.Fallback = i > 0
			sets = append(sets, s)
		}
	}
	sort.SliceStable(sets, func(i, j int) bool {
		if sets[i].Fallback != sets[j].Fallback {
			return !sets[i].Fallback
		}
		return sets[i].Bytes() > sets[j].Bytes()
	})
	return sets
}

// A repeated leading volume with a different article layout starts another
// candidate. Keep subsequent volumes with that posting. Equivalent leading
// reposts can remain together and supply article alternates.
func buildLayouts(k archiveSetKey, files []*File) []*Set {
	firstVol := 0
	for _, f := range files {
		firstVol = min(firstVol, f.Info.Volume)
	}
	var layouts []*Set
	var first *File
	start := 0
	for i, f := range files {
		if f.Info.Volume != firstVol || (k.family == archiveWinZip && !f.Info.NewStyle) {
			continue
		}
		if first != nil && !sameLayout(first, f) {
			layouts = append(layouts, buildSet(k, files[start:i]))
			start = i
		}
		first = f
	}
	layouts = append(layouts, buildSet(k, files[start:]))
	sort.SliceStable(layouts, func(i, j int) bool {
		a, b := layouts[i], layouts[j]
		if a.Complete() != b.Complete() {
			return a.Complete()
		}
		if a.hasAllArticles != b.hasAllArticles {
			return a.hasAllArticles
		}
		return a.Bytes() > b.Bytes()
	})
	return layouts
}

func buildSet(k archiveSetKey, files []*File) *Set {
	s := &Set{Kind: k.kind, Name: k.name, Family: k.family, NewStyle: k.family == archivePartRAR || k.family == archiveWinZip, hasAllArticles: true}
	// In a .z01/.z02/.../.zip set, the plain .zip file (Info.NewStyle == false)
	// is the final volume after the highest .zNN volume.
	zSplitTailVol := -1
	if k.family == archiveWinZip {
		maxZ := -1
		for _, f := range files {
			if f.Info.NewStyle && f.Info.Volume > maxZ {
				maxZ = f.Info.Volume
			}
		}
		if maxZ >= 0 {
			zSplitTailVol = maxZ + 1
		}
	}
	volOf := func(f *File) int {
		if zSplitTailVol >= 0 && !f.Info.NewStyle && f.Info.Volume == 0 {
			return zSplitTailVol
		}
		return f.Info.Volume
	}
	// Lowest volume number present; part00/.000 numbering starts at -1.
	minVol := 0
	for _, f := range files {
		if v := volOf(f); v < minVol {
			minVol = v
		}
	}
	byVol := map[int]*File{}
	for _, f := range files {
		v := volOf(f) - minVol
		if _, ok := byVol[v]; ok {
			s.Duplicates = append(s.Duplicates, f)
			continue
		}
		byVol[v] = f
	}
	maxVol := -1
	for v := range byVol {
		if v > maxVol {
			maxVol = v
		}
	}
	// A WinZip .z01/.z02/... split set always closes with a plain .zip volume
	// holding the Central Directory; flag it as missing when absent.
	if zSplitTailVol >= 0 {
		if tail := zSplitTailVol - minVol; tail > maxVol {
			maxVol = tail
		}
	}
	for v := 0; v <= maxVol; v++ {
		f, ok := byVol[v]
		if !ok {
			s.Missing = append(s.Missing, v)
			continue
		}
		s.Volumes = append(s.Volumes, f)
		s.hasAllArticles = s.hasAllArticles && len(f.Segments) > 0 && f.SegmentCount() == len(f.Segments)
	}
	return s
}

// IsPar2Volume reports whether name is a PAR2 recovery volume
// ("x.vol03+04.par2") rather than an index file ("x.par2").
func IsPar2Volume(name string) bool {
	m := rePar2.FindStringSubmatch(strings.ToLower(path.Base(strings.ReplaceAll(name, `\`, "/"))))
	return m != nil && m[2] != ""
}

// Par2Index returns the PAR2 index file among files: the smallest file
// classified as PAR2 that is not a recovery volume (preferring one that is
// not a sample's), or nil. The index holds only metadata packets (file
// names, sizes, hashes), typically a few KB.
func Par2Index(files []*File) *File {
	var best *File
	for _, f := range files {
		if f.Info.Kind != KindPar2 || IsPar2Volume(f.Name) || len(f.Segments) == 0 {
			continue
		}
		if best == nil || (best.Info.Sample && !f.Info.Sample) ||
			(best.Info.Sample == f.Info.Sample && f.Bytes() < best.Bytes()) {
			best = f
		}
	}
	return best
}
