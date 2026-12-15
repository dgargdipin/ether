package subtitles

import (
	"cmp"
	"sort"
	"strings"

	"github.com/braedonsaunders/ether/internal/langtag"
	"golang.org/x/text/language"
)

// searchLanguage uses the shared aliases and the complete ISO registry in x/text.
// SupportedLanguage resolves a preference against the subtitle language registry.
func SupportedLanguage(raw string) string {
	return searchLanguage(raw)
}

func searchLanguage(raw string) string {
	raw = langtag.CanonicalBCP47(raw)
	if raw == "" {
		return ""
	}
	tag, err := language.Parse(raw)
	if err != nil {
		return ""
	}
	return langtag.Normalize(tag.String())
}

func searchLanguages(raw string) []string {
	var out []string
	seen := map[string]bool{}
	for _, part := range strings.Split(raw, ",") {
		l := searchLanguage(part)
		if l != "" && !seen[l] {
			out = append(out, l)
			seen[l] = true
		}
	}
	return out
}

// providerLanguageMatch retains the actual language and the reason it
// matched. The provider alias is for matching and queries, never display.
type providerLanguageMatch struct {
	actual     string
	preference int
	tier       int
	alias      string
}

func providerLanguageAlias(lang string) string {
	// Providers catalogue Bokmål under Norwegian, without a separate NB code.
	if lang == "nb" {
		return "no"
	}
	return lang
}

func matchProviderLanguage(wanted []string, raw string) providerLanguageMatch {
	actual := searchLanguage(raw)
	alias := providerLanguageAlias(actual)
	for i, want := range wanted {
		tier := langtag.MatchTier(want, actual)
		if tier == 0 && alias == "no" && providerLanguageAlias(want) == alias {
			tier = 2
		}
		if tier > 0 {
			return providerLanguageMatch{actual: actual, preference: i, tier: tier, alias: alias}
		}
	}
	return providerLanguageMatch{}
}

// compare returns a negative value if m should be ordered first.
func (m providerLanguageMatch) compare(other providerLanguageMatch) int {
	return cmp.Or(cmp.Compare(m.preference, other.preference), cmp.Compare(other.tier, m.tier))
}

func matchesSearchLanguages(wanted, actual string) bool {
	return matchProviderLanguage(searchLanguages(wanted), actual).tier > 0
}

// providerLanguages canonicalizes the set so cache keys do not depend on order
// or duplicate aliases. Preferences keep their order separately for ranking.
func providerLanguages(raw string, code func(string) string) string {
	seen := map[string]bool{}
	var codes []string
	for _, l := range searchLanguages(raw) {
		c := code(l)
		if c != "" && !seen[c] {
			codes = append(codes, c)
			seen[c] = true
		}
	}
	sort.Strings(codes)
	return strings.Join(codes, ",")
}
