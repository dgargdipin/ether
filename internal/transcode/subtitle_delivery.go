package transcode

import (
	"slices"

	"github.com/braedonsaunders/ether/internal/clientreg"
	"github.com/braedonsaunders/ether/internal/core"
)

type SubtitleDelivery string

const (
	SubtitleEmbedded    SubtitleDelivery = "embedded"
	SubtitleExternal    SubtitleDelivery = "external"
	SubtitleRendition   SubtitleDelivery = "rendition"
	SubtitleImageWindow SubtitleDelivery = "image-window"
	SubtitleBurn        SubtitleDelivery = "burn"
)

type SubtitleTarget struct {
	SourceContainer string
	Container       string
	Protocol        string
	Original        bool
	Rendition       bool
	Burn            bool
	BurnText        bool

	// MuxOnly is used when assembling FFmpeg arguments for an already
	// negotiated output. A staged text sidecar can be read as an input.
	MuxOnly        bool
	StagedExternal bool
}

// ResolveSubtitleDelivery selects the delivery method for a track in the
// actual output. An empty method means there is no supported delivery.
func ResolveSubtitleDelivery(track core.StreamInfo, caps core.ClientCaps, target SubtitleTarget) SubtitleDelivery {
	codec := core.SubtitleCodecName(track.Codec)
	image, text := IsImageSubtitle(codec), IsTextSubtitle(codec)
	if image && track.External {
		// FFmpeg's bitmap overlay takes a stream from the media input.
		return ""
	}
	if target.Burn && (image || text && target.BurnText) {
		return SubtitleBurn
	}
	muxable := target.Container == ContainerMatroska && target.Protocol != core.ProtocolDASH &&
		(text || codec == "pgs" || codec == "vobsub" || codec == "dvbsub") &&
		(!track.External || text && target.StagedExternal)
	if target.MuxOnly {
		if muxable {
			return SubtitleEmbedded
		}
		return ""
	}
	container := target.Container
	if target.Original {
		container = target.SourceContainer
	}
	profiles := caps.Profiles
	declaresEmbedding := profiles != nil && profiles.Subtitles != nil && caps.Protocol != "vela" && !caps.OwnerPlayback.Subtitles
	embedded := (!track.External && track.ExternalURL == "" && target.Original) || muxable
	if embedded && declaresEmbedding && slices.ContainsFunc(profiles.Subtitles, func(p core.ClientSubtitleProfile) bool {
		return core.MatchesSubtitleProfile(p, track, "embed", container)
	}) {
		return SubtitleEmbedded
	}
	if image {
		if caps.SupportsImageSubtitleWindowIn(track, target.SourceContainer) {
			return SubtitleImageWindow
		}
		if embedded {
			switch {
			case declaresEmbedding:
				// Infuse's sparse declaration describes server-delivered
				// subtitles. Its original player also decodes these images.
				if target.Original && clientreg.InfuseJellyfin(caps.Product) && profiles.DirectPlay == nil && codec != "xsub" {
					return SubtitleEmbedded
				}
			case UsesVelaImageSubtitleDelivery(caps, codec):
				if target.Original && core.SupportsEmbeddedImageSubtitle(track, caps.SubtitleCodecs) {
					return SubtitleEmbedded
				}
			default:
				if core.SupportsEmbeddedImageSubtitle(track, ClientPolicyFor(caps).SubtitleCodecs) {
					return SubtitleEmbedded
				}
			}
		}
		return SubtitleBurn
	}
	if text && target.Rendition && !track.External {
		return SubtitleRendition
	}
	if text || track.Type == "subtitle" {
		// Incomplete probe data can omit the codec. The sidecar service
		// confirms availability before the client receives a URL.
		return SubtitleExternal
	}
	return ""
}

func subtitleTarget(info core.MediaInfo, opts core.DecideOptions, container string, original bool) SubtitleTarget {
	return SubtitleTarget{
		SourceContainer: info.Container, Container: container, Protocol: opts.Protocol,
		Original: original, Burn: opts.BurnSubtitles, BurnText: opts.BurnTextSubtitles,
	}
}
