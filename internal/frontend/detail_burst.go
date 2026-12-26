package frontend

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type DetailBurstTracker = core.DetailBurstTracker

type DetailBurstRecorder interface {
	DetailBurst(userID int64, clientID string, key RatingKey) bool
}

// PlaybackDetailBursts shares the playback runtime's admission history.
// Standalone frontends use their own tracker when playback exposes no limiter.
func PlaybackDetailBursts(playback Playback, fallback *DetailBurstTracker) DetailBurstRecorder {
	if tracker, ok := playback.(DetailBurstRecorder); ok {
		return tracker
	}
	return fallback
}

func (h Host) DetailBursts(fallback *DetailBurstTracker) DetailBurstRecorder {
	if runtime, ok := h.Sessions.(SessionRuntime); ok {
		return PlaybackDetailBursts(runtime.Playback(), fallback)
	}
	return fallback
}

// RefillDetailSearch starts a released movie or episode's release search in
// the background when its detail page opens, as the Plex and Jellyfin detail
// pages do, so versions and Play find warm results. It never waits. A client
// reading detail pages like a library sync gets none, as on Plex.
func RefillDetailSearch(editions Editions, bursts DetailBurstRecorder, userID int64, clientID string, title Title) {
	if editions == nil || clientID == "" || title.Key.IsPluginKey() || (title.Type != TypeMovie && title.Type != TypeEpisode) {
		return
	}
	if !title.Released.IsZero() && title.Released.After(time.Now()) {
		return
	}
	if bursts.DetailBurst(userID, clientID, title.Key) {
		return
	}
	t := title
	_ = editions.RefillSearchCache(&t)
}
