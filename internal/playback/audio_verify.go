package playback

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

const maxUnknownAudioProbes = releasepolicy.MaxUnknownAudioProbes

func normalizedProfileLanguage(profile core.QualityProfile) string {
	return releasepolicy.RequiredProfileLanguage(profile)
}

// candidateNeedsAudioVerification reports whether rel requires a media probe to
// confirm that its audio tracks satisfy profile's strict language rules.
func candidateNeedsAudioVerification(profile core.QualityProfile, title *core.Title, rel core.Release) (required []string, unverified bool) {
	if rel.Info.Title == "" && len(rel.Info.Languages) == 0 && rel.Name != "" {
		rel.Info = releaseparse.Parse(rel.Name)
		rel.Info.Languages = releaseparse.MergeStatedAudio(rel.Info, rel.IndexerAudioLanguages)
	}
	orig := ""
	if title != nil {
		orig = strings.TrimSpace(title.Language)
	}
	if len(profile.ReleaseRules) > 0 {
		if pol, err := releasepolicy.Compile(profile.ReleaseRules); err == nil {
			ctx := releasepolicy.Context{OriginalLanguage: orig}
			if pol.Evaluate(rel, ctx).Rejected {
				if langs, ok := pol.UnverifiedAudioLanguages(rel, ctx); ok {
					required = append(required, langs...)
				}
			}
		}
	}
	required = releasepolicy.AppendUnverifiedProfileLanguage(required, profile, rel.Info, title)
	return required, len(required) > 0
}

// probedRequiredAudioRejection verifies actual probed audio tracks against the
// profile's strict audio-language requirements (profile.Language and
// profile.ReleaseRules "require" audio rules). It returns "" when satisfied or
// "audio is not in the profile's language (<lang>)" when no probed track
// matches the required language.
func probedRequiredAudioRejection(profile core.QualityProfile, title *core.Title, rel core.Release, info core.MediaInfo, fromResume bool) string {
	if missing := probedRequiredAudioLanguage(profile, title, rel, info, fromResume); missing != "" {
		return fmt.Sprintf("audio is not in the profile's language (%s)", missing)
	}
	return ""
}

func probedRequiredAudioLanguage(profile core.QualityProfile, title *core.Title, rel core.Release, info core.MediaInfo, fromResume bool) string {
	if info.StreamListIncomplete {
		return ""
	}
	langs, needsVerify := candidateNeedsAudioVerification(profile, title, rel)
	probed := releasepolicy.ProbedAudioLanguages(info.Streams)
	// Honor a declaration when an incomplete probe cannot contradict it.
	// A release admitted with unknown audio still needs confirmation.
	if len(probed) == 0 || info.Estimated {
		hasAudio := slices.ContainsFunc(info.Streams, func(stream core.StreamInfo) bool { return stream.Type == "audio" })
		if !needsVerify || (fromResume && !info.Estimated && !hasAudio) {
			return ""
		}
		return langs[0]
	}
	if specific := normalizedProfileLanguage(profile); specific != "" && !slices.ContainsFunc(probed, func(tag string) bool {
		return releaseparse.LanguageMatch(tag, specific) != releaseparse.LanguageNoMatch
	}) {
		return specific
	}
	if len(profile.ReleaseRules) > 0 {
		if pol, err := releasepolicy.Compile(profile.ReleaseRules); err == nil {
			orig := ""
			if title != nil {
				orig = strings.TrimSpace(title.Language)
			}
			if missing, ok := pol.RequiredAudioMissing(rel, releasepolicy.Context{OriginalLanguage: orig}, info.Streams, false); !ok {
				return missing
			}
		}
	}
	return ""
}

func audioLanguageEvidenceFor(rel core.Release, info core.MediaInfo, wanted []string, original string) core.AudioEvidence {
	matches := func(tag string) bool {
		return slices.ContainsFunc(wanted, func(want string) bool {
			return releaseparse.LanguageMatch(tag, want) != releaseparse.LanguageNoMatch
		})
	}
	if langs := releasepolicy.ProbedAudioLanguages(info.Streams); !info.Estimated && !info.StreamListIncomplete && len(langs) > 0 {
		if slices.ContainsFunc(langs, matches) {
			return core.AudioConfirmed
		}
		return core.AudioUnknown
	}
	parsed := releaseparse.Parse(rel.Name)
	langs := append(releaseparse.MergeStatedAudio(rel.Info, rel.IndexerAudioLanguages), parsed.Languages...)
	if slices.ContainsFunc(langs, matches) {
		return core.AudioNamed
	}
	if slices.Contains(langs, releaseparse.LanguageDual) || slices.Contains(langs, releaseparse.LanguageMulti) {
		return core.AudioMultilingual
	}
	if len(langs) == 0 && !rel.Info.Dubbed && !parsed.Dubbed && original != "" && matches(original) {
		src := releaseparse.LanguageName(rel.SourceLanguage)
		if src == "" || src == releaseparse.LanguageMulti || src == releaseparse.LanguageDual ||
			releaseparse.LanguageMatch(src, original) != releaseparse.LanguageNoMatch {
			return core.AudioNamed
		}
	}
	return core.AudioUnknown
}

func setPlexAudioEvidence(search *core.AudioSearch, wanted []string, original string, preferOriginal, catalogDefault bool) {
	search.SetEvidence(func(rel core.Release, info core.MediaInfo) core.AudioEvidence {
		evidence := plexAudioEvidence(rel, info, wanted, original, preferOriginal)
		if catalogDefault {
			return max(core.AudioUnknown, evidence)
		}
		return evidence
	})
}

func plexAudioEvidence(rel core.Release, info core.MediaInfo, wanted []string, original string, preferOriginal bool) core.AudioEvidence {
	matches := func(tag string) bool {
		return slices.ContainsFunc(wanted, func(want string) bool {
			return releaseparse.LanguageMatch(tag, want) != releaseparse.LanguageNoMatch
		})
	}
	if !info.Estimated && !info.StreamListIncomplete && slices.ContainsFunc(info.Streams, func(s core.StreamInfo) bool { return s.Type == "audio" }) {
		if !probedAudioAcceptableFor(info, wanted, preferOriginal) {
			return core.AudioProbeMismatch
		}
		// A known track match wins even when the release name says otherwise.
		if slices.ContainsFunc(releasepolicy.ProbedAudioLanguages(info.Streams), matches) {
			return core.AudioConfirmed
		}
		if !preferOriginal && slices.ContainsFunc(info.Streams, func(s core.StreamInfo) bool {
			return s.Type == "audio" && slices.ContainsFunc(wanted, func(want string) bool {
				return langtag.BestStreamMatchRank(want, s.Language, s.Title) > 0
			})
		}) {
			return core.AudioConfirmed
		}
		return core.AudioUnknown
	}
	parsed := releaseparse.Parse(rel.Name)
	// Audio the indexer states counts as named, like the name's own tags.
	langs := releaseparse.MergeStatedAudio(parsed, rel.IndexerAudioLanguages)
	if slices.ContainsFunc(langs, matches) {
		return core.AudioNamed
	}
	if slices.Contains(langs, releaseparse.LanguageMulti) {
		return core.AudioUnknown
	}
	if slices.Contains(langs, releaseparse.LanguageDual) {
		if releaseparse.KnownLanguage(original) && !matches(original) {
			return core.AudioDualOther
		}
		return core.AudioUnknown
	}
	if parsed.OriginalAudioTagged && releaseparse.KnownLanguage(original) {
		if matches(original) {
			return core.AudioNamed
		}
		return core.AudioNameMismatch
	}
	if slices.ContainsFunc(langs, releaseparse.KnownLanguage) {
		return core.AudioNameMismatch
	}
	return core.AudioUnknown
}

// audioSearchAlternates preserves resolver rank within each language tier.
func (m *Manager) audioSearchAlternates(search *core.AudioSearch, wanted []string, missing, original string, alternates []core.Release) []core.Release {
	wanted = append(slices.Clone(wanted), missing)
	var tiers [core.AudioConfirmed + 1][]core.Release
	for _, rel := range alternates {
		if search.KnownWrong(rel) {
			continue
		}
		info, _ := m.CachedReleaseProbe(rel)
		tier := audioLanguageEvidenceFor(rel, info, wanted, original)
		tiers[tier] = append(tiers[tier], rel)
	}
	return slices.Concat(tiers[core.AudioConfirmed], tiers[core.AudioNamed], tiers[core.AudioMultilingual], tiers[core.AudioUnknown])
}

func (m *Manager) plexAudioAlternates(ctx context.Context, search *core.AudioSearch, alternates []core.Release) []core.Release {
	if len(alternates) < 2 || !search.HasEvidence() {
		return alternates
	}
	ctx = m.withPreloadedReleaseProbes(ctx, alternates)
	evidence := make(map[string]core.AudioEvidence, len(alternates))
	for _, rel := range alternates {
		info, _ := m.cachedReleaseProbe(ctx, rel)
		// The resolver has already ranked these sources using the profile.
		// Newly available probes can move language mismatches into fallback.
		evidence[rel.ID] = min(core.AudioUnknown, search.Evidence(rel, info))
	}
	ordered := slices.Clone(alternates)
	slices.SortStableFunc(ordered, func(a, b core.Release) int {
		return cmp.Compare(evidence[b.ID], evidence[a.ID])
	})
	return ordered
}

func (m *Manager) selectAudioFallback(ctx context.Context, s *session, g *generation, wanted string) {
	tracks := &core.AudioFallbackTracks{Audio: -1, Subtitle: -1}
	info := g.infoSnapshot()
	if s.title != nil && s.title.Language != "" {
		tracks.Audio = matchingFallbackTrack(info, "audio", []string{s.title.Language})
	}
	user := m.effectiveResolveUser(ctx, s.user)
	subtitleLanguages := user.SubtitleLanguages
	if len(subtitleLanguages) == 0 {
		subtitleLanguages = []string{wanted}
	}
	tracks.Subtitle = matchingFallbackTrack(info, "subtitle", subtitleLanguages)
	g.audioFallback = tracks

	detail := langtag.CanonicalBCP47(wanted)
	for _, stream := range info.Streams {
		if stream.Type == "subtitle" && stream.Index == tracks.Subtitle {
			langs := langtag.EffectiveLanguages(stream.Language, stream.Title)
			if len(langs) != 0 {
				detail += "|" + langtag.CanonicalBCP47(langs[0])
			}
			break
		}
	}
	m.recordTimelineContext(ctx, s, TimelineEvent{Kind: "audio_language_fallback", Level: "info", Message: "Original audio fallback", Detail: detail})
}

func matchingFallbackTrack(info core.MediaInfo, kind string, wanted []string) int {
	for _, lang := range wanted {
		best, strength := -1, 0
		for _, stream := range info.Streams {
			if stream.Type != kind || (stream.Commentary != nil && *stream.Commentary) {
				continue
			}
			match := langtag.BestStreamMatchRank(lang, stream.Language, stream.Title)
			if match == 0 {
				continue
			}
			score := int(match) * 4
			if !stream.Forced {
				score += 2
			}
			if stream.Default {
				score++
			}
			if score > strength {
				best, strength = stream.Index, score
			}
		}
		if best >= 0 {
			return best
		}
	}
	return -1
}
