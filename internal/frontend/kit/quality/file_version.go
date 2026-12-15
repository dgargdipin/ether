package quality

import (
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// FileVersionLabel describes a file using only recognized media facts.
func FileVersionLabel(v core.ReleaseVariant) string {
	info := v.Release.Info
	height := info.Height
	var dynamicRange string
	switch {
	case info.DolbyVision:
		dynamicRange = "DV"
	case info.HDR10:
		dynamicRange = "HDR10"
	}
	if video := v.Info.Video(); video != nil && !v.Info.Estimated {
		if tier := core.ResolutionTier(video.Width, video.Height); tier != 0 {
			height = tier
		}
		switch {
		case video.DolbyVision, video.DolbyVisionProfile > 0,
			video.ProbedDolbyVisionProfile != nil && *video.ProbedDolbyVisionProfile > 0,
			video.DolbyVisionConfigurationPresent != nil && *video.DolbyVisionConfigurationPresent:
			dynamicRange = "DV"
		case video.HDR10Plus != nil && *video.HDR10Plus:
			dynamicRange = "HDR10+"
		case video.ColorTransfer == "smpte2084":
			dynamicRange = "HDR10"
		case video.ColorTransfer == "arib-std-b67":
			dynamicRange = "HLG"
		case video.ColorTransfer != "" && video.ColorTransfer != "unknown" && video.ColorTransfer != "unspecified":
			dynamicRange = ""
		}
	}
	source := DiscSourceLabel(v.Release, v.DiscFormat)
	if source == "" {
		source = core.SourceLabel(info.Source)
	}
	edition := VersionEditionLabel(v.Edition)
	if edition == "" {
		edition = VersionEditionLabel(info.Edition)
	}
	var parts []string
	if height > 0 {
		parts = append(parts, strconv.Itoa(height)+"p")
	}
	for _, part := range []string{source, FileVideoCodecLabel(v), dynamicRange, edition} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, " ")
}

// VersionFileLabel uses the release facts carried by a version projection,
// with a media-only fallback for older callers that supply just a probe.
func VersionFileLabel(v frontend.Version) string {
	if v.Display.FileLabel != "" {
		return v.Display.FileLabel
	}
	return FileVersionLabel(core.ReleaseVariant{Edition: v.Edition, Info: v.Media})
}

// FileVideoCodecLabel names a recognized codec from the probe or release.
func FileVideoCodecLabel(v core.ReleaseVariant) string {
	codec := v.Release.Info.VideoCodec
	if video := v.Info.Video(); video != nil && !v.Info.Estimated && video.Codec != "" {
		codec = video.Codec
	}
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "hevc", "h265", "h.265", "x265", "hev1", "hvc1":
		return "HEVC"
	case "h264", "h.264", "avc", "avc1":
		return "H.264"
	case "x264":
		return "x264"
	case "av1", "av01":
		return "AV1"
	case "mpeg2", "mpeg2video":
		return "MPEG-2"
	case "mpeg4":
		return "MPEG-4"
	case "vc1":
		return "VC-1"
	case "vp8":
		return "VP8"
	case "vp9":
		return "VP9"
	case "vvc", "h266":
		return "VVC"
	default:
		return ""
	}
}
