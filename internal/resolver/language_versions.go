package resolver

import (
	"slices"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// maxLanguageVersions caps the extra per-language entries in Play
// Version, so a long language list cannot crowd out every other choice.
const maxLanguageVersions = 3

// languageVersionLanguages lists the audio languages Play Version offers
// a version for when resolver.languageVersions is on: the viewer's own
// ordered audio languages, else the profile's preferred languages, else
// what ranking already wants. Nil when the setting is off. A profile
// that requires one language offers only that language, since ranking
// rejects every other release anyway.
func (s *Service) languageVersionLanguages(profile core.QualityProfile, user *core.User) []string {
	if !s.resolverCfg().LanguageVersions {
		return nil
	}
	if lang := profileRequiredLanguage(profile); lang != "" {
		return []string{lang}
	}
	var src []string
	switch {
	case user != nil && len(user.AudioLanguages) > 0:
		src = user.AudioLanguages
	case len(profile.PreferredLanguages) > 0:
		src = profile.PreferredLanguages
	default:
		src = wantedAudio(profile, user, s.catalogLanguage())
	}
	langs := normalizeWantedLanguages(src)
	if len(langs) > maxLanguageVersions {
		langs = langs[:maxLanguageVersions]
	}
	return langs
}

func languageCovered(languages []string, lang string) bool {
	return lang != "" && slices.ContainsFunc(languages, func(l string) bool {
		return l != "" && releaseparse.LanguageMatch(l, lang) != releaseparse.LanguageNoMatch
	})
}

// releaseAudioLanguages prefers known audio tracks. Without a probe, use
// the same declaration and original-language rules as the version label.
func (s *Service) releaseAudioLanguages(rel core.Release, original string) []string {
	if langs := s.probedAudioLanguagesFor(rel); len(langs) > 0 {
		return langs
	}
	return estimateAudioLanguages(rel.Info, original, rel.SourceLanguage)
}

// menuAudioCandidates is acceptableVariantAudio plus the releases a
// per-language version needs: a copy in one of langs stays in the menu
// pool even when ranking marked its audio unaccepted, so the language
// entry can be the best such copy. Auto's own pool order is unchanged.
func (s *Service) menuAudioCandidates(ranked []candidate, langs []string, t *core.Title) []candidate {
	if len(langs) == 0 {
		return acceptableVariantAudio(ranked)
	}
	original := titleOriginalLanguage(t)
	for _, c := range ranked {
		if c.langOK {
			out := make([]candidate, 0, len(ranked))
			for _, candidate := range ranked {
				if candidate.langOK || candidate.localFirst {
					out = append(out, candidate)
					continue
				}
				for _, lang := range langs {
					if languageCovered(s.releaseAudioLanguages(candidate.rel, original), lang) {
						out = append(out, candidate)
						break
					}
				}
			}
			return out
		}
	}
	return ranked
}

// wantedForLanguage puts a version's own language first, so the
// estimated default audio track of a dual-audio copy is the language
// the version was offered for.
func wantedForLanguage(wanted []string, lang string) []string {
	if lang == "" {
		return wanted
	}
	out := make([]string, 0, len(wanted)+1)
	out = append(out, lang)
	for _, w := range wanted {
		if releaseparse.LanguageMatch(w, lang) == releaseparse.LanguageNoMatch {
			out = append(out, w)
		}
	}
	return out
}

// insertLanguageVersions adds the per-language picks right after Auto
// in a menu pickVariants built, within the shared cap. Slots handle the
// same entries in the per-source and per-resolution modes.
func (s *Service) insertLanguageVersions(req core.ResolveRequest, vs []core.ReleaseVariant, pool []candidate, langs []string, profile core.QualityProfile, allowTaller bool, wanted []string, limit int, picks map[string]string) []core.ReleaseVariant {
	if len(langs) == 0 || len(vs) == 0 {
		return vs
	}
	t := req.Title
	original := titleOriginalLanguage(t)
	covered := slices.Clone(req.PresentedAudioLanguages)
	for _, v := range vs {
		covered = append(covered, s.releaseAudioLanguages(v.Release, original)...)
	}
	var extra []core.ReleaseVariant
	for _, lang := range langs {
		if len(extra)+1 >= limit || languageCovered(covered, lang) {
			continue
		}
		for _, c := range pool {
			rel := c.rel
			if releaseAboveProfile(rel, t, profile, allowTaller) {
				continue
			}
			audio := s.releaseAudioLanguages(rel, original)
			if !languageCovered(audio, lang) {
				continue
			}
			extra = append(extra, core.ReleaseVariant{
				ID: rel.ID, Label: variantLabel(rel, "alt"), Edition: rel.Info.Edition, Release: rel,
				Info: estimateVariantInfo(t, sizedForEpisode(rel), wantedForLanguage(wanted, lang)),
				DisplayFacts: displayFactsFromRelease(rel),
			})
			picks[rel.ID] = lang
			covered = append(covered, audio...)
			break
		}
	}
	if len(extra) == 0 {
		return vs
	}
	out := slices.Concat(vs[:1], extra, vs[1:])
	return out[:min(len(out), limit)]
}
