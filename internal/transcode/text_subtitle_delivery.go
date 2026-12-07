package transcode

import (
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/subtitles"
)

// HasTextSubtitle reports tracks attached to this playback's source read.
func (s *Session) HasTextSubtitle(index int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.textSubtitleSource == "" {
		return false
	}
	for _, track := range s.textSubtitleStreams {
		if track == index {
			return true
		}
	}
	return false
}

// ServeTextSubtitlePlaylist follows the video plan, including its ramp and
// discontinuities. Each subtitle fragment is fetched independently, so native
// HLS clients never wait for a complete sidecar or retain an incomplete one.
func (s *Session) ServeTextSubtitlePlaylist(w http.ResponseWriter, r *http.Request, index int) {
	if !s.HasTextSubtitle(index) {
		http.NotFound(w, r)
		return
	}
	if s.measuredMKV {
		if err := s.awaitLiveTarget(r.Context(), 0); err != nil {
			http.Error(w, "subtitle timeline unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	s.mu.Lock()
	lines := strings.Split(string(s.renderPlaylistLocked(0)), "\n")
	s.mu.Unlock()
	var body strings.Builder
	for _, line := range lines {
		if strings.HasPrefix(line, "#EXT-X-MAP:") || line == "#EXT-X-INDEPENDENT-SEGMENTS" {
			continue
		}
		if line != "" && line[0] != '#' {
			n, ok := ParseSegmentName(line)
			if !ok {
				http.Error(w, "subtitle timeline unavailable", 503)
				return
			}
			line = fmt.Sprintf("%05d.vtt", n)
		}
		body.WriteString(line + "\n")
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(body.String()))
	}
}

// demandSubtitleLocked records that a client waits for subtitle segment n and
// lets the encoder reach it: a paused run resumes, and a run the throttle
// stopped restarts where it stopped (never at n, which would seek the video
// away from the player). The demand steers only the video rendition the
// player last requested (wantTrack). A request behind the playhead, past
// subtitleLeadLimit, or for media another rendition is about to produce
// waits as before; the video requests that follow move the encoder there.
func (s *Session) demandSubtitleLocked(n int) {
	if s.closed || s.liveInput || s.m == nil || s.m.opts.maxAhead <= 0 || s.segDur <= 0 || s.wantTrack < 0 || s.wantTrack >= len(s.done) {
		return
	}
	limit := s.subtitleLeadLimit()
	if n <= s.lastReq || n > s.lastReq+limit {
		return
	}
	if r := s.cur; r != nil && !r.finished && !r.stopped && (r.track != s.wantTrack || n < r.startSeg) {
		return
	}
	want := s.subtitleWant
	valid := !s.subtitleWantAt.IsZero() && time.Since(s.subtitleWantAt) <= subtitleDemandTTL && s.subtitleTrack == s.wantTrack && want > s.lastReq && want <= s.lastReq+limit
	if !valid || n > want {
		s.subtitleWant = n
	}
	s.subtitleTrack = s.wantTrack
	s.subtitleWantAt = time.Now()
	if s.pendingStart || s.headerRecovering || s.liveRecovering {
		return
	}
	s.throttleLocked()
}

// ServeTextSubtitleSegment waits for the matching video window. A subtitle
// request never seeks the encoder: only video requests move playback. It
// does keep the encoder going toward its window (demandSubtitleLocked).
// Native HLS players buffer subtitles ahead of video, and AVPlayer stalls
// playback when a subtitle fragment is not answered within about four
// seconds, even one far past the video it has buffered.
func (s *Session) ServeTextSubtitleSegment(w http.ResponseWriter, r *http.Request, index, n int) {
	if !s.HasTextSubtitle(index) || n < 0 {
		http.NotFound(w, r)
		return
	}
	timer := time.NewTimer(s.m.opts.segmentTimeout)
	defer timer.Stop()
	tick := time.NewTicker(100 * time.Millisecond)
	defer tick.Stop()
	var from, to time.Duration
	for {
		s.mu.Lock()
		if s.closed || (s.total > 0 && n >= s.total) {
			s.mu.Unlock()
			http.NotFound(w, r)
			return
		}
		from, to = s.segStart(n), s.segStart(n+1)
		ready := false
		for _, track := range s.done {
			if track[n] {
				ready = true
				break
			}
		}
		if !ready {
			s.demandSubtitleLocked(n)
		}
		s.mu.Unlock()
		if ready {
			break
		}
		select {
		case <-r.Context().Done():
			return
		case <-timer.C:
			http.Error(w, "subtitle window unavailable", 503)
			return
		case <-tick.C:
		}
	}
	cues, err := s.TextSubtitleCues(index, from, to)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	sort.SliceStable(cues, func(i, j int) bool { return cues[i].Start < cues[j].Start })
	// fMP4 timestamps and subtitle cues use the title clock. TS's child muxer
	// adds 1.4 seconds to that clock (the usual HLS transport offset).
	s.mu.Lock()
	offset := int64(0)
	if s.container == ContainerMPEGTS {
		offset = 126000
	}
	ass := false
	if track := findStream(s.info, index, "subtitle"); track != nil {
		ass = assCodec(track.Codec)
	}
	s.mu.Unlock()
	if ass {
		cues = mergeRepeatedCues(cues)
	}
	body := subtitles.RenderVTT(cues)
	body = strings.Replace(body, "WEBVTT\n", "WEBVTT\nX-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:"+strconv.FormatInt(offset, 10)+"\n", 1)
	w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(body))
	}
}

func assCodec(codec string) bool {
	return codec == "ass" || codec == "ssa"
}

// mergeRepeatedCues joins cues with the same text that overlap or touch.
// ASS karaoke and typesetting repeat one line as many timed events (one per
// syllable or animation step); without their styling, WebVTT would stack the
// same words several times. Only ASS and SSA tracks are merged: in SubRip or
// WebVTT a repeated line is the author's. Cues must be sorted by start.
func mergeRepeatedCues(cues []subtitles.Cue) []subtitles.Cue {
	out := make([]subtitles.Cue, 0, len(cues))
	last := make(map[string]int, len(cues))
	for _, cue := range cues {
		if i, ok := last[cue.Text]; ok && cue.Start <= out[i].End {
			out[i].End = max(out[i].End, cue.End)
			continue
		}
		last[cue.Text] = len(out)
		out = append(out, cue)
	}
	return out
}
