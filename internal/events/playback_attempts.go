package events

import (
	"cmp"
	"sync"
	"time"
)

const (
	playbackRetryWindow = 45 * time.Second
	maxRecentAttempts   = 4096
)

type playbackAttemptKey struct {
	viewer                  int64
	protocol, device, title string
	clientAttempt           string
}

type playbackAttempt struct {
	id                 string
	at                 time.Time
	reasonCode, reason string
}

type playbackAttempts struct {
	mu     sync.Mutex
	recent map[playbackAttemptKey]playbackAttempt
}

// markPlaybackAttempt gives Activity and Problems the same identity for a
// burst of failed requests. The window starts at the first failure and never
// extends, so ongoing requests cannot indefinitely hide later attempts.
// It returns true when the same refusal has already been emitted for the
// explicitly identified client attempt.
func (b *Bus) markPlaybackAttempt(ev *Envelope) bool {
	if ev.Meta.DryRun || ev.Node != b.opts.NodeID || ev.Source != SourceBuiltin {
		return false
	}

	var play PlaybackSessionContext
	var reasonCode, reason string
	var sessionless bool
	switch ev.Type {
	case EventPlaybackSessionFailed:
		p, err := DecodePayload[PlaybackSessionFailedPayload](*ev)
		if err != nil || p.Pictured || ev.Meta.PlaybackAttemptID != "" {
			return false
		}
		play = p.PlaybackSessionContext
		reasonCode, reason = p.ReasonCode, p.Reason
		sessionless = p.SessionID == "" && p.PlayID == ""
	case EventPlaybackSessionStarted:
		p, err := DecodePayload[PlaybackSessionStartedPayload](*ev)
		if err != nil {
			return false
		}
		play = p.PlaybackSessionContext
	default:
		return false
	}
	key := playbackAttemptKey{
		viewer:        cmp.Or(play.Viewer.ID, ev.Correlation.ViewerID),
		protocol:      play.Client.Protocol,
		device:        cmp.Or(play.Client.ID, ev.Correlation.DeviceID),
		title:         cmp.Or(play.TitleKey, ev.Correlation.TitleID),
		clientAttempt: play.Client.AttemptID,
	}
	// Sign-in refusals have no verified viewer. Deduplicate their retries
	// separately from every signed-in device, even if no title was supplied.
	if reasonCode == "plex_sign_in_rejected" && key.title == "" {
		key.title = reasonCode
	}
	if (key.viewer == 0 && reasonCode != "plex_sign_in_rejected") || (key.device == "" && key.clientAttempt == "") || key.title == "" {
		return false
	}

	attempts := &b.playbackAttempts
	attempts.mu.Lock()
	defer attempts.mu.Unlock()
	prev, hasAttempt := attempts.recent[key]
	since := ev.OccurredAt.Sub(prev.at)
	if hasAttempt && sessionless && key.clientAttempt != "" &&
		since > -playbackRetryWindow && since < playbackRetryWindow &&
		reasonCode != "" && prev.reasonCode == reasonCode && prev.reason == reason {
		ev.Meta.PlaybackAttemptID = prev.id
		return true
	}
	if hasAttempt && since < 0 {
		// Late failures get their own ID, and late starts leave the newer
		// attempt open. Neither changes the first failure's window.
		if ev.Type == EventPlaybackSessionFailed {
			ev.Meta.PlaybackAttemptID = ev.ID
		}
		return false
	}
	if ev.Type == EventPlaybackSessionStarted {
		delete(attempts.recent, key)
		key.clientAttempt = ""
		delete(attempts.recent, key)
		return false
	}
	if hasAttempt && since < playbackRetryWindow {
		ev.Meta.PlaybackAttemptID = prev.id
		prev.reasonCode, prev.reason = reasonCode, reason
		attempts.recent[key] = prev
		return false
	}
	if attempts.recent == nil {
		attempts.recent = make(map[playbackAttemptKey]playbackAttempt)
	}
	if !hasAttempt && len(attempts.recent) >= maxRecentAttempts {
		var oldestKey playbackAttemptKey
		var oldest time.Time
		for k, p := range attempts.recent {
			if oldest.IsZero() || p.at.Before(oldest) {
				oldest, oldestKey = p.at, k
			}
		}
		delete(attempts.recent, oldestKey)
	}
	attempts.recent[key] = playbackAttempt{id: ev.ID, at: ev.OccurredAt, reasonCode: reasonCode, reason: reason}
	ev.Meta.PlaybackAttemptID = ev.ID
	return false
}
