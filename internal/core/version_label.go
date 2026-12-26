package core

import (
	"strconv"
	"strings"
)

// VersionAudioLabel formats only recognized audio facts.
func VersionAudioLabel(info ReleaseInfo) string {
	codec := map[string]string{
		"aac": "AAC", "ac3": "DD", "eac3": "DD+", "truehd": "TrueHD",
		"dts": "DTS", "dtshd": "DTS-HD", "flac": "FLAC", "opus": "Opus",
		"mp3": "MP3", "pcm": "PCM", "alac": "ALAC", "vorbis": "Vorbis",
		"mp2": "MP2", "ac4": "AC-4",
	}[strings.ToLower(strings.TrimSpace(info.AudioCodec))]
	var parts []string
	if codec != "" {
		parts = append(parts, codec)
	}
	if info.Atmos {
		parts = append(parts, "Atmos")
	}
	switch info.Channels {
	case "1.0", "2.0", "2.1", "3.0", "4.0", "5.0", "5.1", "6.1", "7.1":
		parts = append(parts, info.Channels)
	}
	return strings.Join(parts, " ")
}

// VersionPayloadSize returns the measured payload size when probe facts exist.
func VersionPayloadSize(releaseSize int64, media MediaInfo) int64 {
	if media.FileSize > 0 {
		return media.FileSize
	}
	if !media.Estimated && media.Size > 0 {
		return media.Size
	}
	return releaseSize
}

func VersionSizeLabel(size int64) string {
	if size <= 0 {
		return ""
	}
	const gb = 1 << 30
	if size >= gb {
		return strconv.FormatFloat(float64(size)/gb, 'f', 1, 64) + " GB"
	}
	if size >= 1<<20 {
		return strconv.FormatInt((size+(1<<20)/2)>>20, 10) + " MB"
	}
	return strconv.FormatInt((size+512)>>10, 10) + " KB"
}

// DistinctVersionLabel reserves a display label in menu order. An ordinal
// distinguishes versions with identical display facts.
func DistinctVersionLabel(label string, used map[string]bool) string {
	base := label
	for n := 2; used[label]; n++ {
		label = base + " · Version " + strconv.Itoa(n)
	}
	used[label] = true
	return label
}
