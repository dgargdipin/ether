package core

import (
	"strings"
)

// Ether's built-in custom formats (docs/quality-ranking.md). They score on
// a profile like the owner's and imported formats (QualityProfile.
// CustomFormatScores) but are evaluated from Ether's parsed release and the
// session: the device, the viewer and the connection. Release formats
// describe the release; streaming formats describe how it plays here.

// BuiltinFormatPrefix namespaces built-in format ids.
const BuiltinFormatPrefix = "ether:"

// RuleFormatPrefix keys a Prefer rule's score in CustomFormatScores:
// "rule:<rule id>".
const RuleFormatPrefix = "rule:"

// Built-in format kinds.
const (
	FormatKindRelease   = "release"
	FormatKindStreaming = "streaming"
)

// Built-in format families: at most one format of a family matches a
// release (it has one release type, one video and one audio codec).
const (
	FamilySource = "source"
	FamilyCodec  = "codec"
	FamilyAudio  = "audio"
)

// Built-in format ids that are not per source or codec.
const (
	FormatDolbyVision             = "ether:dolby-vision"
	FormatHDR                     = "ether:hdr"
	FormatHDR10                   = "ether:hdr10"
	FormatAtmos                   = "ether:atmos"
	FormatRepackProper            = "ether:repack-proper"
	FormatChapters                = "ether:chapters"
	FormatLowBitrate              = "ether:low-bitrate"
	FormatPreferredLanguage       = "ether:preferred-language"
	FormatPreferredLanguageRegion = "ether:preferred-language-region"
	FormatOtherLanguage           = "ether:other-language"
	FormatPreferredSubtitles      = "ether:preferred-subtitles"

	FormatViewerLanguage    = "ether:viewer-language"
	FormatViewerSubtitles   = "ether:viewer-subtitles"
	FormatSeriesYearDiffers = "ether:series-year-differs"
	FormatVideoTranscode    = "ether:video-transcode"
	FormatAudioDirect       = "ether:audio-direct"
	FormatAudioTranscode    = "ether:audio-transcode"
	FormatAtmosPassthrough  = "ether:atmos-passthrough"
	FormatToneMapping       = "ether:tone-mapping"
	Format3D                = "ether:3d"
	FormatPastRetention     = "ether:past-retention"
)

// FormatSources, FormatCodecs and FormatAudioCodecs are the release types,
// video codecs and audio formats with a built-in format, in the order the
// console lists them.
var (
	FormatSources     = []Source{SourceRemux, SourceBluRay, SourceWEBDL, SourceWEBRip, SourceHDTV, SourceDVD}
	FormatCodecs      = []string{"hevc", "av1", "h264", "vp9", "vc1", "mpeg2", "xvid"}
	FormatAudioCodecs = []string{"truehd", "dtshd", "eac3", "dts", "ac3", "aac", "flac", "opus", "mp3"}
)

// SourceFormat is the built-in format id of a release type.
func SourceFormat(s Source) string { return BuiltinFormatPrefix + string(s) }

// CodecFormat is the built-in format id of a video codec.
func CodecFormat(codec string) string { return BuiltinFormatPrefix + "codec-" + codec }

// AudioFormat is the built-in format id of an audio format.
func AudioFormat(codec string) string { return BuiltinFormatPrefix + "audio-" + codec }

// BuiltinFormat describes one built-in format.
type BuiltinFormat struct {
	ID     string `json:"id"`
	Kind   string `json:"kind"`             // FormatKindRelease or FormatKindStreaming
	Family string `json:"family,omitempty"` // FamilySource, FamilyCodec, FamilyAudio
}

// BuiltinFormats lists every built-in format in console order.
func BuiltinFormats() []BuiltinFormat {
	var out []BuiltinFormat
	for _, s := range FormatSources {
		out = append(out, BuiltinFormat{ID: SourceFormat(s), Kind: FormatKindRelease, Family: FamilySource})
	}
	for _, id := range []string{FormatDolbyVision, FormatHDR, FormatHDR10, Format3D} {
		out = append(out, BuiltinFormat{ID: id, Kind: FormatKindRelease})
	}
	for _, c := range FormatCodecs {
		out = append(out, BuiltinFormat{ID: CodecFormat(c), Kind: FormatKindRelease, Family: FamilyCodec})
	}
	for _, a := range FormatAudioCodecs {
		out = append(out, BuiltinFormat{ID: AudioFormat(a), Kind: FormatKindRelease, Family: FamilyAudio})
	}
	for _, id := range []string{FormatAtmos, FormatRepackProper, FormatChapters, FormatLowBitrate, FormatPreferredLanguage, FormatPreferredLanguageRegion, FormatOtherLanguage, FormatPreferredSubtitles} {
		out = append(out, BuiltinFormat{ID: id, Kind: FormatKindRelease})
	}
	for _, id := range []string{FormatViewerLanguage, FormatViewerSubtitles, FormatSeriesYearDiffers, FormatVideoTranscode, FormatAudioDirect, FormatAudioTranscode, FormatAtmosPassthrough, FormatToneMapping, FormatPastRetention} {
		out = append(out, BuiltinFormat{ID: id, Kind: FormatKindStreaming})
	}
	return out
}

// IsBuiltinFormat reports whether id names a built-in format.
func IsBuiltinFormat(id string) bool {
	if !strings.HasPrefix(id, BuiltinFormatPrefix) {
		return false
	}
	for _, f := range BuiltinFormats() {
		if f.ID == id {
			return true
		}
	}
	return false
}

// StreamingFormatScores are the scores the device and identity streaming
// formats carry on every profile Ether creates or imports. Viewer's
// language is not among them: a profile scores it only when it expresses
// that preference (Ether's own profiles do; an imported pack's language
// formats are its authors' choice).
// ViewerSubtitlesScore is the default StreamingFormatScores weight for
// FormatViewerSubtitles: enough to settle ties and mild codec/audio
// differences in favour of a release whose indexer lists the viewer's
// subtitle language, without forcing video transcodes (-20), expired posts
// (-20), low-bitrate encodes (-60) or overriding imported pack tiers.
const ViewerSubtitlesScore = 15

const ChaptersScore = 3

func StreamingFormatScores() map[string]int {
	return map[string]int{
		FormatViewerSubtitles:   ViewerSubtitlesScore,
		FormatSeriesYearDiffers: -10000,
		FormatVideoTranscode:    -20,
		FormatAudioDirect:       10,
		FormatAudioTranscode:    -15,
		FormatAtmosPassthrough:  5,
		FormatToneMapping:       -15,
		FormatPastRetention:     -20,
		FormatChapters:          ChaptersScore,
	}
}

// TVOnlyFormats are built-in formats only episodes can match.
var TVOnlyFormats = []string{FormatSeriesYearDiffers}

// CountsTowardMinimum reports whether a format's score counts toward a
// profile's minimum custom format score: only the owner's and imported
// formats do.
func CountsTowardMinimum(id string) bool {
	return !strings.HasPrefix(id, BuiltinFormatPrefix) && !strings.HasPrefix(id, RuleFormatPrefix) && !IsPluginRankingStep(id)
}
