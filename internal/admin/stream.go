package admin

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Console event types pushed over GET /api/stream (WS2). The set is closed:
// WS4, WS7 and WS11 raise events through consoleStreamRuntime.Publish, which
// rejects anything outside this list so a typo never becomes a silent hole.
const (
	StreamDashboard     = "dashboard"
	StreamExtendChanged = "extend.changed"
	StreamPluginsChange = "plugins.changed"
	StreamPluginsLog    = "plugins.log"
	StreamStudioReload  = "studio.reload"
	StreamAgentApproval = "agent.approval"
	StreamNotice        = "notice"
	StreamLiveTVChanged = "livetv.changed"
	// StreamSessions says the set of live streams changed. It carries no
	// list: Overview and Activity both refetch GET /api/status/sessions, so
	// they always show the same streams.
	StreamSessions = "sessions.changed"
	// StreamFlowsChanged announces flow definition changes (create, update,
	// delete, enable, disable, webhook token rotation, auto-disable).
	StreamFlowsChanged = "flows.changed"
	// StreamFlowRun announces flow run lifecycle and step progress updates.
	StreamFlowRun = "flows.run"
	// StreamProblemsChanged says a problem opened, changed or resolved. It
	// carries no data: the console refetches the list and the summary.
	StreamProblemsChanged = "problems.changed"
)

// KnownStreamType reports whether typ is a console event type.
func KnownStreamType(typ string) bool {
	switch typ {
	case StreamDashboard,
		StreamExtendChanged,
		StreamPluginsChange,
		StreamPluginsLog,
		StreamStudioReload,
		StreamAgentApproval,
		StreamNotice,
		StreamLiveTVChanged,
		StreamSessions,
		StreamFlowsChanged,
		StreamFlowRun,
		StreamProblemsChanged:
		return true
	}
	return false
}

// StreamEvent is one console event. On the wire it is an SSE message with
// `event:` set to the type, `data:` to the JSON payload and `id:` to the ID.
type StreamEvent struct {
	ID   uint64
	Type string
	Data json.RawMessage
}

// streamRing keeps the last events so a reconnecting console can resume with
// Last-Event-ID instead of refetching everything.
const streamRing = 512

// streamConnCap bounds one connection's queue. Publishing never blocks: a
// consumer that falls this far behind is disconnected and resumes from the
// ring, so one slow tab cannot slow the server.
const streamConnCap = 64

// streamHeartbeat is the SSE comment cadence. Comments carry no data and
// cost no database work; they only keep proxies and the console from
// timing the connection out.
const streamHeartbeat = 25 * time.Second

// StreamHub is the in-memory fan-out behind GET /api/stream. It is safe for
// concurrent use. In a cluster every node runs its own hub; the app runtime
// forwards events between nodes over clusterbus (topic console:event).
type StreamHub struct {
	generation        string
	dashboardRevision atomic.Uint64
	mu                sync.Mutex
	ring              []StreamEvent
	next              uint64
	subs              map[int]streamSubscriber
	seq               int
}

type streamSubscriber struct {
	ch     chan StreamEvent
	accept func(StreamEvent) bool
}

// NewStreamHub returns an empty hub.
func NewStreamHub() *StreamHub {
	var generation [16]byte
	rand.Read(generation[:])
	return &StreamHub{generation: hex.EncodeToString(generation[:]), subs: map[int]streamSubscriber{}}
}

// Publish appends typ/data to the ring and delivers to every subscriber.
// Unknown types are rejected. Delivery is non-blocking: a full subscriber is
// evicted (its channel is closed) so the publisher never waits on a reader.
func (h *StreamHub) Publish(typ string, data json.RawMessage) (StreamEvent, error) {
	if !KnownStreamType(typ) {
		return StreamEvent{}, fmt.Errorf("unknown console event type %q", typ)
	}
	if len(data) == 0 {
		data = json.RawMessage("null")
	}
	h.mu.Lock()
	h.next++
	ev := StreamEvent{ID: h.next, Type: typ, Data: data}
	h.ring = append(h.ring, ev)
	if len(h.ring) > streamRing {
		h.ring = append([]StreamEvent(nil), h.ring[len(h.ring)-streamRing:]...)
	}
	for id, sub := range h.subs {
		if sub.accept != nil && !sub.accept(ev) {
			continue
		}
		select {
		case sub.ch <- ev:
		default:
			delete(h.subs, id)
			close(sub.ch)
		}
	}
	h.mu.Unlock()
	return ev, nil
}

// Subscribers is the number of connected consoles.
func (h *StreamHub) Subscribers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// Subscribe replays up to the latest streamConnCap local events after lastID,
// then delivers live events until cancellation or queue eviction.
func (h *StreamHub) Subscribe(lastID uint64) (<-chan StreamEvent, func()) {
	sub := h.subscribe(lastID, lastID != 0, false, nil, true)
	return sub.ch, sub.cancel
}

type streamSubscription struct {
	ch         chan StreamEvent
	cancel     func()
	replay     []StreamEvent
	checkpoint uint64
	gap        bool
}

// subscribe selects replay and installs the live subscriber under the same lock.
// HTTP drains replay separately so a full replay leaves room for live traffic.
func (h *StreamHub) subscribe(lastID uint64, resume, unknownGeneration bool, accept func(StreamEvent) bool, preload bool) streamSubscription {
	h.mu.Lock()
	defer h.mu.Unlock()
	sub := streamSubscription{ch: make(chan StreamEvent, streamConnCap), checkpoint: h.next, gap: unknownGeneration}
	if resume && lastID <= h.next {
		if len(h.ring) > 0 && lastID < h.ring[0].ID-1 {
			// The evicted range could have included events matching this filter.
			sub.gap = true
		}
		for _, ev := range h.ring {
			if ev.ID > lastID && (accept == nil || accept(ev)) {
				sub.replay = append(sub.replay, ev)
			}
		}
		if excess := len(sub.replay) - streamConnCap; excess > 0 {
			sub.gap = true
			sub.replay = sub.replay[excess:]
		}
		if len(sub.replay) > 0 {
			sub.checkpoint = sub.replay[0].ID - 1
		}
	} else if resume {
		sub.gap = true
	}
	if preload {
		for _, ev := range sub.replay {
			sub.ch <- ev
		}
	}
	id := h.seq
	h.seq++
	h.subs[id] = streamSubscriber{ch: sub.ch, accept: accept}
	sub.cancel = func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if _, ok := h.subs[id]; ok {
			delete(h.subs, id)
			close(sub.ch)
		}
	}
	return sub
}

func (h *StreamHub) cursor(id uint64) string {
	return h.generation + ":" + strconv.FormatUint(id, 10)
}

// StreamHandler serves GET /api/stream behind console authentication.
func StreamHandler(hub *StreamHub) http.Handler {
	return streamHandler(hub, streamHeartbeat, nil)
}

func streamHandler(hub *StreamHub, heartbeat time.Duration, filter func(*http.Request) func(StreamEvent) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeError(w, http.StatusMethodNotAllowed, "method_not_allowed", "use GET")
			return
		}
		if hub == nil {
			writeError(w, http.StatusServiceUnavailable, "unavailable", "live stream is not configured")
			return
		}
		fl, ok := w.(http.Flusher)
		if !ok {
			writeError(w, http.StatusInternalServerError, "streaming_unsupported", "this server cannot stream events")
			return
		}
		var accept func(StreamEvent) bool
		if filter != nil {
			accept = filter(r)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("Connection", "keep-alive")
		w.Header().Set("X-Accel-Buffering", "no")
		serveStreamEvents(w, r, hub, heartbeat, fl, accept)
	})
}

func serveStreamEvents(w http.ResponseWriter, r *http.Request, hub *StreamHub, heartbeat time.Duration, fl http.Flusher, accept func(StreamEvent) bool) {
	raw := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if raw == "" {
		raw = strings.TrimSpace(r.URL.Query().Get("lastEventId"))
	}
	generation, number, qualified := strings.Cut(raw, ":")
	if !qualified {
		number = raw
	}
	lastID, err := strconv.ParseUint(number, 10, 64)
	resume := raw != "" && err == nil && (!qualified || generation == hub.generation)
	sub := hub.subscribe(lastID, resume, raw != "" && (!resume || !qualified), accept, false)
	defer sub.cancel()
	w.WriteHeader(http.StatusOK)
	_, _ = fmt.Fprint(w, "retry: 10000\n\n")
	// Even a quiet connection establishes a cursor. Send a reset before
	// replay so the refresh signal cannot be skipped on the next reconnect.
	typ := "stream.ready"
	if sub.gap {
		typ = "stream.reset"
	}
	writeStreamEvent(w, hub.cursor(sub.checkpoint), StreamEvent{Type: typ})
	fl.Flush()
	for _, ev := range sub.replay {
		if r.Context().Err() != nil {
			return
		}
		writeStreamEvent(w, hub.cursor(ev.ID), ev)
		fl.Flush()
	}
	if heartbeat <= 0 {
		heartbeat = streamHeartbeat
	}
	beat := time.NewTicker(heartbeat)
	defer beat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-beat.C:
			_, _ = fmt.Fprintf(w, ": heartbeat %d\n\n", time.Now().Unix())
			fl.Flush()
		case ev, ok := <-sub.ch:
			if !ok {
				return
			}
			writeStreamEvent(w, hub.cursor(ev.ID), ev)
			fl.Flush()
		}
	}
}

func writeStreamEvent(w http.ResponseWriter, cursor string, ev StreamEvent) {
	_, _ = fmt.Fprintf(w, "id: %s\nevent: %s\n", cursor, ev.Type)
	data := string(ev.Data)
	if data == "" {
		data = "null"
	}
	for _, line := range strings.Split(data, "\n") {
		_, _ = fmt.Fprintf(w, "data: %s\n", line)
	}
	_, _ = fmt.Fprint(w, "\n")
}

// dashboardBody builds the GET /api/dashboard body without serving HTTP, so
// the console stream can push the same payload the dashboard route serves.
func (h *Handler) dashboardBody(r *http.Request) map[string]any {
	body := make(map[string]any)
	if hub := h.deps.ConsoleStream; hub != nil {
		// Stamp the snapshot before reading providers, so a slow read retains
		// its original position even if a newer snapshot finishes first.
		body["dashboardGeneration"] = hub.generation
		body["dashboardRevision"] = hub.dashboardRevision.Add(1)
	}
	providers := h.statusProviders()
	names := make([]string, 0, len(providers))
	access, _ := RequestAccess(r.Context())
	for n := range providers {
		if access.Admins && !administratorStatus(access.AdminsRole, n) {
			continue
		}
		names = append(names, n)
	}
	sort.Strings(names)
	sections := map[string]any{}
	for _, n := range names {
		sections[n] = h.safeStatus(r, providers[n])
	}
	cfg := h.deps.Config.Read()
	steps, complete := h.setupStatus(r)
	plexEnabled := cfg.Frontends == nil || cfg.Frontends["plex"].Enabled
	if !plexEnabled {
		delete(sections, "remote")
		kept := names[:0]
		for _, n := range names {
			if n != "remote" {
				kept = append(kept, n)
			}
		}
		names = kept
	}
	body["sections"] = sections
	body["names"] = names
	body["setupComplete"] = complete
	body["version"] = h.version
	body["plexEnabled"] = plexEnabled
	body["serverName"] = cfg.Server.FriendlyName
	if !access.Admins {
		body["setupSteps"] = steps
		body["configWarnings"] = h.savedConfigWarnings(cfg, nil)
	}
	return body
}

// SnapshotDashboard returns the dashboard payload for contexts without an
// HTTP request, such as the console stream's push path. It performs the same
// provider calls as GET /api/dashboard, so it must only run when pushing a
// change, never on a timer: an idle stream connection costs no database work.
func (h *Handler) SnapshotDashboard(ctx context.Context) map[string]any {
	if ctx == nil {
		ctx = context.Background()
	}
	r, _ := http.NewRequestWithContext(ctx, http.MethodGet, "/api/dashboard", nil)
	return h.dashboardBody(r)
}
