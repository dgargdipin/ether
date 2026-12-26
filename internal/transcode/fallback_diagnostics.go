package transcode

import (
	"fmt"
	pathpkg "path"
	"regexp"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// fallbackDiagnostics is what a hardware-to-processor fallback problem needs
// to be diagnosed from a support bundle alone: the source picture, the
// complete failing command and FFmpeg's own error. Every field is redacted
// here; the problem store and bundle export scrub again.
type fallbackDiagnostics struct {
	sourceVideo string
	ffmpegArgs  string
	ffmpegError string
}

const (
	diagnosticArgsLimit  = 6000
	diagnosticErrorLimit = 800
)

func fallbackDiagnosticsFor(spec runSpec, args []string, stderr string) fallbackDiagnostics {
	d := fallbackDiagnostics{sourceVideo: sourceVideoFacts(spec.Info.Video())}
	if len(args) > 0 {
		d.ffmpegArgs = clipDiagnostic(strings.Join(diagnosticArgs(args), " "), diagnosticArgsLimit)
	}
	if stderr = strings.TrimSpace(stderr); stderr != "" {
		d.ffmpegError = diagnosticTail(redactDiagnosticText(stderr), diagnosticErrorLimit)
	}
	return d
}

// sourceVideoFacts describes the probed source picture in the terms that
// select a GPU pipeline: codec, profile, bit depth, pixel format, dynamic
// range and Dolby Vision configuration, size and frame rate.
func sourceVideoFacts(v *core.StreamInfo) string {
	if v == nil {
		return ""
	}
	var parts []string
	codec := v.Codec
	if v.Profile != "" {
		codec += " " + v.Profile
	}
	parts = append(parts, strings.TrimSpace(codec))
	depth := v.BitDepth
	if depth > 0 {
		parts = append(parts, strconv.Itoa(depth)+"-bit")
	}
	if v.PixelFormat != "" {
		parts = append(parts, v.PixelFormat)
	}
	rng := strings.ToUpper(dynamicRange(v))
	if v.DolbyVision {
		dv := "Dolby Vision"
		if v.DolbyVisionProfile > 0 {
			dv += fmt.Sprintf(" profile %d.%d", v.DolbyVisionProfile, v.DolbyVisionCompatibilityID)
		}
		rng = dv + ", base layer " + strings.ToUpper(encodedRange(v))
	}
	parts = append(parts, rng)
	if v.ColorPrimaries != "" || v.ColorTransfer != "" || v.ColorSpace != "" || v.ColorRange != "" {
		parts = append(parts, fmt.Sprintf("colour %s/%s/%s/%s", orUnknown(v.ColorPrimaries), orUnknown(v.ColorTransfer), orUnknown(v.ColorSpace), orUnknown(v.ColorRange)))
	}
	if v.Width > 0 && v.Height > 0 {
		parts = append(parts, fmt.Sprintf("%dx%d", v.Width, v.Height))
	}
	if v.FrameRate > 0 {
		parts = append(parts, strconv.FormatFloat(v.FrameRate, 'f', 3, 64)+" fps")
	}
	if v.Interlaced {
		parts = append(parts, "interlaced")
	}
	return strings.Join(parts, ", ")
}

func orUnknown(s string) string {
	if s == "" {
		return "?"
	}
	return s
}

// diagnosticArgs keeps the command's shape and removes what identifies the
// server or its sources: input URLs and request headers (redactedRTXArgs),
// any other URL, and the directories of files the command reads or writes.
func diagnosticArgs(args []string) []string {
	out := redactedRTXArgs(args)
	for i, arg := range out {
		switch {
		case arg == "[redacted]":
		case strings.Contains(arg, "://"):
			out[i] = "[url]"
		case absolutePath(arg):
			out[i] = "[dir]/" + pathpkg.Base(strings.ReplaceAll(arg, `\`, "/"))
		default:
			out[i] = redactDiagnosticText(arg)
		}
	}
	return out
}

func absolutePath(s string) bool {
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, `\\`) {
		return true
	}
	return len(s) > 2 && s[1] == ':' && (s[2] == '\\' || s[2] == '/') &&
		(s[0] >= 'A' && s[0] <= 'Z' || s[0] >= 'a' && s[0] <= 'z')
}

var (
	diagnosticURL         = regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s'"]+`)
	diagnosticWindowsPath = regexp.MustCompile(`(?:[A-Za-z]\\?:[\\/]|\\\\)[^\s'",;\[\]]+`)
	diagnosticUnixPath    = regexp.MustCompile(`(^|[\s'"=(])/(?:[^\s'",;:\[\]]+/)+([^\s'",;:\[\]/]*)`)
	diagnosticFilterFile  = regexp.MustCompile(`((?:subtitles|movie|ass)=(?:filename=)?)('(?:[^'\\]|\\.)*'|[^:,\[\]]+)`)
)

// redactDiagnosticText removes URLs, absolute paths and credentials from
// FFmpeg output and filter graphs.
func redactDiagnosticText(s string) string {
	s = diagnosticFilterFile.ReplaceAllString(s, "${1}[path]")
	s = diagnosticURL.ReplaceAllString(s, "[url]")
	s = diagnosticWindowsPath.ReplaceAllString(s, "[path]")
	s = diagnosticUnixPath.ReplaceAllString(s, "${1}[dir]/${2}")
	return logredact.String(s)
}

func clipDiagnostic(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := n
	for cut > 0 && (s[cut]&0xC0) == 0x80 {
		cut--
	}
	return s[:cut] + "…"
}

// diagnosticTail keeps the last n bytes on a line boundary: FFmpeg prints
// the failing component's error last.
func diagnosticTail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	if i := strings.IndexByte(s, '\n'); i >= 0 && i < len(s)-1 {
		s = s[i+1:]
	}
	return "…" + s
}
