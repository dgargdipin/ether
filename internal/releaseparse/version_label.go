package releaseparse

import (
	"slices"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

// DiscSourceLabel names an authored disc. Release names are used only to
// recognize disc markers and never copied into the label.
func DiscSourceLabel(release core.Release, format string) string {
	if format == "" {
		format = DiscBackupFormat(release.Name)
	}
	switch format {
	case "dvd":
		return "DVD"
	case "uhd", "uhd-bluray":
		return "UHD Blu-ray"
	case "bluray":
		tokens := Tokens(release.Name)
		if release.Info.Height >= 1800 || slices.Contains(tokens, "uhd") ||
			slices.Contains(tokens, "2160p") || slices.Contains(tokens, "4k") {
			return "UHD Blu-ray"
		}
		return "Blu-ray"
	}
	return ""
}

// VersionQualityLabel is the compact video description used by version menus.
func VersionQualityLabel(release core.Release) string {
	info := release.Info
	disc := DiscSourceLabel(release, "")
	res := "SD"
	switch {
	case info.Height >= 1800:
		res = "4K"
	case info.Height >= 1000:
		res = "1080p"
	case info.Height >= 700:
		res = "720p"
	case info.Height > 0 && (disc != "DVD" || info.Height > 576):
		res = strconv.Itoa(info.Height) + "p"
	}
	if info.Height <= 0 {
		switch disc {
		case "Blu-ray":
			res = ""
		case "UHD Blu-ray":
			res = "4K"
		}
	}
	parts := []string{res}
	switch {
	case info.DolbyVision:
		parts = append(parts, "Dolby Vision")
	case info.HDR10:
		parts = append(parts, "HDR10")
	}
	video := strings.TrimSpace(strings.Join(parts, " "))
	if disc != "" {
		if video == "" {
			return disc
		}
		return disc + " · " + video
	}
	if source := core.SourceLabel(info.Source); source != "" {
		return video + " " + source
	}
	return video
}

// VersionLabel describes a release from its structured facts.
func VersionLabel(release core.Release, size int64) string {
	parts := []string{VersionQualityLabel(release)}
	for _, part := range []string{
		VersionEditionLabel(release.Info.Edition),
		core.VersionAudioLabel(release.Info),
		core.VersionSizeLabel(size),
	} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, " · ")
}

// VersionLabelFromMedia describes a copy from the release and available tracks.
func VersionLabelFromMedia(release core.Release, media core.MediaInfo) string {
	if video := media.Video(); video != nil {
		release.Info.Height = core.ResolutionTier(video.Width, video.Height)
		release.Info.DolbyVision = video.DolbyVision
		release.Info.HDR10 = video.ColorTransfer == "smpte2084"
	}
	for _, stream := range media.Streams {
		if stream.Type == "audio" {
			release.Info.AudioCodec = stream.Codec
			break
		}
	}
	size := media.Size
	if size <= 0 {
		size = release.Size
	}
	return VersionLabel(release, size)
}
