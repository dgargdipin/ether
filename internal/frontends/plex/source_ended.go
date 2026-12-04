package plex

import (
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
)

// sourceEndedTTL bounds how long a part read stays refused after its
// session ended on a permanent source failure. Long enough to cover a
// client's retry burst, short enough that a later press starts clean.
const sourceEndedTTL = 2 * time.Minute

type sourceEndedKey struct {
	viewer int64
	client string
	key    frontend.RatingKey
}

// sourceEnded remembers, per viewer, client and title key, that a
// download-range session ended on a permanent source failure. The session is
// gone by the time the client retries, so without this memo a ranged retry
// would prepare a new session on another release and serve that file's bytes
// at the old file's offset.
type sourceEnded struct {
	mu sync.Mutex
	at map[sourceEndedKey]time.Time
}

func (e *sourceEnded) mark(k sourceEndedKey, now time.Time) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.at == nil {
		e.at = map[sourceEndedKey]time.Time{}
	}
	for old, t := range e.at {
		if now.Sub(t) > sourceEndedTTL {
			delete(e.at, old)
		}
	}
	e.at[k] = now
}

func (e *sourceEnded) has(k sourceEndedKey, now time.Time) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	t, ok := e.at[k]
	if ok && now.Sub(t) > sourceEndedTTL {
		delete(e.at, k)
		return false
	}
	return ok
}

func (e *sourceEnded) clear(k sourceEndedKey) {
	e.mu.Lock()
	defer e.mu.Unlock()
	delete(e.at, k)
}

// rangeFromStart reports whether a request reads from byte 0: no Range
// header, or a single "bytes=0-..." range. A suffix or later start cannot
// continue the ended release.
func rangeFromStart(r *http.Request) bool {
	h := strings.TrimSpace(r.Header.Get("Range"))
	if h == "" {
		return true
	}
	spec, ok := strings.CutPrefix(h, "bytes=")
	if !ok || strings.Contains(spec, ",") {
		return false
	}
	start, end, ok := strings.Cut(strings.TrimSpace(spec), "-")
	if !ok {
		return false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(start), 10, 64)
	if err != nil || n != 0 {
		return false
	}
	end = strings.TrimSpace(end)
	if end == "" {
		return true
	}
	n, err = strconv.ParseInt(end, 10, 64)
	return err == nil && n >= 0
}
