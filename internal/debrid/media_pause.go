package debrid

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type mediaPause struct {
	until  time.Time
	status int
}

func mediaPauseKey(provider, raw string) string {
	if raw == "" && provider != "" {
		return provider + "\x00"
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	// Signed paths and queries are credentials, not a cooldown scope.
	return provider + "\x00" + strings.ToLower(u.Host)
}

func mediaPausedError(p mediaPause, now time.Time) error {
	if p.status == http.StatusTooManyRequests || p.status >= 500 {
		return fmt.Errorf("debrid: media HTTP %d; retry in %s: %w: %w", p.status, p.until.Sub(now).Round(time.Millisecond), core.ErrSourceUnavailable, ErrRateLimited)
	}
	return fmt.Errorf("debrid: media HTTP %d; retry in %s: %w", p.status, p.until.Sub(now).Round(time.Millisecond), core.ErrSourceUnavailable)
}

func (e *Engine) checkMediaPause(provider, raw string) error {
	now := e.now()
	keys := [...]string{mediaPauseKey(provider, raw), mediaPauseKey(provider, "")}
	e.mediaPauseMu.Lock()
	defer e.mediaPauseMu.Unlock()
	for _, key := range keys {
		if p, ok := e.mediaPauses[key]; ok {
			if now.Before(p.until) {
				return mediaPausedError(p, now)
			}
			delete(e.mediaPauses, key)
		}
	}
	return nil
}

func (e *Engine) pauseMedia(provider, raw string, status int, after time.Duration) error {
	if after <= 0 {
		after = 2 * time.Second
	}
	now := e.now()
	p := mediaPause{until: now.Add(after), status: status}
	if key := mediaPauseKey(provider, raw); key != "" {
		e.mediaPauseMu.Lock()
		if e.mediaPauses == nil {
			e.mediaPauses = make(map[string]mediaPause)
		}
		for k, v := range e.mediaPauses {
			if !now.Before(v.until) {
				delete(e.mediaPauses, k)
			}
		}
		if _, exists := e.mediaPauses[key]; !exists && len(e.mediaPauses) >= 512 {
			// Signed links may rotate across many CDN hosts. Bound this
			// advisory cache; evict the entry closest to its retry time.
			var oldest string
			var until time.Time
			for k, v := range e.mediaPauses {
				if oldest == "" || v.until.Before(until) {
					oldest, until = k, v.until
				}
			}
			delete(e.mediaPauses, oldest)
		}
		if previous, ok := e.mediaPauses[key]; ok && previous.until.After(p.until) {
			p = previous
		}
		e.mediaPauses[key] = p
		e.mediaPauseMu.Unlock()
	}
	return mediaPausedError(p, now)
}

// Shared pauses gate discovery of new files; they do not break a healthy
// viewer's established source because another file hit a CDN limit.
// A file that receives its own rate limit always honors its own pause.
func (f *remoteFile) checkMediaPause(provider, raw string) error {
	key, now := mediaPauseKey(provider, raw), f.e.now()
	f.mu.Lock()
	p, own, healthy := f.mediaPause, f.mediaPauseKey == key, f.mediaHealthyKey == key
	f.mu.Unlock()
	if own && now.Before(p.until) {
		return mediaPausedError(p, now)
	}
	if healthy {
		return nil
	}
	return f.e.checkMediaPause(provider, raw)
}

func (f *remoteFile) pauseMedia(provider, raw string, status int, after time.Duration) error {
	if after <= 0 {
		after = 2 * time.Second
	}
	key := mediaPauseKey(provider, raw)
	pause := mediaPause{until: f.e.now().Add(after), status: status}
	f.mu.Lock()
	if f.mediaPauseKey != key || pause.until.After(f.mediaPause.until) {
		f.mediaPauseKey, f.mediaPause = key, pause
	}
	f.mu.Unlock()
	return f.e.recordMediaPause(provider, raw, status, after)
}

// A known provider account can hand out links on many CDN hosts. Gate its
// acquisition before asking it for another link during the same cooldown.
func (e *Engine) recordMediaPause(provider, raw string, status int, after time.Duration) error {
	if e.svc != nil && e.svc.entryByID(provider) != nil {
		e.pauseMedia(provider, "", status, after)
	}
	return e.pauseMedia(provider, raw, status, after)
}
