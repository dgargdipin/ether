package playback

import (
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

var _ frontend.PlaybackStartOffsetRecorder = (*Manager)(nil)

// Viewer-experience accounting: how long a play took to show a picture and
// how often it stalled afterwards. It runs only where client timelines are
// already handled and costs a few comparisons per report.
const (
	// stallMinimum is the shortest inferred stall counted for clients that
	// report positions but no buffering state.
	stallMinimum = 3 * time.Second
	// stallSeekSlack tolerates position jitter before an interval reads
	// as a seek rather than playback.
	stallSeekSlack = 2 * time.Second
	// Jellyfin can echo a small position correction while the decoder opens.
	startupPositionAdvance = 250 * time.Millisecond
	// stallMaxInterval bounds the report gap an inferred stall may span; a
	// longer silence is a missing client, not buffering.
	stallMaxInterval = 2 * time.Minute
	// bufferingCap bounds one explicit buffering spell so a client that
	// vanished mid-buffer cannot add hours.
	bufferingCap = 10 * time.Minute
	// loadAdvance and loadWindow bound the first load at a new position:
	// buffering reported this close to where playback started or jumped,
	// and this soon after it, is that load rather than a stall.
	loadAdvance = time.Second
	loadWindow  = 10 * time.Second
	// startLoadMax is how long a start's load may run before it counts as a
	// stall anyway, so a stuck start is still noticed.
	startLoadMax = 10 * time.Second
)

type experienceState struct {
	requestedAt time.Time // earliest play request; zero for a prepared-only source
	// newPlayAt is when the viewer pressed Play again on this session after
	// an attempt that ended before its first picture (paused, stopped, gave
	// up). Requests before it belong to that attempt, not to this one.
	newPlayAt   time.Time
	reported    bool      // a client timeline arrived
	clientStart time.Time // Jellyfin start can arrive before media delivery
	pictureAt   time.Time
	pausedAt    time.Time
	pausedOpen  bool
	startPaused time.Duration
	failure     string

	plexStartOffset    time.Duration
	plexStartOffsetSet bool
	plexStartUncertain bool
	plexWaitingAt      time.Time
	plexWaitingPos     time.Duration

	startupStillSince time.Time
	startupLastReport time.Time
	startupPosition   time.Duration
	startupAdvanced   bool
	startupStalled    bool

	// First report, the baseline for clients that only report positions.
	baseAt  time.Time
	basePos time.Duration

	// Explicit buffering (Plex timelines). A spell that began with a
	// position jump is a seek, not a stall; one that began before playback
	// left its first position is still the start.
	bufferingSince time.Time
	bufferingPos   time.Duration
	bufferingSeek  bool
	bufferingStart bool
	// Where a Plex player last started or jumped to, until it plays on from
	// there. Some report "playing" at the new position before they load it.
	loadAt    time.Time
	loadPos   time.Duration
	loadStart bool
	// earlyPlaying marks Plex players, whose first "playing" can precede
	// the picture.
	earlyPlaying bool
	lastPause    bool // lastAt was a paused report: the playhead stood still
	// Inferred stalls (Jellyfin, Emby, Silo).
	lastAt  time.Time
	lastPos time.Duration
	stalled bool

	events   int
	buffered time.Duration
}

// noteRequest records a play request of the current attempt; the earliest
// one wins.
func (e *experienceState) noteRequest(at time.Time) {
	if !at.IsZero() && !at.Before(e.newPlayAt) && (e.requestedAt.IsZero() || at.Before(e.requestedAt)) {
		e.requestedAt = at
	}
}

// newPlay starts a fresh attempt when the viewer presses Play again on a
// session whose earlier attempt never showed a picture. The time that
// attempt waited (and any pause or silence after it) is not this Play's
// start time. Once a picture was shown the start is already measured.
func (e *experienceState) newPlay(at time.Time) {
	if at.IsZero() || !e.pictureAt.IsZero() || (e.requestedAt.IsZero() && !e.reported) {
		return
	}
	*e = experienceState{newPlayAt: at, earlyPlaying: e.earlyPlaying}
	e.noteRequest(at)
}

// closeStartPause ends a pause reported before the first picture; the
// paused time is the viewer's, not part of the start.
func (e *experienceState) closeStartPause(at time.Time) {
	if !e.pausedAt.IsZero() {
		e.startPaused += max(0, at.Sub(e.pausedAt))
		e.pausedAt = time.Time{}
	}
}

// observe accounts one client timeline report.
func (e *experienceState) observe(now time.Time, explicit bool, pos time.Duration, state string) {
	e.reported = true
	if e.pictureAt.IsZero() {
		e.observeStart(now, explicit, pos, state)
		if !e.pictureAt.IsZero() {
			e.observeStartupStill(now, pos, state)
		}
		return
	}
	e.observeStartupStill(now, pos, state)
	if explicit {
		if !e.bufferingSince.IsZero() && state != "buffering" {
			e.endBuffering(now, state)
		}
		if state == "buffering" {
			e.observeBuffering(now, pos)
		}
		if state == "playing" || state == "paused" {
			if e.jumped(now, pos) {
				e.loadAt, e.loadPos, e.loadStart = now, pos, false
			} else if !e.loading(now, pos) {
				e.loadAt = time.Time{}
			}
			e.lastAt, e.lastPos, e.lastPause = now, pos, state == "paused"
		}
		return
	}
	if state != "playing" {
		e.lastAt, e.stalled = time.Time{}, false
		return
	}
	if e.lastAt.IsZero() {
		e.lastAt, e.lastPos = now, pos
		return
	}
	dt, dp := now.Sub(e.lastAt), pos-e.lastPos
	e.lastAt, e.lastPos = now, pos
	if dt <= 0 || dt > stallMaxInterval || dp < -time.Second || dp > dt+stallSeekSlack {
		// A seek, a clock step or a silent client: not evidence of a stall.
		e.stalled = false
		return
	}
	stall := dt - max(0, dp)
	if stall >= stallMinimum {
		e.buffered += stall
		if !e.stalled {
			e.events++
		}
	}
	e.stalled = stall >= stallMinimum && dp < time.Second
}

// jumped reports whether a Plex position left the playback line since the
// last playing or paused report.
func (e *experienceState) jumped(now time.Time, pos time.Duration) bool {
	if e.lastAt.IsZero() {
		return false
	}
	var elapsed time.Duration
	if !e.lastPause {
		elapsed = now.Sub(e.lastAt)
	}
	return pos < e.lastPos-time.Second || pos-e.lastPos > elapsed+stallSeekSlack
}

// loading reports whether playback has yet to move on from the position it
// last started at or jumped to.
func (e *experienceState) loading(now time.Time, pos time.Duration) bool {
	return !e.loadAt.IsZero() && now.Sub(e.loadAt) <= loadWindow && (pos-e.loadPos).Abs() < loadAdvance
}

// observeBuffering opens a buffering spell, or notes a seek during one.
// Players rebuffer after every seek or scrub. The seek shows as a jump on
// the buffering report itself, on the playing or paused report just before
// it, or on a later buffering report.
func (e *experienceState) observeBuffering(now time.Time, pos time.Duration) {
	if e.bufferingSince.IsZero() {
		jumped, loading := e.jumped(now, pos), e.loading(now, pos)
		e.bufferingSince, e.bufferingPos = now, pos
		e.bufferingSeek = jumped || (loading && !e.loadStart)
		e.bufferingStart = !e.bufferingSeek && loading
		return
	}
	if pos >= e.bufferingPos-time.Second && pos-e.bufferingPos <= stallSeekSlack {
		return
	}
	// The viewer skipped while the player was loading. A wait that was
	// already a stall stays one; the new position's load is the seek's.
	if d, ok := e.explicitStall(now); ok {
		e.events++
		e.buffered += d
	}
	e.bufferingSince, e.bufferingPos = now, pos
	e.bufferingSeek, e.bufferingStart = true, false
}

// endBuffering closes the open buffering spell. A start's load belongs to
// the start time once playback follows; a viewer who stopped during it
// waited through a stall.
func (e *experienceState) endBuffering(now time.Time, state string) {
	d, stalled := e.explicitStall(now)
	if e.bufferingStart && !stalled {
		switch state {
		case "playing":
			if e.failure == "" {
				e.pictureAt = now
			}
		case "stopped":
			d = max(0, now.Sub(e.bufferingSince))
			stalled = d >= stallMinimum
		}
	}
	if stalled {
		e.events++
		e.buffered += d
	}
	if (e.bufferingSeek || e.bufferingStart) && state == "playing" {
		// That load is done: buffering here again is a stall.
		e.loadAt = time.Time{}
		e.lastAt, e.lastPos, e.lastPause = now, e.bufferingPos, false
	}
	e.bufferingSince, e.bufferingSeek, e.bufferingStart = time.Time{}, false, false
}

// A first picture followed by silence is not a stall. Require playing reports
// spanning the minimum duration while the initial playhead stays still.
func (e *experienceState) observeStartupStill(now time.Time, pos time.Duration, state string) {
	if e.startupAdvanced || e.startupStalled {
		return
	}
	if state != "playing" {
		e.startupStillSince = time.Time{}
		return
	}
	if e.startupLastReport.IsZero() {
		e.startupPosition = pos
	}
	if delta := pos - e.startupPosition; delta >= startupPositionAdvance || delta <= -startupPositionAdvance {
		e.startupAdvanced = true
		return
	}
	if gap := now.Sub(e.startupLastReport); e.startupStillSince.IsZero() || gap < 0 || gap > stallMaxInterval {
		e.startupStillSince = now
	}
	e.startupLastReport = now
	e.startupStalled = now.Sub(e.startupStillSince) >= stallMinimum
}

// observeJellyfinStart accepts the player's start event once its source has
// delivered media. Without a start event, even a final stop can confirm
// that the position advanced from the preceding playing sample.
func (e *experienceState) observeJellyfinStart(now time.Time, pos time.Duration, state string, started, delivered, wasPlaying bool) {
	if !e.pictureAt.IsZero() {
		return
	}
	if started && e.clientStart.IsZero() {
		e.clientStart = now
	}
	if delivered && !e.clientStart.IsZero() {
		e.pictureAt, e.failure = e.clientStart, ""
		return
	}
	if state == "stopped" && wasPlaying && pos > 0 {
		e.observeStart(now, false, pos, "playing")
	}
}

// observeStart waits for the first picture. A Plex "playing" report can
// confirm it even at the starting position. Position-only clients need
// evidence that their playhead advanced.
func (e *experienceState) observeStart(now time.Time, explicit bool, pos time.Duration, state string) {
	if explicit {
		if e.plexStartOffsetSet && now.Before(e.requestedAt) {
			return
		}
		if state == "buffering" || state == "paused" {
			// A moved playhead before "playing" may be a seek or a reset.
			if (!e.plexWaitingAt.IsZero() && pos != e.plexWaitingPos) || now.Before(e.plexWaitingAt) {
				e.plexStartUncertain = true
			}
			e.plexWaitingAt, e.plexWaitingPos = now, pos
		}
		if state == "paused" {
			e.pausedOpen = true
			if e.pausedAt.IsZero() {
				e.pausedAt = now
			}
			return
		}
		at := now
		if state == "playing" {
			at = e.plexPictureTime(now, pos)
			e.pictureAt = at
			e.lastAt, e.lastPos = now, pos
			if e.earlyPlaying && at.Equal(now) {
				e.loadAt, e.loadPos, e.loadStart = now, pos, true
			}
		} else if state == "stopped" {
			e.plexStartUncertain = true
		}
		if state == "playing" || state == "buffering" {
			e.pausedOpen = false
		}
		e.closeStartPause(at)
		return
	}
	if state == "paused" {
		// A player paused before its first picture (by the viewer, or by
		// the OS when the app went to the background) is not loading.
		// Position-only clients are held to the same rule as Plex: the
		// pause is not start time.
		if e.pausedAt.IsZero() {
			e.pausedAt = now
		}
		e.baseAt, e.basePos = now, pos
		return
	}
	if e.baseAt.IsZero() || state == "buffering" {
		e.closeStartPause(now)
		e.baseAt, e.basePos = now, pos
		return
	}
	elapsed, advance := now.Sub(e.baseAt), pos-e.basePos
	if state == "playing" && elapsed > 0 && elapsed <= stallMaxInterval &&
		advance >= 0 && advance < startupPositionAdvance {
		// Keep the baseline so small, genuine advances can accumulate.
		e.closeStartPause(now)
		return
	}
	e.baseAt, e.basePos = now, pos
	// Resume seeks and resets during a player retry are not evidence that
	// the decoder showed a frame. Use the new position as the next baseline.
	if state != "playing" || elapsed <= 0 ||
		elapsed > stallMaxInterval || advance <= 0 || advance > elapsed+stallSeekSlack {
		if state == "playing" {
			e.closeStartPause(now)
		}
		return
	}
	at := now.Add(-min(elapsed, advance))
	// The player resumed no later than the playback this report proves.
	e.closeStartPause(at)
	e.pictureAt, e.failure = at, ""
	if state == "playing" {
		e.lastAt, e.lastPos = now, pos
	}
}

func (e *experienceState) plexPictureTime(now time.Time, pos time.Duration) time.Time {
	if !e.plexStartOffsetSet || e.plexStartUncertain || e.requestedAt.IsZero() ||
		(!e.plexWaitingAt.IsZero() && e.plexWaitingPos != e.plexStartOffset) {
		return now
	}
	// No playback can be credited before the request or across a known
	// buffering report. An open pause ends when the inferred playback starts.
	from := e.requestedAt
	if e.plexWaitingAt.After(from) {
		from = e.plexWaitingAt
	}
	elapsed, advance := now.Sub(from), pos-e.plexStartOffset
	if elapsed <= 0 || elapsed > stallMaxInterval || advance <= 0 || advance > elapsed+stallSeekSlack {
		return now
	}
	return now.Add(-min(elapsed, advance))
}

// snapshot reports the accounting; nil until a play request or timeline.
func (e *experienceState) snapshot(now time.Time) *core.PlayExperience {
	if e.requestedAt.IsZero() && !e.reported {
		return nil
	}
	out := &core.PlayExperience{Requested: true, PausedOpen: e.pausedOpen && e.pictureAt.IsZero(), StartTime: -1, RequestedAt: e.requestedAt, NewPlayAt: e.newPlayAt, StartFailure: e.failure, StartupStalled: e.startupStalled, BufferEvents: e.events, Buffering: e.buffered}
	if !e.pictureAt.IsZero() && e.failure == "" {
		paused := e.startPaused
		if !e.pausedAt.IsZero() && e.pictureAt.After(e.pausedAt) {
			// Media delivery (Jellyfin) or a redirect proved the picture
			// while the player still reported its pre-picture pause.
			paused += e.pictureAt.Sub(e.pausedAt)
		}
		out.Pictured, out.PicturedAt, out.StartPaused = true, e.pictureAt, paused
		if !e.requestedAt.IsZero() {
			out.StartTime = max(0, e.pictureAt.Sub(e.requestedAt)-paused)
		}
	}
	if d, ok := e.explicitStall(now); ok {
		out.BufferEvents++
		out.Buffering += d
	}
	return out
}

// stallCount returns the number of mid-play stalls observed so far, including
// an active explicit buffering spell once it crosses stallMinimum.
func (e *experienceState) stallCount(now time.Time) int {
	n := e.events
	if _, ok := e.explicitStall(now); ok {
		n++
	}
	return n
}

// explicitStall reports a Plex buffering spell as a stall: one that began
// mid-play (not with a seek) and lasted at least stallMinimum, the same
// floor inferred stalls use. Shorter blips and post-seek rebuffering are not
// counted, nor is a start's own load until startLoadMax.
func (e *experienceState) explicitStall(now time.Time) (time.Duration, bool) {
	if e.bufferingSince.IsZero() || e.bufferingSeek {
		return 0, false
	}
	d := min(max(0, now.Sub(e.bufferingSince)), bufferingCap)
	if e.bufferingStart {
		return d, d >= startLoadMax
	}
	return d, d >= stallMinimum
}

// NotePlayRequest records when a frontend's play request for a prepared
// source arrived (for example a Jellyfin PlaybackInfo that planned and
// opened it). The earliest request wins.
func (m *Manager) NotePlayRequest(id string, at time.Time) {
	if s := m.lookup(id); s != nil {
		s.mu.Lock()
		s.exp.noteRequest(at)
		s.mu.Unlock()
	}
}

// NotePlaybackStartOffset records the encoder's starting position in the client's
// timeline. A negative offset or a replacement that changes the origin makes
// advance ambiguous.
func (m *Manager) NotePlaybackStartOffset(id string, offset time.Duration) {
	if s := m.lookup(id); s != nil {
		s.mu.Lock()
		s.exp.notePlexStartOffset(offset)
		s.mu.Unlock()
	}
}

func (e *experienceState) notePlexStartOffset(offset time.Duration) {
	if !e.pictureAt.IsZero() {
		return
	}
	if offset < 0 || (e.plexStartOffsetSet && offset != e.plexStartOffset) {
		e.plexStartUncertain = true
		return
	}
	e.plexStartOffset, e.plexStartOffsetSet = offset, true
}

// NotePrerollHandoff keeps the elapsed feature setup before and after the
// preroll. A new feature request starts a fresh clock on the reused source.
func (m *Manager) NotePrerollHandoff(id string, clipAt, featureAt time.Time) {
	if s := m.lookup(id); s != nil {
		s.mu.Lock()
		defer s.mu.Unlock()
		e := &s.exp
		if !e.pictureAt.IsZero() || featureAt.IsZero() {
			return
		}
		if clipAt.IsZero() {
			e.requestedAt = featureAt
			e.startPaused = 0
			e.pausedAt = time.Time{}
		} else if !e.requestedAt.IsZero() && featureAt.After(e.requestedAt) {
			if e.requestedAt.After(clipAt) {
				clipAt = e.requestedAt
			}
			e.startPaused += max(0, featureAt.Sub(clipAt))
		}
		if e.clientStart.Before(featureAt) {
			e.clientStart = time.Time{}
		}
	}
}

// NotePlaybackInfoRead credits a broker file read to its PlaybackInfo request.
func (m *Manager) NotePlaybackInfoRead(id string) {
	if s := m.lookup(id); s != nil {
		s.mu.Lock()
		s.playbackInfoRead = true
		s.mu.Unlock()
	}
}

// NoteFailedStart marks a play whose client never showed a picture although
// it reported playing (a stalled start the server ended).
func (m *Manager) NoteFailedStart(id, reason string) {
	m.noteFailedStart(id, "Playback failed before first frame", reason, false)
}

// NotePlayerFailure records an error explicitly reported by the player.
// A failure after the first picture preserves the time already watched.
func (m *Manager) NotePlayerFailure(id string) {
	s := m.lookup(id)
	if s == nil {
		return
	}
	s.mu.Lock()
	started := !s.exp.pictureAt.IsZero() || s.startupMediaDeliveredLocked()
	existing := s.exp.failure
	if !started && existing == "" {
		s.exp.noteRequest(s.startedAt)
	}
	s.mu.Unlock()
	if existing != "" {
		return
	}
	const reason = "Playback failed"
	if started {
		m.emitEvent("error", s, errors.New(reason))
		return
	}
	m.NoteFailedStart(id, reason)
}

// NoteStalledStart handles a Plex guard that observed delivery but no picture.
// A provisional "playing" report can precede this diagnosis.
func (m *Manager) NoteStalledStart(id string) {
	s := m.lookup(id)
	if s == nil {
		return
	}
	s.mu.Lock()
	if s.closed || s.caps.NoPlaybackTelemetry || s.viewing.watched > 0 || s.startupMediaDeliveredLocked() {
		s.mu.Unlock()
		return
	}
	s.exp.pictureAt = time.Time{}
	s.viewing.reached = 0
	s.mu.Unlock()
	m.NotePlayerFailure(id)
}

// NoteAdmissionRefusal records a capacity refusal on a prepared session.
func (m *Manager) NoteAdmissionRefusal(id, reason string) {
	m.noteFailedStart(id, "Refused: "+reason, reason, true)
}

func (m *Manager) noteFailedStart(id, message, reason string, refusal bool) {
	if s := m.lookup(id); s != nil && reason != "" {
		clean := OwnerError(errors.New(reason))
		s.mu.Lock()
		if s.closed || s.caps.NoPlaybackTelemetry || !s.exp.pictureAt.IsZero() ||
			(!refusal && s.startupMediaDeliveredLocked()) {
			s.mu.Unlock()
			return
		}
		if refusal {
			s.exp.noteRequest(s.startedAt)
		}
		s.exp.failure = clean
		s.mu.Unlock()
		m.log.Warn("playback start failed", "session", s.id, "reason", clean)
		m.recordTimeline(s, TimelineEvent{
			Kind:    "error",
			Level:   "error",
			Failing: true,
			Message: OwnerError(errors.New(message)),
			Detail:  clean,
		})
		snap := s.snapshot(m.now())
		m.emitSessionFailed(s, snap, "start", errors.New(clean))
		if refusal {
			snap.Source, snap.Resolution = nil, nil
			m.publishEvent(Event{Kind: "error", At: m.now(), Session: snap, Error: clean})
		}
	}
}
