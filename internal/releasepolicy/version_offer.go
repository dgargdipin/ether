package releasepolicy

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// VersionFallback checks the facts that a replacement for an issued version
// must preserve. Callers supply cached or already-probed media facts.
type VersionFallback struct {
	id        string
	tier      int
	band      int
	hdr       string
	languages []string
	sameTier  bool
	edition   string
}

func NewVersionFallback(offer core.VersionOffer, wanted []string) VersionFallback {
	if offer.Release.Info.Height == 0 && offer.Release.Info.Title == "" {
		offer.Release.Info = releaseparse.Parse(offer.Release.Name)
	}
	tier, band, hdr := versionVideoFacts(offer.Release, offer.Info)
	advertised := ProbedAudioLanguages(offer.Info.Streams)
	if len(advertised) == 0 {
		advertised = versionAudioFacts(offer.Release, offer.Info)
	}
	languages := advertised
	if offer.AudioLanguage != "" {
		languages = []string{offer.AudioLanguage}
	} else if len(wanted) > 0 && (len(advertised) == 0 || matchesVersionLanguage(advertised, wanted[0])) {
		languages = wanted[:1]
	}
	return VersionFallback{offer.Release.ID, tier, band, hdr, languages, offer.SameTier, offer.Release.Info.Edition}
}

func (v VersionFallback) Allows(rel core.Release, info core.MediaInfo) bool {
	if v.id == "" || rel.ID == v.id {
		return true
	}
	if !v.matchesVideo(rel, info) {
		return false
	}
	langs := versionAudioFacts(rel, info)
	return len(v.languages) > 0 && !slices.ContainsFunc(v.languages, func(want string) bool {
		return !matchesVersionLanguage(langs, want)
	})
}

// AllowsUntagged preserves the advertised picture and edition for a language
// slot whose candidate has neither a declared language nor a known audio track.
func (v VersionFallback) AllowsUntagged(rel core.Release, info core.MediaInfo) bool {
	return len(rel.Info.Languages) == 0 && strings.TrimSpace(rel.SourceLanguage) == "" &&
		len(versionAudioFacts(rel, info)) == 0 &&
		(v.id == "" || rel.ID == v.id || v.matchesVideo(rel, info))
}

func (v VersionFallback) matchesVideo(rel core.Release, info core.MediaInfo) bool {
	tier, band, hdr := versionVideoFacts(rel, info)
	return v.tier != 0 && tier == v.tier && band == v.band &&
		((!v.sameTier && v.hdr == "sdr") || hdr == v.hdr) &&
		(!v.sameTier || strings.EqualFold(v.edition, rel.Info.Edition))
}

func matchesVersionLanguage(languages []string, want string) bool {
	return slices.ContainsFunc(languages, func(lang string) bool {
		return releaseparse.LanguageMatch(lang, want) == releaseparse.LanguageExactMatch
	})
}

func versionAudioFacts(rel core.Release, info core.MediaInfo) []string {
	if !info.Estimated {
		if langs := ProbedAudioLanguages(info.Streams); len(langs) > 0 {
			return langs
		}
	}
	return slices.DeleteFunc(slices.Clone(rel.Info.Languages), func(lang string) bool {
		switch releaseparse.LanguageName(lang) {
		case "", releaseparse.LanguageMulti, releaseparse.LanguageDual:
			return true
		}
		return false
	})
}

func versionVideoFacts(rel core.Release, info core.MediaInfo) (tier, band int, hdr string) {
	if !info.Estimated {
		if video := info.Video(); video != nil {
			return core.ResolutionTier(video.Width, video.Height), core.ResolutionTier(0, video.Height), VideoDynamicRange(video)
		}
	}
	tier = rel.Info.ResolutionTier()
	hdr = "sdr"
	name := strings.ToUpper(rel.Name)
	switch {
	case rel.Info.DolbyVision:
		hdr = "dv"
	case rel.Info.HDR10 && (strings.Contains(name, "HDR10+") || strings.Contains(name, "HDR10PLUS")):
		hdr = "hdr10+"
	case rel.Info.HDR10:
		hdr = "hdr10"
	}
	return tier, tier, hdr
}

func VideoDynamicRange(video *core.StreamInfo) string {
	switch {
	case video.DolbyVision || video.DolbyVisionProfile > 0 || (video.ProbedDolbyVisionProfile != nil && *video.ProbedDolbyVisionProfile > 0):
		return "dv"
	case video.HDR10Plus != nil && *video.HDR10Plus:
		return "hdr10+"
	case video.ColorTransfer == "smpte2084":
		return "hdr10"
	case video.ColorTransfer == "arib-std-b67":
		return "hlg"
	default:
		return "sdr"
	}
}
