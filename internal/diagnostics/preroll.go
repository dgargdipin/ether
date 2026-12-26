package diagnostics

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"
	"time"
)

const (
	requestHistoryWindow = 3 * time.Minute
	maxRequestHistory    = 500
)

// Only fixed route shapes, allowlisted words, digests and measurements may
// cross into this ring. In particular, there are no headers, query strings,
// request/response samples, usernames or raw correlation keys here.
// On 64-bit platforms the row is 248 bytes, plus at most 64 bytes of owned
// string data. The rolling ring and both recording snapshots share strings.
type historyEntry struct {
	at           time.Time
	device       [32]byte
	attempt      [32]byte
	viewer       int64
	bytes        int64
	duration     time.Duration
	dbQueries    int64
	dbTime       time.Duration
	kind         Kind
	protocol     string
	method       string
	route        string
	signal       string
	phase        string
	outcome      string
	status       int
	cancelled    bool
	unidentified bool
}

type requestHistory struct {
	entries [maxRequestHistory]historyEntry
	next    int
	count   int
}

func (h *requestHistory) append(e historyEntry) {
	h.entries[h.next] = e
	h.next = (h.next + 1) % len(h.entries)
	h.count = min(h.count+1, len(h.entries))
}

func (h *requestHistory) expire(at time.Time) {
	from := at.Add(-requestHistoryWindow)
	for h.count > 0 {
		i := (h.next - h.count + len(h.entries)) % len(h.entries)
		if !h.entries[i].at.Before(from) {
			break
		}
		h.entries[i] = historyEntry{}
		h.count--
	}
}

func (h *requestHistory) snapshot(at time.Time) []historyEntry {
	var out []historyEntry
	from := at.Add(-requestHistoryWindow)
	for i := 0; i < h.count; i++ {
		e := h.entries[(h.next-h.count+i+len(h.entries))%len(h.entries)]
		if inWindow(e.at, from, at) {
			if out == nil {
				out = make([]historyEntry, 0, h.count)
			}
			out = append(out, e)
		}
	}
	return out
}

func playbackHistory(e Event) (historyEntry, bool) {
	if e.Kind != KindRequest && e.Kind != KindRequestStarted {
		return historyEntry{}, false
	}
	route := PlaybackTrafficRoute(e.Protocol, e.Route)
	if route == "" {
		return historyEntry{}, false
	}
	if e.Protocol == "plex" || e.Protocol == "" {
		p := strings.ToLower(stripQuery(e.Route))
		if root, action, ok := strings.Cut(p, "/:/transcode/universal/"); ok {
			switch playbackRouteFor(p) {
			case decisionRoute, manifestStartRoute, httpStartRoute:
				// playbackRouteFor recognizes these actions and roots by exact match.
				route = root + "/:/transcode/universal/" + action
			}
		}
	}
	h := historyEntry{
		at: e.Time.UTC(), kind: e.Kind, protocol: canonicalHistoryProtocol(e.Protocol), method: canonicalHistoryMethod(e.Method), route: route,
		viewer: e.ViewerID, status: e.Status, bytes: max(0, e.Bytes), duration: e.Duration,
		dbQueries: e.DBQueries, dbTime: e.DBTime, cancelled: e.Cancelled, unidentified: e.Uncorrelated,
	}
	if e.ViewerID != 0 {
		if key, dropped := boundKey(e.DeviceKey); key != "" {
			h.device = sha256.Sum256([]byte(key))
		} else if dropped {
			h.unidentified = true
		}
	}
	if key, _ := boundKey(e.AttemptKey); key != "" {
		h.attempt = sha256.Sum256([]byte("ether-support-alias:attempt:" + key))
	}
	return h, true
}

func canonicalHistoryProtocol(protocol string) string {
	switch protocol {
	case "", "plex":
		return "plex"
	case "emby":
		return "emby"
	case "jellyfin":
		return "jellyfin"
	case "silo":
		return "silo"
	case "stremio":
		return "stremio"
	case "vela":
		return "vela"
	}
	return ""
}

func canonicalHistoryMethod(method string) string {
	switch method {
	case http.MethodGet:
		return http.MethodGet
	case http.MethodHead:
		return http.MethodHead
	case http.MethodPost:
		return http.MethodPost
	case http.MethodPut:
		return http.MethodPut
	case http.MethodDelete:
		return http.MethodDelete
	case http.MethodPatch:
		return http.MethodPatch
	case http.MethodOptions:
		return http.MethodOptions
	}
	return ""
}

func (c *capture) historyEvidence(out []Event, from, end time.Time) []Event {
	device := sha256.Sum256([]byte(c.deviceKey))
	for _, h := range c.history {
		if h.at.Before(from) || h.at.After(end) ||
			(c.fromClient && (h.device != device || h.viewer != 0 && h.viewer != c.viewerID)) {
			continue
		}
		e := h.event()
		e.beforeRecording = true
		switch {
		case e.Kind == KindServerSignal:
		case !c.confirmed:
			e.Uncorrelated = true
			e.ViewerID = 0
			e.attemptAlias = ""
			e.Route = PlaybackTrafficRoute(e.Protocol, e.Route)
		case h.device == device:
			e.DeviceKey = c.deviceKey
		case h.device == ([32]byte{}) && !h.unidentified && h.viewer != 0 && h.viewer == c.viewerID:
			e.Uncorrelated = true
		default:
			continue
		}
		out = append(out, e)
	}
	return out
}

func (h historyEntry) event() Event {
	e := Event{
		Time: h.at, Until: h.at, Kind: h.kind, Protocol: h.protocol, Method: h.method, Route: h.route,
		Status: h.status, Bytes: h.bytes, Duration: h.duration, Cancelled: h.cancelled,
		DBQueries: h.dbQueries, DBTime: h.dbTime, ViewerID: h.viewer, Uncorrelated: h.unidentified,
		signal: h.signal, signalPhase: h.phase, signalOutcome: h.outcome,
	}
	if h.attempt != ([32]byte{}) {
		e.attemptAlias = "attempt:" + hex.EncodeToString(h.attempt[:8])
	}
	return e
}

func requestAttempt(e Event) string {
	if e.attemptAlias != "" {
		return e.attemptAlias
	}
	return Alias("attempt", e.AttemptKey)
}

// ObserveServerLog reuses the archive projection and stores only its
// allowlisted message, phase, outcome and duration.
func (r *Recorder) ObserveServerLog(rec LogRecord) {
	if !serverLogSignal(rec.Message) {
		return
	}
	row := projectServerLog(rec)
	d, _ := time.ParseDuration(row.Dur)
	e := historyEntry{
		at: row.At, kind: KindServerSignal, duration: d,
		signal: strings.Clone(row.Msg), phase: strings.Clone(row.Phase), outcome: strings.Clone(row.Outcome),
	}
	r.mu.Lock()
	r.history.append(e)
	r.mu.Unlock()
}
