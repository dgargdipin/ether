package transcode

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Seek within the already-open file and decode up to the requested time.
// The job queue owns the concurrency cap and the source context owns its life.
func (t *Thumbnails) extractLocalPreview(ctx context.Context, src core.TrickplaySource, at time.Duration) ([][]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, t.frameTimeout)
	defer cancel()
	if t.previewInput == nil {
		return nil, core.ErrNotAvailable
	}
	input, closeInput, err := t.previewInput(ctx, src.InputURL)
	if err != nil {
		return nil, err
	}
	defer closeInput()
	dir, err := os.MkdirTemp("", "ether-local-preview-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	filter, err := previewPictureFilter(t.width, src.Info.Video(), filepath.Join(dir, "tone.cube"))
	if err != nil {
		return nil, err
	}
	args := []string{"-nostdin", "-hide_banner", "-loglevel", "error", "-filter_threads", "1"}
	args = append(args, inputSafetyArgs(input, false)...)
	args = append(args, "-threads", "1", "-ss", strconv.FormatFloat(at.Seconds(), 'f', 6, 64),
		"-i", input, "-map", "0:V:0", "-frames:v", "1", "-vf", filter,
		"-c:v", "mjpeg", "-threads", "1", "-q:v", strconv.Itoa(t.quality), "-f", "image2pipe", "pipe:1")
	var stdout bytes.Buffer
	if err := t.runner.Run(ctx, Command{Path: t.ffmpegPath(), Args: args, Stdout: &stdout, PreviewPriority: true}); err != nil {
		return nil, errors.Join(err, ctx.Err())
	}
	if frame := limitPreviewJPEG(stdout.Bytes()); frame != nil {
		return [][]byte{frame}, nil
	}
	return nil, errors.New("local seek produced no frame")
}
