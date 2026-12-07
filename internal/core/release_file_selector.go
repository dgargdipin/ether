package core

import (
	"errors"
	"path"
	"regexp"
	"slices"
	"sort"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

var ErrNoMatchingReleaseFile = errors.New("no matching file in release")

var releaseFileExtension = regexp.MustCompile(`^[a-z0-9]{1,10}$`)
var trailingFilenameTag = regexp.MustCompile(`\s*(?:\(([^()]*)\)|\[([^\[\]]*)\])\s*$`)

// ReleaseFileSelector matches a single payload by normalized basename and
// extension. Trailing filename tags are ignored for identity unless excluded;
// preferred tags provide a deterministic ranking when editions coexist.
type ReleaseFileSelector struct {
	Title           string   `json:"title"`
	AlternateTitles []string `json:"alternateTitles,omitempty"`
	Extensions      []string `json:"extensions"`
	PreferredTags   []string `json:"preferredTags,omitempty"`
	ExcludedTags    []string `json:"excludedTags,omitempty"`
}

func (s ReleaseFileSelector) Valid() bool {
	if normalizeReleaseFilename(s.Title) != s.Title || s.Title == "" || len(s.Title) > 256 ||
		len(s.AlternateTitles) > 8 || len(s.Extensions) == 0 || len(s.Extensions) > 16 || len(s.PreferredTags) > 16 || len(s.ExcludedTags) > 32 {
		return false
	}
	for _, title := range s.AlternateTitles {
		if title == "" || len(title) > 256 || normalizeReleaseFilename(title) != title {
			return false
		}
	}
	for _, ext := range s.Extensions {
		if !releaseFileExtension.MatchString(ext) {
			return false
		}
	}
	for _, tags := range [][]string{s.PreferredTags, s.ExcludedTags} {
		for _, tag := range tags {
			if tag == "" || len(tag) > 32 || normalizeReleaseFilename(tag) != tag {
				return false
			}
		}
	}
	return true
}

func normalizeReleaseFilename(value string) string {
	var b strings.Builder
	space := false
	for _, r := range norm.NFKD.String(strings.ToLower(value)) {
		switch {
		case unicode.IsLetter(r) || unicode.IsNumber(r):
			if space && b.Len() > 0 {
				b.WriteByte(' ')
			}
			space = false
			b.WriteRune(r)
		case !unicode.IsMark(r):
			space = true
		}
	}
	return b.String()
}

// Match scores one basename without interpreting it as a local path.
func (s ReleaseFileSelector) Match(filename string, extensions []string) (int, bool) {
	base := path.Base(strings.ReplaceAll(filename, "\\", "/"))
	ext := path.Ext(base)
	var allowed bool
	for _, e := range extensions {
		if strings.EqualFold(ext, "."+e) {
			allowed = true
			break
		}
	}
	if !allowed || strings.HasPrefix(base, ".") {
		return 0, false
	}
	stem := strings.TrimSuffix(base, ext)
	if score := s.titleScore(stem); score != 0 {
		return score, true
	}
	var tags []string
	for {
		idx := trailingFilenameTag.FindStringSubmatchIndex(stem)
		if idx == nil {
			break
		}
		tag := idx[2:4]
		if tag[0] < 0 {
			tag = idx[4:6]
		}
		for _, value := range strings.Split(stem[tag[0]:tag[1]], ",") {
			tags = append(tags, normalizeReleaseFilename(value))
		}
		stem = stem[:idx[0]]
	}
	titleScore := s.titleScore(stem)
	if titleScore == 0 {
		return 0, false
	}
	score := 0
	for _, tag := range tags {
		for _, rejected := range s.ExcludedTags {
			if tag == rejected || strings.HasPrefix(tag, rejected+" ") {
				return 0, false
			}
		}
		for i, preferred := range s.PreferredTags {
			if tag == preferred {
				score = max(score, len(s.PreferredTags)-i+1)
			}
		}
	}
	return titleScore + score, true
}

func (s ReleaseFileSelector) titleScore(stem string) int {
	name := normalizeReleaseFilename(stem)
	if name == s.Title {
		return len(s.PreferredTags) + 2
	}
	if slices.Contains(s.AlternateTitles, name) {
		return 1
	}
	return 0
}

// Best indexes a uniquely highest-ranked path. With no explicitly named
// payload, a single outer archive may be inspected for a matching member.
func (s ReleaseFileSelector) Best(paths []string, allowArchive bool) int {
	type match struct{ index, score int }
	var direct, archives, namedArchives []match
	for i, name := range paths {
		if score, ok := s.Match(name, s.Extensions); ok {
			direct = append(direct, match{i, score})
			continue
		}
		if !allowArchive {
			continue
		}
		extensions := []string{"zip", "7z", "rar"}
		ext := strings.ToLower(strings.TrimPrefix(path.Ext(name), "."))
		for _, candidate := range extensions {
			if ext == candidate {
				archives = append(archives, match{i, 1})
				break
			}
		}
		if score, ok := s.Match(name, extensions); ok {
			namedArchives = append(namedArchives, match{i, score})
		}
	}
	for _, set := range [][]match{direct, namedArchives} {
		if len(set) == 0 {
			continue
		}
		sort.Slice(set, func(i, j int) bool { return set[i].score > set[j].score })
		if len(set) == 1 || set[0].score > set[1].score {
			return set[0].index
		}
		return -1
	}
	if len(archives) == 1 {
		return archives[0].index
	}
	return -1
}
