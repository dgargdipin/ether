package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	stillMaxWidth   = 1920
	stillMaxHeight  = 1080
	stillMaxBytes   = 8 << 20
	stillRunTimeout = 15 * time.Second
)

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
	over  bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.limit {
		b.over = true
		return 0, errors.New("transcode: still image exceeds size limit")
	}
	return b.buf.Write(p)
}

// ExtractStill decodes one SDR JPEG frame near start from inputURL, tone-mapping
// HDR sources on CPU and scaling down to fit maxWidth x maxHeight (at most
// 1920x1080). It runs outside the active video transcode slot budget so menu
// fallback stills work on constrained or busy servers.
func (m *Manager) ExtractStill(ctx context.Context, inputURL string, info core.MediaInfo, start time.Duration, maxWidth, maxHeight int) (string, []byte, error) {
	if m == nil || m.runner == nil {
		return "", nil, errors.New("transcode: still extractor unavailable")
	}
	if inputURL == "" {
		return "", nil, errors.New("transcode: ExtractStill: empty input URL")
	}
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	v := info.Video()
	if v == nil {
		return "", nil, errors.New("transcode: ExtractStill: source has no video stream")
	}
	if start < 0 {
		start = 0
	}
	extractCtx, cancel := context.WithTimeout(ctx, stillRunTimeout)
	defer cancel()

	// Animated disc menus often open with a brief fade-in from black at the
	// authored start timestamp. Probe slightly past start when the clip is long
	// enough, falling back to exact start if that seek yields no frame.
	seeks := []time.Duration{start}
	if info.Duration > 3*time.Second && start+2*time.Second < info.Duration {
		seeks = []time.Duration{start + 1500*time.Millisecond, start}
	}

	var lastErr error
	for _, seek := range seeks {
		data, err := m.extractStillAt(extractCtx, inputURL, v, seek, maxWidth, maxHeight)
		if err == nil && len(data) > 0 {
			return "image/jpeg", data, nil
		}
		lastErr = err
		if extractCtx.Err() != nil {
			break
		}
	}
	if lastErr == nil {
		lastErr = errors.New("transcode: ffmpeg produced no still frame")
	}
	return "", nil, lastErr
}

func (m *Manager) extractStillAt(ctx context.Context, inputURL string, v *core.StreamInfo, seek time.Duration, maxWidth, maxHeight int) ([]byte, error) {
	st := m.hardware()
	args := extractStillArgsFor(st.feat, inputURL, v, seek, maxWidth, maxHeight)
	out := limitedBuffer{limit: stillMaxBytes}
	stderr := newTailBuffer(20)
	err := m.runner.Run(ctx, Command{
		Path:       st.ffmpeg,
		Args:       args,
		Stdout:     &out,
		Stderr:     &lineWriter{fn: stderr.add},
		Background: true,
	})
	if err != nil {
		detail := strings.TrimSpace(stderr.String())
		if detail != "" {
			return nil, fmt.Errorf("transcode: still extract: %w (%s)", err, detail)
		}
		return nil, fmt.Errorf("transcode: still extract: %w", err)
	}
	if out.over || out.buf.Len() == 0 {
		return nil, errors.New("transcode: still extract produced empty output")
	}
	return out.buf.Bytes(), nil
}

func extractStillArgsFor(feat features, inputURL string, v *core.StreamInfo, seek time.Duration, maxWidth, maxHeight int) []string {
	args := []string{"-hide_banner", "-nostdin", "-loglevel", "error"}
	args = append(args, inputSafetyArgs(inputURL, false)...)
	args = append(args, httpInputArgs(inputURL, true)...)
	args = append(args, "-probesize", "5000000", "-analyzeduration", "2000000")
	if seek > 0 {
		args = append(args, "-ss", secs(seek))
	}
	args = append(args, "-i", inputURL)
	streamMap := "0:v:0"
	if v != nil && v.Index >= 0 {
		streamMap = "0:" + strconv.Itoa(v.Index)
	}
	args = append(args, "-map", streamMap)
	if vf := stillFilterChain(v, feat, maxWidth, maxHeight); vf != "" {
		args = append(args, "-vf", vf)
	}
	args = append(args, "-frames:v", "1", "-an", "-sn", "-dn", "-f", "image2pipe", "-vcodec", "mjpeg", "-q:v", "3", "pipe:1")
	return args
}

func stillTargetSize(v *core.StreamInfo, maxWidth, maxHeight int) (int, int) {
	if v == nil {
		return 0, 0
	}
	dw, dh := displaySize(v)
	if dw <= 0 || dh <= 0 {
		return 0, 0
	}
	limitW := minPositive(maxWidth, stillMaxWidth)
	if limitW <= 0 {
		limitW = stillMaxWidth
	}
	limitH := minPositive(maxHeight, stillMaxHeight)
	if limitH <= 0 {
		limitH = stillMaxHeight
	}
	w, h := dw, dh
	if w > limitW {
		h = even(dh * limitW / dw)
		w = even(limitW)
	}
	if h > limitH {
		w = even(dw * limitH / dh)
		h = even(limitH)
	}
	if w < 2 {
		w = 2
	}
	if h < 2 {
		h = 2
	}
	if w >= dw && h >= dh {
		return 0, 0
	}
	return w, h
}

func stillFilterChain(v *core.StreamInfo, f features, maxWidth, maxHeight int) string {
	var parts []string
	w, h := stillTargetSize(v, maxWidth, maxHeight)
	scaleExpr := ""
	if w > 0 && h > 0 {
		scaleExpr = fmt.Sprintf("scale=%d:%d:flags=bilinear", w, h)
	}
	source := rangeSDR
	if v != nil {
		source = encodedRange(v)
	}
	if source != rangeSDR {
		switch {
		case source != rangeDV && f.hasFilter("tonemapx"):
			if scaleExpr != "" {
				parts = append(parts, scaleExpr)
			}
			parts = append(parts, "format=yuv420p10le,tonemapx=tonemap=hable:desat=0:t=bt709:m=bt709:p=bt709:format=yuv420p")
		case f.hasFilter("zscale") && f.hasFilter("tonemap"):
			if filter, ok := cpuToneMap(f); ok {
				parts = append(parts, filter)
			}
			if scaleExpr != "" {
				parts = append(parts, scaleExpr)
			}
		case f.hasFilter("libplacebo"):
			parts = append(parts, "libplacebo=tonemapping=hable:colorspace=bt709:color_primaries=bt709:color_trc=bt709:format=yuv420p")
			if scaleExpr != "" {
				parts = append(parts, scaleExpr)
			}
		default:
			if scaleExpr != "" {
				parts = append(parts, scaleExpr)
			}
			parts = append(parts, "format=yuv420p")
		}
	} else if scaleExpr != "" {
		parts = append(parts, scaleExpr)
	}
	parts = append(parts, "format=yuvj420p")
	return strings.Join(parts, ",")
}
