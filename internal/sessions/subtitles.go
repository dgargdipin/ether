package sessions

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/subtitles"
	"github.com/braedonsaunders/ether/internal/transcode"
)

// SubtitleURL authorizes a subtitle by the session's probed stream index.
// The returned URL contains only the scoped stream capability.
func (b *Broker) SubtitleURL(ctx context.Context, a frontend.SessionAccess, id string, index int, format string) (string, error) {
	s, ps, err := b.subtitleSession(ctx, a, id)
	if err != nil {
		return "", err
	}
	return b.subtitleURLForSession(s, ps, index, format)
}

// SubtitleURLs authorizes a batch of subtitle stream URLs for one session with
// a single viewer and policy check. Tracks that cannot be delivered are left
// empty in the returned slice.
func (b *Broker) SubtitleURLs(ctx context.Context, a frontend.SessionAccess, id string, reqs []frontend.SubtitleURLRequest) ([]string, error) {
	if len(reqs) == 0 {
		return nil, nil
	}
	s, ps, err := b.subtitleSession(ctx, a, id)
	if err != nil {
		return nil, err
	}
	out := make([]string, len(reqs))
	for i, req := range reqs {
		if url, e := b.subtitleURLForSession(s, ps, req.Index, req.Format); e == nil {
			out[i] = url
		}
	}
	return out, nil
}

func (b *Broker) subtitleSession(ctx context.Context, a frontend.SessionAccess, id string) (*brokerSession, *core.PlaySession, error) {
	s, viewer, err := b.access(ctx, a, id)
	if err != nil {
		return nil, nil, err
	}
	if viewer.ID != s.public.ViewerID {
		viewer, err = b.deps.ActiveViewer(ctx, s.public.ViewerID)
	}
	if err != nil || !b.currentMediaPolicy(ctx, viewer, s) {
		return nil, nil, core.ErrUnauthorized
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil {
		return nil, nil, core.ErrNotFound
	}
	return s, ps, nil
}

func (b *Broker) subtitleURLForSession(s *brokerSession, ps *core.PlaySession, index int, format string) (string, error) {
	format = strings.ToLower(format)
	if index < 0 || (!subtitleFormat(format) && format != "hls" && format != "pgs" && format != "vobsub") {
		return "", core.ErrNotAvailable
	}
	if format == "hls" {
		// "hls" asks for the track's rendition in the session's HLS stream.
		if url, ok := b.hlsTextRenditionURL(s, ps.Info, index); ok {
			return url, nil
		}
		return "", core.ErrNotAvailable
	}
	st, ok := subtitleStream(ps.Info, index)
	if format == "pgs" || format == "vobsub" {
		if ok && b.offersImageSubtitle(s, st, ps.Info.Container, format) {
			if url := imageSubtitleURL(s, ps, st, format); url != "" {
				return url, nil
			}
		}
		return "", core.ErrNotAvailable
	}
	if !ok || transcode.IsImageSubtitle(st.Codec) {
		return "", core.ErrNotAvailable
	}
	if st.External && (!strings.HasPrefix(st.ExternalURL, "ether-subtitle:") || b.deps.OpenSubtitle == nil) {
		return "", core.ErrNotAvailable
	}
	if !st.External && b.deps.ExtractSubtitle == nil && !b.progressiveSubtitle(s, ps.Info, st) {
		return "", core.ErrNotAvailable
	}
	url := fmt.Sprintf("/sessions/media/%s/%s/subtitles/%d.%s", s.public.ID, s.grant, index, format)
	if mediaBrowserEmbeddedSubtitle(s, st) {
		// Native clients load an ordinary, complete subtitle file. Only
		// Ether's Web adapter declares support for the live cue stream.
		url += "?ether_full=1"
		if (format == "vtt" || format == "js") && b.progressiveSubtitle(s, ps.Info, st) {
			if hs, ok := b.transcodeSession(s.public.ID); ok {
				if _, ok := hs.(playbackTextSubtitles); ok {
					url += "&ether_stream=1&from_ms=0"
				}
			}
		}
	} else if b.progressiveSubtitle(s, ps.Info, st) {
		for _, p := range s.caps.Profiles.Subtitles {
			if p.Format == "ether-vtt-window" {
				return url + "?ether_window=1&from_ms=0", nil
			}
		}
		url += "?ether_stream=1"
	}
	return url, nil
}

func mediaBrowserEmbeddedSubtitle(s *brokerSession, stream core.StreamInfo) bool {
	return (s.public.Protocol == "jellyfin" || s.public.Protocol == "emby") &&
		!stream.External && transcode.IsTextSubtitle(stream.Codec)
}

// subtitleFormat includes Jellyfin web's JSON renderer and ASS renderer.
func subtitleFormat(format string) bool {
	switch format {
	case "vtt", "srt", "js", "ass":
		return true
	}
	return false
}

// subtitleContext names the session's source for the extraction cache and
// hands the extractor the source itself, so an indexed track is read line by
// line instead of FFmpeg reading the whole release.
func (b *Broker) subtitleContext(ctx context.Context, playID string) context.Context {
	if keyer, ok := b.deps.Playback.(interface{ SourceKey(string) string }); ok {
		ctx = transcode.WithSubtitleSource(ctx, keyer.SourceKey(playID))
	}
	if reader, ok := b.deps.Playback.(interface {
		SourceReader(string) (io.ReaderAt, int64, func(), bool)
	}); ok {
		ctx = transcode.WithSubtitleReader(ctx, func() (io.ReaderAt, int64, func(), bool) { return reader.SourceReader(playID) })
	}
	return ctx
}

func (b *Broker) subtitleExtractionInput(ctx context.Context, s *brokerSession, ps *core.PlaySession, stream core.StreamInfo) (context.Context, string) {
	if source, ok := b.deps.Playback.(interface {
		SubtitleInput(string, string) (string, string, context.Context, func() (io.ReaderAt, int64, func(), bool))
	}); ok && mediaBrowserEmbeddedSubtitle(s, stream) {
		key, input, lifetime, open := source.SubtitleInput(s.playID, core.SourceRevision(ps))
		if input == "" {
			return ctx, ""
		}
		ctx = core.WithSubtitleRead(ctx)
		ctx = transcode.WithSubtitleSource(ctx, key)
		ctx = transcode.WithSubtitleReader(ctx, open)
		ctx = transcode.WithSubtitleLifetime(ctx, lifetime)
		return ctx, input + "?subtitle=1"
	}
	return b.subtitleContext(ctx, s.playID), b.deps.Playback.InputURL(s.playID)
}

func subtitleStream(info core.MediaInfo, index int) (core.StreamInfo, bool) {
	for _, s := range info.Streams {
		if s.Type == "subtitle" && s.Index == index {
			return s, true
		}
	}
	return core.StreamInfo{}, false
}
func (b *Broker) serveSubtitle(w http.ResponseWriter, r *http.Request, s *brokerSession, name string) {
	number, format, ok := strings.Cut(name, ".")
	if !ok || (!subtitleFormat(format) && format != "pgs" && format != "vobsub") {
		http.NotFound(w, r)
		return
	}
	index, err := strconv.Atoi(number)
	if err != nil || index < 0 {
		http.NotFound(w, r)
		return
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil {
		http.NotFound(w, r)
		return
	}
	stream, ok := subtitleStream(ps.Info, index)
	if format == "pgs" || format == "vobsub" {
		if ok && b.offersImageSubtitle(s, stream, ps.Info.Container, format) {
			b.serveImageSubtitle(w, r, s, ps, stream, format)
		} else {
			http.NotFound(w, r)
		}
		return
	}
	if !ok || transcode.IsImageSubtitle(stream.Codec) {
		http.NotFound(w, r)
		return
	}
	if r.URL.Query().Get("ether_window") == "1" && format == "vtt" {
		if b.progressiveSubtitle(s, ps.Info, stream) {
			// A window is a growing view of the live cue tee.
			w.Header().Set("X-Ether-Subtitle-Complete", "0")
			b.serveSubtitleWindow(w, r, s, stream)
			return
		}
		// Cached and sidecar tracks answer a window request with the whole
		// track, so the client can stop polling.
		w.Header().Set("X-Ether-Subtitle-Complete", "1")
	}
	if r.URL.Query().Get("ether_stream") == "1" && (format == "js" || format == "vtt") && b.progressiveSubtitle(s, ps.Info, stream) {
		b.serveProgressiveSubtitle(w, r, s, stream)
		return
	}
	// Embedded extraction can read across a large remote file. Bound the
	// player-blocking request independently of offline extraction. Remote
	// (debrid) sources routinely need longer than a few seconds to seek to
	// and read the subtitle stream, so the bound stays generous; a track
	// that still cannot extract in time answers 404 as before.
	started := time.Now()
	// The waiter stays on the request context (a disconnect leaves here);
	// the cache's producer job runs detached and bounded, so the extracted
	// track is still cached for the next caller.
	ctx := r.Context()
	prepared := stream.External && core.IsPreparedSourceTrack(stream.ExternalURL)
	if prepared {
		// Empty responses can become usable after the authorized fetch finishes.
		w.Header().Set("Cache-Control", "no-store")
	} else if r.URL.Query().Get("ether_full") != "1" || !mediaBrowserEmbeddedSubtitle(s, stream) {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 240*time.Second)
		defer cancel()
	}
	unavailable := func() {
		if b.deps.Logger != nil {
			b.deps.Logger.Debug("subtitle unavailable", "session", s.playID, "stream", index,
				"external", stream.External, "elapsed_ms", time.Since(started).Milliseconds(), "context_error", ctx.Err())
		}
		w.Header().Set("Cache-Control", "no-store")
		http.NotFound(w, r)
	}
	// Authored ASS must retain its styles and positioning, using the same
	// scoped source reader as the subtitle artifact API.
	if format == "ass" && !stream.External && subtitles.IsASSCodec(stream.Codec) {
		read := func(ctx context.Context) ([]byte, error) {
			return b.readEmbeddedAuthoredASS(ctx, s, ps, stream)
		}
		var raw []byte
		var err error
		if cache, ok := b.deps.Transcoder.(interface {
			ExtractAuthoredSubtitle(context.Context, int, string, func(context.Context) ([]byte, error)) ([]byte, error)
		}); ok && mediaBrowserEmbeddedSubtitle(s, stream) {
			extractCtx, input := b.subtitleExtractionInput(ctx, s, ps, stream)
			if input == "" {
				unavailable()
				return
			}
			raw, err = cache.ExtractAuthoredSubtitle(extractCtx, stream.Index, stream.Codec, read)
		} else {
			raw, err = read(ctx)
		}
		if err != nil {
			unavailable()
			return
		}
		if ms, ok := syncMS(r); ok {
			raw = subtitles.ShiftASS(raw, time.Duration(ms)*time.Millisecond)
		}
		writeSubtitle(w, r, raw, "text/x-ssa; charset=utf-8")
		return
	}
	sourceFormat := format
	if format == "js" || format == "ass" {
		sourceFormat = "vtt"
	}
	const maxSubtitle = 32 << 20
	var raw []byte
	if stream.External {
		if r.Method == http.MethodHead && prepared {
			w.WriteHeader(http.StatusOK)
			return
		}
		if b.deps.OpenSubtitle == nil || !strings.HasPrefix(stream.ExternalURL, "ether-subtitle:") {
			http.NotFound(w, r)
			return
		}
		reader, actual, err := b.openSubtitle(ctx, s, stream.ExternalURL, sourceFormat)
		if err != nil {
			unavailable()
			return
		}
		defer reader.Close()
		raw, err = io.ReadAll(io.LimitReader(reader, maxSubtitle+1))
		if err != nil || len(raw) > maxSubtitle || actual != sourceFormat {
			unavailable()
			return
		}
	} else {
		if b.deps.ExtractSubtitle == nil {
			http.NotFound(w, r)
			return
		}
		var buf limitedBuffer
		buf.limit = maxSubtitle
		extractCtx, input := b.subtitleExtractionInput(ctx, s, ps, stream)
		if input == "" {
			unavailable()
			return
		}
		if err := b.deps.ExtractSubtitle(extractCtx, input, index, stream.Codec, &buf); err != nil {
			unavailable()
			return
		}
		raw = buf.Bytes()
		if format == "srt" {
			cues, err := subtitles.ParseCues(string(raw))
			if err != nil {
				unavailable()
				return
			}
			raw = []byte(subtitles.RenderSRT(cues))
		}
	}
	contentType := "text/vtt; charset=utf-8"
	switch format {
	case "vtt":
		if len(raw) == 0 {
			raw = []byte("WEBVTT\n\n")
		}
		raw = b.presentSubtitle(r, bytes.ToValidUTF8(raw, []byte("\uFFFD")), sourceFormat)
	case "srt":
		raw = b.presentSubtitle(r, raw, sourceFormat)
		contentType = "application/x-subrip; charset=utf-8"
	case "js", "ass":
		cues, err := subtitles.ParseCues(string(raw))
		if err != nil {
			unavailable()
			return
		}
		if offset := subtitleOffset(r); offset != 0 {
			cues = (subtitles.Timeline{Offset: offset, Rate: 1}).Cues(cues)
		}
		if format == "js" {
			raw, err = jellyfinSubtitleJSON(cues)
			contentType = "application/json; charset=utf-8"
		} else {
			raw = []byte(subtitles.RenderASS(cues))
			contentType = "text/x-ssa; charset=utf-8"
		}
		if err != nil {
			unavailable()
			return
		}
	}
	writeSubtitle(w, r, raw, contentType)
}

// Jellyfin web fetchSubtitles parses JSON, then renders TrackEvents on the
// title clock (10,000,000 ticks per second). Its text renderer expands \N.
func jellyfinSubtitleJSON(cues []subtitles.Cue) ([]byte, error) {
	type event struct {
		Id                 string
		Text               string
		StartPositionTicks int64
		EndPositionTicks   int64
	}
	events := make([]event, 0, len(cues))
	for n, cue := range cues {
		events = append(events, event{
			Id:                 strconv.Itoa(n + 1),
			Text:               strings.ReplaceAll(strings.ReplaceAll(cue.Text, "\r", ""), "\n", `\N`),
			StartPositionTicks: cue.Start.Nanoseconds() / 100,
			EndPositionTicks:   cue.End.Nanoseconds() / 100,
		})
	}
	return json.Marshal(struct{ TrackEvents []event }{TrackEvents: events})
}

func writeSubtitle(w http.ResponseWriter, r *http.Request, raw []byte, contentType string) {
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	if r.Method != http.MethodHead {
		_, _ = w.Write(raw)
	}
}

func (b *Broker) presentSubtitle(r *http.Request, raw []byte, format string) []byte {
	offset := subtitleOffset(r)
	if offset == 0 {
		return raw
	}
	cues, err := subtitles.ParseCues(string(raw))
	if err != nil {
		return raw
	}
	shifted := (subtitles.Timeline{Offset: offset, Rate: 1}).Cues(cues)
	if format == "srt" {
		return []byte(subtitles.RenderSRT(shifted))
	}
	return []byte(subtitles.RenderVTT(shifted))
}

func subtitleOffset(r *http.Request) time.Duration {
	ms, _ := syncMS(r)
	return time.Duration(ms) * time.Millisecond
}

func syncMS(r *http.Request) (int, bool) {
	raw := r.URL.Query().Get("sync_ms")
	if raw == "" {
		return 0, false
	}
	value, err := strconv.Atoi(raw)
	if err != nil || value < -10000 || value > 10000 || value == 0 {
		return 0, false
	}
	return value, true
}

func (b *Broker) playSource(s *brokerSession) string {
	if b.deps.Playback == nil || s == nil {
		return ""
	}
	if keyer, ok := b.deps.Playback.(interface{ SourceKey(string) string }); ok {
		if k := keyer.SourceKey(s.playID); k != "" {
			return k
		}
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if ok && ps != nil && ps.Resolution != nil && ps.Resolution.Release.ID != "" {
		return ps.Resolution.Release.ID
	}
	if s.playID != "" {
		return s.playID
	}
	return ""
}

func (b *Broker) openSubtitle(ctx context.Context, s *brokerSession, id, format string) (io.ReadCloser, string, error) {
	if core.IsPreparedSourceTrack(id) {
		ps, ok := b.deps.Playback.Session(s.playID)
		if !ok || ps == nil || ps.UserID != s.public.ViewerID || ps.Key != s.public.Item || b.deps.OpenPreparedSubtitle == nil {
			return nil, "", core.ErrNotFound
		}
		return b.deps.OpenPreparedSubtitle(ctx, ps, id, format)
	}
	source := b.playSource(s)
	if id != "" && id == s.startupSubtitleID && b.deps.OpenStartupSubtitle != nil {
		return b.deps.OpenStartupSubtitle(id, format, source)
	}
	if b.deps.OpenSubtitleFrom != nil && source != "" {
		return b.deps.OpenSubtitleFrom(id, format, source)
	}
	if b.deps.OpenSubtitle == nil {
		return nil, "", core.ErrNotFound
	}
	return b.deps.OpenSubtitle(id, format)
}

type limitedBuffer struct {
	bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.Len()+len(p) > b.limit {
		return 0, fmt.Errorf("subtitle exceeds limit")
	}
	return b.Buffer.Write(p)
}

// prewarmSubtitles extracts a session's embedded text tracks in the
// background so a later subtitle selection hits the cache instead of
// paying remote extraction latency at press time. Sequential per track:
// indexed reads are cheap when the source edge cooperates, and the
// FFmpeg fallback reads the whole file, so parallel tracks would only
// contend for the same source.
func (b *Broker) prewarmSubtitles(s *brokerSession, ps *core.PlaySession) {
	if b.deps.ExtractSubtitle == nil || ps == nil {
		return
	}
	var tracks []core.StreamInfo
	for _, st := range ps.Info.Streams {
		if st.Type == "subtitle" && !st.External && transcode.IsTextSubtitle(st.Codec) {
			tracks = append(tracks, st)
		}
	}
	if len(tracks) == 0 {
		return
	}
	if len(tracks) > prewarmMaxTracks {
		tracks = tracks[:prewarmMaxTracks]
	}
	// Capture the source identity and input together, before scheduling:
	// a later version switch rewrites s.playID under lock, and warming must
	// never pair old track metadata with a replacement source.
	playID := s.playID
	input := b.deps.Playback.InputURL(playID)
	baseCtx := b.subtitleContext(context.Background(), playID)
	go func() {
		// One shared budget for the whole speculative pass, a small track
		// cap, and a stop between tracks when the broker closes. Warming is
		// sequential: the FFmpeg fallback reads the whole file per track.
		deadline := time.Now().Add(10 * time.Minute)
		for _, st := range tracks {
			if b.isClosed() {
				return
			}
			remaining := time.Until(deadline)
			if remaining <= 0 {
				return
			}
			timeout := min(240*time.Second, remaining)
			ctx, cancel := context.WithTimeout(baseCtx, timeout)
			var buf limitedBuffer
			buf.limit = 32 << 20
			_ = b.deps.ExtractSubtitle(ctx, input, st.Index, st.Codec, &buf)
			cancel()
		}
	}()
}

// prewarmMaxTracks bounds speculative subtitle warming per session.
const prewarmMaxTracks = 4
