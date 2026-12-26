package releasepolicy

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func TestProbedRegionalFrenchAudioKeepsBothTags(t *testing.T) {
	streams := []core.StreamInfo{
		{Type: "audio", Language: "french-france"},
		{Type: "audio", Language: "french-canada"},
		{Type: "subtitle", Language: "fr"},
	}
	if got, want := ProbedAudioLanguages(streams), []string{"fr-FR", "fr-CA"}; !slices.Equal(got, want) {
		t.Fatalf("probed audio languages = %v, want %v", got, want)
	}
}

func TestUnverifiedAudioLanguagesAndProbedVerification(t *testing.T) {
	englishOnly, err := Compile([]core.ReleaseRule{{
		ID: "eng", Name: "English audio", Action: "require",
		Conditions: []core.ReleaseCondition{{Field: "language", Operator: "equals", Value: "en"}},
	}})
	if err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{
		"[Group] One Piece - 001 [Dual Audio]",
		"[Group] One Piece - 001 [Multi Audio]",
		"[SubsPlease] One Piece - 001 (1080p) [A1B2C3D4].mkv",
	} {
		rel := core.Release{Name: name, Info: releaseparse.Parse(name)}
		langs, unverified := englishOnly.UnverifiedAudioLanguages(rel, Context{OriginalLanguage: "ja"})
		if !unverified || !slices.Equal(langs, []string{"english"}) {
			t.Fatalf("%q: got unverified=%v langs=%v, want true [english]", name, unverified, langs)
		}
	}

	// Declared Japanese-only is a positive Miss, never unverified.
	jpn := core.Release{Name: "One.Piece.S01E01.JAPANESE.1080p.WEB-DL-GRP", Info: releaseparse.Parse("One.Piece.S01E01.JAPANESE.1080p.WEB-DL-GRP")}
	if _, unverified := englishOnly.UnverifiedAudioLanguages(jpn, Context{OriginalLanguage: "ja"}); unverified {
		t.Fatal("explicit Japanese release must not be treated as unverified")
	}

	// Generic primary tag when region/script is required is unverified until probed.
	latamOnly, err := Compile([]core.ReleaseRule{{
		ID: "latam", Name: "Latin American Spanish", Action: "require",
		Conditions: []core.ReleaseCondition{{Field: "language", Operator: "equals", Value: "es-419"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	genericSpanish := core.Release{Name: "Show.S01E01.SPANISH.1080p.WEB-DL-GRP", Info: releaseparse.Parse("Show.S01E01.SPANISH.1080p.WEB-DL-GRP")}
	if langs, unverified := latamOnly.UnverifiedAudioLanguages(genericSpanish, Context{OriginalLanguage: "ja"}); !unverified || len(langs) != 1 {
		t.Fatalf("generic Spanish under es-419 rule: unverified=%v langs=%v", unverified, langs)
	}
	if missing, ok := latamOnly.RequiredAudioMissing(genericSpanish, Context{}, []core.StreamInfo{
		{Type: "audio", Language: "spa", Title: "Español Latino"},
	}, false); !ok || missing != "" {
		t.Fatalf("probed Latino track rejected: ok=%v missing=%q", ok, missing)
	}
	if missing, ok := latamOnly.RequiredAudioMissing(genericSpanish, Context{}, []core.StreamInfo{
		{Type: "audio", Language: "spa", Title: "Castellano"},
	}, false); ok || missing == "" {
		t.Fatalf("probed Castilian track accepted for es-419: ok=%v missing=%q", ok, missing)
	}

	// Probed Dual Audio: ja+en passes; ja+es fails with "english".
	dual := core.Release{Name: "[Group] One Piece - 001 [Dual Audio]", Info: releaseparse.Parse("[Group] One Piece - 001 [Dual Audio]")}
	if missing, ok := englishOnly.RequiredAudioMissing(dual, Context{OriginalLanguage: "ja"}, []core.StreamInfo{
		{Type: "audio", Language: "jpn"},
		{Type: "audio", Language: "eng"},
	}, false); !ok || missing != "" {
		t.Fatalf("probed ja+en rejected: ok=%v missing=%q", ok, missing)
	}
	if missing, ok := englishOnly.RequiredAudioMissing(dual, Context{OriginalLanguage: "ja"}, []core.StreamInfo{
		{Type: "audio", Language: "jpn"},
	}, false); ok || missing != "english" {
		t.Fatalf("probed ja-only: got ok=%v missing=%q, want false/english", ok, missing)
	}
}

func TestRequiredProfileLanguage(t *testing.T) {
	for _, tc := range []struct {
		language, mode, want string
	}{
		{"de", "", "german"},
		{" German ", "required", "german"},
		{"es-419", "", "spanish-latino"},
		{"de", "preferred", ""},
		{"", "", ""},
		{"Original", "", ""},
		{" ANY ", "", ""},
		{"klingon", "", ""},
		{"multi", "", ""},
	} {
		profile := core.QualityProfile{Language: tc.language, AudioLanguageMode: tc.mode}
		if got := RequiredProfileLanguage(profile); got != tc.want {
			t.Errorf("RequiredProfileLanguage(%q, %q) = %q, want %q", tc.language, tc.mode, got, tc.want)
		}
	}
}

func TestDeclaresConcreteLanguage(t *testing.T) {
	untagged := core.ReleaseInfo{}
	for _, tc := range []struct {
		name  string
		info  core.ReleaseInfo
		want  string
		title *core.Title
		ok    bool
	}{
		{"untagged takes the original language", untagged, "german", &core.Title{Language: "de"}, true},
		{"untagged with another original language", untagged, "german", &core.Title{Language: "en"}, false},
		{"untagged with a padded original language", untagged, "german", &core.Title{Language: " DE "}, true},
		{"untagged with no title", untagged, "german", nil, false},
		{"untagged with no original language", untagged, "german", &core.Title{}, false},
		{"subtitle-only declaration", core.ReleaseInfo{SubtitleLanguages: []string{"german"}}, "german", &core.Title{Language: "en"}, false},
		{"declared language", core.ReleaseInfo{Languages: []string{"german"}}, "german", &core.Title{Language: "en"}, true},
		{"conflicting declared language", core.ReleaseInfo{Languages: []string{"english"}}, "german", &core.Title{Language: "de"}, false},
		{"dual names no language", core.ReleaseInfo{Languages: []string{releaseparse.LanguageDual}}, "german", &core.Title{Language: "de"}, false},
		{"multi names no language", core.ReleaseInfo{Languages: []string{releaseparse.LanguageMulti}}, "german", &core.Title{Language: "de"}, false},
		{"multi with the language", core.ReleaseInfo{Languages: []string{releaseparse.LanguageMulti, "german"}}, "german", nil, true},
		// The original language is normalised before matching. Matched as
		// written, a scene tag with a subtag ("vff-FR") reads as the unknown
		// code "vff"; normalised first, "vff" is the French scene tag.
		{"normalised esp original language", untagged, "spanish", &core.Title{Language: "esp-ES"}, true},
		{"normalised jap original language", untagged, "japanese", &core.Title{Language: "jap-JP"}, true},
		{"normalised vff original language", untagged, "french", &core.Title{Language: "vff-FR"}, true},
		{"normalised vfq original language", untagged, "french", &core.Title{Language: "vfq-CA"}, true},
	} {
		if got := DeclaresConcreteLanguage(tc.info, tc.want, tc.title); got != tc.ok {
			t.Errorf("%s: DeclaresConcreteLanguage = %v, want %v", tc.name, got, tc.ok)
		}
	}
}
