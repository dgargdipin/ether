package transcode

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const ImageSubtitleWindowDuration = 30 * time.Second

type ImageSubtitleArtifact struct {
	Data            []byte
	CompletePreroll bool
}

func imageSubtitleArtifact(data []byte) ImageSubtitleArtifact {
	return ImageSubtitleArtifact{Data: data[1:], CompletePreroll: data[0] == 1}
}

var ErrImageSubtitlePending = errors.New("subtitle window is being prepared")

// ImageSubtitleWindow caches bitmap windows alongside the existing text
// artifacts. The first byte is an internal marker so empty windows occupy a
// cache entry too. Only one request extracts a window.
func (m *Manager) ImageSubtitleWindow(ctx context.Context, source string, track core.StreamInfo, start, end time.Duration, info core.MediaInfo, open func(context.Context) (string, func() bool, error)) (ImageSubtitleArtifact, error) {
	var origin time.Duration
	if info.FormatStartTime != nil {
		origin = *info.FormatStartTime
	}
	key := subtitleCacheKey(source, fmt.Sprintf("bitmap:%s:%d:%d:%d", track.Codec, start, end, origin), track.Index)
	if data, ok := m.subtitles.cached(key); ok {
		return imageSubtitleArtifact(data), nil
	}
	data, err := m.subtitles.extractWindow(ctx, key, func(ctx context.Context, buf *bytes.Buffer) error {
		format := core.ImageSubtitleWindowFormat(track.Codec)
		var slots chan struct{}
		if format == "pgs" {
			// Waiting viewers have their own limit, independent of long text
			// subtitle streams.
			m.pgsWindowSlotsOnce.Do(func() { m.pgsWindowSlots = make(chan struct{}, maxSubtitleStreams) })
			slots = m.pgsWindowSlots
		} else {
			slots = m.subtitleSlots()
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			return ErrImageSubtitlePending
		}
		seek := max(0, start-ImageSubtitleWindowDuration)
		if format == "pgs" {
			if reader, ok := ctx.Value(subtitleReaderKey{}).(SubtitleReaderOpener); ok {
				if src, size, release, ok := reader(); ok {
					if info.Container == "mpegts" {
						err := m.extractTransportPGSWindow(ctx, open, src, source, track, seek, end, origin, buf)
						release()
						if err == nil || ctx.Err() != nil {
							return err
						}
					} else {
						raw, complete, err := m.readMatroskaPGSWindow(ctx, source, src, size, track, info, seek, start, end, origin)
						release()
						if err == nil {
							if complete {
								buf.WriteByte(1)
							} else {
								buf.WriteByte(0)
							}
							buf.Write(raw)
							return nil
						}
						if ctx.Err() != nil {
							return ctx.Err()
						}
						if m.log != nil {
							m.log.Debug("Matroska subtitle window falling back to FFmpeg", "source", source, "track", track.Index, "start", start, "err", err)
						}
					}
				}
			}
		}
		input, closeInput, err := open(ctx)
		if err != nil {
			m.log.Warn("bitmap subtitle input unavailable", "source", source, "track", track.Index, "start", start, "end", end, "err", err)
			return err
		}
		muxer := "sup"
		if format == "vobsub" {
			// Matroska keeps the DVD palette and packets in one binary file.
			muxer = "matroska"
		}
		// Include preroll so a display set spanning the window boundary can
		// be reconstructed. The output clock remains the normalized source
		// clock, with the input seek offset left in each packet timestamp.
		args := []string{"-nostdin", "-v", "error", "-xerror", "-copyts"}
		stop := end
		var outputClock []string
		if muxer == "sup" && info.Container == "mpegts" && info.FormatStartTime != nil && origin <= time.Duration(1<<63-1)-end {
			// A PGS-only TS remux can choose the first cue as its start time.
			// Rebase explicitly using the full source's probed clock.
			stop += origin
			outputClock = []string{"-output_ts_offset", subtitleWindowSeconds(-origin)}
		} else {
			args = append(args, "-start_at_zero")
		}
		args = append(args, inputSafetyArgs(input, false)...)
		args = append(args, "-ss", subtitleWindowSeconds(seek), "-t", subtitleWindowSeconds(end-seek), "-i", input,
			"-map", "0:"+strconv.Itoa(track.Index), "-c:s", "copy", "-to", subtitleWindowSeconds(stop))
		args = append(args, outputClock...)
		args = append(args, "-avoid_negative_ts", "disabled", "-f", muxer, "pipe:1")
		buf.WriteByte(0)
		dst := &boundedImageSubtitle{buf: buf}
		var stderr tailWriter
		err = m.runSubtitleStream(ctx, args, dst, &stderr)
		withinBudget := closeInput()
		if !withinBudget {
			err = errors.Join(err, fmt.Errorf("subtitle window input budget exhausted: %w", io.ErrUnexpectedEOF))
		}
		if err != nil {
			m.log.Warn("bitmap subtitle extraction failed", "source", source, "track", track.Index, "start", start, "end", end,
				"inputBudgetExhausted", !withinBudget, "err", err, "stderr", stderr.String())
			return err
		}
		if muxer == "matroska" && !imageSubtitleHasCluster(ctx, buf.Bytes()[1:]) {
			buf.Truncate(1)
		}
		return nil
	})
	if err != nil {
		return ImageSubtitleArtifact{}, err
	}
	return imageSubtitleArtifact(data), nil
}

func (m *Manager) readMatroskaPGSWindow(ctx context.Context, source string, src io.ReaderAt, size int64, track core.StreamInfo, info core.MediaInfo, seek, start, end, origin time.Duration) ([]byte, bool, error) {
	index, err := m.pgsIndexes.read(ctx, source, src, size, track, info)
	if err != nil {
		return nil, false, err
	}
	if len(index.lines) > 0 {
		data, err := index.indexedWindow(ctx, src, size, start, end, origin)
		if err == nil || ctx.Err() != nil || len(index.clusters) == 0 {
			return data, true, err
		}
	}
	data, err := index.clusterWindow(ctx, src, size, seek, end, origin)
	return data, false, err
}

func (m *Manager) extractTransportPGSWindow(ctx context.Context, open func(context.Context) (string, func() bool, error), src io.ReaderAt, source string, track core.StreamInfo, seek, end, origin time.Duration, buf *bytes.Buffer) error {
	input, closeInput, err := open(ctx)
	if err != nil {
		return err
	}
	var stderr tailWriter
	raw, err := m.transportPGSWindow(ctx, input, src, track.Index, seek, end, origin, &stderr)
	if !closeInput() {
		err = errors.Join(err, fmt.Errorf("subtitle window input budget exhausted: %w", io.ErrUnexpectedEOF))
	}
	if err != nil {
		m.log.Warn("transport subtitle extraction failed", "source", source, "track", track.Index, "seek", seek, "end", end, "err", err, "stderr", stderr.String())
		return err
	}
	buf.WriteByte(0)
	buf.Write(raw)
	return nil
}

func subtitleWindowSeconds(value time.Duration) string {
	return strconv.FormatFloat(value.Seconds(), 'f', 6, 64)
}

type boundedImageSubtitle struct {
	buf *bytes.Buffer
}

func (w *boundedImageSubtitle) Write(p []byte) (int, error) {
	if len(p) > subtitleEntryMax-w.buf.Len() {
		return 0, errors.New("subtitle window is too large")
	}
	return w.buf.Write(p)
}

// A VobSub Matroska file can contain headers and a palette with zero packets.
func imageSubtitleHasCluster(ctx context.Context, data []byte) bool {
	size := int64(len(data))
	s := nativeSource{ctx: ctx, src: bytes.NewReader(data), size: size, head: data}
	for off, end := int64(0), size; off < end; {
		id, start, stop, err := s.header(off, end)
		if err != nil || stop <= off {
			return false
		}
		switch id {
		case mkvCluster:
			return true
		case mkvSegment:
			off, end = start, stop
		default:
			off = stop
		}
	}
	return false
}
