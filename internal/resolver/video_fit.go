package resolver

import (
	"github.com/braedonsaunders/ether/internal/clientreg"
	"github.com/braedonsaunders/ether/internal/core"
)

const (
	reasonDolbyVision = "dolby vision not allowed for client"
	reasonHDR         = "HDR not allowed for client"
)

type videoFitKind uint8

const (
	videoCopy videoFitKind = iota
	videoConvertible
	videoUnsupported
)

type videoFit struct {
	kind        videoFitKind
	reason      string
	averageKbps float64
}

// releaseRangeRejection uses parsed range facts. A Dolby Vision release can
// also advertise an HDR10 base layer that the profile or decoder accepts.
func releaseRangeRejection(info core.ReleaseInfo, hdr10, dolbyVision bool) string {
	if info.DolbyVision {
		if !dolbyVision && !(info.HDR10 && hdr10) {
			return reasonDolbyVision
		}
	} else if info.HDR10 && !hdr10 {
		return reasonHDR
	}
	return ""
}

func exceedsCodecHeight(info core.ReleaseInfo, caps core.ClientCaps) bool {
	codec := info.VideoCodec
	limit := caps.VideoMaxHeights[codec]
	// At this point the name usually provides no bitstream level. Use the
	// standard height implied by the decoder's level as a pre-probe estimate.
	levelHeight := clientreg.DecoderLevelHeight(codec, caps.VideoLevels[codec])
	return (limit > 0 && info.Height > limit) ||
		(!caps.OwnerPlayback.Video && levelHeight > 0 && info.Height > levelHeight)
}

// releaseVideoFit checks known video facts before a media probe. Requested
// source height and reported screen size are ranking preferences outside this
// calculation. Callers choose the effective decoder and delivery caps.
func releaseVideoFit(rel core.Release, title *core.Title, caps core.ClientCaps, remoteCap int) videoFit {
	info := rel.Info
	fit := videoFit{averageKbps: releaseBitsPerSecond(sizedForEpisode(rel), title) / 1000}
	hasClient := caps.Download || len(caps.VideoCodecs) > 0 || len(caps.Containers) > 0 ||
		caps.MaxHeight > 0 || caps.MaxBitrateKbps > 0 || len(caps.VideoMaxHeights) > 0 || len(caps.VideoMaxBitrates) > 0 || len(caps.VideoLevels) > 0 ||
		caps.Product != "" || caps.Platform != "" || caps.Protocol != "" || caps.ExplicitNoHDR
	if caps.NoDeviceFit || !hasClient {
		return fit
	}

	codecHeightExceeded := exceedsCodecHeight(info, caps)
	// The download worker can retry with a taller source for encoding.
	allowTallerSource := caps.Download && !caps.OriginalDownload && caps.DownloadSourceMaxHeight > 0 && !caps.NoVideoTranscode
	switch {
	case sourceCodecNeedsTranscode(info, caps):
		fit.reason = "video codec unsupported by client"
	case (caps.MaxHeight > 0 && info.Height > caps.MaxHeight) || (codecHeightExceeded && !allowTallerSource):
		fit.reason = ReasonAboveClientMaxResolution
	default:
		fit.reason = releaseRangeRejection(info, caps.HDR10, caps.DolbyVision)
	}
	if fit.reason == "" && exceedsVideoBitrate(info, fit.averageKbps, caps, remoteCap) {
		fit.reason = "size too large for runtime"
	}
	if fit.reason != "" {
		fit.kind = videoConvertible
		if caps.Download || caps.NoVideoTranscode {
			fit.kind = videoUnsupported
		}
	} else if codecHeightExceeded {
		fit.kind, fit.reason = videoConvertible, ReasonAboveClientMaxResolution
	}
	return fit
}

func sourceCodecNeedsTranscode(info core.ReleaseInfo, caps core.ClientCaps) bool {
	return info.VideoCodec != "" && len(caps.VideoCodecs) > 0 && !caps.SupportsVideo(info.VideoCodec) &&
		!caps.OriginalSourceVideoCandidate(info.Container, info.VideoCodec)
}

func exceedsVideoBitrate(info core.ReleaseInfo, average float64, caps core.ClientCaps, remoteCap int) bool {
	limit := caps.MaxBitrateKbps
	if caps.Download {
		return limit > 0 && average*1.1 > float64(limit)
	}
	if caps.Remote && remoteCap > 0 && (limit == 0 || remoteCap < limit) {
		limit = remoteCap
	}
	switch info.AudioCodec {
	case "truehd", "dtshd", "flac":
		average -= 4000
	}
	return limit > 0 && average > float64(limit)
}

// releaseNeedsVideoTranscode checks only video. Remux and audio conversion
// remain possible when the picture already fits.
func releaseNeedsVideoTranscode(rel core.Release, title *core.Title, caps core.ClientCaps, remoteCap int) bool {
	return releaseVideoFit(rel, title, caps, remoteCap).kind != videoCopy
}
