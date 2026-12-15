package core

import (
	"fmt"
	"slices"
)

// ReleaseQualityName is a release's quality in a quality order's terms
// ("webdl-1080", "unknown-2160") at height h; "" when it names no height.
// A DVD rip that names none is a 480p DVD, as Radarr and Sonarr grade it.
func ReleaseQualityName(info ReleaseInfo, h int) string {
	source := string(info.Source)
	if info.Source == SourceUnknown {
		source = "unknown"
	}
	if h == 0 {
		if info.Source != SourceDVD {
			return ""
		}
		h = 480
	}
	return fmt.Sprintf("%s-%d", source, h)
}

// QualityPosition is the release's place in the quality order (Radarr and
// Sonarr's QualityProfile.GetIndex): higher is better, qualities in one item
// tie, and a quality no item lists ranks 0. An explicitly listed height
// takes precedence over its nominal tier.
func QualityPosition(order []QualityItem, info ReleaseInfo, height int) int {
	q := ReleaseQualityName(info, height)
	if q == "" {
		return 0
	}
	var tierName string
	if tier := ResolutionTier(0, height); tier != height {
		tierName = ReleaseQualityName(info, tier)
	}
	tierPosition := 0
	for i, item := range order {
		if slices.Contains(item.Qualities, q) {
			return len(order) - i
		}
		if tierPosition == 0 && tierName != "" && slices.Contains(item.Qualities, tierName) {
			tierPosition = len(order) - i
		}
	}
	return tierPosition
}

// CompareFallbackQuality orders playable alternates by configured quality group.
// Unlisted releases fall back in descending resolution order.
func CompareFallbackQuality(a, b ReleaseInfo, order []QualityItem) int {
	if x, y := QualityPosition(order, a, a.Height), QualityPosition(order, b, b.Height); x != y || x != 0 {
		return y - x
	}
	return b.ResolutionTier() - a.ResolutionTier()
}
