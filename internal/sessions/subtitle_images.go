package sessions

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type imageSubtitleExtractor interface {
	ImageSubtitleWindow(context.Context, string, core.StreamInfo, time.Duration, time.Duration, core.MediaInfo, func(context.Context) (string, func() bool, error)) (transcode.ImageSubtitleArtifact, error)
}

type imageSubtitleInput interface {
	ImageSubtitleInput(context.Context, string) (string, func() bool, error)
}

var errImageSubtitleDeadline = errors.New("subtitle window extraction deadline")

func (b *Broker) offersImageSubtitle(s *brokerSession, track core.StreamInfo, container, format string) bool {
	_, extractor := b.deps.Transcoder.(imageSubtitleExtractor)
	_, scopedInput := b.deps.Playback.(imageSubtitleInput)
	return extractor && scopedInput && s.public.Protocol == "vela" && !s.live &&
		s.caps.SupportsImageSubtitleWindowIn(track, container) && core.ImageSubtitleWindowFormat(track.Codec) == format
}

func imageSubtitleURL(s *brokerSession, ps *core.PlaySession, track core.StreamInfo, format string) string {
	revision := core.SourceRevision(ps)
	if revision == "" {
		return ""
	}
	return fmt.Sprintf("/sessions/media/%s/%s/subtitles/%d.%s?source=%s",
		s.public.ID, s.grant, track.Index, format, url.QueryEscape(revision))
}

func (b *Broker) serveImageSubtitle(w http.ResponseWriter, r *http.Request, s *brokerSession, ps *core.PlaySession, track core.StreamInfo, format string) {
	w.Header().Set("Cache-Control", "no-store")
	revision := core.SourceRevision(ps)
	if revision == "" || r.URL.Query().Get("source") != revision {
		http.NotFound(w, r)
		return
	}
	const window = transcode.ImageSubtitleWindowDuration
	duration := max(0, ps.Info.Duration-ps.SegmentStart)
	base := imageSubtitleURL(s, ps, track, format)
	if !r.URL.Query().Has("window") {
		width, height := track.Width, track.Height
		canvasSource := "subtitle"
		if format == "pgs" && (width == 0 || height == 0) {
			width, height = b.imageSubtitleCanvas(r.Context(), s, track, revision)
		}
		if video := ps.Info.Video(); video != nil && (width == 0 || height == 0) {
			width, height = video.Width, video.Height
			canvasSource = "video"
		}
		extension, mime := "sup", "application/octet-stream"
		if format == "vobsub" {
			extension, mime = "mks", "video/x-matroska"
		}
		var count int64
		if duration > 0 {
			count = int64((duration-1)/window) + 1
		}
		imageSubtitleJSON(w, r, http.StatusOK, map[string]any{
			"format": format, "trackId": strconv.Itoa(track.Index), "language": track.Language,
			"forced": track.Forced, "default": track.Default, "width": width, "height": height,
			"canvasSource": canvasSource, "windowDurationMs": window.Milliseconds(), "durationMs": duration.Milliseconds(),
			"windowCount":       count,
			"windowUrlTemplate": base + "&window={window}", "extension": extension, "contentType": mime,
			"timestampOffsetMs": -ps.SegmentStart.Milliseconds(),
		})
		return
	}
	index, err := strconv.ParseInt(r.URL.Query().Get("window"), 10, 32)
	firstIndex := -int64(ps.SegmentStart / window)
	if ps.SegmentStart%window != 0 {
		firstIndex--
	}
	if err != nil || index < firstIndex || index > int64((1<<63-1)/window)-1 {
		imageSubtitleJSON(w, r, http.StatusBadRequest, map[string]any{"status": "error", "code": "invalid_subtitle_window", "message": "Invalid subtitle window."})
		return
	}
	start := time.Duration(index) * window
	if duration > 0 && start >= duration || ps.SegmentStart < 0 || start > time.Duration(1<<63-1)-window-ps.SegmentStart {
		imageSubtitleJSON(w, r, http.StatusBadRequest, map[string]any{"status": "error", "code": "invalid_subtitle_window", "message": "Invalid subtitle window."})
		return
	}
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	input := b.deps.Playback.InputURL(s.playID)
	timeout := 20 * time.Second
	if format == "pgs" {
		// A cold PGS scan may walk up to a minute of interleaved packets.
		timeout = 45 * time.Second
	}
	ctx, cancel := context.WithTimeoutCause(r.Context(), timeout, errImageSubtitleDeadline)
	defer cancel()
	sourceStart := max(0, ps.SourcePosition(start))
	sourceEnd := ps.SourcePosition(start) + window
	if duration > 0 {
		sourceEnd = min(sourceEnd, ps.SourcePosition(duration))
	}
	extractor := b.deps.Transcoder.(imageSubtitleExtractor)
	open := func(ctx context.Context) (string, func() bool, error) {
		return b.deps.Playback.(imageSubtitleInput).ImageSubtitleInput(ctx, input)
	}
	var artifact transcode.ImageSubtitleArtifact
	if source, ok := b.deps.Playback.(core.PlaybackSourceResource); ok {
		if format == "pgs" {
			ctx = core.WithSubtitleWindowRead(ctx)
		}
		err = source.WithSourceResource(ctx, s.playID, revision, func(ctx context.Context, reader io.ReaderAt, size int64) error {
			ctx = transcode.WithSubtitleReader(ctx, func() (io.ReaderAt, int64, func(), bool) {
				return reader, size, func() {}, true
			})
			var extractErr error
			artifact, extractErr = extractor.ImageSubtitleWindow(ctx, revision, track, sourceStart, sourceEnd, ps.Info, open)
			return extractErr
		})
	} else {
		artifact, err = extractor.ImageSubtitleWindow(ctx, revision, track, sourceStart, sourceEnd, ps.Info, open)
	}
	if r.Context().Err() != nil {
		return
	}
	latest, ok := b.deps.Playback.Session(s.playID)
	if !ok || core.SourceRevision(latest) != revision || b.deps.Playback.InputURL(s.playID) != input {
		http.NotFound(w, r)
		return
	}
	raw := artifact.Data
	if err == nil {
		// Sparse PGS can leave a composition visible for longer than the
		// preroll. Link back until the client reaches an epoch reset or the
		// first window. Link forward to the window that can carry its clear.
		if index > firstIndex && !artifact.CompletePreroll && (format != "pgs" || !pgsWindowResets(raw, sourceStart)) {
			w.Header().Add("Link", fmt.Sprintf("<%s&window=%d>; rel=prev", base, index-1))
		}
		if duration == 0 || start+window < duration {
			w.Header().Add("Link", fmt.Sprintf("<%s&window=%d>; rel=next", base, index+1))
		}
	}
	switch {
	case errors.Is(err, transcode.ErrImageSubtitlePending),
		err != nil && format == "pgs" && context.Cause(ctx) == errImageSubtitleDeadline:
		w.Header().Set("Retry-After", "1")
		imageSubtitleJSON(w, r, http.StatusAccepted, map[string]any{"status": "pending", "window": index})
	case err != nil:
		imageSubtitleJSON(w, r, http.StatusBadGateway, map[string]any{"status": "error", "code": "subtitle_window_unavailable", "window": index, "message": "This subtitle window could not be loaded."})
	case len(raw) == 0:
		imageSubtitleJSON(w, r, http.StatusOK, map[string]any{"status": "empty", "window": index})
	default:
		mime := "application/octet-stream"
		if format == "vobsub" {
			mime = "video/x-matroska"
		}
		w.Header().Set("Content-Type", mime)
		w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
		_, _ = w.Write(raw)
	}
}

func (b *Broker) imageSubtitleCanvas(ctx context.Context, s *brokerSession, track core.StreamInfo, revision string) (int, int) {
	extractor, supported := b.deps.Transcoder.(interface {
		ImageSubtitleCanvas(context.Context, string, core.StreamInfo, io.ReaderAt, int64) (int, int)
	})
	source, scoped := b.deps.Playback.(core.PlaybackSourceResource)
	if !supported || !scoped {
		return 0, 0
	}
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	var width, height int
	if err := source.WithSourceResource(ctx, s.playID, revision, func(ctx context.Context, reader io.ReaderAt, size int64) error {
		width, height = extractor.ImageSubtitleCanvas(ctx, revision, track, reader, size)
		return nil
	}); err != nil {
		return 0, 0
	}
	return width, height
}

// A PGS epoch start resets the decoder's object and palette state. A normal
// composition (including a clear) does not prove that the window is standalone.
func pgsWindowResets(raw []byte, start time.Duration) bool {
	for len(raw) >= 13 && raw[0] == 'P' && raw[1] == 'G' {
		size := int(binary.BigEndian.Uint16(raw[11:13]))
		if len(raw) < 13+size {
			break
		}
		pts := int64(binary.BigEndian.Uint32(raw[2:6]))
		// SUP stores a wrapping 32-bit 90 kHz clock.
		ticks := int64(start/time.Second)*90000 + int64(start%time.Second)*90000/int64(time.Second)
		if raw[10] == 0x16 && size >= 8 && raw[20]&0x80 != 0 && int32(uint32(ticks)-uint32(pts)) >= 0 {
			return true
		}
		raw = raw[13+size:]
	}
	return false
}

func imageSubtitleJSON(w http.ResponseWriter, r *http.Request, status int, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_ = json.NewEncoder(w).Encode(body)
	}
}
