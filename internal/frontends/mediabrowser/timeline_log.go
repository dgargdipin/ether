package mediabrowser

import (
	"net/http"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/lru"
)

type timelineMissKey struct {
	viewer  int64
	device  string
	session string
	item    frontend.RatingKey
}

type timelineMissLog struct {
	mu     sync.Mutex
	logged *lru.Cache[timelineMissKey, time.Time]
}

func (i *instance) logUnappliedTimeline(r *http.Request, access frontend.SessionAccess, item frontend.RatingKey, session string) {
	if i.host.Log == nil {
		return
	}
	key := timelineMissKey{viewer: access.Viewer.ID, device: access.Device.ID, session: session}
	if session == "" {
		key.item = item
	}
	now := time.Now()
	misses := &i.timelineMisses
	misses.mu.Lock()
	if misses.logged == nil {
		misses.logged = lru.New(lru.Options[timelineMissKey, time.Time]{MaxEntries: 4096})
	}
	last, seen := misses.logged.Get(key)
	misses.logged.Add(key, now)
	misses.mu.Unlock()
	if !seen || (session == "" && now.Sub(last) > 10*time.Minute) {
		i.host.Log.WarnContext(r.Context(), "playback report could not find its item", "frontend", i.protocol,
			"item", item, "session", playbackSessionReference("PlaySessionId", session))
	}
}
