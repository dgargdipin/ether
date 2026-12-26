package plex

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/language"
	"github.com/braedonsaunders/ether/internal/frontend/kit/quality"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

type bareMKVVersion struct {
	index   int
	variant frontend.ReleaseVariant
}

// An unnamed Media can fall back to its advertised container. A default MKV
// container on a row with no container facts is insufficient evidence.
func isBareMKVVersion(media *model.Media, variant frontend.ReleaseVariant) bool {
	if variant.Auto || variant.MenuEdition != "" || variant.Release.ID == "" ||
		strings.HasPrefix(variant.Release.ID, frontend.VersionSelectorPrefix) {
		return false
	}
	explicit := false
	for _, attr := range media.Extra {
		label, _ := attr.Value.(string)
		label = strings.TrimSpace(label)
		if label == "" || (attr.Name != "title" && attr.Name != "displayTitle") {
			continue
		}
		if !strings.EqualFold(label, "MKV") {
			return false
		}
		explicit = true
	}
	return explicit || (media.Container == "mkv" && variant.Info.Container != "")
}

func distinguishBareMKVVersions(media []model.Media, rows []bareMKVVersion) {
	if len(rows) == 0 {
		return
	}
	// Reserve every existing name, including a name after the colliding rows,
	// before the first replacement can take a generated suffix.
	used := make(map[string]bool, len(media))
	next := 0
	for i, m := range media {
		if next < len(rows) && rows[next].index == i {
			next++
			continue
		}
		for _, attr := range m.Extra {
			if label, ok := attr.Value.(string); ok && (attr.Name == "title" || attr.Name == "displayTitle") {
				used[label] = true
			}
		}
	}
	if len(rows) == 1 {
		reserveMediaTitle(&media[rows[0].index], used)
		return
	}
	facts := make([][5]string, len(rows))
	var differs [5]bool
	for i, row := range rows {
		facts[i] = mkvVersionFacts(row.variant)
		for j, detail := range facts[i] {
			differs[j] = differs[j] || !strings.EqualFold(detail, facts[0][j])
		}
	}
	for i, row := range rows {
		parts := []string{"MKV"}
		for j, detail := range facts[i] {
			if differs[j] && detail != "" {
				parts = append(parts, detail)
			}
		}
		label := quality.DistinctVersionLabel(strings.Join(parts, " · "), used)
		m := &media[row.index]
		m.Extra = slices.DeleteFunc(m.Extra, func(attr model.Attr) bool {
			return attr.Name == "title" || attr.Name == "displayTitle"
		})
		m.Extra = append(m.Extra, model.A("title", label), model.A("displayTitle", label))
	}
}

func mkvVersionFacts(v frontend.ReleaseVariant) [5]string {
	info := v.Release.Info
	name := frontend.VersionReleaseName(v.Release)
	if name != "" {
		parsed := quality.VersionReleaseInfo(name)
		if info.Source == "" {
			info.Source = parsed.Source
		}
		if !info.DolbyVision && !info.HDR10 {
			info.DolbyVision, info.HDR10 = parsed.DolbyVision, parsed.HDR10
		}
		if len(info.Languages) == 0 {
			info.Languages = parsed.Languages
		}
		if info.AudioCodec == "" {
			info.AudioCodec, info.Atmos, info.Channels = parsed.AudioCodec, parsed.Atmos, parsed.Channels
		}
	}
	var dynamicRange string
	switch {
	case info.DolbyVision:
		dynamicRange = "dv"
	case info.HDR10:
		dynamicRange = "hdr10"
		tags := strings.ToUpper(name)
		if strings.Contains(tags, "HDR10+") || strings.Contains(tags, "HDR10PLUS") {
			dynamicRange = "hdr10+"
		}
	}
	languages := info.Languages
	if !v.Info.Estimated {
		if video := v.Info.Video(); video != nil {
			dr := quality.VideoDynamicRange(video)
			if dr != "sdr" || video.ColorTransfer != "" && video.ColorTransfer != "unknown" && video.ColorTransfer != "unspecified" {
				dynamicRange = dr
			}
		}
		if probed := language.ProbedAudioLanguages(v.Info); len(probed) > 0 {
			languages = probed
		}
		if codec := audioCodecFamily(primaryAudioCodec(v.Info)); codec != "" && codec != audioCodecFamily(info.AudioCodec) {
			info.AudioCodec, info.Atmos, info.Channels = codec, false, ""
		}
	}
	var languageNames []string
	for _, lang := range languages {
		if name := quality.VersionLanguageName(lang); name != "" {
			languageNames = append(languageNames, name)
		}
	}
	slices.Sort(languageNames)
	hdr := map[string]string{"dv": "Dolby Vision", "hdr10": "HDR10", "hdr10+": "HDR10+", "hlg": "HLG"}[dynamicRange]
	return [5]string{
		frontend.SourceLabel(info.Source), hdr, strings.Join(slices.Compact(languageNames), "/"),
		quality.VersionAudioLabel(info), quality.VersionSizeLabel(quality.VersionPayloadSize(v.Release.Size, v.Info)),
	}
}
