package tmdb

import (
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
)

var requestCounts sync.Map // caller and endpoint -> *atomic.Uint64

// RequestCounts returns process-local outbound attempts, including retries.
func RequestCounts() map[string]uint64 {
	out := make(map[string]uint64)
	requestCounts.Range(func(key, value any) bool {
		out[key.(string)] = value.(*atomic.Uint64).Load()
		return true
	})
	return out
}

func requestCounter(endpoint string) *atomic.Uint64 {
	var pcs [24]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	caller := "unknown"
	for {
		frame, more := frames.Next()
		name, ok := strings.CutPrefix(frame.Function, "github.com/braedonsaunders/ether/internal/")
		if ok && !strings.HasPrefix(name, "tmdb.") && !strings.HasPrefix(name, "flight.") {
			caller = name
			break
		}
		if !more {
			break
		}
	}
	return counterFor(caller + " " + endpoint)
}

func counterFor(key string) *atomic.Uint64 {
	if counter, ok := requestCounts.Load(key); ok {
		return counter.(*atomic.Uint64)
	}
	counter, _ := requestCounts.LoadOrStore(key, new(atomic.Uint64))
	return counter.(*atomic.Uint64)
}

// ObservePluginRequest counts direct TMDB calls through the generic plugin
// HTTP host API. Plugins use their own credentials and response handling.
func ObservePluginRequest(u *url.URL) {
	switch strings.ToLower(u.Hostname()) {
	case "api.themoviedb.org", "files.tmdb.org", "image.tmdb.org":
		counterFor("plugins.HTTPFetch " + strings.ToLower(u.Hostname())).Add(1)
	}
}
