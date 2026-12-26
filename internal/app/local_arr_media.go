package app

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/collections"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/localmedia/identify"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

func localArrFile(connection, url string, file collections.ArrFile, minutes int) *identify.ArrFile {
	id, size, quality, media := file.ID, file.Size, file.Quality, file.MediaInfo
	indexed := &identify.ArrFile{Size: size}
	if id > 0 {
		indexed.Key = localArrIndexKey(connection, url, id)
	}
	info := &indexed.Info
	info.Size, info.FileSize = size, size
	info.Estimated, info.StreamListIncomplete = true, true
	info.Container = strings.TrimPrefix(strings.ToLower(filepath.Ext(file.Path)), ".")
	switch info.Container {
	case "m4v", "mov":
		info.Container = "mp4"
	case "ts", "m2ts", "mts":
		info.Container = "mpegts"
	}
	video := core.StreamInfo{Type: "video"}
	if quality != nil {
		video.Height = quality.Quality.Resolution
	}
	if media != nil {
		w, h := arrResolution(media)
		if h > 0 {
			video.Width, video.Height = w, h
		}
		// Radarr and Sonarr report codec and bit depth but neither the
		// profile nor the pixel format (chroma). Both stay unknown here
		// rather than guessed: clients see only what the file is known to
		// be, and hardware decode completes them from codec and depth when
		// it chooses a decoder.
		video.Codec = arrCodec(media.VideoCodec)
		video.BitDepth = media.VideoBitDepth
		setArrHDR(&video, media.VideoDynamicRangeType+" "+media.VideoDynamicRange)
		info.Duration = arrFileRuntime(media.RunTime)
	}
	if info.Duration == 0 && minutes > 0 {
		info.Duration = time.Duration(minutes) * time.Minute
		info.DurationEstimated = true
	}
	if media == nil {
		media = &collections.ArrFileMediaInfo{}
	}
	audio := arrLanguages(media.AudioLanguages)
	if len(audio) == 0 && file.Languages != nil {
		for _, language := range *file.Languages {
			if name := strings.TrimSpace(language.Name); name != "" && !strings.EqualFold(name, "unknown") {
				audio = append(audio, name)
			}
		}
	}
	codecs := arrLanguages(media.AudioCodecs)
	if len(codecs) == 0 && media.AudioCodec != "" {
		codecs = splitArrValues(media.AudioCodec)
	}
	subs := arrLanguages(media.SubtitleLanguages)
	if len(subs) == 0 {
		subs = arrLanguages(media.Subtitles)
	}
	audioCount := max(len(audio), len(codecs))
	if video.Height > 0 || video.Codec != "" || audioCount > 0 || len(subs) > 0 {
		info.Streams = make([]core.StreamInfo, 0, 1+audioCount+len(subs))
	}
	if video.Height > 0 || video.Codec != "" {
		info.Streams = append(info.Streams, video)
	}
	setArrMediaCompleteness(info)
	for i := range max(len(audio), len(codecs)) {
		stream := core.StreamInfo{Index: len(info.Streams), Type: "audio"}
		if i < len(audio) {
			stream.Language = arrLanguageCode(audio[i])
		}
		if i < len(codecs) {
			stream.Codec = arrCodec(codecs[i])
		}
		if i == 0 {
			channels := int(media.AudioChannels)
			stream.Channels = channels + int((media.AudioChannels-float64(channels))*10+0.5)
		}
		info.Streams = append(info.Streams, stream)
	}
	for _, lang := range subs {
		info.Streams = append(info.Streams, core.StreamInfo{Index: len(info.Streams), Type: "subtitle", Language: arrLanguageCode(lang)})
	}
	return indexed
}

func localArrIndexKey(connection, url string, id int) string {
	if id <= 0 {
		return ""
	}
	return fmt.Sprintf("%x/%d", sha256.Sum256([]byte(connection+"\x00"+url)), id)
}

func setArrMediaCompleteness(info *core.MediaInfo) {
	video := info.Video()
	info.Estimated = video == nil || video.Codec == "" || info.Duration <= 0 ||
		info.Container == "" || info.Container == "strm"
}

func setArrHDR(video *core.StreamInfo, value string) {
	value = strings.ToLower(value)
	video.DolbyVision = strings.Contains(value, "dolby vision") || strings.Contains(value, "dolbyvision") ||
		strings.Contains(value, "dovi") || slices.Contains(strings.Fields(value), "dv")
	switch {
	case strings.Contains(value, "hlg"):
		video.ColorTransfer = "arib-std-b67"
	case strings.Contains(value, "hdr") || strings.Contains(value, "pq"):
		video.ColorTransfer = "smpte2084"
	}
	if strings.Contains(value, "hdr10+") || strings.Contains(value, "hdr10plus") {
		yes := true
		video.HDR10Plus = &yes
	}
}

func arrLanguageCode(value string) string {
	if code := releaseparse.LanguageCode(value); code != "" {
		return strings.ToLower(code)
	}
	return strings.TrimSpace(value)
}

func arrResolution(media *collections.ArrFileMediaInfo) (int, int) {
	if media.Height > 0 {
		return media.Width, media.Height
	}
	raw := strings.ToLower(strings.TrimSpace(media.Resolution))
	for _, separator := range []string{"x", "×", ":"} {
		if width, height, ok := strings.Cut(raw, separator); ok {
			w, _ := strconv.Atoi(strings.TrimSpace(width))
			h, _ := strconv.Atoi(strings.TrimSpace(height))
			return w, h
		}
	}
	h, _ := strconv.Atoi(strings.TrimRight(raw, "pi"))
	return 0, h
}

func arrCodec(raw string) string {
	codec := strings.ToLower(strings.TrimSpace(raw))
	switch codec {
	case "unknown", "none", "n/a":
		return ""
	case "x264", "h.264", "avc":
		return "h264"
	case "x265", "h.265", "h265":
		return "hevc"
	// Arr's names for the other video formats; ffprobe's names elsewhere.
	case "mpeg2", "mpeg-2":
		return "mpeg2video"
	case "xvid", "divx":
		return "mpeg4"
	case "e-ac-3", "eac-3", "ddp":
		return "eac3"
	case "ac-3", "dd":
		return "ac3"
	default:
		return codec
	}
}

func arrLanguages(raw json.RawMessage) []string {
	var values []string
	if json.Unmarshal(raw, &values) == nil {
		return values
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return nil
	}
	return splitArrValues(value)
}

func splitArrValues(value string) []string {
	parts := strings.FieldsFunc(value, func(r rune) bool { return r == ',' || r == '/' || r == ';' || r == '|' })
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

func arrFileRuntime(raw json.RawMessage) time.Duration {
	var value string
	if json.Unmarshal(raw, &value) != nil {
		value = string(raw)
	}
	parts := strings.Split(strings.TrimSpace(value), ":")
	var seconds float64
	for _, part := range parts {
		n, err := strconv.ParseFloat(part, 64)
		if err != nil || n < 0 {
			return 0
		}
		seconds = seconds*60 + n
	}
	if seconds > 0 && seconds < 86400*365 {
		return time.Duration(seconds * float64(time.Second))
	}
	return 0
}
