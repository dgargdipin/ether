package extras

import (
	"bytes"
	"context"
	"math"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/mediaproc"
)

var (
	cropFrameSize = regexp.MustCompile(`(?m)^\[Parsed_showinfo_\d+ @ [^\]\r\n]+\][^\r\n]*\bs:(\d+)x(\d+)\b`)
	cropRectangle = regexp.MustCompile(`(?m)^\[Parsed_cropdetect_\d+ @ [^\]\r\n]+\][^\r\n]*\bcrop=(-?\d+):(-?\d+):(-?\d+):(-?\d+)\b`)
)

type pixelCrop struct {
	frameWidth, frameHeight int
	x, y, width, height     int
}

func detectTrailerPicture(ctx context.Context, ffmpeg, ffprobe, path string) *frontend.ActivePicture {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := mediaproc.BackgroundCommandContext(ctx, 4*time.Second, ffprobe,
		"-v", "error", "-protocol_whitelist", "file", "-f", "mov", "-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1", path).Output()
	if err != nil {
		return nil
	}
	duration, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil || math.IsNaN(duration) || math.IsInf(duration, 0) || duration < 2 {
		return nil
	}

	votes := make(map[pixelCrop]int, 3)
	// Seek past the opening and leave room to decode the last short sample.
	start := min(3, duration*0.25)
	end := max(start, duration-0.75)
	for _, fraction := range []float64{0.15, 0.5, 0.85} {
		at := strconv.FormatFloat(start+fraction*(end-start), 'f', 3, 64)
		out, err := mediaproc.BackgroundCommandContext(ctx, 4*time.Second, ffmpeg,
			"-nostdin", "-hide_banner", "-nostats", "-v", "info", "-protocol_whitelist", "file", "-f", "mov",
			"-ss", at, "-threads", "1", "-max_pixels", "33177600", "-i", path, "-map", "0:V:0", "-an", "-sn", "-dn",
			"-filter_threads", "1", "-vf", "cropdetect=limit=24:round=2:reset=1:skip=0,showinfo=checksum=0",
			"-t", "0.75", "-frames:v", "24", "-f", "null", "-").CombinedOutput()
		if err != nil {
			continue
		}
		if crop, ok := stableSampleCrop(out); ok {
			votes[crop]++
		}
	}
	for crop, count := range votes {
		if count >= 2 {
			return crop.activePicture()
		}
	}
	return nil
}

func stableSampleCrop(log []byte) (pixelCrop, bool) {
	sizes := cropFrameSize.FindAllSubmatch(log, -1)
	if len(sizes) < 3 {
		return pixelCrop{}, false
	}
	fw, _ := strconv.Atoi(string(sizes[0][1]))
	fh, _ := strconv.Atoi(string(sizes[0][2]))
	for _, size := range sizes[1:] {
		if !bytes.Equal(size[1], sizes[0][1]) || !bytes.Equal(size[2], sizes[0][2]) {
			return pixelCrop{}, false
		}
	}
	votes := make(map[pixelCrop]int)
	for _, match := range cropRectangle.FindAllSubmatch(log, -1) {
		w, _ := strconv.Atoi(string(match[1]))
		h, _ := strconv.Atoi(string(match[2]))
		x, _ := strconv.Atoi(string(match[3]))
		y, _ := strconv.Atoi(string(match[4]))
		if w <= 0 || h <= 0 || x < 0 || y < 0 || x > fw-w || y > fh-h {
			continue
		}
		crop := pixelCrop{frameWidth: fw, frameHeight: fh, x: x, y: y, width: w, height: h}
		// Treat an axis as full-frame when both of its edge insets are tiny.
		if max(x, fw-x-w)*50 < fw {
			crop.x, crop.width = 0, fw
		}
		if max(y, fh-y-h)*50 < fh {
			crop.y, crop.height = 0, fh
		}
		votes[crop]++
	}
	for crop, count := range votes {
		if count > len(sizes)/2 {
			return crop, true
		}
	}
	return pixelCrop{}, false
}

func (p pixelCrop) activePicture() *frontend.ActivePicture {
	if p.width == p.frameWidth && p.height == p.frameHeight {
		return nil
	}
	// FFmpeg autorotates before filtering. SAR scales both the width and the
	// horizontal pixel coordinates by the same factor, so it cancels here.
	return &frontend.ActivePicture{
		X: float64(p.x) / float64(p.frameWidth), Y: float64(p.y) / float64(p.frameHeight),
		Width: float64(p.width) / float64(p.frameWidth), Height: float64(p.height) / float64(p.frameHeight),
	}
}
