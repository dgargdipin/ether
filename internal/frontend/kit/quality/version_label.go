package quality

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/extend"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
	"github.com/braedonsaunders/ether/internal/releaseparse"
	"github.com/braedonsaunders/ether/internal/releasepolicy"
)

// VersionLabel describes the structured facts for a version picker.
func VersionLabel(release core.Release, size int64) string {
	return releaseparse.VersionLabel(release, size)
}

// VersionQualityLabel describes the release’s picture quality and source.
func VersionQualityLabel(release core.Release, media core.MediaInfo) string {
	return releaseparse.VersionQualityLabel(release, media)
}

// VersionLabelFromMedia describes a version from a plan or probed copy.
func VersionLabelFromMedia(release core.Release, media core.MediaInfo) string {
	return releaseparse.VersionLabelFromMedia(release, media)
}

// VersionReleaseInfo supplies parsed facts when a plan only has a release name.
func VersionReleaseInfo(name string) core.ReleaseInfo {
	return releaseparse.Parse(name)
}

// VideoDynamicRange classifies the transfer and HDR metadata of a video track.
func VideoDynamicRange(video *core.StreamInfo) string {
	return releasepolicy.VideoDynamicRange(video)
}

func DiscSourceLabel(release core.Release, format string) string {
	return releaseparse.DiscSourceLabel(release, format)
}

func VersionEditionLabel(edition string) string      { return releaseparse.VersionEditionLabel(edition) }
func VersionAudioLabel(info core.ReleaseInfo) string { return core.VersionAudioLabel(info) }

// VersionLanguageLabel lists the audio language codes a release declares
// ("ENG/JPN"), or "" when it declares none reliably.
func VersionLanguageLabel(info core.ReleaseInfo) string {
	return releaseparse.LanguageCodesLabel(info.Languages)
}

// VersionLanguageName gives the display name of one known release language.
// Unknown values and tags that describe multiple languages return no name.
func VersionLanguageName(lang string) string {
	if releaseparse.LanguageCode(lang) == "" {
		return ""
	}
	return releaseparse.LanguageDisplayName(lang)
}

func VersionPayloadSize(releaseSize int64, media core.MediaInfo) int64 {
	return core.VersionPayloadSize(releaseSize, media)
}

func VersionSizeLabel(size int64) string { return core.VersionSizeLabel(size) }
func DistinctVersionLabel(label string, used map[string]bool) string {
	return core.DistinctVersionLabel(label, used)
}

// StereoLayout reports the layout from cached media or the release metadata.
func StereoLayout(release core.Release, media core.MediaInfo) string {
	return releaseparse.StereoLayout(release, "", media)
}

// WithStereoLabel includes the detected layout in a version label.
func WithStereoLabel(label, layout string) string {
	return releaseparse.WithStereoLabel(label, layout)
}

// MoreVersionsLabel names the on-demand streaming choice in the client's language.
func MoreVersionsLabel(language string) string {
	source := extend.T("More versions").Source
	return (&rowtext.Message{Source: source}).Render(rowtext.Locale(language), source)
}

// VariantLabel is the shared picker label. Configured slots and resolver
// offers already have labels, including labels for sources not yet found.
func VariantLabel(v core.ReleaseVariant) string {
	if v.FixedLabel {
		return EditionMenuLabel(v.Label, v.MenuEdition)
	}
	if v.Label == "" && (v.Release.Info.Height > 0 || !v.Info.Estimated && v.Info.Video() != nil) {
		media := v.Info
		if media.Estimated {
			media.Size = 0
			media.Streams = nil
		}
		v.Label = VersionLabelFromMedia(v.Release, media)
	}
	v.Label = releaseparse.WithVersionPayloadSize(v.Label, v.Release.Size, v.Info)
	return EditionMenuLabel(WithStereoLabel(v.Label, StereoLayout(v.Release, v.Info)), v.MenuEdition)
}

// EditionMenuLabel puts the cut first while retaining the choice's picture,
// audio, and source details.
func EditionMenuLabel(label, edition string) string {
	if edition == "" {
		return label
	}
	if label == "Auto" {
		return label + " · " + edition
	}
	label, auto := strings.CutPrefix(label, "Auto · ")
	label = strings.TrimPrefix(label, edition+" — ")
	parts := slices.DeleteFunc(strings.Split(label, " · "), func(part string) bool {
		return part == "" || part == edition
	})
	if len(parts) > 0 {
		parts[0] = strings.Replace(parts[0], "4K", "2160p", 1)
	}
	prefix := edition
	if auto {
		prefix = "Auto · " + prefix
	}
	return strings.Join(append([]string{prefix}, parts...), " · ")
}

// VerifiedVariantLabel accepts an offered label when it matches structured
// release or probe facts. Legacy labels can contain provider or uploader text.
func VerifiedVariantLabel(v core.ReleaseVariant) string {
	if v.FixedLabel || v.MenuEdition != "" {
		return VariantLabel(v)
	}
	if v.Label == "" || v.DiscFormat != "" {
		return ""
	}
	label := VariantLabel(v)
	fromRelease := WithStereoLabel(VersionLabel(v.Release, VersionPayloadSize(v.Release.Size, v.Info)), StereoLayout(v.Release, v.Info))
	v.Label = ""
	if label == fromRelease || label == VariantLabel(v) {
		return label
	}
	return ""
}

// VariantDisplay keeps known source facts separate from playback estimates.
func VariantDisplay(v core.ReleaseVariant, movie bool) frontend.VersionDisplay {
	out := frontend.VersionDisplay{
		Label: VariantLabel(v), FileLabel: FileVersionLabel(v), Size: VersionPayloadSize(0, v.Info),
		ReleaseInfo: v.Release.Info, Availability: v.Availability,
	}
	r := v.Release
	if r.ID == "" || strings.HasPrefix(r.ID, frontend.VersionSelectorPrefix) {
		return out
	}
	if label := VerifiedVariantLabel(v); label != "" {
		out.Label = label
	} else {
		v.Label = ""
		out.Label = VariantLabel(v)
	}
	out.ReleaseName = frontend.VersionReleaseName(r)
	out.Height = r.Info.Height
	out.AudioCodec = r.Info.AudioCodec
	out.HDR = r.Info.HDR10 || r.Info.DolbyVision
	if out.Size <= 0 && movie && r.Size > 0 && r.KnownFileCount() <= 1 && !r.Info.FullSeason && (r.Target == nil || r.Target.PackID == "") {
		out.Size = r.Size
	}
	return out
}
