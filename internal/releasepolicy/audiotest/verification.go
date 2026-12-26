// Package audiotest contains shared regression cases for the resolver and
// playback audio-verification callers.
package audiotest

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// RunVerificationCases checks the ordered languages each caller asks a probe
// to confirm. The caller receives parsed audio and subtitle declarations.
func RunVerificationCases(t *testing.T, verify func(*testing.T, core.QualityProfile, *core.Title, core.Release) ([]string, bool)) {
	germanTitle := &core.Title{Language: " DE "}
	englishTitle := &core.Title{Language: "en"}
	for _, tc := range []struct {
		name         string
		language     string
		mode         string
		title        *core.Title
		audioTags    []string
		subtitleTags []string
		ruleLanguage string
		want         []string
	}{
		{name: "untagged with matching original", language: " German ", title: germanTitle},
		{name: "untagged with other original", language: "de", title: englishTitle, want: []string{"german"}},
		{name: "untagged with unknown original", language: "de", title: &core.Title{}, want: []string{"german"}},
		{name: "untagged without title", language: "de", want: []string{"german"}},
		{name: "original scene alias", language: "fr", title: &core.Title{Language: "vff-FR"}},
		{name: "explicit audio alias", language: "de", title: englishTitle, audioTags: []string{"deu"}},
		{name: "explicit other audio overrides original", language: "de", title: germanTitle, audioTags: []string{"english"}, want: []string{"german"}},
		{name: "German subtitles alone", language: "de", title: englishTitle, subtitleTags: []string{"german"}, want: []string{"german"}},
		{name: "German subtitles with German original", language: "de", title: germanTitle, subtitleTags: []string{"german"}},
		{name: "Dual alone", language: "de", title: germanTitle, audioTags: []string{releaseparse.LanguageDual}, want: []string{"german"}},
		{name: "Multi alone", language: "de", title: germanTitle, audioTags: []string{releaseparse.LanguageMulti}, want: []string{"german"}},
		{name: "Multi with German", language: "de", title: englishTitle, audioTags: []string{releaseparse.LanguageMulti, "german"}},
		{name: "preferred German", language: "de", mode: core.AudioLanguageModePreferred},
		{name: "original profile", language: core.ProfileLanguageOriginal},
		{name: "any profile", language: core.ProfileLanguageAny},
		{name: "rule and profile require same language", language: "de", audioTags: []string{releaseparse.LanguageMulti}, ruleLanguage: "de", want: []string{"german"}},
		{name: "rule language precedes profile language", language: "de", audioTags: []string{releaseparse.LanguageMulti}, ruleLanguage: "fr", want: []string{"french", "german"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profile := core.QualityProfile{Language: tc.language, AudioLanguageMode: tc.mode}
			if tc.ruleLanguage != "" {
				profile.ReleaseRules = []core.ReleaseRule{{
					ID: "required-audio", Name: "Required audio", Action: "require",
					Conditions: []core.ReleaseCondition{{Field: "language", Operator: "equals", Value: tc.ruleLanguage}},
				}}
			}
			rel := core.Release{Info: core.ReleaseInfo{
				Title: "Example", Languages: tc.audioTags, SubtitleLanguages: tc.subtitleTags,
			}}
			got, unverified := verify(t, profile, tc.title, rel)
			if !slices.Equal(got, tc.want) || unverified != (len(tc.want) > 0) {
				t.Errorf("required languages = %v, unverified = %v; want %v, %v", got, unverified, tc.want, len(tc.want) > 0)
			}
		})
	}
}
