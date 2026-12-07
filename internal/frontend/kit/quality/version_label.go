package quality

import (
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

// VersionLabel describes the structured facts for a version picker.
func VersionLabel(release core.Release, size int64) string {
	return releaseparse.VersionLabel(release, size)
}

// VersionLabelFromMedia describes a version from a plan or probed copy.
func VersionLabelFromMedia(release core.Release, media core.MediaInfo) string {
	return releaseparse.VersionLabelFromMedia(release, media)
}

// VersionReleaseInfo supplies parsed facts when a plan only has a release name.
func VersionReleaseInfo(name string) core.ReleaseInfo {
	return releaseparse.Parse(name)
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
