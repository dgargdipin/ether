package transcode

import (
	"fmt"

	"github.com/braedonsaunders/ether/internal/core"
)

// OriginalPlaybackBudgetRejection checks the limits shared by source
// preparation and final admission of an original file.
func OriginalPlaybackBudgetRejection(info core.MediaInfo, caps core.ClientCaps, opts core.DecideOptions, remoteCap int) []string {
	var reasons []string
	if caps.EffectiveAlwaysEncodeVideo() {
		reasons = append(reasons, "owner policy requires video encoding")
	}
	if caps.OwnerPlayback.Containers && (!info.Estimated || info.Container != "") && !caps.SupportsContainer(info.Container) {
		reasons = append(reasons, "source container excluded by app compatibility override")
	}
	if v := info.Video(); v != nil {
		if caps.OwnerPlayback.Video && !caps.SupportsVideo(v.Codec) {
			reasons = append(reasons, "video codec excluded by app compatibility override")
		}
		if reason := DirectPlayDolbyVisionRejection(v, caps, opts); reason != "" {
			reasons = append(reasons, reason)
		}
		if height := SDROutputHeightLimit(v, opts, false); height > 0 && v.Height > height {
			reasons = append(reasons, fmt.Sprintf("%dp exceeds client %dp limit", v.Height, height))
		}
		if opts.MaxHeight > 0 && v.Height > opts.MaxHeight {
			reasons = append(reasons, fmt.Sprintf("%dp exceeds client %dp limit", v.Height, opts.MaxHeight))
		}
		if opts.MaxWidth > 0 && v.Width > opts.MaxWidth {
			reasons = append(reasons, fmt.Sprintf("%dpx width exceeds client %dpx limit", v.Width, opts.MaxWidth))
		}
		if h := caps.VideoMaxHeights[v.Codec]; h > 0 && v.Height > h {
			reasons = append(reasons, fmt.Sprintf("%dp exceeds %dp %s decoder limit", v.Height, h, v.Codec))
		}
		if _, sourceVideoKbps := sourceRates(info, v); caps.VideoMaxBitrates[v.Codec] > 0 && sourceVideoKbps > caps.VideoMaxBitrates[v.Codec] && !caps.OwnerPlayback.Bitrate {
			reasons = append(reasons, fmt.Sprintf("%d kbps exceeds %d kbps %s decoder limit", sourceVideoKbps, caps.VideoMaxBitrates[v.Codec], v.Codec))
		}
		if caps.MaxHeightSource == "App compatibility override" && caps.MaxHeight > 0 && v.Height > caps.MaxHeight {
			reasons = append(reasons, fmt.Sprintf("%dp exceeds %dp app compatibility limit", v.Height, caps.MaxHeight))
		} else if height := minPositive(caps.QualityRuleMaxHeight, caps.MaxHeight); height > 0 &&
			(caps.ExplicitMaxHeight || caps.QualityRuleMaxHeight > 0) && v.Height > height &&
			(opts.MaxHeight <= 0 || height < opts.MaxHeight) {
			reasons = append(reasons, fmt.Sprintf("%dp exceeds client %dp limit", v.Height, height))
		}
	}
	sourceKbps := SourceBitrateKbps(info)
	if limit := playbackBitrateLimit(sourceKbps, caps, opts, remoteCap); limit.RejectsOriginal {
		reasons = append(reasons, caps.BitrateLimitReason(sourceKbps, limit.Kbps))
	}
	return reasons
}
