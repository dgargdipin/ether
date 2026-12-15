package remuxdb

import (
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/langtag"
)

// MediaInfo describes v in Ether's terms. The result stays Estimated: it is
// another server's probe, so nothing that relies on Ether's own probes
// (checks on open, availability, probe caches) treats it as probed.
func MediaInfo(v Version) core.MediaInfo {
	info := core.MediaInfo{
		Container:   strings.ToLower(v.Container),
		Duration:    time.Duration(v.Duration * float64(time.Second)),
		Size:        v.Size,
		BitrateKbps: int(v.Bitrate / 1000),
		Estimated:   true,
	}
	for _, t := range v.Tracks {
		if s, ok := stream(t); ok {
			info.Streams = append(info.Streams, s)
		}
	}
	return info
}

func stream(t Track) (core.StreamInfo, bool) {
	if t.IsExternal {
		return core.StreamInfo{}, false
	}
	switch t.Kind {
	case "video", "audio", "subtitle":
	default:
		return core.StreamInfo{}, false
	}
	s := core.StreamInfo{
		Index:       t.Idx,
		Type:        t.Kind,
		Codec:       strings.ToLower(t.Codec),
		Profile:     t.Profile,
		Level:       t.Level,
		Language:    language(t.Language),
		Title:       t.Title,
		Default:     t.IsDefault,
		Forced:      t.IsForced,
		BitrateKbps: int(t.BitRate / 1000),
	}
	if t.IsHearingImpaired {
		s.HearingImpaired = new(true)
	}
	switch t.Kind {
	case "video":
		s.Width, s.Height, s.FrameRate = t.Width, t.Height, t.FPS
		s.PixelFormat, s.DisplayAspectRatio = t.PixelFormat, t.AspectRatio
		s.ColorPrimaries, s.ColorRange, s.ColorSpace, s.ColorTransfer = t.ColorPrimaries, t.ColorRange, t.ColorSpace, t.ColorTransfer
		s.BitDepth = t.BitDepth
		if s.BitDepth == 0 {
			s.BitDepth = pixelFormatDepth(t.PixelFormat)
		}
		if t.DVProfile > 0 {
			s.DolbyVision = true
			s.DolbyVisionProfile = t.DVProfile
		}
		if t.HDR10PlusPresent {
			s.HDR10Plus = new(true)
		}
	case "audio":
		s.Channels, s.ChannelLayout, s.SampleRate = t.Channels, t.ChannelLayout, t.SampleRate
	}
	return s, true
}

// language keeps the ISO 639-2 tag the way Ether's own probe stores it:
// lower case, and empty for "und" or anything langtag does not know.
func language(tag string) string {
	tag = strings.ToLower(strings.TrimSpace(tag))
	if langtag.Normalize(tag) == "" {
		return ""
	}
	return tag
}

var pixelFormatDepthPattern = regexp.MustCompile(`^(?:(?:yuv(?:a)?[0-9]{3}p|gbrap?|gray|xyz|y2|x2rgb|x2bgr)|p[024])(9|10|12|14|16)(?:le|be)$`)

// pixelFormatDepth infers per-component depth for known FFmpeg pixel formats.
func pixelFormatDepth(format string) int {
	format = strings.ToLower(strings.TrimSpace(format))
	if match := pixelFormatDepthPattern.FindStringSubmatch(format); match != nil {
		depth, _ := strconv.Atoi(match[1])
		return depth
	}
	switch format {
	case "yuv420p", "yuv422p", "yuv444p", "yuv410p", "yuv411p", "yuv440p",
		"yuvj420p", "yuvj422p", "yuvj444p", "yuvj411p", "yuvj440p",
		"yuva420p", "yuva422p", "yuva444p", "yuyv422", "uyvy422",
		"nv12", "nv21", "nv16", "nv24", "nv42", "gray", "gray8",
		"rgb24", "bgr24", "rgba", "bgra", "argb", "abgr", "gbrp", "gbrap":
		return 8
	case "xv30le", "xv30be":
		return 10
	case "xv36le", "xv36be":
		return 12
	case "rgb48le", "rgb48be", "bgr48le", "bgr48be", "rgba64le", "rgba64be", "bgra64le", "bgra64be":
		return 16
	default:
		return 0
	}
}
