package transcode

import (
	"os"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// openingNote records how a session's HLS opening was planned, for the one
// "first segment sent" line.
type openingNote struct {
	plan      string // which opening the segment plan uses
	shortened bool   // the shortened copy opening applied
	skipped   string // the first condition that kept the shortened copy opening off
}

// Opening plans, as logged.
const (
	openingSteady        = "steady"
	openingRemux         = "short remux segments"
	openingRamp          = "fast-start ramp"
	openingOneClockRamp  = "fast-start ramp on one encoder run"
	openingContinuous    = "continuous opening"
	openingShortenedCopy = "shortened copy opening"
)

// shortCopyOpeningSkipped names the first unmet condition of the shortened
// copy opening (manager.go, shortenOpening), or "" when all hold. The
// shortened opening only exists for clients that hold their first media
// response for several leading segments (Plex for Roku): a player that
// starts on the first short segment would need the next, longer one sooner
// than a copy produced at little above real time can finish it.
func shortCopyOpeningSkipped(req core.HLSRequest, d core.Decision, fastStart bool, offset, span time.Duration) string {
	switch {
	case !d.VideoCopy:
		return "video is encoded"
	case req.StartupSegments <= 1:
		return "client starts on the first segment"
	case req.StartupSegments > replayOpeningCount:
		return "startup lead too long"
	case d.Container != ContainerMPEGTS:
		return "container " + d.Container
	case fastStart:
		return "encoded TS fast-start ramp"
	case req.AdaptiveHLS:
		return "adaptive HLS"
	case req.Resume != nil:
		return "authored-timeline resume"
	case req.SegmentDuration > 0:
		return "client segment duration"
	case req.FirstSegmentAt != 0 || offset != 0:
		return "starts mid-title"
	case span <= 0:
		return "unknown duration"
	case req.LiveInput || req.ArchiveInput:
		return "live or archive input"
	}
	return ""
}

// noteStartupManifestLocked records when the first media playlist or MPD
// is ready to write. The request may have arrived before the encoder.
func (s *Session) noteStartupManifestLocked(kind string, started time.Time, n int) {
	if s.log == nil || s.firstManifestLogged {
		return
	}
	s.firstManifestLogged = true
	s.log.Info("startup manifest ready", "kind", kind, "bytes", n,
		"request_ms", time.Since(started).Milliseconds(), "session_ms", time.Since(s.created).Milliseconds())
}

func (s *Session) noteStartupRequestLocked(kind string, track, segment int, logged *bool) {
	if s.log == nil || *logged {
		return
	}
	*logged = true
	s.log.Info("startup media request", "kind", kind, "track", track, "segment", segment,
		"session_ms", time.Since(s.created).Milliseconds())
}

// noteFirstFragmentLocked records the published file's last write time and
// the time publication made it available to clients. Aliases do not count.
func (s *Session) noteFirstFragmentLocked(r *run, track, segment int, path string) {
	if s.log == nil || !r.firstFragmentAt.IsZero() {
		return
	}
	r.firstFragmentAt = time.Now()
	r.firstFragmentTrack, r.firstFragmentSegment = track, segment
	if segment == r.startSeg && r.openingSpeedKey.source != "" && r.openingSpeedKey.source == s.openingSource {
		key, elapsed := r.openingSpeedKey, r.firstFragmentAt.Sub(r.requested)
		s.m.openingSpeeds.record(key, r.firstFragmentAt, elapsed)
		s.log.Debug("HDR burn-in opening speed recorded", "width", key.width, "height", key.height,
			"encoder", key.encoder, "cached_input", key.buffered, "sample_ms", elapsed.Milliseconds())
	}
	attrs := []any{"run", r.seq, "track", track, "segment", segment,
		"run_ms", r.firstFragmentAt.Sub(r.started).Milliseconds(), "session_ms", r.firstFragmentAt.Sub(s.created).Milliseconds()}
	if file, err := os.Stat(path); err == nil {
		attrs = append(attrs, "last_write_at", file.ModTime(), "bytes", file.Size())
	}
	s.log.Info("first fragment published", attrs...)
}

// firstSegmentTiming is the startup summary of one session, taken under s.mu
// when its first media segment is ready and logged once it was sent.
type firstSegmentTiming struct {
	attrs []any
	ready time.Time
}

func (s *Session) firstSegmentTimingLocked(t, n int, waited time.Duration) *firstSegmentTiming {
	if s.firstSentLogged {
		return nil
	}
	now := time.Now()
	hw := false
	decision := s.decision
	if s.cur != nil {
		hw = s.cur.hw
		if s.cur.track == t || s.isDASH() && t == s.audioTrackLocked() {
			decision = s.cur.spec.Decision
		}
	}
	attrs := []any{"segment", n, "track", t,
		"sinceSessionStartMs", now.Sub(s.created).Milliseconds(),
		"waitedMs", waited.Milliseconds(),
		"kind", decision.Kind, "videoCopy", decision.VideoCopy, "hw", hw, "container", s.container,
		"ffmpegStarts", s.runSeq,
		"opening", s.openingNote.plan, "shortenedOpening", s.openingNote.shortened}
	if s.openingNote.skipped != "" {
		attrs = append(attrs, "shortenedOpeningSkipped", s.openingNote.skipped)
	}
	if !s.firstFFmpegAt.IsZero() {
		attrs = append(attrs, "sessionToFFmpegMs", s.firstFFmpegAt.Sub(s.created).Milliseconds())
	}
	if r := s.cur; r != nil && !r.firstFragmentAt.IsZero() && r.firstFragmentTrack == t && r.firstFragmentSegment == n {
		attrs = append(attrs,
			"runToFragmentMs", r.firstFragmentAt.Sub(r.started).Milliseconds(),
			"fragmentToRequestMs", max(now.Add(-waited).Sub(r.firstFragmentAt), 0).Milliseconds())
	}
	if !s.playbackStartedAt.IsZero() {
		attrs = append(attrs, "sincePlaybackStartMs", now.Sub(s.playbackStartedAt).Milliseconds())
	}
	return &firstSegmentTiming{attrs: attrs, ready: now}
}

// logFirstSegmentSent writes the summary once, after the segment was sent.
func (s *Session) logFirstSegmentSent(timing *firstSegmentTiming) {
	if timing == nil {
		return
	}
	s.mu.Lock()
	if s.firstSentLogged {
		s.mu.Unlock()
		return
	}
	s.firstSentLogged = true
	s.mu.Unlock()
	s.log.Info("first segment sent", append(timing.attrs, "transfer_ms", time.Since(timing.ready).Milliseconds())...)
}
