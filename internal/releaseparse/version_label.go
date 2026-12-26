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
func VersionQualityLabel(release core.Release, media core.MediaInfo) string {
	return WithStereoLabel(versionQualityLabel(release), StereoLayout(release, "", media))
}

// WithStereoLabel includes the detected stereo layout in an existing version label.
func WithStereoLabel(label, layout string) string {
	label, auto := strings.CutPrefix(label, "Auto · ")
	if rest, ok := strings.CutPrefix(label, "3D · "); ok {
		description, remaining, _ := strings.Cut(rest, " · ")
		switch description {
		case "Half Side by Side", "Full Side by Side", "Side by Side",
			"Half Top/Bottom", "Full Top/Bottom", "Top/Bottom", "Multiview", "MV-HEVC":
			rest = remaining
		}
		label = rest
	}
	var stereo string
	switch layout {
	case "", "2D":
	case "HSBS":
		stereo = "3D · Half Side by Side"
	case "FSBS":
		stereo = "3D · Full Side by Side"
	case "HOU", "TAB-half", "TAB-HALF":
		stereo = "3D · Half Top/Bottom"
	case "FOU":
		stereo = "3D · Full Top/Bottom"
	case "SBS":
		stereo = "3D · Side by Side"
	case "OU", "TAB":
		stereo = "3D · Top/Bottom"
	case "MV-HEVC":
		stereo = "3D · MV-HEVC"
	case "MVC":
		stereo = "3D · Multiview"
	default:
		stereo = "3D"
	}
	if stereo != "" {
		if label != "" {
			label = stereo + " · " + label
		} else {
			label = stereo
		}
	}
	if auto && label == "" {
		return "Auto"
	}
	if auto {
		return "Auto · " + label
	}
	return label
}

func versionQualityLabel(release core.Release) string {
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

// VersionLabel describes a release from its structured facts. The audio
// languages the name declares are listed after the audio facts
// ("· ENG/JPN") so a dub can be told apart from the original; a bare
// MULTI or DUAL names no language and adds nothing.
func VersionLabel(release core.Release, size int64) string {
	return versionLabel(release, core.MediaInfo{}, size, LanguageCodesLabel(release.Info.Languages))
}

func versionLabel(release core.Release, media core.MediaInfo, size int64, languages string) string {
	parts := []string{VersionQualityLabel(release, media)}
	for _, part := range []string{
		VersionEditionLabel(release.Info.Edition),
		core.VersionAudioLabel(release.Info),
		languages,
		core.VersionSizeLabel(size),
	} {
		if part != "" {
			parts = append(parts, part)
		}
	}
	return strings.Join(parts, " · ")
}

// WithVersionPayloadSize updates an existing structured label while preserving
// slot names, language markers, and other facts already in the label.
func WithVersionPayloadSize(label string, releaseSize int64, media core.MediaInfo) string {
	oldSize := core.VersionSizeLabel(releaseSize)
	newSize := core.VersionSizeLabel(core.VersionPayloadSize(releaseSize, media))
	if oldSize == "" || oldSize == newSize {
		return label
	}
	parts := strings.Split(label, " · ")
	for i := range parts {
		size, suffix, decorated := strings.Cut(parts[i], " — ")
		if size == oldSize {
			parts[i] = newSize
			if decorated {
				parts[i] += " — " + suffix
			}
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
	size := core.VersionPayloadSize(release.Size, media)
	if size <= 0 && media.Estimated {
		size = media.Size
	}
	// A probe knows the real audio tracks; its languages replace what
	// the name declares. An estimate invents tracks (an untagged copy
	// is shown in the original language), so it keeps the name's facts.
	if !media.Estimated {
		var langs []string
		for _, stream := range media.Streams {
			if stream.Type == "audio" && stream.Language != "" {
				langs = append(langs, stream.Language)
			}
		}
		if label := LanguageCodesLabel(langs); label != "" {
			return versionLabel(release, media, size, label)
		}
	}
	return versionLabel(release, media, size, LanguageCodesLabel(release.Info.Languages))
}
