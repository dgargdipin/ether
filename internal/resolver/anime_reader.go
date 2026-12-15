package resolver

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

var (
	animeWidth      = strings.NewReplacer("０", "0", "１", "1", "２", "2", "３", "3", "４", "4", "５", "5", "６", "6", "７", "7", "８", "8", "９", "9", "　", " ", "–", "-", "—", "-", "−", "-")
	animeMarker     = regexp.MustCompile(`(?i)(?: +(?:- *|(?:episode|ep)\.? *-? *|\[)|[ ._]s[0-9]{1,3}e[0-9]|[ ._](?:NCOP|NCED|OP|ED|OVA|OAD|SP|SPECIAL|EXTRA|PV|TRAILER|CREDIT(?:LESS)?)(?:[ ._\[-]|[0-9]|$))`)
	animeSingle     = regexp.MustCompile(`(?i)^(?:(?:ep(?:isode)?)[ ._-]*)?([0-9]{1,4})(?:v[0-9]{1,2})?`)
	animeStructured = regexp.MustCompile(`(?i)^s([0-9]{1,3})e([0-9]{1,4})(?:v[0-9]{1,2})?`)
	animeRange      = regexp.MustCompile(`(?i)^ *[-~] *([0-9]{1,4})(?:v[0-9]{1,2})?`)
	animeExtra      = regexp.MustCompile(`(?i)^(?:\[?[AB](?:\]|[ ._(-]|$)|[.,][0-9]{1,2}(?:v[0-9]{1,2}|of[0-9]{1,4})?(?:[^0-9a-z]|$)|[½⅓⅔]|\[?(?:NCOP|NCED|OP|ED|OVA|OAD|SP|SPECIAL|EXTRA|PV|TRAILER|CREDIT(?:LESS)?|SAMPLE)[0-9]*(?:[ ._\[\](-]|$))`)
	animeTail       = regexp.MustCompile(`(?i)^(?:$|[\[\](]|- +\S|(?:1080p|720p|2160p|480p|576p|4k|uhd|opus|aac|flac|ac3|eac3|10bit|8bit|hi10p?|hevc|av1|[xh]\.?26[45]|web(?:-dl|rip)?|blu-?ray|bdrip|bd|dvd|hdtv|dual|multi|end|final|complete|batch|[a-f0-9]{8})(?:$|[ ._\[(+-]))`)
)

// Read only after a whole stem is recognized. An explicit separator and a
// bounded number keep codec, resolution and date tokens out of the episode.
func readAnimeEpisode(raw string, known func(string) bool) (core.ReleaseInfo, bool, bool) {
	if len(raw) > 2048 {
		return core.ReleaseInfo{}, false, false
	}
	raw = animeTitleStem(animeWidth.Replace(raw))
	for _, ext := range []string{".mkv", ".mp4", ".avi", ".webm", ".m4v", ".nzb"} {
		if strings.HasSuffix(strings.ToLower(raw), ext) {
			raw = raw[:len(raw)-len(ext)]
			break
		}
	}
	markers := animeMarker.FindAllStringIndex(raw, -1)
	// A title can contain a separator of its own. Prefer the longest
	// recognized stem, including an explicit season or edition suffix.
	for j := len(markers) - 1; j >= 0; j-- {
		marker := markers[j]
		title := strings.TrimRight(raw[:marker[0]], " ._-")
		if !known(title) {
			continue
		}
		tail := strings.TrimLeft(raw[marker[0]:], " ._-=[")
		if animeExtra.MatchString(tail) {
			return core.ReleaseInfo{}, false, true
		}
		info := core.ReleaseInfo{Title: title}
		part := animeStructured.FindStringSubmatch(tail)
		if part != nil {
			season, _ := strconv.Atoi(part[1])
			info.Seasons = []int{season}
			part = []string{part[0], part[2]}
		} else {
			part = animeSingle.FindStringSubmatch(tail)
		}
		if part == nil {
			continue
		}
		n, _ := strconv.Atoi(part[1])
		if n == 0 || n >= 1888 && n <= 2100 && len(info.Seasons) == 0 {
			continue
		}
		rest := strings.TrimSpace(tail[len(part[0]):])
		if animeExtra.MatchString(rest) {
			return core.ReleaseInfo{}, false, true
		}
		if end := animeRange.FindStringSubmatch(rest); end != nil && len(info.Seasons) == 0 {
			last, _ := strconv.Atoi(end[1])
			if last <= n || last-n > 1000 || !animeTail.MatchString(strings.TrimSpace(rest[len(end[0]):])) {
				continue
			}
			info.FullSeason = true
			info.Episodes = make([]int, last-n+1)
			for i := range info.Episodes {
				info.Episodes[i] = n + i
			}
		} else {
			if !animeTail.MatchString(rest) {
				continue
			}
			if len(info.Seasons) == 0 {
				info.AbsoluteEpisodes = []int{n}
			} else {
				info.Episodes = []int{n}
			}
		}
		return info, true, false
	}
	return core.ReleaseInfo{}, false, false
}
