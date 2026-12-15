package frontend

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// DetailBurst reports a client reading detail pages faster than a person
// could (a library sync). Such clients get no speculative detail work.
func DetailBurst(userID int64, clientID string, key RatingKey) bool {
	return core.DetailBurst(userID, clientID, key)
}

// RefillDetailSearch starts a released movie or episode's release search in
// the background when its detail page opens, as the Plex and Jellyfin detail
// pages do, so versions and Play find warm results. It never waits. A client
// reading detail pages like a library sync gets none, as on Plex.
func RefillDetailSearch(editions Editions, userID int64, clientID string, title Title) {
	if editions == nil || clientID == "" || title.Key.IsPluginKey() || (title.Type != TypeMovie && title.Type != TypeEpisode) {
		return
	}
	if !title.Released.IsZero() && title.Released.After(time.Now()) {
		return
	}
	if DetailBurst(userID, clientID, title.Key) {
		return
	}
	t := title
	_ = editions.RefillSearchCache(&t)
}
