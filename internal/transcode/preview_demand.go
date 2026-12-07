package transcode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const maxPreviewDuration = 24 * time.Hour

func (t *Thumbnails) TrickplayEnabled() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.demand && !t.disabled && !t.closed
}

// SetPreviewEnabled leaves published cache entries intact for the next enable.
func (t *Thumbnails) SetPreviewEnabled(enabled bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.disabled = !enabled
	if !enabled {
		for _, job := range t.running {
			job.canceled, job.pending = true, nil
			job.cancel()
		}
	}
}

func (t *Thumbnails) RequestTrickplay(ctx context.Context, src core.TrickplaySource) {
	if src.Request != nil && src.Info.Duration > 0 && src.Info.Duration <= maxPreviewDuration {
		t.EnsureTrickplay(ctx, src)
	}
}

func (t *Thumbnails) generateRequested(ctx context.Context, src core.TrickplaySource) {
	if !previewSourceCurrent(ctx, src) {
		return
	}
	t.restorePreview(src.ReleaseID)
	req := src.Request
	var slots []time.Duration
	if req.Coarse {
		slots = intervalSlots(src.Info.Duration, core.TrickplayCoarseInterval)
	} else {
		start := max(0, req.Start)
		start -= start % t.interval
		// Publish one frame per coarse bucket first so a sheet can render
		// while its fine cells fill in.
		end := min(src.Info.Duration, start+time.Duration(min(req.Slots, 100))*t.interval)
		for at := start - start%core.TrickplayCoarseInterval; at < end; at += core.TrickplayCoarseInterval {
			slots = append(slots, at)
		}
		for at := start; at < end; at += t.interval {
			if at%core.TrickplayCoarseInterval != 0 {
				slots = append(slots, at)
			}
		}
	}
	changed := false
	defer func() {
		t.mu.Lock()
		changed = changed || t.running[src.ReleaseID].tapPublished
		t.mu.Unlock()
		if changed {
			t.persistPreview(src.ReleaseID)
		}
	}()
	const previewBatch = 4
	for start := 0; start < len(slots); {
		if !previewSourceCurrent(ctx, src) {
			return
		}
		// The first available coarse image publishes independently. Following
		// seeks share a pair of FFmpeg processes without reading between cues.
		end := start + 1
		if start > 0 {
			end = min(start+previewBatch, len(slots))
		}
		var targets []time.Duration
		for _, at := range slots[start:end] {
			if !t.previewFrameReady(ctx, src.ReleaseID, at) {
				targets = append(targets, at)
			}
		}
		if len(targets) == 0 || !previewSourceCurrent(ctx, src) {
			start = end
			continue
		}
		jpegs, err := t.extractPreviews(ctx, src, targets)
		if !previewSourceCurrent(ctx, src) {
			return
		}
		if err != nil {
			t.log.Debug("seek preview extraction failed", "key", src.ReleaseID, "slots", targets, "err", err)
		}
		t.mu.Lock()
		entry := t.entries[src.ReleaseID]
		for i, jpeg := range jpegs {
			at := targets[i]
			if !IsJPEG(jpeg) || len(entry.frames[at]) != 0 || t.disabled {
				continue
			}
			entry.frames[at] = jpeg
			entry.bytes += int64(len(jpeg))
			t.touchLocked(entry)
			t.bumpRevisionLocked(entry)
			changed = true
		}
		t.evictLocked(src.ReleaseID)
		t.mu.Unlock()
		if errors.Is(err, context.Canceled) {
			continue // Playback preempted the permit. Retry the missing slots.
		}
		if len(jpegs) == 0 && err != nil {
			t.finish(src.ReleaseID, false, "extraction failing")
			return
		}
		start = end
	}
}

func (t *Thumbnails) previewFrameReady(ctx context.Context, key string, at time.Duration) bool {
	t.mu.Lock()
	_, have := t.entries[key].frames[at]
	tap := t.running[key].tap
	t.mu.Unlock()
	if have || tap == nil || tap.at != at {
		return have
	}
	wait := time.NewTimer(2 * time.Second)
	defer wait.Stop()
	select {
	case <-tap.done:
	case <-wait.C:
	case <-ctx.Done():
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.entries[key].frames[at]) != 0
}

func previewSourceCurrent(ctx context.Context, src core.TrickplaySource) bool {
	return ctx.Err() == nil && (src.Current == nil || src.Current())
}

func previewSeek(points []core.KeyframePoint, at time.Duration) time.Duration {
	index, found := slices.BinarySearchFunc(points, at, func(p core.KeyframePoint, tm time.Duration) int {
		switch {
		case p.Time < tm:
			return -1
		case p.Time > tm:
			return 1
		default:
			return 0
		}
	})
	if found {
		return points[index].Time
	}
	if index > 0 {
		return max(0, points[index-1].Time)
	}
	return at
}

// extractPreviews first remuxes one keyframe per sparse input, then decodes
// the small, finite clips. Ending each input at its first packet flushes
// decoder reorder buffers immediately, even on HEVC sources with long GOPs.
func (t *Thumbnails) extractPreviews(ctx context.Context, src core.TrickplaySource, targets []time.Duration) ([][]byte, error) {
	if t.waitForPlayback != nil {
		ready, release, err := t.waitForPlayback(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
		ctx = ready
	}
	ctx, cancel := context.WithTimeout(ctx, t.frameTimeout)
	defer cancel()
	dir, err := os.MkdirTemp("", "ether-seek-preview-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	const prefix = "keyframe-"
	copyArgs := []string{"-nostdin", "-hide_banner", "-loglevel", "error"}
	for _, at := range targets {
		input := backgroundReadURL(src.InputURL)
		if t.previewInput != nil {
			scoped, closeInput, err := t.previewInput(ctx, src.InputURL)
			if err != nil {
				return nil, err
			}
			defer closeInput()
			input = scoped
		}
		copyArgs = append(copyArgs, inputSafetyArgs(input, false)...)
		seek := previewSeek(src.Info.Keyframes, at)
		copyArgs = append(copyArgs, "-threads", "1", "-probesize", "1048576", "-analyzeduration", "500000",
			"-ss", strconv.FormatFloat(seek.Seconds(), 'f', 6, 64), "-noaccurate_seek", "-i", input)
	}
	for index := range targets {
		name := filepath.Join(dir, prefix+strconv.Itoa(index)+".mkv")
		copyArgs = append(copyArgs, "-map", fmt.Sprintf("%d:v:0", index), "-c:v", "copy", "-frames:v", "1", "-f", "matroska", name)
	}
	copyErr := t.runner.Run(ctx, Command{Path: t.ffmpeg, Args: copyArgs, PreviewPriority: true})
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var copied []int
	for index := range targets {
		name := filepath.Join(dir, prefix+strconv.Itoa(index)+".mkv")
		if info, err := os.Stat(name); err == nil && info.Size() > 0 && info.Size() <= 8<<20 {
			copied = append(copied, index)
		}
	}
	if len(copied) == 0 {
		if copyErr == nil {
			copyErr = errors.New("seek preview produced no keyframes")
		}
		return nil, copyErr
	}
	hardware := ""
	if t.hardware != nil {
		hardware = t.hardware()
	}
	jpegs, err := t.decodePreviews(ctx, dir, prefix, len(targets), copied, hardware)
	if err != nil && hardware != "" && ctx.Err() == nil {
		jpegs, err = t.decodePreviews(ctx, dir, prefix, len(targets), copied, "")
	}
	return jpegs, errors.Join(copyErr, err)
}

func (t *Thumbnails) decodePreviews(ctx context.Context, dir, prefix string, count int, copied []int, hardware string) ([][]byte, error) {
	args := []string{"-y", "-nostdin", "-hide_banner", "-loglevel", "error", "-filter_threads", "1"}
	for _, index := range copied {
		args = append(args, "-threads", "1", "-skip_frame", "nokey")
		if hardware != "" {
			args = append(args, "-hwaccel", hardware)
		}
		args = append(args, "-i", filepath.Join(dir, prefix+strconv.Itoa(index)+".mkv"))
	}
	for input, index := range copied {
		args = append(args, "-map", fmt.Sprintf("%d:v:0", input), "-frames:v", "1", "-vf", previewScale(t.width),
			"-c:v", "mjpeg", "-threads", "1", "-q:v", strconv.Itoa(t.quality),
			"-f", "image2", "-update", "1", filepath.Join(dir, strconv.Itoa(index)+".jpg"))
	}
	err := t.runner.Run(ctx, Command{Path: t.ffmpeg, Args: args, PreviewPriority: true})
	var jpegs [][]byte
	for _, index := range copied {
		raw, readErr := os.ReadFile(filepath.Join(dir, strconv.Itoa(index)+".jpg"))
		if readErr != nil {
			continue
		}
		if frame := limitPreviewJPEG(raw); frame != nil {
			if jpegs == nil {
				jpegs = make([][]byte, count)
			}
			jpegs[index] = frame
		}
	}
	if jpegs == nil && err == nil {
		err = errors.New("seek preview decoded no frames")
	}
	return jpegs, err
}

func limitPreviewJPEG(raw []byte) []byte {
	if !IsJPEG(raw) {
		return nil
	}
	if len(raw) <= core.TrickplayMaxJPEGBytes {
		return raw
	}
	img, err := jpeg.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil
	}
	var smaller bytes.Buffer
	for _, quality := range []int{65, 45, 25} {
		smaller.Reset()
		if err := jpeg.Encode(&smaller, img, &jpeg.Options{Quality: quality}); err != nil {
			return nil
		}
		if smaller.Len() <= core.TrickplayMaxJPEGBytes {
			return smaller.Bytes()
		}
	}
	return nil
}

func previewScale(width int) string {
	return fmt.Sprintf("scale=%[1]d:%[2]d:force_original_aspect_ratio=decrease:force_divisible_by=2,pad=%[1]d:%[2]d:(ow-iw)/2:(oh-ih)/2,setsar=1,format=yuvj420p", width, core.TrickplayPreviewHeight)
}

func (t *Thumbnails) previewFile(key string) string {
	return filepath.Join(t.cacheDir, fmt.Sprintf("%x.bif", sha256.Sum256([]byte(key))))
}

func (t *Thumbnails) restorePreview(key string) {
	if t.cacheDir == "" {
		return
	}
	t.mu.Lock()
	entry := t.entries[key]
	have := len(entry.frames) != 0
	t.mu.Unlock()
	path := t.previewFile(key)
	if have {
		_ = os.Chtimes(path, time.Now(), time.Now())
		return
	}
	file, err := os.Open(path)
	if err != nil {
		return
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, t.maxBytes+1))
	if err != nil || int64(len(data)) > t.maxBytes {
		return
	}
	bif, err := ParseBIF(data)
	if err != nil {
		return
	}
	if err := os.Chtimes(path, time.Now(), time.Now()); err != nil {
		t.log.Debug("seek preview cache touch", "err", err)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for i := 0; i < bif.Len(); i++ {
		raw := bif.Frame(i)
		if IsJPEG(raw) {
			entry.frames[bif.Time(i)] = raw
			entry.bytes += int64(len(raw))
		}
	}
	t.bumpRevisionLocked(entry)
	t.evictLocked(key)
}

func (t *Thumbnails) persistPreview(key string) {
	if t.cacheDir == "" {
		return
	}
	t.mu.Lock()
	frames := t.entries[key].snapshotLocked()
	t.mu.Unlock()
	if err := t.writePreview(key, frames); err != nil {
		t.log.Warn("save seek preview cache", "err", err)
	}
}

func (t *Thumbnails) writePreview(key string, frames []BIFFrame) error {
	if err := os.MkdirAll(t.cacheDir, 0700); err != nil {
		return err
	}
	file, err := os.CreateTemp(t.cacheDir, ".preview-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	err = WriteBIF(file, frames)
	closeErr := file.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	if err := os.Rename(file.Name(), t.previewFile(key)); err != nil {
		return err
	}
	return t.trimPreviewCache()
}

func (t *Thumbnails) trimPreviewCache() error {
	entries, err := os.ReadDir(t.cacheDir)
	if err != nil {
		return err
	}
	var files []os.FileInfo
	var total int64
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".bif" {
			continue
		}
		info, err := entry.Info()
		if err == nil && info.Mode().IsRegular() {
			total += info.Size()
			files = append(files, info)
		}
	}
	slices.SortFunc(files, func(a, b os.FileInfo) int { return a.ModTime().Compare(b.ModTime()) })
	for index, file := range files {
		if total <= t.maxBytes && len(files)-index <= t.maxReleases {
			break
		}
		if err := os.Remove(filepath.Join(t.cacheDir, file.Name())); err != nil {
			return err
		}
		total -= file.Size()
	}
	return nil
}

// PreviewHardware uses the decoder associated with the probed encoder. FFmpeg
// transfers decoded frames to software for the small JPEG output.
func (m *Manager) PreviewHardware() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cfg.HWAccel == AccelNone {
		return ""
	}
	switch m.hw.Name {
	case AccelNVENC:
		return "cuda"
	case AccelVideoToolbox:
		return "videotoolbox"
	case AccelVAAPI:
		return "vaapi"
	case AccelQSV, AccelAMF:
		if m.feat.hwaccels["d3d11va"] {
			return "d3d11va"
		}
		if m.feat.hwaccels["vaapi"] {
			return "vaapi"
		}
	}
	return ""
}
