package core

import "time"

// Shared session liveness thresholds across playback, broker, live TV,
// Activity/Overview, restart/update gating, upload budget, and stream limits.
const (
	// PausedSessionRetention bounds a silent pause without treating it as an
	// abandoned stream. Explicit stop still closes immediately.
	PausedSessionRetention = 30 * time.Minute

	// AwaySessionThreshold is how long a session can remain paused with no
	// viewer control action (play, pause, seek, or stop) before becoming "away":
	// it leaves active Now Playing and protocol session lists, releases its
	// encoder and buffers, and does not count toward stream limits.
	AwaySessionThreshold = 10 * time.Minute

	// ViewerSeekActionThreshold is the minimum playhead jump while paused (or
	// non-playing) that counts as an explicit viewer seek rather than clock jitter.
	ViewerSeekActionThreshold = 2 * time.Second

	// AbandonedSessionTimeout is how long a session that never received a
	// playback position and never served media bytes is kept before expiring.
	AbandonedSessionTimeout = 2 * time.Minute

	// StartupGraceWindow is how long a freshly prepared/opened session holds a
	// stream-limit reservation while the client connects and starts fetching.
	StartupGraceWindow = 12 * time.Second

	// PlayingEvidenceWindowDirect is how recently a direct-play / range session
	// must have served media bytes or received a playing progress/timeline
	// report to count as playing when no range read is currently in flight.
	PlayingEvidenceWindowDirect = 45 * time.Second

	// PlayingEvidenceWindowHLS is how recently an HLS/DASH/transcode session
	// must have served a segment or received a playing progress/timeline report
	// to count as playing. HLS clients fetch segments in bursts between buffer
	// refills.
	PlayingEvidenceWindowHLS = 60 * time.Second

	// PlayingEvidenceWindowLive is how recently a Live TV viewer must have
	// consumed live media bytes/segments to count as playing.
	PlayingEvidenceWindowLive = 30 * time.Second

	// PlayingEvidenceWindowShort covers brief gaps between reads of clips.
	PlayingEvidenceWindowShort = 5 * time.Second
)

// SessionActivity is an optional output-session extension. Only authenticated,
// ownership-checked player timelines may renew it; playlist polls may not.
type SessionActivity interface{ PlaybackState(state string) }

// AwayResourceReleaser is an optional output-session extension that stops any
// running encoder and releases buffered media once a paused player has had no
// viewer action for AwaySessionThreshold.
type AwayResourceReleaser interface{ ReleaseAwayResources() }

// OutputStopped reports whether an output is waiting to be retired after a
// player stop. Start handlers use it before reusing an existing output.
func OutputStopped(output HLSSession) bool {
	stopped, ok := output.(interface{ PlaybackStopped() bool })
	return ok && stopped.PlaybackStopped()
}

// MediaAccessTracker is an optional output-session extension reporting when
// client-facing media bytes (segments, init segments, or HTTP stream bytes —
// never session creation, playlists, or paused timelines) were last served.
type MediaAccessTracker interface{ LastMediaAccess() time.Time }

// SessionLivenessState classifies a playback session under the shared liveness rule.
type SessionLivenessState string

const (
	// SessionLivenessPlaying means the session has recent playing evidence:
	// an in-flight media read, or media bytes served or a playing
	// progress/timeline report within the transport's playing window.
	SessionLivenessPlaying SessionLivenessState = "playing"

	// SessionLivenessPaused means the client explicitly reported "paused" and
	// had a viewer action within AwaySessionThreshold. Shown as Paused in
	// Activity/Overview; NOT counted as an active stream for restart gating,
	// upload budget, or stream limits.
	SessionLivenessPaused SessionLivenessState = "paused"

	// SessionLivenessAway means the client has been paused with no viewer
	// control action for at least AwaySessionThreshold (and within
	// PausedSessionRetention). Excluded from active Now Playing and protocol
	// session lists, stream limits, upload budget, and restart gating; shown in
	// the owner console as a single paused-since line with resources released.
	SessionLivenessAway SessionLivenessState = "away"

	// SessionLivenessStarting means the session was just opened/prepared within
	// StartupGraceWindow and has not yet served media bytes or reported a
	// playback position. Holds a brief stream-limit slot during client startup;
	// visible in Activity/Overview and excluded from restart/upload-budget.
	SessionLivenessStarting SessionLivenessState = "starting"

	// SessionLivenessOpen holds a file or live output reservation between reads.
	SessionLivenessOpen SessionLivenessState = "open"

	// SessionLivenessIdle means the session has no recent playing evidence and
	// was not explicitly paused. Hidden from Activity/Overview and excluded
	// from restart gating, upload budget, and stream limits.
	SessionLivenessIdle SessionLivenessState = "idle"

	// SessionLivenessStopped means the session was closed, explicitly stopped,
	// or returned to prepared-only after stop.
	SessionLivenessStopped SessionLivenessState = "stopped"
)

// SessionLiveness is the evaluated liveness classification at a point in time.
type SessionLiveness struct {
	State         SessionLivenessState
	Expired       bool
	PlayingWindow time.Duration
}

// Active reports whether the session counts as an active stream for the
// restart/update gate and upload budget.
func (l SessionLiveness) Active() bool {
	return !l.Expired && l.State == SessionLivenessPlaying
}

// CountsForLimit reports whether the session occupies a stream-limit slot.
// Playing streams and freshly opened sessions within StartupGraceWindow count;
// paused, away, idle, abandoned, and stopped sessions do not.
func (l SessionLiveness) CountsForLimit() bool {
	return !l.Expired && (l.State == SessionLivenessPlaying || l.State == SessionLivenessStarting || l.State == SessionLivenessOpen)
}

// Visible reports whether the session should appear in active Now Playing and
// protocol session lists. Show reservations alongside playing and recently
// paused sessions; away sessions leave active lists.
func (l SessionLiveness) Visible() bool {
	return l.CountsForLimit() || (!l.Expired && l.State == SessionLivenessPaused)
}

// ConsoleVisible reports whether the session should be returned to the owner
// console: active/paused sessions plus non-expired away sessions (rendered
// outside the active Now Playing list as a single paused-since line).
func (l SessionLiveness) ConsoleVisible() bool {
	return l.Visible() || (!l.Expired && l.State == SessionLivenessAway)
}

// SessionLivenessInput holds the session timestamps and counters needed to
// evaluate the shared liveness rule deterministically at a given clock instant.
type SessionLivenessInput struct {
	Closed           bool
	PreparedOnly     bool
	StoppedBySurface bool
	BackgroundHeld   bool
	StopAt           time.Time
	StartedAt        time.Time
	OpenedAt         time.Time

	IsLive bool
	IsHLS  bool

	ViewerState    string
	PausedAt       time.Time
	LastActionAt   time.Time
	LastProgressAt time.Time
	HasPosition    bool

	ActiveReads int32
	MediaBytes  int64
	LastMediaAt time.Time
	LastActive  time.Time
	LastPreroll time.Time

	PlayingWindow  time.Duration
	StartupGrace   time.Duration
	IdleTimeout    time.Duration
	AbandonedAfter time.Duration
	PauseRetention time.Duration
}

// EvaluateSessionLiveness evaluates the single shared liveness rule for all
// protocols (Plex, Jellyfin/Emby, Vela, Silo, Stremio, Xtream, Live TV).
func EvaluateSessionLiveness(in SessionLivenessInput, now time.Time) SessionLiveness {
	playingWindow := in.PlayingWindow
	if playingWindow <= 0 {
		switch {
		case in.IsLive:
			playingWindow = PlayingEvidenceWindowLive
		case in.IsHLS:
			playingWindow = PlayingEvidenceWindowHLS
		default:
			playingWindow = PlayingEvidenceWindowDirect
		}
	}
	startupGrace := in.StartupGrace
	if startupGrace <= 0 {
		startupGrace = StartupGraceWindow
	}
	abandonedAfter := in.AbandonedAfter
	if abandonedAfter <= 0 {
		abandonedAfter = AbandonedSessionTimeout
	}
	idleTimeout := in.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = AbandonedSessionTimeout
	}
	if idleTimeout < abandonedAfter {
		abandonedAfter = idleTimeout
	}
	pauseRetention := EffectivePauseRetention(in.PauseRetention, idleTimeout)

	if in.Closed {
		return SessionLiveness{State: SessionLivenessStopped, Expired: true, PlayingWindow: playingWindow}
	}
	if !in.StopAt.IsZero() {
		return SessionLiveness{
			State:         SessionLivenessStopped,
			Expired:       !now.Before(in.StopAt),
			PlayingWindow: playingWindow,
		}
	}
	if in.ViewerState == "stopped" {
		return SessionLiveness{State: SessionLivenessStopped, PlayingWindow: playingWindow}
	}
	if in.StoppedBySurface {
		expired := false
		if !in.BackgroundHeld && in.ActiveReads <= 0 {
			ref := latestTime(in.LastActive, in.LastMediaAt, in.LastProgressAt, in.StartedAt)
			expired = !ref.IsZero() && now.Sub(ref) > abandonedAfter
		}
		return SessionLiveness{State: SessionLivenessStopped, Expired: expired, PlayingWindow: playingWindow}
	}

	// Explicit client pause is retained up to pauseRetention and never counts
	// as an active stream for restart/budget/limits. After AwaySessionThreshold
	// with no viewer control action it transitions from "paused" to "away".
	if in.ViewerState == "paused" {
		// Count from the latest real viewer action entering or during the pause.
		// Periodic paused timelines repeat while the app sits on its pause screen;
		// they refresh LastProgressAt only, so they neither prevent "away" nor
		// keep the session open past pauseRetention.
		ref := latestTime(in.PausedAt, in.LastActionAt)
		if ref.IsZero() {
			ref = latestTime(in.LastProgressAt, in.StartedAt)
		}
		expired := !in.BackgroundHeld && in.ActiveReads <= 0 && PausedPastRetention(ref, now, pauseRetention)
		state := SessionLivenessPaused
		if !ref.IsZero() && now.Sub(ref) >= AwaySessionThreshold {
			state = SessionLivenessAway
		}
		return SessionLiveness{
			State:         state,
			Expired:       expired,
			PlayingWindow: playingWindow,
		}
	}

	// Prepared-only sources (detail plans before Open) hold a brief startup
	// reservation and expire after abandonedAfter unless background-held.
	if in.PreparedOnly {
		ref := latestTime(in.LastMediaAt, in.LastProgressAt, in.OpenedAt, in.StartedAt, in.LastPreroll)
		expired := !in.BackgroundHeld && in.ActiveReads <= 0 && !ref.IsZero() && now.Sub(ref) > abandonedAfter
		if start := latestTime(in.OpenedAt, in.StartedAt); !expired && !start.IsZero() && now.Sub(start) <= startupGrace {
			return SessionLiveness{State: SessionLivenessStarting, PlayingWindow: playingWindow}
		}
		return SessionLiveness{State: SessionLivenessIdle, Expired: expired, PlayingWindow: playingWindow}
	}

	hasMedia := in.ActiveReads > 0 || in.MediaBytes > 0 || !in.LastMediaAt.IsZero()
	hasProgress := in.HasPosition || !in.LastProgressAt.IsZero() || in.ViewerState == "playing"
	hasStarted := hasMedia || hasProgress

	// A long in-flight media read (e.g. direct-play range or live TS response)
	// is always live and never dropped.
	if in.ActiveReads > 0 {
		return SessionLiveness{State: SessionLivenessPlaying, PlayingWindow: playingWindow}
	}
	lastPlaying := in.LastMediaAt
	if in.LastProgressAt.After(lastPlaying) {
		lastPlaying = in.LastProgressAt
	}
	if !lastPlaying.IsZero() && now.Sub(lastPlaying) <= playingWindow {
		return SessionLiveness{State: SessionLivenessPlaying, PlayingWindow: playingWindow}
	}

	// Prepared/opened without ever serving media bytes or receiving a position:
	// never shown as playing, expires after abandonedAfter (~2m).
	if !hasStarted {
		ref := latestTime(in.StartedAt, in.LastPreroll)
		expired := !in.BackgroundHeld && !ref.IsZero() && now.Sub(ref) > abandonedAfter
		if !expired {
			startRef := latestTime(in.OpenedAt, in.StartedAt)
			if !startRef.IsZero() && now.Sub(startRef) <= startupGrace {
				return SessionLiveness{State: SessionLivenessStarting, PlayingWindow: playingWindow}
			}
		}
		return SessionLiveness{State: SessionLivenessIdle, Expired: expired, PlayingWindow: playingWindow}
	}

	// Started previously, now silent past playingWindow without reporting paused:
	// no longer playing (hidden and excluded from active counts), expires after idleTimeout.
	ref := latestTime(lastPlaying, in.StartedAt)
	if !hasMedia {
		ref = latestTime(ref, in.LastPreroll)
	}
	expired := !in.BackgroundHeld && !ref.IsZero() && now.Sub(ref) > idleTimeout
	return SessionLiveness{State: SessionLivenessIdle, Expired: expired, PlayingWindow: playingWindow}
}

// EffectivePauseRetention returns the paused-stream limit: configured when
// positive, otherwise PausedSessionRetention (30m), floored at idleTimeout
// when positive.
func EffectivePauseRetention(configured, idleTimeout time.Duration) time.Duration {
	retention := configured
	if retention <= 0 {
		retention = PausedSessionRetention
	}
	if idleTimeout > retention {
		retention = idleTimeout
	}
	return retention
}

// PausedPastRetention reports whether an unbroken pause starting at pausedAt
// has passed retention at now.
func PausedPastRetention(pausedAt, now time.Time, retention time.Duration) bool {
	return !pausedAt.IsZero() && retention > 0 && now.Sub(pausedAt) > retention
}

// PausedSessionAway reports whether a paused session whose last real viewer
// action was at lastActionAt has reached AwaySessionThreshold at now.
func PausedSessionAway(state string, lastActionAt, now time.Time) bool {
	return state == "paused" && !lastActionAt.IsZero() && now.Sub(lastActionAt) >= AwaySessionThreshold
}

// ViewerReportIsAction distinguishes a viewer control action (play, pause,
// seek, or stop) or advancing playback position from a periodic paused
// timeline/progress heartbeat.
func ViewerReportIsAction(prevState string, hasPrevPos bool, prevPos time.Duration, newState string, newPos time.Duration, explicitAction bool) bool {
	if explicitAction || newState == "stopped" || newState == "ended" {
		return true
	}
	if prevState != newState {
		return true
	}
	if newState == "playing" && (!hasPrevPos || newPos != prevPos) {
		return true
	}
	if hasPrevPos {
		diff := newPos - prevPos
		if diff < 0 {
			diff = -diff
		}
		if diff > ViewerSeekActionThreshold {
			return true
		}
	}
	return false
}

func latestTime(ts ...time.Time) time.Time {
	var best time.Time
	for _, t := range ts {
		if t.After(best) {
			best = t
		}
	}
	return best
}

// PlaySessionLiveness returns the evaluated liveness state of a PlaySession
// snapshot. Real session managers populate Liveness explicitly; minimal test
// fixtures with an unset Liveness fall back to PreparedOnly/ViewerState.
func PlaySessionLiveness(ps *PlaySession) SessionLivenessState {
	if ps == nil {
		return SessionLivenessStopped
	}
	if ps.Liveness != "" {
		return ps.Liveness
	}
	if ps.PreparedOnly || ps.ViewerState == "stopped" {
		return SessionLivenessStopped
	}
	if ps.ViewerState == "paused" {
		return SessionLivenessPaused
	}
	return SessionLivenessPlaying
}

// SessionActiveStream reports whether ps is an actively playing stream for the
// restart/update gate and upload budget. Paused, away, idle, abandoned,
// prepared-only, and stopped sessions return false.
func SessionActiveStream(ps *PlaySession) bool {
	return PlaySessionLiveness(ps) == SessionLivenessPlaying
}

// SessionVisible reports whether ps should be shown in active Now Playing and
// protocol session lists.
func SessionVisible(ps *PlaySession) bool {
	return (SessionLiveness{State: PlaySessionLiveness(ps)}).Visible()
}

// SessionConsoleVisible reports whether ps should be returned to the owner
// console (active/paused sessions plus non-expired away sessions).
func SessionConsoleVisible(ps *PlaySession) bool {
	return (SessionLiveness{State: PlaySessionLiveness(ps)}).ConsoleVisible()
}

// SessionCountsForLimit reports whether ps counts toward stream limits.
// Playing streams and freshly starting sessions count; paused, away, idle,
// abandoned, and stopped sessions do not.
func SessionCountsForLimit(ps *PlaySession) bool {
	return (SessionLiveness{State: PlaySessionLiveness(ps)}).CountsForLimit()
}

// SessionPaused reports whether ps is explicitly paused (and not yet away).
func SessionPaused(ps *PlaySession) bool {
	return PlaySessionLiveness(ps) == SessionLivenessPaused
}

// SessionAway reports whether ps is paused past AwaySessionThreshold with no
// viewer control action.
func SessionAway(ps *PlaySession) bool {
	return PlaySessionLiveness(ps) == SessionLivenessAway
}
