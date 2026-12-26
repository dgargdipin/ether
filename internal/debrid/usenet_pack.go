package debrid

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
	"github.com/braedonsaunders/ether/internal/releasename"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// packUnit is one episode-sized thing in a Usenet season pack: a plain
// video file or one archive set. Names are what the episode is read from.
type packUnit struct {
	name    string
	bytes   int64
	files   map[*nzb.File]bool
	archive bool // an archive set, whose members' names the NZB does not show
}

// PackNamer writes real file names (read from PAR2 or the first articles)
// into an obfuscated NZB's subjects. Implemented by *stream.Engine.
type PackNamer interface {
	NameFiles(ctx context.Context, releaseID string, nzbData []byte) ([]byte, error)
}

// minUnnamedBytes is the size below which an unidentified file (an nfo, a
// sample part) is not worth probing.
const minUnnamedBytes = 1 << 20

// episodeNZB is EpisodeNZB for a release whose files may be obfuscated:
// unidentifiable big files are named first when a namer is set.
func (x *Indexer) episodeNZB(ctx context.Context, r core.Release, data []byte) ([]byte, error) {
	if x.packNamer != nil && hasUnnamedFiles(data) {
		named, err := x.packNamer.NameFiles(ctx, r.ID, data)
		if err != nil {
			return nil, err
		}
		data = named
	}
	return PackEpisodeNZB(data, r)
}

func hasUnnamedFiles(data []byte) bool {
	doc, err := nzb.Parse(data)
	if err != nil {
		return false
	}
	for _, f := range doc.Files {
		if (f.Info.Kind == nzb.KindUnknown || (f.Obfuscated && f.Info.Kind != nzb.KindPar2)) && f.Bytes() >= minUnnamedBytes {
			return true
		}
	}
	return false
}

// NeedsExactFileNaming reports whether an explicit ExactFile selection failed
// against an NZB that still has obfuscated or unidentified files whose real
// PAR2/yEnc names have not been probed yet.
func NeedsExactFileNaming(data []byte, t *core.ReleaseTarget) bool {
	if t == nil || t.ExactFile == "" {
		return false
	}
	doc, err := nzb.Parse(data)
	if err != nil {
		return false
	}
	if t.FileIndex != nil {
		i := *t.FileIndex
		if i < 0 || i >= len(doc.Files) {
			return false
		}
		f := doc.Files[i]
		return f.Obfuscated || f.Info.Kind == nzb.KindUnknown
	}
	for _, f := range doc.Files {
		if f.Obfuscated || f.Info.Kind == nzb.KindUnknown {
			return true
		}
	}
	return false
}

func coreTrackToNZB(t *core.TrackHint) *nzb.TrackHint {
	if t == nil || (t.Number <= 0 && strings.TrimSpace(t.Title) == "") {
		return nil
	}
	return &nzb.TrackHint{
		Disc:   t.Disc,
		Number: t.Number,
		Title:  strings.TrimSpace(t.Title),
	}
}

func episodeHintForTarget(t *core.ReleaseTarget, singleOK bool) nzb.EpisodeHint {
	hint := nzb.EpisodeHint{
		Season:   t.Season,
		Episode:  t.Episode,
		Absolute: t.AbsoluteEpisode,
		SingleOK: singleOK,
	}
	for _, n := range t.Aliases {
		if n.Season > 0 && n.Episode > 0 {
			hint.Aliases = append(hint.Aliases, [2]int{n.Season, n.Episode})
		}
	}
	return hint
}

// unnamedPackFiles counts unidentified non-sample, non-extra files that may
// hold episodes whose real names are not yet visible in the NZB. When the NZB
// contains any file >= minUnnamedBytes, tiny unidentified clutter is ignored;
// otherwise all unidentified files count (matching small synthetic NZBs).
func unnamedPackFiles(doc *nzb.NZB) int {
	hasLarge := false
	for _, f := range doc.Files {
		if f.Bytes() >= minUnnamedBytes {
			hasLarge = true
			break
		}
	}
	n := 0
	for _, f := range doc.Files {
		if f.Info.Kind != nzb.KindUnknown || f.Info.Sample || f.Info.Extra {
			continue
		}
		if hasLarge && f.Bytes() < minUnnamedBytes {
			continue
		}
		n++
	}
	return n
}

// unitNamesEpisode reports whether a pack unit's filename explicitly names an
// episode (as opposed to being obfuscated or season-only).
func unitNamesEpisode(name string, t *core.ReleaseTarget) bool {
	if nzb.IsObfuscated(name) {
		return false
	}
	info := releaseparse.Parse(name)
	if len(info.Episodes) > 0 || len(info.AbsoluteEpisodes) > 0 || info.AirDate != "" {
		return true
	}
	if _, ok := releaseparse.ClassicPackEpisode(name+".mkv", t.Season); ok {
		return true
	}
	for _, a := range t.Aliases {
		if _, ok := releaseparse.ClassicPackEpisode(name+".mkv", a.Season); ok {
			return true
		}
	}
	return false
}

// PackEpisodeNZB narrows the NZB of a Usenet episode pack to the release's
// target episode. A season pack always narrows. A range pack (S01E59-E70)
// narrows too, unless it holds a single playable file (such as a combined
// S01E01E02.mkv or one obfuscated file) that does not contradict the target;
// a single archive set keeps all volumes and receives an episode hint with
// SingleOK so the stream engine picks the wanted episode when multiple
// episodes are inside and still plays a sole obfuscated member.
func PackEpisodeNZB(data []byte, r core.Release) ([]byte, error) {
	if r.Info.FullSeason || r.Target == nil || r.Target.AllowNonVideo || r.Target.Episode <= 0 {
		return EpisodeNZB(data, r.Target)
	}
	doc, err := nzb.ParseMedia(data)
	if err != nil {
		return nil, err
	}
	units := packUnits(doc)
	unknowns := unnamedPackFiles(doc)
	switch {
	case len(units) == 0 && unknowns == 1:
		return data, nil
	case len(units) == 1 && unknowns == 0:
		u := units[0]
		if unitNamesEpisode(u.name, r.Target) && len(pickPackUnits(units, r.Target)) == 0 {
			return nil, fmt.Errorf("usenet range pack has no file for S%02dE%02d: %w", r.Target.Season, r.Target.Episode, core.ErrNotAvailable)
		}
		if u.archive {
			info := releaseparse.Parse(u.name)
			if (len(info.Seasons) > 0 && !targetAllowsSeason(r.Target, info.Seasons)) || !fileCourMatchesTarget(u.name+".mkv", r.Target) {
				return nil, fmt.Errorf("usenet range pack has no file for S%02dE%02d: %w", r.Target.Season, r.Target.Episode, core.ErrNotAvailable)
			}
			hint := episodeHintForTarget(r.Target, true)
			out, ok := doc.SubsetMeta(func(*nzb.File) bool { return true }, map[string]string{nzb.MetaEpisode: hint.String()})
			if !ok {
				return nil, fmt.Errorf("usenet range pack has no file for S%02dE%02d: %w", r.Target.Season, r.Target.Episode, core.ErrNotAvailable)
			}
			return out, nil
		}
		return data, nil
	}
	return episodeNZBDoc(doc, r.Target)
}

// EpisodeNZB narrows the NZB of a Usenet season pack to the files of the
// wanted episode (its video, or its archive set, plus its PAR2 index).
// The stream engine then plays that episode like any single-episode
// release. A pack with no file for the episode wraps core.ErrNotAvailable.
func EpisodeNZB(data []byte, t *core.ReleaseTarget) ([]byte, error) {
	if t != nil && t.AllowNonVideo && (t.FileIndex != nil || t.ExactFile != "") {
		return exactFileNZB(data, t)
	}
	if t != nil && t.AllowNonVideo && (t.Member != "" || t.MemberIndex != nil || coreTrackToNZB(t.Track) != nil || nzb.IsNonVideoMIME(t.MIME)) {
		return nonVideoNZB(data, t)
	}
	if t != nil && t.Episode <= 0 && (len(t.MovieTitles) > 0 || len(t.WantedLanguages) > 0) {
		doc, err := nzb.ParseMedia(data)
		if err != nil {
			return nil, err
		}
		hint := nzb.MovieHint{
			Titles:           t.MovieTitles,
			Year:             t.MovieYear,
			WantedLanguages:  t.WantedLanguages,
			OriginalLanguage: t.OriginalLanguage,
		}
		out, ok := doc.SubsetMeta(func(f *nzb.File) bool {
			return true // the engine arbitrates after learning the complete playable file list
		}, map[string]string{nzb.MetaMovie: hint.String()})
		if !ok {
			return nil, core.ErrWrongContent
		}
		return out, nil
	}
	if t == nil || t.Episode <= 0 {
		return data, nil
	}
	doc, err := nzb.ParseMedia(data)
	if err != nil {
		return nil, err
	}
	return episodeNZBDoc(doc, t)
}

func episodeNZBDoc(doc *nzb.NZB, t *core.ReleaseTarget) ([]byte, error) {
	units := packUnits(doc)
	chosen := pickPackUnits(units, t)
	var extra map[string]string
	if len(chosen) == 0 && t.CrosswalkPack == nil {
		// No file name carries the episode, but an archive set whose name
		// says nothing may hold the season. Keep it whole and tell the stream
		// engine which member to play; it rejects the release if none matches.
		chosen = opaqueArchives(units, t)
		hint := episodeHintForTarget(t, false)
		extra = map[string]string{nzb.MetaEpisode: hint.String()}
	} else {
		// A narrowed archive set whose own name covers multiple episodes
		// (for example, S01E59-E64.rar inside a larger pack) may hold each
		// episode as a separate member or as one combined obfuscated file.
		for _, u := range chosen {
			if u.archive && len(releaseparse.Parse(u.name).Episodes) > 1 {
				hint := episodeHintForTarget(t, true)
				extra = map[string]string{nzb.MetaEpisode: hint.String()}
				break
			}
		}
	}
	if len(chosen) == 0 {
		return nil, fmt.Errorf("usenet season pack has no file for S%02dE%02d: %w", t.Season, t.Episode, core.ErrNotAvailable)
	}
	keep := map[*nzb.File]bool{}
	var stems []string
	for _, u := range chosen {
		stems = append(stems, strings.ToLower(u.name))
		for f := range u.files {
			keep[f] = true
		}
	}
	// PAR2 files named after the episode, and the pack's index when the
	// episode has none of its own. The index also lists the other episodes;
	// the engine's integrity check looks up the stream's file by name and
	// never consults those entries. Recovery volumes are never kept: they
	// span the whole pack and nothing here repairs.
	own := map[*nzb.File]bool{}
	ownIndex := false
	for _, f := range doc.Files {
		if f.Info.Kind != nzb.KindPar2 || nzb.IsPar2Volume(f.Name) {
			continue
		}
		for _, stem := range stems {
			if strings.HasPrefix(strings.ToLower(f.Name), stem) {
				own[f] = true
				ownIndex = true
			}
		}
	}
	packIndex := nzb.Par2Index(doc.Files)
	out, ok := doc.SubsetMeta(func(f *nzb.File) bool {
		return keep[f] || own[f] || (!ownIndex && f == packIndex)
	}, extra)
	if !ok {
		return nil, fmt.Errorf("usenet season pack has no file for S%02dE%02d: %w", t.Season, t.Episode, core.ErrNotAvailable)
	}
	return out, nil
}

// exactFileNZB narrows an NZB to one explicitly selected file — by NZB
// document index (FileIndex, the order a release_files listing returns) or
// by name (ExactFile, full name or unique basename) — plus its archive set
// when the file is one volume of one, its PAR2 index and recovery volumes. This is how a
// plugin's file choice is honoured on Usenet as ChooseFile honours it on
// debrid.
func exactFileNZB(data []byte, t *core.ReleaseTarget) ([]byte, error) {
	doc, err := nzb.ParseMedia(data)
	if err != nil {
		return nil, err
	}
	var selected *nzb.File
	if t.FileIndex != nil {
		i := *t.FileIndex
		if i < 0 || i >= len(doc.Files) {
			return nil, fmt.Errorf("usenet fileIndex %d outside file list of %d: %w", i, len(doc.Files), core.ErrWrongContent)
		}
		selected = doc.Files[i]
		if t.ExactFile != "" && !exactNZBFileMatches(selected, t.ExactFile) {
			return nil, wrongContentIndexError(i, selected, t.ExactFile)
		}
	} else {
		var matches []*nzb.File
		for _, f := range doc.Files {
			if !f.RepairOnly && exactNZBFileMatches(f, t.ExactFile) {
				matches = append(matches, f)
			}
		}
		if len(matches) != 1 {
			return nil, fmt.Errorf("usenet file %q matched %d files: %w", t.ExactFile, len(matches), core.ErrWrongContent)
		}
		selected = matches[0]
	}
	if releasename.IsExecutableFile(selected.Name) {
		return nil, core.ErrNotMediaFile
	}

	if selected.RepairOnly {
		return nil, fmt.Errorf("usenet file %q is reserved for repair: %w", selected.Name, core.ErrWrongContent)
	}

	// Serve loose posted files as raw bytes. For archive files, keep and
	// unwrap the archive set unless the caller explicitly asked for a raw
	// wrapper-archive MIME with no member selector.
	unwrapArchive := selected.Info.Kind.IsArchive() &&
		(!nzb.IsArchiveMIME(t.MIME) || t.Member != "" || t.MemberIndex != nil || coreTrackToNZB(t.Track) != nil)
	rawFile := !unwrapArchive

	keep := map[*nzb.File]bool{selected: true}
	stems := []string{strings.ToLower(strings.TrimSuffix(selected.Name, path.Ext(selected.Name)))}
	if orig := selected.OriginalName(); orig != "" && orig != selected.Name {
		if stem := strings.ToLower(strings.TrimSuffix(orig, path.Ext(orig))); stem != "" && stem != stems[0] {
			stems = append(stems, stem)
		}
	}
	if unwrapArchive {
		for _, s := range nzb.GroupSets(doc.Files) {
			for _, v := range s.Volumes {
				if v == selected {
					for _, vol := range s.Volumes {
						keep[vol] = true
					}
					stems = append(stems, strings.ToLower(s.Name))
				}
			}
		}
	}
	own := map[*nzb.File]bool{}
	ownIndex := false
	for _, f := range doc.Files {
		if f.Info.Kind != nzb.KindPar2 || nzb.IsPar2Volume(f.Name) {
			continue
		}
		for _, stem := range stems {
			if strings.HasPrefix(strings.ToLower(f.Name), stem) {
				own[f] = true
				ownIndex = true
			}
		}
	}
	packIndex := nzb.Par2Index(doc.Files)
	hint := nzb.NonVideoHint{
		ExplicitFile: true,
		ExactFile:    selected.Name,
		RawFile:      rawFile,
		Member:       strings.TrimSpace(t.Member),
		MemberIndex:  t.MemberIndex,
		Track:        coreTrackToNZB(t.Track),
		MIME:         nzb.NormalizeMIME(t.MIME),
	}
	extra := map[string]string{nzb.MetaNonVideo: hint.String()}
	if pw := strings.TrimSpace(t.ArchivePassword); pw != "" && doc.Password() == "" {
		extra["password"] = pw
	}
	// Keep the original selection's cache slots stable. Recovery volumes
	// go after all formerly selected files, regardless of their source order.
	var selectedFiles, recovery []*nzb.File
	for _, f := range doc.Files {
		switch {
		case keep[f] || own[f] || (!ownIndex && f == packIndex):
			selectedFiles = append(selectedFiles, f)
		case f.Info.Kind == nzb.KindPar2 && nzb.IsPar2Volume(f.Name):
			volume := *f
			volume.RepairOnly = true
			recovery = append(recovery, &volume)
		}
	}
	doc.Files = append(selectedFiles, recovery...)
	out, ok := doc.SubsetMeta(func(*nzb.File) bool { return true }, extra)
	if !ok {
		return nil, fmt.Errorf("usenet release has no file %q: %w", t.ExactFile, core.ErrWrongContent)
	}
	return out, nil
}

// nonVideoNZB annotates an NZB with ether-nonvideo metadata so the stream
// engine selects the requested non-video member or media-MIME file (loose or
// archived) instead of running video-only heuristics.
func nonVideoNZB(data []byte, t *core.ReleaseTarget) ([]byte, error) {
	doc, err := nzb.ParseMedia(data)
	if err != nil {
		return nil, err
	}
	hint := nzb.NonVideoHint{
		Member:      strings.TrimSpace(t.Member),
		MemberIndex: t.MemberIndex,
		Track:       coreTrackToNZB(t.Track),
		MIME:        nzb.NormalizeMIME(t.MIME),
	}
	extra := map[string]string{nzb.MetaNonVideo: hint.String()}
	if pw := strings.TrimSpace(t.ArchivePassword); pw != "" && doc.Password() == "" {
		extra["password"] = pw
	}
	out, ok := doc.SubsetMeta(func(f *nzb.File) bool { return true }, extra)
	if !ok {
		return nil, fmt.Errorf("usenet release has no files: %w", core.ErrNoUsableFile)
	}
	return out, nil
}

func exactNZBFileMatches(f *nzb.File, want string) bool {
	if f == nil {
		return false
	}
	if exactNZBNameMatches(f.Name, want) {
		return true
	}
	if orig := f.OriginalName(); orig != "" && orig != f.Name && exactNZBNameMatches(orig, want) {
		return true
	}
	return false
}

func wrongContentIndexError(i int, f *nzb.File, want string) error {
	orig := f.OriginalName()
	if orig != "" && orig != f.Name {
		return fmt.Errorf("usenet file at index %d is %q (subject %q), not %q: %w", i, f.Name, orig, want, core.ErrWrongContent)
	}
	actual := f.Name
	if actual == "" {
		actual = orig
	}
	return fmt.Errorf("usenet file at index %d is %q, not %q: %w", i, actual, want, core.ErrWrongContent)
}

func exactNZBNameMatches(name, want string) bool {
	want = strings.ReplaceAll(strings.TrimSpace(want), "\\", "/")
	name = strings.ReplaceAll(strings.TrimSpace(name), "\\", "/")
	if name == "" || want == "" {
		return false
	}
	if strings.TrimPrefix(name, "/") == strings.TrimPrefix(want, "/") {
		return true
	}
	// NZB file names carry no directories, so a torrent-style path the
	// plugin learned elsewhere still selects by its basename.
	return path.Base(name) == path.Base(want)
}

// opaqueArchives returns the archive sets whose names carry no episode (an
// obfuscated base name), the ones that may hold a whole season. A set whose
// name does give a season or cour must be the target's: "Show.S02.rar" of a
// complete-series pack never stands in for season 1, whose classic-numbered
// "05 - Title.mkv" member would otherwise match S01E05.
func opaqueArchives(units []packUnit, t *core.ReleaseTarget) []packUnit {
	var out []packUnit
	for _, u := range units {
		info := releaseparse.Parse(u.name)
		if !u.archive || len(info.Episodes) > 0 || len(info.AbsoluteEpisodes) > 0 {
			continue
		}
		if len(info.Seasons) > 0 && !targetAllowsSeason(t, info.Seasons) || !fileCourMatchesTarget(u.name+".mkv", t) {
			continue
		}
		out = append(out, u)
	}
	return out
}

func packUnits(doc *nzb.NZB) []packUnit {
	var units []packUnit
	var vols []*nzb.File
	for _, f := range doc.Files {
		switch {
		case f.Info.Kind == nzb.KindVideo && !f.Info.Sample && !f.Info.Extra:
			name := strings.TrimSuffix(f.Name, path.Ext(f.Name))
			units = append(units, packUnit{name: name, bytes: f.Bytes(), files: map[*nzb.File]bool{f: true}})
		case f.Info.Kind.IsArchive():
			vols = append(vols, f)
		}
	}
	for _, s := range nzb.GroupSets(vols) {
		if len(s.Volumes) == 0 || s.Volumes[0].Info.Sample {
			continue
		}
		u := packUnit{name: s.Name, bytes: s.Bytes(), files: map[*nzb.File]bool{}, archive: true}
		for _, v := range s.Volumes {
			u.files[v] = true
		}
		units = append(units, u)
	}
	return units
}

// pickPackUnits returns the plausible units for the target episode. Keeping
// multiple versions lets playback retry the same episode after a bad probe.
func pickPackUnits(units []packUnit, t *core.ReleaseTarget) []packUnit {
	if rules := t.CrosswalkPack; rules != nil {
		var chosen []packUnit
		for _, u := range units {
			info := releaseparse.Parse(u.name)
			if releaseparse.CrosswalkPackFileMatches(info, u.name, rules) {
				chosen = append(chosen, u)
			}
		}
		return chosen
	}
	sized := make([]releaseparse.PackSizedFile, 0, len(units))
	for _, u := range units {
		if fileCourMatchesTarget(u.name+".mkv", t) {
			sized = append(sized, releaseparse.PackSizedFile{Path: u.name + ".mkv", Size: u.bytes})
		}
	}
	sizeGate := releaseparse.NewPackEpisodeSizeGate(sized, t.Season, t.Cour)

	var best, seasonCounted []packUnit
	for _, u := range units {
		if !fileCourMatchesTarget(u.name+".mkv", t) || !sizeGate.Accept(u.name+".mkv", u.bytes) {
			continue
		}
		info := releaseparse.Parse(u.name)
		ok := releaseparse.EpisodeMatches(info, t.Season, t.Episode) ||
			(t.AbsoluteEpisode > 0 && releaseparse.EpisodeMatchesAbsolute(info, t.AbsoluteEpisode)) ||
			(t.Season > 0 && len(info.Episodes) == 0 && len(info.AbsoluteEpisodes) == 0 && releaseparse.EpisodeMatchesAirDateString(info, t.AirDate)) ||
			(len(info.Episodes) == 0 && classicPackEpisodeMatches(u.name+".mkv", t.Season, t.Episode))
		if !ok && info.Cour == 0 {
			for _, n := range t.Aliases {
				if releaseparse.EpisodeMatches(info, n.Season, n.Episode) {
					ok = true
					break
				}
			}
		}
		if info.Cour > 0 && t.Cour == info.Cour && t.CourEpisode > 0 {
			if releaseparse.EpisodeMatches(info, t.Season, t.CourEpisode) ||
				releaseparse.EpisodeMatchesAbsolute(info, t.CourEpisode) {
				best = append(best, u)
				continue
			}
			// A unit numbered within the season ("S04.Part.2.S04E17")
			// stands in only when none carries the cour-relative number.
			if ok && !info.CourRelative && releaseparse.EpisodeMatches(info, t.Season, t.Episode) {
				seasonCounted = append(seasonCounted, u)
			}
			continue
		}
		if ok {
			best = append(best, u)
		}
	}
	if best == nil {
		return seasonCounted
	}
	return best
}
