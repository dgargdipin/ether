package identify

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// parsedName is what name parsing extracts from a file stem plus its
// folder context, before any search.
type parsedName struct {
	Title    string // movie title, or show title for an episode
	Year     int
	IsTV     bool
	Season   int // -1 when unknown
	Episodes []int
	Absolute []int
	AirDate  string
	Edition  string
	Height   int
	// MovieSignals is true when the name carries a year, scene/release
	// markers, or sits in a folder named like the file: evidence this
	// is meant to be a movie rather than a home video.
	MovieSignals bool
	AnimeStyle   bool
	// FileYear is the year of the file's stored change time (0 when
	// unknown). A candidate first released later cannot be this file.
	FileYear            int
	InvalidEpisodeRange bool
}

var (
	// Season folders: "Season 1", "Season 01", "Series 2", "Staffel 3",
	// "S01", "Specials", "Season 00". A bare 1-2 digit folder ("05")
	// counts only under a show folder (depth >= 1) and only when the
	// item carries an episode marker or tvshow.nfo, so a movie folder
	// named "42" or a date folder "2023/07" is never a season.
	reSeasonFolder = regexp.MustCompile(`(?i)^(?:season|series|staffel|saison|temporada|s)\s*0*(\d{1,3})$`)
	reBareSeason   = regexp.MustCompile(`^0*(\d{1,2})$`)

	reSE         = regexp.MustCompile(`(?i)(?:^|[\s._\-(\[])(?:ep)?S(\d{1,4})E(\d{1,4})`)
	reXEp        = regexp.MustCompile(`(?i)(?:^|[\s._\-(\[])(\d{1,2})x(\d{1,3})(?:$|[\s._\-)\]])`)
	reLoneXTitle = regexp.MustCompile(`(?i)^\d{1,3}x\d{1,3}$`)
	reDate       = regexp.MustCompile(`(?:^|[\s._\-])((?:19|20)\d{2})[-.](0[1-9]|1[0-2])[-.](0[1-9]|[12]\d|3[01])(?:$|[\s._\-])`)
	reYearPar    = regexp.MustCompile(`\((\d{4})\)`)
	// Fansub / anime absolute: "[Group] Show - 101", "Show - 101 [1080p]".
	reFansubGroup = regexp.MustCompile(`^\s*\[([^\]]+)\]\s*`)
	reAbsTail     = regexp.MustCompile(`[\s._]*[-–—][\s._]*(\d{1,4})\s*(?:v\d+)?\s*(?:\[|\(|$)`)
	reAbsRange    = regexp.MustCompile(`[\s._]+[-–—][\s._]+(\d{1,4})\s*[-–—]\s*(\d{1,4})\s*(?:v\d+)?\s*(?:\[|\(|$)`)
	// A hyphen with spaces can introduce an episode title. Only an explicit
	// E can continue the marker across that separator.
	reEpContinuation = regexp.MustCompile(`(?i)^(?:\s*(-?)\s*E\s*(\d{1,4})|-(\d+))`)

	// Stacked media parts require a separator before the keyword so words
	// like "Sparta" or "Attempt 1" never match. Spaced "Part <N>" is matched
	// separately and only stacked when the base carries a year or quality tag,
	// so distinct films like "Kill Bill Part 1" + "Part 2" stay separate.
	rePartSuffix       = regexp.MustCompile(`(?i)[\s._\-]+(?:(?:cd|dvd|disc|disk|pt)[\s._\-]*(\d{1,2}|[a-d])|part(\d{1,2}))$`)
	reSpacedPartSuffix = regexp.MustCompile(`(?i)[\s._\-]+part[\s._\-]+(\d{1,2})$`)
	reQuality          = regexp.MustCompile(`(?i)\b(2160p|1080p|720p|480p|4k|uhd|bluray|blu-ray|remux|webdl|web-dl|webrip|hdtv|dvdrip|x264|x265|h\.?264|h\.?265|hevc|av1)\b`)
)

// seasonFolderOf reports whether a folder component names a season.
// depth is the component's index in the path (0 = directly under root).
// bare is true when the match came from a bare 1-2 digit folder ("01").
func seasonFolderOf(comp string, depth int) (season int, ok bool, bare bool) {
	c := strings.TrimSpace(comp)
	if strings.EqualFold(c, "specials") || strings.EqualFold(c, "special") {
		return 0, true, false
	}
	if m := reSeasonFolder.FindStringSubmatch(c); m != nil {
		n, _ := strconv.Atoi(m[1])
		return n, true, false
	}
	if depth >= 1 {
		if m := reBareSeason.FindStringSubmatch(c); m != nil {
			n, _ := strconv.Atoi(m[1])
			return n, true, true
		}
	}
	return -1, false, false
}

// extrasFolders maps a lower-cased folder name to its ExtraType (Plex/Jellyfin
// plural conventions; singular words like "trailer" or "extra" are omitted so
// movie folders with those names are not misclassified).
var extrasFolders = map[string]string{
	"trailers":          "trailer",
	"featurettes":       "featurette",
	"behind the scenes": "behindthescenes",
	"deleted scenes":    "deleted",
	"interviews":        "interview",
	"scenes":            "scene",
	"shorts":            "short",
	"other":             "other",
	"extras":            "other",
}

// extraSuffixes are checked at the end of a file stem (Plex style: literal
// "-<type>" with no space between hyphen and keyword).
var extraSuffixes = []struct{ suffix, typ string }{
	{"-behindthescenes", "behindthescenes"},
	{"-featurette", "featurette"},
	{"-trailer", "trailer"},
	{"-deleted", "deleted"},
	{"-interview", "interview"},
	{"-scene", "scene"},
	{"-short", "short"},
	{"-other", "other"},
}

// extraFromSuffix returns the extra type named by a Plex-style literal
// "-<type>" stem suffix. Space-separated title words like "The Interview"
// or "Crime Scene" do not match.
func extraFromSuffix(stem string) string {
	low := strings.ToLower(strings.TrimSpace(stem))
	for _, e := range extraSuffixes {
		if strings.HasSuffix(low, e.suffix) && len(low) > len(e.suffix) {
			return e.typ
		}
	}
	return ""
}

// StackPart returns the directory and shared stem key for a numbered part.
func StackPart(rel string) (string, int, bool) {
	base, num, ok := splitPart(stemOf(baseOf(rel)))
	if !ok || base == "" {
		return "", 0, false
	}
	return dirOf(rel) + "\x00" + strings.ToLower(base), num, true
}

// splitPart splits a stacked-part suffix (cd1, disc2, pt1, .part1) off a stem,
// returning the shared base and the part number. Spaced "Part 1" only matches
// when the base already carries a release year or quality tag so distinct films
// like "Kill Bill Part 1" + "Kill Bill Part 2" are never stacked together.
func splitPart(stem string) (base string, part int, ok bool) {
	if m := rePartSuffix.FindStringSubmatchIndex(stem); m != nil {
		tok := ""
		if m[2] >= 0 {
			tok = stem[m[2]:m[3]]
		} else if m[4] >= 0 {
			tok = stem[m[4]:m[5]]
		}
		if n, err := strconv.Atoi(tok); err == nil {
			part = n
		} else if len(tok) > 0 {
			part = int(strings.ToLower(tok)[0]-'a') + 1
		}
		return strings.TrimRight(stem[:m[0]], " ._-"), part, true
	}
	if m := reSpacedPartSuffix.FindStringSubmatchIndex(stem); m != nil {
		b := strings.TrimRight(stem[:m[0]], " ._-")
		if b != "" && (reYearPar.MatchString(b) || reQuality.MatchString(b)) {
			if n, err := strconv.Atoi(stem[m[2]:m[3]]); err == nil {
				return b, n, true
			}
		}
	}
	return stem, 0, false
}

// cleanTitleText turns a raw name fragment into a display/search
// title: tags removed, separators spaced, Radarr/Sonarr colon
// replacements (fullwidth colon, modifier letter colon) left readable.
func cleanTitleText(s string) string {
	s = stripTags(s)
	s = strings.ReplaceAll(s, "：", ": ")
	s = strings.ReplaceAll(s, "\uA789", ": ")
	r := strings.NewReplacer(".", " ", "_", " ")
	s = r.Replace(s)
	s = strings.Trim(s, " -–—[]()")
	return strings.Join(strings.Fields(s), " ")
}

// titleYearFromName parses "Title (Year)" from a folder name.
func titleYearFromName(name string) (title string, year int) {
	clean := name
	if m := reYearPar.FindStringSubmatchIndex(clean); m != nil {
		year, _ = strconv.Atoi(clean[m[2]:m[3]])
		clean = clean[:m[0]]
	}
	return cleanTitleText(clean), year
}

func isCameraPrefix(title string) bool {
	switch strings.ToLower(strings.TrimSpace(title)) {
	case "", "vid", "img", "pxl", "mov", "dsc", "mvi", "gopr", "dji", "clip", "video", "screen recording", "recording":
		return true
	}
	return false
}

func isGenericContainerFolder(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "tv", "tv shows", "tvshows", "shows", "series", "television",
		"anime", "movies", "films", "media", "downloads", "download",
		"video", "videos", "incoming", "unsorted", "new", "mixed", "library":
		return true
	}
	return false
}

func isPlausibleAbsoluteNumber(n int, animeStyle bool, folderSeason int, hasParenYear bool, titleBefore string) bool {
	if n <= 0 {
		return false
	}
	if animeStyle {
		return true
	}
	if isCameraPrefix(titleBefore) {
		return false
	}
	isYear := n >= 1900 && n <= 2099
	isRes := n == 480 || n == 576 || n == 720 || n == 1080 || n == 2160
	if isYear || isRes {
		return false
	}
	if folderSeason >= 0 {
		return true
	}
	return n > 100 && !hasParenYear
}

const invalidEpisodeRangeSeason = -2

func bareEpisodeRangeBoundary(rest string) bool {
	if rest == "" {
		return true
	}
	// A hyphen followed by a digit is part of the same token (e.g. 7-00).
	if rest[0] == '-' && len(rest) > 1 && rest[1] >= '0' && rest[1] <= '9' {
		return false
	}
	if rest[0] == 'E' || rest[0] == 'e' {
		// An adjacent explicit continuation can follow a bare range.
		return reEpContinuation.MatchString(rest)
	}
	r, _ := utf8.DecodeRuneInString(rest)
	return unicode.IsSpace(r) || unicode.IsPunct(r)
}

// parseEpisodeMarker extracts S/E, multi-episode ranges, 1x02 and
// date forms from a spaced stem. It returns the text before the match
// (the show title candidate) too.
func parseEpisodeMarker(stem string, folderSeason int) (season int, episodes []int, airDate, before string, ok bool) {
	if matches := reSE.FindAllStringSubmatchIndex(stem, 2); len(matches) > 0 {
		loc := matches[0]
		if len(matches) > 1 {
			// Separate season/episode markers cannot be represented by
			// the single-season mapping. Keep the title for review.
			return -1, nil, "", stem[:loc[0]], true
		}
		season, _ = strconv.Atoi(stem[loc[2]:loc[3]])
		first, _ := strconv.Atoi(stem[loc[4]:loc[5]])
		episodes = []int{first}
		// A dash fills the gap from the previous episode. Joined E
		// markers list only the named episodes.
		const maxRangeEpisodes = 100
		previous := first
		for rest := stem[loc[1]:]; len(rest) > 0; {
			part := reEpContinuation.FindStringSubmatch(rest)
			if part == nil {
				break
			}
			rest = rest[len(part[0]):]
			digits, dashed := part[2], part[1] == "-"
			if part[3] != "" {
				if !bareEpisodeRangeBoundary(rest) {
					break
				}
				digits, dashed = part[3], true
			}
			n, err := strconv.Atoi(digits)
			if dashed {
				if err != nil || len(digits) > 4 || previous <= 0 || n < previous || n-previous >= maxRangeEpisodes ||
					(len(rest) > 0 && rest[0] >= '0' && rest[0] <= '9') {
					return invalidEpisodeRangeSeason, nil, "", stem[:loc[0]], true
				}
				for ep := previous + 1; ep < n; ep++ {
					episodes = append(episodes, ep)
				}
			}
			if n > 0 {
				episodes = append(episodes, n)
			}
			previous = n
		}
		return season, dedupe(episodes), "", stem[:loc[0]], true
	}
	if loc := reDate.FindStringSubmatchIndex(stem); loc != nil {
		before := stem[:loc[0]]
		// Require a real show title before the date (or an explicit season
		// folder), so date-stamped home videos ("2023-07-04 Picnic.mp4",
		// "VID_2024-03-05.mp4") are not treated as daily TV shows.
		if folderSeason >= 0 || !isCameraPrefix(cleanTitleText(before)) {
			airDate = stem[loc[2]:loc[3]] + "-" + stem[loc[4]:loc[5]] + "-" + stem[loc[6]:loc[7]]
			return -1, nil, airDate, before, true
		}
	}
	if loc := reXEp.FindStringSubmatchIndex(stem); loc != nil {
		// "10x10" alone is a movie title, not season 10 episode 10: a
		// 1x02 marker needs a show title before it, or a season folder
		// around it, to count.
		if cleanTitleText(stem[:loc[0]]) != "" || folderSeason >= 0 {
			season, _ = strconv.Atoi(stem[loc[2]:loc[3]])
			ep, _ := strconv.Atoi(stem[loc[4]:loc[5]])
			return season, []int{ep}, "", stem[:loc[0]], true
		}
	}
	return -1, nil, "", "", false
}

func dedupe(in []int) []int {
	seen := map[int]bool{}
	out := in[:0]
	for _, n := range in {
		if !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out
}

// parseStem parses one file stem. folderTitle/folderYear and
// folderSeason carry the context of the folders above the file; for
// episodes the show folder beats the file name unless the folder is a
// generic container ("TV Shows", "Downloads") with no season subfolder.
func parseStem(stem, folderTitle string, folderYear, folderSeason int) parsedName {
	p := parsedName{Season: -1}
	raw := stripTags(stem)

	// Fansub group prefix marks anime style.
	work := raw
	if reFansubGroup.MatchString(work) {
		p.AnimeStyle = true
		work = reFansubGroup.ReplaceAllString(work, "")
	}

	info := releaseparse.Parse(stripIDTags(stem))
	p.Edition = info.Edition
	p.Height = info.Height

	season, episodes, airDate, before, hasMarker := parseEpisodeMarker(work, folderSeason)
	explicitNumber := len(episodes) > 0 || len(info.Seasons) > 0
	dateRejected := !hasMarker && reDate.MatchString(work)
	hasParenYear := reYearPar.MatchString(work)
	// Read the whole absolute range before a trailing-number parser can
	// discard its first member.
	if !hasMarker && !dateRejected {
		if loc := reAbsRange.FindStringSubmatchIndex(work); loc != nil {
			first, _ := strconv.Atoi(work[loc[2]:loc[3]])
			last, _ := strconv.Atoi(work[loc[4]:loc[5]])
			title := cleanTitleText(work[:loc[0]])
			if last >= first && isPlausibleAbsoluteNumber(first, p.AnimeStyle, folderSeason, hasParenYear, title) &&
				isPlausibleAbsoluteNumber(last, p.AnimeStyle, folderSeason, hasParenYear, title) {
				for n := first; n <= last; n++ {
					p.Absolute = append(p.Absolute, n)
				}
				before = work[:loc[0]]
			}
		}
	}
	// A lone "10x10" token is a title, not an episode marker, however
	// releaseparse reads it. Also guard seasonless episode guesses from
	// releaseparse when the stem looks like a movie "(YYYY)" or camera clip.
	loneXTitle := reLoneXTitle.MatchString(strings.TrimSpace(reYearPar.ReplaceAllString(work, "")))
	if !hasMarker && len(p.Absolute) == 0 && len(info.Episodes) > 0 && !loneXTitle {
		if len(info.Seasons) > 0 || p.AnimeStyle || folderSeason >= 0 || (!hasParenYear && !isCameraPrefix(info.Title)) {
			hasMarker = true
			episodes = info.Episodes
			if len(info.Seasons) > 0 {
				season = info.Seasons[0]
			}
		}
	}
	if airDate == "" && info.AirDate != "" && !dateRejected {
		if folderSeason >= 0 || !isCameraPrefix(info.Title) {
			airDate = info.AirDate
			hasMarker = true
		}
	}
	if len(p.Absolute) == 0 && len(info.AbsoluteEpisodes) > 0 {
		allPlausible := true
		for _, n := range info.AbsoluteEpisodes {
			if !isPlausibleAbsoluteNumber(n, p.AnimeStyle, folderSeason, hasParenYear, info.Title) {
				allPlausible = false
				break
			}
		}
		if allPlausible {
			p.Absolute = info.AbsoluteEpisodes
		}
	}
	// Anime absolute tail: "Show - 101", possibly with [1080p] after.
	// Guard against years ("The Matrix - 1999"), resolutions ("- 1080"),
	// camera prefixes ("IMG-4021"), and movie stems with "(YYYY)".
	if !hasMarker && len(p.Absolute) == 0 {
		if loc := reAbsTail.FindStringSubmatchIndex(work); loc != nil {
			if n, err := strconv.Atoi(work[loc[2]:loc[3]]); err == nil {
				titleBefore := cleanTitleText(work[:loc[0]])
				if isPlausibleAbsoluteNumber(n, p.AnimeStyle, folderSeason, hasParenYear, titleBefore) {
					p.Absolute = []int{n}
					before = work[:loc[0]]
				}
			}
		}
	}

	// The fallback parser can report the same fansub number as both an
	// episode and an absolute number. A season folder does not verify the
	// episode number within that season.
	if len(p.Absolute) > 0 && !explicitNumber {
		episodes = nil
	}
	isTV := hasMarker || len(p.Absolute) > 0 || folderSeason >= 0
	p.IsTV = isTV
	p.Season = season
	p.Episodes = episodes
	p.AirDate = airDate
	if season == invalidEpisodeRangeSeason {
		p.InvalidEpisodeRange = true
		p.Season, p.Absolute, p.AirDate = -1, nil, ""
	}
	if p.Season < 0 && folderSeason >= 0 {
		p.Season = folderSeason
	}
	if p.AnimeStyle || releaseparse.AnimeReleaseStyle(raw, info) {
		p.AnimeStyle = true
	}

	useFolderTitle := folderTitle != ""
	if isTV && useFolderTitle && folderSeason < 0 && isGenericContainerFolder(folderTitle) &&
		(cleanTitleText(before) != "" || info.Title != "") {
		useFolderTitle = false
	}

	// Title.
	switch {
	case isTV && useFolderTitle:
		// The show folder beats the file name for episodes.
		p.Title = folderTitle
		p.Year = folderYear
	case isTV:
		t := cleanTitleText(before)
		if t == "" {
			t = info.Title
		}
		// A year may sit in the "before" text: "Show (2013) S01E01".
		tt, y := titleYearFromName(t)
		p.Title, p.Year = tt, y
		if p.Year == 0 {
			p.Year = info.Year
		}
	default:
		// Clean-name movie path first: "Title (Year) [- label]".
		if m := reYearPar.FindStringSubmatchIndex(work); m != nil {
			p.Year, _ = strconv.Atoi(work[m[2]:m[3]])
			p.Title = cleanTitleText(work[:m[0]])
		} else if info.Title != "" && !dateRejected {
			p.Title = info.Title
			p.Year = info.Year
		} else {
			p.Title = cleanTitleText(work)
		}
		if p.Title == "" && folderTitle != "" {
			p.Title, p.Year = folderTitle, folderYear
		}
		// Folder named exactly like the file (movie-per-folder layout)
		// is the stronger title source when the file adds only
		// quality labels after the folder's title.
		if folderTitle != "" && folderYear != 0 && p.Year == 0 {
			p.Year = folderYear
		}
	}
	// A 4-digit season from releaseparse on a date show is the year,
	// not a season.
	if p.Season > 1900 {
		p.Season = folderSeason
	}

	p.MovieSignals = p.Year > 0 || info.Source != "" || info.Height > 0 ||
		reQuality.MatchString(raw) ||
		(folderTitle != "" && releaseparse.NormalizeTitle(folderTitle) == releaseparse.NormalizeTitle(p.Title))
	return p
}
