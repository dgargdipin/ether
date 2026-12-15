package transcode

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestActiveMediaSessions(t *testing.T) {
	now := time.Date(2026, time.December, 11, 0, 0, 0, 0, time.UTC)
	live := &Session{id: "playing-hls"}
	live.lastMediaAccess.Store(now.UnixNano())
	idle := &Session{id: "idle-hls"}
	idle.lastMediaAccess.Store(now.Add(-2 * time.Minute).UnixNano())
	m := &Manager{
		opts:     options{now: func() time.Time { return now }},
		sessions: map[string]*Session{live.id: live, idle.id: idle},
		httpSessions: map[string]*httpSession{
			"reserved-http": {id: "reserved-http"},
			"playing-http":  {id: "playing-http", lastMediaAccess: now},
		},
	}

	rows := m.ActiveMediaSessions()
	if len(rows) != 2 || rows[0].ID != live.id || rows[1].ID != "playing-http" ||
		!core.SessionActiveStream(rows[0]) || !core.SessionActiveStream(rows[1]) {
		t.Fatalf("want only HLS and HTTP encoders with recent media, got %+v", rows)
	}
}
