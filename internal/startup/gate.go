package startup

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// StatusPath is the public, read-only startup status endpoint (Status.Public).
const StatusPath = "/ether/api/startup-status"

// RecoveryPrefix is where a failed start's recovery API is mounted.
const RecoveryPrefix = "/ether/api/startup/recovery/"

// retryAfter is the Retry-After (seconds) of a 503 while starting.
const retryAfter = "5"

// holdLimit bounds how long one request waits for a held gate to open
// (Hold) before it is answered as while starting.
var holdLimit = 2 * time.Minute

// Gate is the server's root handler for its whole life. Until Open it
// serves only the startup status, the console shell and (while a start has
// failed) the recovery API. Other requests get 503. After Open it passes
// requests to the server, and Close stops doing so and waits for requests
// in flight, so a restart drains before the server shuts down.
type Gate struct {
	// Tracker supplies the status.
	Tracker *Tracker
	// Shell serves the console's static files (GET /ether/...).
	Shell http.Handler
	// Recovery, when set, serves RecoveryPrefix while the start has failed.
	Recovery http.Handler
	// Console wraps every /ether/ handler the gate serves itself (the
	// owner console's network policy). Nil leaves them as they are.
	Console func(http.Handler) http.Handler
	// DisableConsole, when set and returning true, stops this gate from
	// serving /ether, StatusPath, and RecoveryPrefix (used on the main port
	// while a dedicated console listener is bound and /ether on the main
	// port is turned off).
	DisableConsole func() bool
	// RedirectRoot redirects GET/HEAD "/" to "/ether/" while starting (used
	// on a dedicated console listener).
	RedirectRoot bool

	// DatabaseOutage, when set, shares reachability across public listeners.
	DatabaseOutage func() *DatabaseOutage

	// Serving costs a ready server two atomic adds and a load per request.
	app    atomic.Pointer[http.Handler]
	active atomic.Int64
	idle   atomic.Pointer[idleSignal]
	// hold, while set, makes requests that find the gate shut wait for it
	// to open (Hold).
	hold    atomic.Pointer[idleSignal]
	waiting atomic.Int64
}

// idleSignal is closed once when the last in-flight request finishes.
type idleSignal struct {
	ch   chan struct{}
	once sync.Once
}

// Open routes every request to h: the server is ready. Requests a Hold
// kept waiting go to h.
func (g *Gate) Open(h http.Handler) {
	g.app.Store(&h)
	g.Tracker.Set(PhaseReady)
	g.Release()
}

// Hold makes requests that find the gate shut wait until it opens again,
// instead of answering them as while starting: a server that replaces its
// App in place (a database move's switch to PostgreSQL) holds its gates
// across the swap, so its clients see a pause and no errors. Each request
// waits at most holdLimit. Held requests are not in flight: Close does not
// wait for them. Open or Release ends the hold.
func (g *Gate) Hold() {
	g.hold.CompareAndSwap(nil, &idleSignal{ch: make(chan struct{})})
}

// Release ends a Hold without opening: waiting requests are answered as
// while starting, or by the server if it is open.
func (g *Gate) Release() {
	if sig := g.hold.Swap(nil); sig != nil {
		sig.once.Do(func() { close(sig.ch) })
	}
}

// Held reports whether a Hold is in effect.
func (g *Gate) Held() bool { return g.hold.Load() != nil }

// Waiting is the number of requests a Hold keeps waiting.
func (g *Gate) Waiting() int64 { return g.waiting.Load() }

// await waits for a held gate to open. It reports whether to look again.
func (g *Gate) await(r *http.Request) bool {
	sig := g.hold.Load()
	if sig == nil {
		return false
	}
	g.waiting.Add(1)
	defer g.waiting.Add(-1)
	t := time.NewTimer(holdLimit)
	defer t.Stop()
	select {
	case <-sig.ch:
		return true
	case <-r.Context().Done():
		return false
	case <-t.C:
		return false
	}
}

// Close stops routing requests to the server (new ones get 503 and the
// stopping status) and waits until the requests in flight have finished or
// ctx ends.
func (g *Gate) Close(ctx context.Context) {
	select {
	case <-g.BeginClose():
	case <-ctx.Done():
	}
}

// BeginClose stops admission and returns a signal for the in-flight requests.
// Multiple gates can stop admission before any of them begins waiting.
func (g *Gate) BeginClose() <-chan struct{} {
	g.Tracker.Set(PhaseStopping)
	sig := &idleSignal{ch: make(chan struct{})}
	g.app.Store(nil)
	g.idle.Store(sig)
	if g.active.Load() == 0 {
		sig.once.Do(func() { close(sig.ch) })
	}
	return sig.ch
}

func (g *Gate) consoleDisabled() bool {
	return g.DisableConsole != nil && g.DisableConsole()
}

func (g *Gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == StatusPath && !g.consoleDisabled() {
		g.console(http.HandlerFunc(g.serveStatus)).ServeHTTP(w, r)
		return
	}
	for {
		// Counted before the handler is read, so Close never misses a
		// request that is about to reach the server.
		g.active.Add(1)
		outage := g.databaseOutage()
		if app := g.app.Load(); app != nil && !outage.Down() {
			defer g.done()
			outage.Serve(*app, w, r)
			return
		}
		g.done()
		if !g.await(r) {
			break
		}
	}
	g.serveStarting(w, r)
}

func (g *Gate) done() {
	if g.active.Add(-1) == 0 {
		if sig := g.idle.Load(); sig != nil {
			sig.once.Do(func() { close(sig.ch) })
		}
	}
}

func (g *Gate) console(h http.Handler) http.Handler {
	if g.Console != nil {
		return g.Console(h)
	}
	return h
}

func (g *Gate) serveStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	status := g.status()
	public := status.Public()
	if status.Phase == PhaseWaitingDatabase && status.Database != nil {
		public.Database.Host = status.Database.Host
	}
	_ = json.NewEncoder(w).Encode(public)
}

func (g *Gate) databaseOutage() *DatabaseOutage {
	if g.DatabaseOutage == nil {
		return nil
	}
	return g.DatabaseOutage()
}

func (g *Gate) status() Status {
	status := g.Tracker.Snapshot()
	if g.databaseOutage().Down() && status.Phase != PhaseStopping && status.Phase != PhaseFailed {
		status.Phase, status.Message, status.Ready = PhaseWaitingDatabase, databaseUnavailableMessage, false
	}
	return status
}

// serveStarting answers a request the server is not ready for.
func (g *Gate) serveStarting(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	st := g.status()
	if path == "/ether/api/health" && st.Phase == PhaseFailed &&
		(r.Method == http.MethodGet || r.Method == http.MethodHead) {
		seconds := 0
		if st.RetryAt != nil {
			seconds = int((max(0, st.RetryAt.Sub(g.Tracker.now())) + time.Second - 1) / time.Second)
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", strconv.Itoa(seconds))
		w.WriteHeader(http.StatusServiceUnavailable)
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(struct {
				Status         string `json:"status"`
				Phase          Phase  `json:"phase"`
				RetryInSeconds int    `json:"retryInSeconds"`
			}{"failed", st.Phase, seconds})
		}
		return
	}
	if !g.consoleDisabled() {
		switch {
		case g.RedirectRoot && path == "/" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
			g.console(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/ether/", http.StatusFound)
			})).ServeHTTP(w, r)
			return
		case path == "/ether":
			g.console(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, "/ether/", http.StatusFound)
			})).ServeHTTP(w, r)
			return
		case strings.HasPrefix(path, RecoveryPrefix):
			if g.Recovery != nil && g.Tracker.Phase() == PhaseFailed {
				g.console(g.Recovery).ServeHTTP(w, r)
				return
			}
		case strings.HasPrefix(path, "/ether/") && !strings.HasPrefix(path, "/ether/api/") &&
			(r.Method == http.MethodGet || r.Method == http.MethodHead) && g.Shell != nil:
			g.console(g.Shell).ServeHTTP(w, r)
			return
		}
	}
	w.Header().Set("Retry-After", retryAfter)
	w.Header().Set("Cache-Control", "no-store")
	if !g.consoleDisabled() && strings.HasPrefix(path, "/ether/") {
		g.console(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if st.Phase == PhaseWaitingDatabase {
				writeDatabaseUnavailable(w, true)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
				"code": "starting", "message": st.Message, "phase": string(st.Phase),
			}})
		})).ServeHTTP(w, r)
		return
	}
	if st.Phase == PhaseWaitingDatabase {
		writeDatabaseUnavailable(w, false)
		return
	}
	http.Error(w, "Ether is not ready yet: "+st.Message, http.StatusServiceUnavailable)
}
