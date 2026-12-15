// Package selection defines the language preference shared by artwork sources.
package selection

import (
	"strings"

	"golang.org/x/text/language"
)

// Locale canonicalizes the request while retaining region and script for text.
func Locale(value string) string {
	if strings.EqualFold(value, "zhtw") {
		value = "zh-Hant-TW"
	}
	tag, err := language.Parse(value)
	if err != nil || tag == language.Und {
		return ""
	}
	return tag.String()
}

func Base(locale string) string {
	if locale == "" {
		return ""
	}
	base, _ := language.Make(locale).Base()
	return base.String()
}

// TMDBLanguage projects a locale to TMDB's language-region parameter.
func TMDBLanguage(locale string) string {
	tag := language.Make(locale)
	base := Base(locale)
	if region, confidence := tag.Region(); confidence == language.Exact {
		return base + "-" + region.String()
	}
	if script, confidence := tag.Script(); base == "zh" && confidence == language.Exact {
		switch script.String() {
		case "Hant":
			return "zh-TW"
		case "Hans":
			return "zh-CN"
		}
	}
	return base
}

type Preference struct {
	Locale, Original string
}

func New(locale, original string) Preference {
	return Preference{Locale: Locale(locale), Original: Locale(original)}
}

// Rank orders candidates by locale, then textless artwork, then the
// original language. The canonical path takes priority over the last two ranks.
func (p Preference) Rank(value string) int {
	if value == "" {
		return 1
	}
	locale := Locale(value)
	if locale != "" {
		if match(p.Locale, locale) {
			return 2
		}
		if match(p.Original, locale) {
			return -1
		}
	}
	return -2
}

func match(want, candidate string) bool {
	if want == "" || Base(want) != Base(candidate) {
		return false
	}
	ws, wc := language.Make(want).Script()
	cs, cc := language.Make(candidate).Script()
	return wc != language.Exact || cc != language.Exact || ws == cs
}

// Pick returns the selected path and its index, or -1 for a pinned or
// canonical path. Scores break ties within a language tier.
func Pick[T any](p Preference, items []T, pin, canonical string, candidate func(T) (path, locale string, score int)) (string, int) {
	if pin != "" {
		return pin, -1
	}
	best, index, rank, score := canonical, -1, 0, 0
	if canonical == "" {
		rank = -2
	}
	for i, item := range items {
		path, locale, weight := candidate(item)
		if path == "" {
			continue
		}
		r := p.Rank(locale)
		if r > rank || (r == rank && index >= 0 && weight > score) {
			best, index, rank, score = path, i, r, weight
		}
	}
	return best, index
}
