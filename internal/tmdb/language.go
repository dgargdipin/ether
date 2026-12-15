package tmdb

import (
	"strings"

	"golang.org/x/text/language"
)

// MetadataLanguage uses the ISO macrolanguage spelling used by TMDB metadata
// (for example nb-NO -> no-NO). Config keeps the owner's original locale.
// Use the standard language registry rather than a per-language alias table.
func MetadataLanguage(locale string) string {
	tag, err := language.All.Parse(locale)
	if err != nil {
		return locale
	}
	return tag.String()
}

// DescriptionLanguages identifies the locale of copy that matches the
// provider's translations. TMDB can fall back to another language when
// the requested translation is unavailable.
func (t *Translations) DescriptionLanguages(summary, tagline string) (string, string) {
	if t == nil {
		return "", ""
	}
	summary, tagline = strings.TrimSpace(summary), strings.TrimSpace(tagline)
	var summaryLanguage, taglineLanguage string
	var ambiguousSummary, ambiguousTagline bool
	for _, tr := range t.Translations {
		lang := MetadataLanguage(tr.Language)
		if lang == "" {
			continue
		}
		if summary != "" && summary == strings.TrimSpace(tr.Data.Overview) {
			ambiguousSummary = ambiguousSummary || (summaryLanguage != "" && summaryLanguage != lang)
			summaryLanguage = lang
		}
		if tagline != "" && tagline == strings.TrimSpace(tr.Data.Tagline) {
			ambiguousTagline = ambiguousTagline || (taglineLanguage != "" && taglineLanguage != lang)
			taglineLanguage = lang
		}
	}
	if ambiguousSummary {
		summaryLanguage = ""
	}
	if ambiguousTagline {
		taglineLanguage = ""
	}
	return summaryLanguage, taglineLanguage
}
