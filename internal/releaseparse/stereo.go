package releaseparse

import (
	"path"
	"regexp"
	"strings"
	"unicode"

	"github.com/braedonsaunders/ether/internal/clientreg"
	"github.com/braedonsaunders/ether/internal/core"
)

// stereoName returns the layout and the title prefix when a stereo tag
// precedes the rest of the release metadata.
func stereoName(stem, spaced string, year, episode, airDate, metadata int) (layout, title string) {
	if !stereoTag.MatchString(spaced) {
		return "", ""
	}
	boundary := len(spaced)
	for _, at := range []int{year, episode, airDate} {
		if at > 0 {
			boundary = min(boundary, at)
		}
	}
	if boundary == len(spaced) && metadata <= 0 {
		// Some uploads separate all the tags with punctuation the general
		// title parser preserves. Recheck the metadata in that token stream.
		normalized := strings.Join(strings.FieldsFunc(spaced, stereoSeparator), " ")
		if at := firstMetadataAt(normalized, normalized); at > 0 {
			spaced, boundary, metadata = normalized, len(normalized), at
		}
	}
	// A year or episode number gives an unambiguous end to the title.
	// Without one, look for a stereo tag adjoining technical metadata.
	var suffix string
	if boundary < len(spaced) {
		suffix = spaced[boundary:]
	} else if metadata > 0 && metadata < len(spaced) {
		suffix = spaced[metadata:]
		prefix := strings.TrimRightFunc(spaced[:metadata], stereoSeparator)
		words := stereoWords(prefix)
		positions := stereoWord.FindAllStringIndex(prefix, -1)
		for i := max(1, len(words)-3); i < len(words); i++ {
			next, n := stereoToken(words[i:])
			if next != "" && i+n == len(words) {
				title = strings.TrimRightFunc(prefix[:positions[i][0]], stereoSeparator)
				layout = next
				break
			}
		}
	} else {
		// With no other tags, accept explicit bracketed metadata or a
		// compact, unambiguous layout suffix.
		words := stereoWords(stem)
		for i := 1; i < len(words); i++ {
			next, n := stereoToken(words[i:])
			if i+n == len(words) && next != "" && (next != "3D" && next != "SBS" && next != "OU" && next != "TAB" || strings.ContainsAny(stem, "[({")) {
				return next, ""
			}
		}
	}
	words := stereoWords(suffix)
	for i := 0; i < len(words); {
		next, n := stereoToken(words[i:])
		if next != "" && (layout == "" || layout == "3D") {
			layout = next
		}
		i += max(n, 1)
	}
	return layout, title
}

var stereoWord = regexp.MustCompile(`[\pL\pN]+`)
var stereoTag = regexp.MustCompile(`(?i)(?:^|[^\pL\pN])(?:3D|BD3D|[HF]?SBS|[HF]?OU|TAB|MVC|MV[ ._-]?HEVC)(?:$|[^\pL\pN])`)

func stereoSeparator(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }

func stereoWords(s string) []string { return strings.FieldsFunc(strings.ToUpper(s), stereoSeparator) }

func stereoToken(words []string) (string, int) {
	switch words[0] {
	case "TAB":
		if len(words) > 1 && words[1] == "HALF" {
			return "HOU", 2
		}
		return "TAB", 1
	case "SBS", "HSBS", "FSBS", "OU", "HOU", "FOU", "MVC", "3D":
		return words[0], 1
	case "MVHEVC":
		return "MV-HEVC", 1
	case "MV":
		if len(words) > 1 && words[1] == "HEVC" {
			return "MV-HEVC", 2
		}
	case "BD3D":
		return "MVC", 1
	case "HALF", "H", "FULL", "F":
		if len(words) > 1 {
			half := words[0] == "HALF" || words[0] == "H"
			if words[1] == "SBS" {
				if half {
					return "HSBS", 2
				}
				return "FSBS", 2
			}
			if words[1] == "OU" || words[1] == "TAB" {
				if half {
					return "HOU", 2
				}
				return "FOU", 2
			}
		}
	}
	return "", 0
}

// StereoLayout prefers an explicit video probe, then the release and the
// actual or advertised filename. An absent probe flag is unknown.
func StereoLayout(r core.Release, filename string, media core.MediaInfo) string {
	if !media.Estimated {
		if video := media.Video(); video != nil && video.Stereo3D != "" {
			return video.Stereo3D
		}
	}
	layout := r.Info.Stereo3D
	if layout == "" {
		layout = stereoParsedName(r.Name)
	}
	if layout != "" && layout != "3D" {
		return layout
	}
	var exactFile string
	if r.Target != nil {
		exactFile = r.Target.ExactFile
		if index := r.Target.FileIndex; exactFile == "" && index != nil && *index >= 0 && *index < len(r.TorrentFiles) {
			exactFile = r.TorrentFiles[*index].Path
		}
	}
	for _, name := range []string{filename, r.FileName, exactFile} {
		if next := StereoName(name); next != "" && next != "3D" {
			return next
		} else if next == "3D" {
			layout = next
		}
	}
	return layout
}

// EffectiveThreeDMode resolves a profile's 3D mode for a client. An unset mode
// behaves as ThreeDPrefer on Meta Quest headsets and ThreeDOff elsewhere; an
// explicit ThreeDOff disables automatic 3D everywhere, including Meta Quest.
func EffectiveThreeDMode(mode string, caps core.ClientCaps) string {
	switch mode {
	case core.ThreeDOff, core.ThreeDPrefer, core.ThreeDRequire:
		return mode
	default:
		if clientreg.MetaQuest(caps) {
			return core.ThreeDPrefer
		}
		return core.ThreeDOff
	}
}

// AutoStereo determines which 3D layouts a profile can pick automatically.
func AutoStereo(layout string, mode string, caps core.ClientCaps) bool {
	effective := EffectiveThreeDMode(mode, caps)
	if !IsStereo(layout) || caps.BroadcastBitrateKbps > 0 || caps.Download ||
		(effective != core.ThreeDPrefer && effective != core.ThreeDRequire) {
		return false
	}
	if clientreg.MetaQuest(caps) {
		switch layout {
		case "SBS", "HSBS", "FSBS", "OU", "HOU", "FOU", "TAB", "TAB-half", "TAB-HALF":
			return true
		default:
			return false
		}
	}
	return true
}

func IsStereo(layout string) bool { return layout != "" && layout != "2D" }

// KindAutoSource permits an opted-in plugin item to use stereo on an unset
// profile. Explicit modes and device restrictions retain their usual meaning.
func KindAutoSource(layout string, allowStereo bool, policy core.KindStereoPolicy) bool {
	if !IsStereo(layout) {
		return !allowStereo || policy.Mode != core.ThreeDRequire
	}
	mode := policy.Mode
	if allowStereo && mode == "" {
		mode = core.ThreeDPrefer
	}
	return AutoStereo(layout, mode, policy.Client)
}

// StereoName recognizes layout metadata in a release or a file's basename.
func StereoName(name string) string {
	return stereoParsedName(path.Base(strings.ReplaceAll(name, "\\", "/")))
}

func stereoParsedName(name string) string {
	if !stereoTag.MatchString(name) {
		return ""
	}
	return Parse(name).Stereo3D
}
