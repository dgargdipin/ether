package extras

import (
	"bufio"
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
	cropFrameSize = regexp.MustCompile(`^\[Parsed_showinfo_\d+ @ [^\]]+\].*\bs:(\d+)x(\d+)\b`)
	cropEdges     = regexp.MustCompile(`^\[Parsed_cropdetect_\d+ @ [^\]]+\] x1:(-?\d+) x2:(-?\d+) y1:(-?\d+) y2:(-?\d+)\b`)
)

type pixelCrop struct {
	frameWidth, frameHeight int
	x, y, width, height     int
}

// The bool distinguishes a measured full frame from an inconclusive run.
func detectTrailerPicture(ctx context.Context, ffmpeg, ffprobe, path string) (*frontend.ActivePicture, bool) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	out, err := mediaproc.BackgroundCommandContext(ctx, 4*time.Second, ffprobe,
		"-v", "error", "-protocol_whitelist", "file", "-f", "mov", "-show_entries", "format=duration",
		"-of", "default=noprint_wrappers=1:nokey=1", path).Output()
	if err != nil {
		return nil, false
	}
	duration, err := strconv.ParseFloat(strings.TrimSpace(string(out)), 64)
	if err != nil || math.IsNaN(duration) || math.IsInf(duration, 0) || duration <= 0 {
		return nil, false
	}

	fractions := [...]float64{0.15, 0.33, 0.5, 0.67, 0.85}
	votes := make([]pixelCrop, 0, len(fractions))
	var bounds pixelCrop
	usableSamples := 0
	// Seek past the opening and leave room to decode the last short sample.
	start := min(3, duration*0.25)
	end := max(start, duration-0.75)
	for _, fraction := range fractions {
		at := strconv.FormatFloat(start+fraction*(end-start), 'f', 3, 64)
		out, err := mediaproc.BackgroundCommandContext(ctx, 4*time.Second, ffmpeg,
			"-nostdin", "-hide_banner", "-nostats", "-v", "info", "-protocol_whitelist", "file", "-f", "mov",
			"-ss", at, "-threads", "1", "-max_pixels", "33177600", "-i", path, "-map", "0:V:0", "-an", "-sn", "-dn",
			"-filter_threads", "1", "-vf", "blackframe=amount=98:threshold=24,cropdetect=limit=24:round=2:reset=1:skip=0,showinfo=checksum=0",
			"-t", "0.75", "-frames:v", "24", "-f", "null", "-").CombinedOutput()
		if err != nil {
			return nil, false
		}
		crop, stable, valid := stableSampleCrop(out)
		if !valid || !bounds.include(crop) {
			return nil, false
		}
		if crop.frameWidth > 0 {
			usableSamples++
		}
		if stable {
			votes = append(votes, crop)
		}
	}
	if !hasCropConsensus(votes, max(2, usableSamples/2+1)) {
		// The samples contain too little picture or disagree about its bounds.
		// Persist a conservative full frame instead of probing on every play.
		return &frontend.ActivePicture{Width: 1, Height: 1}, true
	}

	// Treat an axis as full-frame when both of its edge insets are tiny.
	if max(bounds.x, bounds.frameWidth-bounds.x-bounds.width)*50 < bounds.frameWidth {
		bounds.x, bounds.width = 0, bounds.frameWidth
	}
	if max(bounds.y, bounds.frameHeight-bounds.y-bounds.height)*50 < bounds.frameHeight {
		bounds.y, bounds.height = 0, bounds.frameHeight
	}
	return bounds.activePicture(), true
}

// stableSampleCrop returns the enclosing bounds of all usable frames, even when
// the sample is too variable to vote. Outliers can only make the final crop wider.
func stableSampleCrop(log []byte) (bounds pixelCrop, stable, valid bool) {
	scanner := bufio.NewScanner(bytes.NewReader(log))
	var votes []pixelCrop
	var x1, x2, y1, y2 int
	var haveEdges bool
	var black bool
	var fw, fh int
	for scanner.Scan() {
		line := scanner.Bytes()
		switch {
		case bytes.HasPrefix(line, []byte("[Parsed_blackframe_")) && bytes.Contains(line, []byte(" pblack:")):
			black = true
		case bytes.HasPrefix(line, []byte("[Parsed_cropdetect_")):
			// The rounded crop can shave off an odd edge. Use the raw bounds.
			edges := cropEdges.FindSubmatch(line)
			haveEdges = edges != nil
			if haveEdges {
				x1, x2 = cropLogInt(edges[1]), cropLogInt(edges[2])
				y1, y2 = cropLogInt(edges[3]), cropLogInt(edges[4])
			}
		case bytes.HasPrefix(line, []byte("[Parsed_showinfo_")):
			size := cropFrameSize.FindSubmatch(line)
			if size == nil {
				continue
			}
			width, height := cropLogInt(size[1]), cropLogInt(size[2])
			if fw != 0 && (fw != width || fh != height) {
				return pixelCrop{}, false, false
			}
			fw, fh = width, height
			if !black {
				if !haveEdges {
					return pixelCrop{}, false, false
				}
				// Dark frames can have isolated bright pixels without a picture
				// large enough for cropdetect to identify valid edges.
				if x1 >= 0 && y1 >= 0 && x1 <= x2 && y1 <= y2 && x2 < fw && y2 < fh {
					crop := pixelCrop{fw, fh, x1, y1, x2 - x1 + 1, y2 - y1 + 1}
					votes = append(votes, crop)
					bounds.include(crop)
				}
			}
			haveEdges, black = false, false
		}
	}
	if scanner.Err() != nil || fw == 0 || fh == 0 {
		return pixelCrop{}, false, false
	}
	return bounds, hasCropConsensus(votes, max(3, len(votes)/2+1)), true
}

func cropLogInt(b []byte) int {
	n, _ := strconv.Atoi(string(b))
	return n
}

func hasCropConsensus(votes []pixelCrop, minimum int) bool {
	for _, anchor := range votes {
		count := 0
		for _, vote := range votes {
			if absCropDelta(anchor.x-vote.x)*50 <= anchor.frameWidth &&
				absCropDelta(anchor.y-vote.y)*50 <= anchor.frameHeight &&
				absCropDelta(anchor.x+anchor.width-vote.x-vote.width)*50 <= anchor.frameWidth &&
				absCropDelta(anchor.y+anchor.height-vote.y-vote.height)*50 <= anchor.frameHeight {
				count++
			}
		}
		if count >= minimum {
			return true
		}
	}
	return false
}

func absCropDelta(n int) int { return max(n, -n) }

func (p *pixelCrop) include(other pixelCrop) bool {
	if other.frameWidth == 0 {
		return true
	}
	if p.frameWidth == 0 {
		*p = other
		return true
	}
	if p.frameWidth != other.frameWidth || p.frameHeight != other.frameHeight {
		return false
	}
	left, top := min(p.x, other.x), min(p.y, other.y)
	p.width = max(p.x+p.width, other.x+other.width) - left
	p.height = max(p.y+p.height, other.y+other.height) - top
	p.x, p.y = left, top
	return true
}

func (p pixelCrop) activePicture() *frontend.ActivePicture {
	// FFmpeg autorotates before filtering. SAR scales both the width and the
	// horizontal pixel coordinates by the same factor, so it cancels here.
	return &frontend.ActivePicture{
		X: float64(p.x) / float64(p.frameWidth), Y: float64(p.y) / float64(p.frameHeight),
		Width: float64(p.width) / float64(p.frameWidth), Height: float64(p.height) / float64(p.frameHeight),
	}
}
