package debrid

import (
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

var (
	reLeadingTags   = regexp.MustCompile(`^(?:\s*\[[^\]]*\])+`)
	reTitledEpisode = regexp.MustCompile(`(?i)^(.*?\pL.*?)[\s._-]+S(\d{1,3})[\s._-]?E(\d{1,4})\b`)
)

// titledEpisode returns the show title a file name carries in front of its
// own SxxEyy number, or "" for a name of any other form. A name such as
// "03.Home" or "S01E03.Home" has an episode title there, not a show title.
func titledEpisode(filePath string, ep core.EpisodeNumber) string {
	base := path.Base(strings.ReplaceAll(filePath, "\\", "/"))
	m := reTitledEpisode.FindStringSubmatch(reLeadingTags.ReplaceAllString(base, ""))
	if m == nil {
		return ""
	}
	season, _ := strconv.Atoi(m[2])
	episode, _ := strconv.Atoi(m[3])
	if season != ep.Season || episode != ep.Episode {
		return ""
	}
	return releaseparse.Parse(m[1] + ".S01E01").Title
}

// ownShowFile settles a tie in a pack that holds several shows. When every
// file that fits the episode names a show and exactly one of them names the
// wanted one, that file is taken. Otherwise pick, the file chosen without
// looking at titles, stays.
func ownShowFile(pick File, videos []File, target *core.ReleaseTarget, ep core.EpisodeNumber, comparable func(File) bool) File {
	if len(videos) < 2 || len(target.PackTitles) == 0 {
		return pick
	}
	own := func(f File) bool {
		title := titledEpisode(f.Path, ep)
		return title != "" && slices.ContainsFunc(target.PackTitles, func(known string) bool { return releaseparse.TitlesMatch(title, known) })
	}
	if titledEpisode(pick.Path, ep) == "" || own(pick) {
		return pick
	}
	var match File
	count := 0
	for _, f := range videos {
		if comparable(f) && own(f) {
			match = f
			count++
		}
	}
	// A provider that already holds only some files cannot hand out the others.
	if count != 1 || pick.selected && !match.selected {
		return pick
	}
	for _, f := range videos {
		if comparable(f) && fitsEpisode(f, target) && titledEpisode(f.Path, ep) == "" {
			return pick
		}
	}
	return match
}

// fitsEpisode reports whether f's own numbering, in any form, is the target's.
func fitsEpisode(f File, target *core.ReleaseTarget) bool {
	for _, cand := range targetEpisodeCandidates(target) {
		if classicPackEpisodeMatches(f.Path, cand.Season, cand.Episode) {
			return true
		}
	}
	alone := *target
	alone.FileName = ""
	_, err := chooseFile([]File{f}, &alone, false)
	return err == nil
}
