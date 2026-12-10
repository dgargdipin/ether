package app

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/experience"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// frontendVersion exposes only facts known for this candidate. Resolver names
// are release labels, not verified file names, and a release's aggregate size
// does not prove a particular file revision or part count. ID stays the
// candidate id; broker issuance replaces it before a client-facing handle.
func frontendVersion(title *core.Title, version core.ReleaseVariant) frontend.Version {
	offer := experience.VersionOfferFrom(title, version)
	out := frontend.Version{ID: offer.ID, Name: offer.Name, Edition: offer.Edition, Media: offer.Media, AddedAt: offer.AddedAt, PublishedAt: offer.Publication}
	if out.Media.Estimated {
		out.Media.Streams = estimatedStreamsFromRelease(version.Release)
	}
	if strings.HasPrefix(version.Release.ID, "lab-") {
		out.Name = releaseparse.VersionLabelFromMedia(version.Release, version.Info)
	}
	if !offer.Media.Estimated {
		if name := probedFileName(offer.Name); name != "" {
			out.FileName = name
			out.Name = releaseparse.VersionLabelFromMedia(version.Release, version.Info)
			// The probed basename is that one file, so the version is a single part.
			one := 1
			out.PartCount = &one
		}
	}
	return out
}

// estimatedStreamsFromRelease derives display-only stream facts from the
// release tokens parsed out of the torrent/file name at search time
// (Release.Info). The synthesized profile estimate it replaces claimed the
// same 2160p/H.264/AAC for every candidate, which told pickers nothing;
// parsed tokens at least distinguish releases. Still Estimated: browse
// publishes these flagged and clients must not treat them as compatibility
// evidence. Nil when the release carries no usable tokens.
func estimatedStreamsFromRelease(rel core.Release) []core.StreamInfo {
	parsed := rel.Info
	if parsed.VideoCodec == "" && parsed.Height == 0 && !parsed.HDR10 && !parsed.DolbyVision && parsed.AudioCodec == "" {
		parsed = releaseparse.Parse(rel.Name)
	}
	var streams []core.StreamInfo
	if parsed.VideoCodec != "" || parsed.Height > 0 || parsed.HDR10 || parsed.DolbyVision {
		stream := core.StreamInfo{Type: "video", Codec: parsed.VideoCodec, Height: parsed.Height, DolbyVision: parsed.DolbyVision}
		if parsed.HDR10 && !parsed.DolbyVision {
			stream.ColorTransfer = "smpte2084"
		}
		streams = append(streams, stream)
	}
	if parsed.AudioCodec != "" {
		streams = append(streams, core.StreamInfo{Type: "audio", Codec: parsed.AudioCodec})
	}
	return streams
}
