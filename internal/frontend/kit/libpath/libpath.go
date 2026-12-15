// Package libpath defines the shared virtual library names exposed by clients.
package libpath

import (
	"fmt"
	"path"
	"sort"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/core"
	"golang.org/x/text/unicode/norm"
)

// Safe converts a title to one cross-platform path component. It never returns
// a traversal component; callers must still detect duplicate names per folder.
func Safe(value string) string {
	value = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || strings.ContainsRune(`<>:"/\|?*`, r) {
			return ' '
		}
		return r
	}, value)
	value = strings.Trim(strings.TrimSpace(value), ". ")
	value = strings.Join(strings.Fields(value), " ")
	if value == "" {
		return "Untitled"
	}
	base := strings.ToUpper(strings.SplitN(value, ".", 2)[0])
	if base == "CON" || base == "PRN" || base == "AUX" || base == "NUL" || (len(base) == 4 && (strings.HasPrefix(base, "COM") || strings.HasPrefix(base, "LPT")) && base[3] >= '1' && base[3] <= '9') {
		value = "_" + value
	}
	return value
}

func MovieName(title core.Title) string {
	name := Safe(title.Title)
	if title.Year > 0 {
		name += fmt.Sprintf(" (%d)", title.Year)
	}
	return name
}

func Season(show string, season int) string {
	return path.Join("TV", Safe(show), fmt.Sprintf("Season %02d", season))
}
func Episode(title core.Title) string {
	show := Safe(title.ShowTitle)
	return path.Join(Season(show, title.Season), fmt.Sprintf("%s - S%02dE%02d.mkv", show, title.Season, title.Episode))
}

// NamedKey names a sibling using its stable catalogue identity.
type NamedKey struct {
	Name string
	Key  core.RatingKey
	// Extension includes the dot. Leave it empty for directories.
	Extension string
}

// ComparisonKey matches names on case-insensitive, Unicode-normalizing clients.
func ComparisonKey(name string) string {
	return norm.NFC.String(strings.ToLower(name))
}

// Disambiguate returns one stable name per key. Names that collide on
// case-insensitive filesystems acquire their rating key as a suffix.
func Disambiguate(items []NamedKey) map[core.RatingKey]string {
	byKey := make(map[core.RatingKey]NamedKey, len(items))
	for _, item := range items {
		if item.Key != 0 {
			if _, exists := byKey[item.Key]; !exists {
				item.Name = Safe(item.Name)
				byKey[item.Key] = item
			}
		}
	}
	keys := make([]core.RatingKey, 0, len(byKey))
	counts := map[string]int{}
	for key, item := range byKey {
		keys = append(keys, key)
		counts[ComparisonKey(item.Name+item.Extension)]++
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	used := map[string]bool{}
	result := make(map[core.RatingKey]string, len(keys))
	// Reserve unique original names before allocating generated suffixes.
	for _, key := range keys {
		item := byKey[key]
		name := item.Name + item.Extension
		if counts[ComparisonKey(name)] == 1 {
			used[ComparisonKey(name)] = true
			result[key] = name
		}
	}
	for _, key := range keys {
		if _, ok := result[key]; ok {
			continue
		}
		item := byKey[key]
		suffix := fmt.Sprintf(" [%d]", key)
		stem := item.Name + suffix
		name := stem + item.Extension
		for used[ComparisonKey(name)] {
			stem += suffix
			name = stem + item.Extension
		}
		used[ComparisonKey(name)] = true
		result[key] = name
	}
	return result
}
