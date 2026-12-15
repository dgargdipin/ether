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
}

type playbackAttempt struct {
	id string
	at time.Time
}

type playbackAttempts struct {
	mu     sync.Mutex
	recent map[playbackAttemptKey]playbackAttempt
}

// markPlaybackAttempt gives Activity and Problems the same identity for a
// burst of failed requests. The window starts at the first failure and never
// extends, so ongoing requests cannot indefinitely hide later attempts.
func (b *Bus) markPlaybackAttempt(ev *Envelope) {
	if ev.Meta.DryRun || ev.Node != b.opts.NodeID || ev.Source != SourceBuiltin {
		return
	}

	var play PlaybackSessionContext
	switch ev.Type {
	case EventPlaybackSessionFailed:
		p, err := DecodePayload[PlaybackSessionFailedPayload](*ev)
		if err != nil || p.Pictured || ev.Meta.PlaybackAttemptID != "" {
			return
		}
		play = p.PlaybackSessionContext
	case EventPlaybackSessionStarted:
		p, err := DecodePayload[PlaybackSessionStartedPayload](*ev)
		if err != nil {
			return
		}
		play = p.PlaybackSessionContext
	default:
		return
	}
	key := playbackAttemptKey{
		viewer:   cmp.Or(play.Viewer.ID, ev.Correlation.ViewerID),
		protocol: play.Client.Protocol,
		device:   cmp.Or(play.Client.ID, ev.Correlation.DeviceID),
		title:    cmp.Or(play.TitleKey, ev.Correlation.TitleID),
	}
	if key.viewer == 0 || key.device == "" || key.title == "" {
		return
	}

	attempts := &b.playbackAttempts
	attempts.mu.Lock()
	defer attempts.mu.Unlock()
	prev, hasAttempt := attempts.recent[key]
	if hasAttempt && ev.OccurredAt.Before(prev.at) {
		// Late failures get their own ID, and late starts leave the newer
		// attempt open. Neither changes the first failure's window.
		if ev.Type == EventPlaybackSessionFailed {
			ev.Meta.PlaybackAttemptID = ev.ID
		}
		return
	}
	if ev.Type == EventPlaybackSessionStarted {
		delete(attempts.recent, key)
		return
	}
	if hasAttempt && ev.OccurredAt.Sub(prev.at) < playbackRetryWindow {
		ev.Meta.PlaybackAttemptID = prev.id
		return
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
	attempts.recent[key] = playbackAttempt{id: ev.ID, at: ev.OccurredAt}
	ev.Meta.PlaybackAttemptID = ev.ID
}
