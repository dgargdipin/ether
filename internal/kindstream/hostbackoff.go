package kindstream

import (
	"net/url"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/hostbackoff"
	"github.com/braedonsaunders/ether/internal/retryafter"
)

// HostBackoff tracks per-host exponential backoff and Retry-After windows on
// 429 and 503 responses.
type HostBackoff struct {
	tracker *hostbackoff.Tracker
}

func NewHostBackoff() *HostBackoff {
	return &HostBackoff{tracker: hostbackoff.New(4096, 100*time.Millisecond, 3200*time.Millisecond, 5)}
}

var defaultBackoff = NewHostBackoff()

// IsBackingOff reports whether rawURL's host currently has a retry pause.
func (b *HostBackoff) IsBackingOff(rawURL string) bool {
	if b == nil || b.tracker == nil {
		return false
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	_, until := b.tracker.Admit(strings.ToLower(u.Hostname()), time.Now())
	return !until.IsZero()
}

func (b *HostBackoff) pause(host, header string) {
	now := time.Now()
	b.tracker.Pause(host, now, rangeRetryDelay(header, now))
}

func rangeRetryDelay(header string, now time.Time) time.Duration {
	// A zero hint leaves the exponential fallback in place.
	delay, _ := retryafter.Parse(header, now, 10*time.Second)
	return delay
}
