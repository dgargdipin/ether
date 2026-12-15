package resolver

import (
	"math"
	"regexp"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// uhdDiscMaxMBPerMin is the most an untouched UHD Blu-ray can average
// (the format tops out near 144 Mbps for video and audio together).
const uhdDiscMaxMBPerMin = 1100

// effectiveMaxSizeMBPerMin is a profile's size ceiling for one release. A
// ceiling already sized for remuxes (400 MB/min and up, 1080p remuxes run
// 200-300) accepts every UHD disc remux or encode up to what the disc
// format can hold: 4K remuxes average 600-800 MB/min, so the default 4K
// profile's 600 would otherwise turn every one of them away. A lower
// ceiling is a deliberate bandwidth or storage limit and stands.
func effectiveMaxSizeMBPerMin(profileMax float64, info core.ReleaseInfo) float64 {
	if profileMax >= 400 && info.Height >= 2160 && (info.Source == core.SourceRemux || info.Source == core.SourceBluRay) {
		return max(profileMax, uhdDiscMaxMBPerMin)
	}
	return profileMax
}

// bitrateFloorMbps is the average bitrate below which a release of this
// resolution and source is a starved re-encode rather than what its name
// claims: a "2160p" BluRay rip at 5 Mbps looks worse than a good 1080p.
// Untouched web streams are allowed less (services ship efficient HEVC);
// 0 means no floor applies.
func bitrateFloorMbps(info core.ReleaseInfo, animation bool) float64 {
	var floor float64
	switch {
	case info.Height >= 2160:
		switch info.Source {
		case core.SourceRemux:
			floor = 25
		case core.SourceBluRay:
			floor = 12
		case core.SourceWEBDL:
			floor = 5
		case core.SourceHDTV:
			floor = 10
		default:
			floor = 7
		}
	case info.Height >= 1080:
		switch info.Source {
		case core.SourceRemux:
			floor = 15
		case core.SourceBluRay:
			floor = 5
		case core.SourceHDTV:
			floor = 3
		default:
			floor = 2
		}
	case info.Height >= 720:
		floor = 1
	default:
		return 0
	}
	if animation {
		// Flat colour compresses far better than live action.
		floor /= 2
	}
	return floor
}

// starvedPenalty drops a release below its floor under a well-encoded
// release one resolution down, HDR, codec and audio bonuses included: a
// starved "4K" keeps no advantage from its label.
func starvedPenalty(height int) float64 {
	switch {
	case height >= 2160:
		return 60
	case height >= 1080:
		return 30
	default:
		return 10
	}
}

// averageMbps is a release's average bitrate over the title's runtime.
func averageMbps(size int64, t *core.Title) (float64, bool) {
	if size <= 0 || t == nil || t.Runtime <= 0 {
		return 0, false
	}
	return float64(size) * 8 / t.Runtime.Seconds() / 1e6, true
}

// bitrateScore rates how well a release's bitrate serves its resolution:
// a penalty below the floor, and up to 8 points for twice to four times
// the floor, so a fuller encode beats a starved one of the same name.
func bitrateScore(rel core.Release, t *core.Title) float64 {
	mbps, ok := averageMbps(rel.Size, t)
	if !ok {
		return 0
	}
	floor := bitrateFloorMbps(rel.Info, isAnimation(t))
	if floor <= 0 {
		return 0
	}
	if mbps < floor {
		return -starvedPenalty(rel.Info.Height)
	}
	return min(8, 4*math.Log2(mbps/floor))
}

func isAnimation(t *core.Title) bool {
	if t == nil {
		return false
	}
	for _, g := range t.Genres {
		if g == "Animation" {
			return true
		}
	}
	return t.IsAnime()
}

// sameTier reports releases of one tier for hedged validation: the same
// place in the quality order, height and HDR kind (qualityTier), both
// above or both below their bitrate floor, and both in an accepted audio
// language or both not.
func sameTier(a, b candidate) bool {
	if a.keys.sourceBand != b.keys.sourceBand || a.localFirst != b.localFirst {
		return false
	}
	if a.keys.addonOrder > 0 || b.keys.addonOrder > 0 {
		return a.keys.addonOrder == b.keys.addonOrder
	}
	return a.keys.position == b.keys.position &&
		qualityTier(a.rel.Info) == qualityTier(b.rel.Info) &&
		a.starved == b.starved &&
		a.langOK == b.langOK &&
		a.langRank == b.langRank
}

// sameQuality reports releases that are interchangeable for source
// routing: one cut, policy and quality tier (sameTier), and the same kind of
// source, since a remux is not a re-encode, nor a disc encode a web file.
// A faster or preferred source never swaps one for another.
func sameQuality(a, b candidate) bool {
	return core.SameReleaseCut(a.rel.Info, b.rel.Info) &&
		releaseparse.IsStereo(a.rel.Info.Stereo3D) == releaseparse.IsStereo(b.rel.Info.Stereo3D) &&
		samePreferenceTier(a, b) && releasepolicy.Equivalent(a.policy, b.policy) && pluginKeysEqual(a, b) &&
		sameTier(a, b) &&
		sourceClass(a.rel.Info.Source) == sourceClass(b.rel.Info.Source)
}

func sourceClass(s core.Source) string {
	switch s {
	case core.SourceRemux:
		return "remux"
	case core.SourceBluRay:
		return "disc"
	case core.SourceWEBDL, core.SourceWEBRip:
		return "web"
	}
	return "other"
}

// upscaleRe matches names that say they were upscaled or AI-enhanced.
// Frame-interpolated 60 fps copies of film and TV are made the same way.
var upscaleRe = regexp.MustCompile(`(?i)(^|[ ._\-\[(])(upscaled?|upscaler|uprez|upres|ai[ ._-]?(upscaled?|enhanced|upscale)|60fps|interpolated)($|[ ._\-\])])`)

// upscaleEvidence identifies 2160p releases that are upscales
// rather than UHD sources: any that say so, and, when the pool has a
// 1080p remux but nothing from a UHD disc (a 2160p remux or a UHD-labelled
// Blu-ray), every 2160p "Blu-ray" or unlabelled file. Titles without a UHD
// release (most anime, older TV) get 4K files made from the 1080p disc;
// they are no better than that disc. Anime is mastered at 1080p, so there a 2160p
// web file without a UHD disc is a service-side upscale too; live-action
// web 4K is often a genuine 4K master and stays.
type upscaleEvidence struct {
	hdRemux bool
	uhdDisc bool
}

func discEvidence(rels []core.Release) upscaleEvidence {
	var evidence upscaleEvidence
	for _, r := range rels {
		switch {
		case r.Info.ResolutionTier() == 1080 && r.Info.Source == core.SourceRemux:
			evidence.hdRemux = true
		case r.Info.ResolutionTier() >= 2160 && (r.Info.Source == core.SourceRemux || (r.Info.Source == core.SourceBluRay && uhdLabelled(r.Name))):
			evidence.uhdDisc = true
		}
	}
	return evidence
}

func (e upscaleEvidence) isUpscale(r core.Release, anime bool) bool {
	return r.Info.ResolutionTier() >= 2160 && (upscaleRe.MatchString(r.Name) ||
		(e.hdRemux && !e.uhdDisc && (r.Info.Source == core.SourceBluRay || r.Info.Source == core.SourceUnknown || anime)))
}

func uhdLabelled(name string) bool {
	return uhdRe.MatchString(name)
}

var uhdRe = regexp.MustCompile(`(?i)(^|[ ._\-\[(])uhd($|[ ._\-\])])`)
