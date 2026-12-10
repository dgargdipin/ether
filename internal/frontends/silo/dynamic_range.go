package silo

import "github.com/braedonsaunders/ether/internal/frontend"

func siloObservedRange(media frontend.MediaInfo, stream frontend.StreamInfo) string {
	if media.Estimated {
		return ""
	}
	return siloDynamicRange(stream)
}

// observedRangeToken maps the first video stream's measured range to the
// display token rows publish (empty when unmeasured).
func observedRangeToken(media frontend.MediaInfo, streams []frontend.StreamInfo) string {
	for _, stream := range streams {
		if stream.Type != "video" {
			continue
		}
		switch siloObservedRange(media, stream) {
		case "dolby_vision":
			return "DV"
		case "hdr10_plus":
			return "HDR10+"
		case "hdr10":
			return "HDR10"
		case "hlg":
			return "HLG"
		case "sdr":
			return "SDR"
		}
		return ""
	}
	return ""
}

// siloDynamicRange returns an empty string when the probe cannot establish a
// range. Positive enhancement evidence takes precedence over base transfer.
func siloDynamicRange(s frontend.StreamInfo) string {
	positive := func(v *bool) bool { return v != nil && *v }
	if s.DolbyVision || positive(s.DolbyVisionConfigurationPresent) || positive(s.DolbyVisionBLCompatibilityIDPresent) || positive(s.DolbyVisionRPUPresent) || positive(s.DolbyVisionELPresent) || positive(s.DolbyVisionBLPresent) || s.DolbyVisionProfile > 0 || (s.ProbedDolbyVisionProfile != nil && *s.ProbedDolbyVisionProfile > 0) {
		return "dolby_vision"
	}
	if positive(s.HDR10Plus) {
		return "hdr10_plus"
	}
	switch s.ColorTransfer {
	case "smpte2084":
		return "hdr10"
	case "arib-std-b67":
		return "hlg"
	}
	// The same evidence Emby uses: Dolby Vision is known absent, HDR10+ is
	// not present, and the transfer is not PQ. Untagged 8-bit 4:2:0 is SDR.
	if s.DolbyVisionConfigurationPresent != nil && !*s.DolbyVisionConfigurationPresent && (s.HDR10Plus == nil || !*s.HDR10Plus) && frontend.KnownSDR(s) {
		return "sdr"
	}
	return ""
}
