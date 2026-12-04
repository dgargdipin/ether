package stats

import (
	"cmp"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
)

// One press of Play is one history row, as on a real PMS. Clients do not
// open media once: Apple TV, Plex HTPC and Android TV send HEAD and range
// probes, a decision and a start, and reopen after a seek, a track change
// or a stalled read. Each of those may prepare its own playback session.
// A viewing coalesces the sessions of one viewer, client and title that
// open within viewingWindow of its last activity into a single row, and a
// row is written only once the viewing has delivered media or failed.
const (
	// viewingWindow is the play-session window: a session that opens this
	// soon after the viewing's last activity continues it.
	viewingWindow = 5 * time.Minute
	// viewingMinBytes is delivered media that proves a viewing rather than a
	// probe. Container probes read headers, cues and a few range bytes; a
	// second of any real stream is larger.
	viewingMinBytes = 1 << 20
	// maxViewings bounds the in-memory viewings. They are this node's live
	// and recently ended plays; the oldest ended ones go first.
	maxViewings = 4096
	// maxEndedParts bounds the ended session ids a viewing remembers so a
	// sample racing a stop cannot reopen it.
	maxEndedParts = 64
)

type viewingKey struct {
	user    int64
	client  string
	key     core.RatingKey
	channel string
	mvGroup string
	mvTile  int
}

func makeViewingKey(p core.PlaySession) viewingKey {
	k := viewingKey{
		user:   p.UserID,
		client: cmp.Or(p.ClientID, p.Client.ClientID),
		key:    p.Key,
	}
	if p.Client.MultiviewGroup != "" {
		k.mvGroup = p.Client.MultiviewGroup
		k.mvTile = p.Client.MultiviewTile
	}
	if p.LiveChannel != nil {
		k.key = 0
		k.channel = cmp.Or(p.LiveChannel.ID, p.LiveChannel.Name, p.TitleName)
	} else if k.key == 0 {
		k.channel = p.TitleName
	}
	return k
}

func liveWatchedMS(p core.PlaySession, end time.Time) int64 {
	if p.LiveChannel == nil || (p.ViewerState != "playing" && p.BytesServed <= 0) {
		return 0
	}
	start := p.StartedAt
	if e := p.Experience; e != nil && e.Pictured && !e.PicturedAt.IsZero() && (start.IsZero() || e.PicturedAt.After(start)) {
		start = e.PicturedAt
	}
	if start.IsZero() {
		return 0
	}
	return max(0, end.Sub(start).Milliseconds())
}

// vodWatchedMS is how long the viewer watched a VOD session by its own
// timeline reports (core.PlaySession.Watched); live air time is measured by
// liveWatchedMS instead.
func vodWatchedMS(p core.PlaySession) int64 {
	if p.LiveChannel != nil {
		return 0
	}
	return p.Watched.Milliseconds()
}

// vodCompleted reports a VOD session its viewer played past the watched
// threshold of its probed duration. An estimated duration cannot establish
// completion.
func vodCompleted(p core.PlaySession) bool {
	return p.LiveChannel == nil && !p.Info.Estimated && state.ReachedWatchedThreshold(p.PlayedTo, p.Info.Duration)
}

type viewingPart struct {
	bytes         int64
	watchedMS     int64
	completed     bool
	failovers     int
	downFailovers int
	// Mid-play buffering of the session (its counters only grow).
	bufferEvents int
	buffering    time.Duration
}

func (p viewingPart) add(o viewingPart) viewingPart {
	p.bytes += o.bytes
	p.watchedMS += o.watchedMS
	p.completed = p.completed || o.completed
	p.failovers += o.failovers
	p.downFailovers += o.downFailovers
	p.bufferEvents += o.bufferEvents
	p.buffering += o.buffering
	return p
}

// viewingStart is the viewing's start experience across its sessions: the
// first play request, the first picture, and why a start failed.
type viewingStart struct {
	requested   bool
	requestedAt time.Time
	picturedAt  time.Time
	startPaused time.Duration
	failure     string
}

func (s *viewingStart) observe(e *core.PlayExperience) {
	if e == nil {
		return
	}
	s.requested = s.requested || e.Requested
	if !e.RequestedAt.IsZero() && (s.requestedAt.IsZero() || e.RequestedAt.Before(s.requestedAt)) {
		s.requestedAt = e.RequestedAt
	}
	if e.Pictured && !e.PicturedAt.IsZero() && (s.picturedAt.IsZero() || e.PicturedAt.Before(s.picturedAt)) {
		s.picturedAt, s.startPaused = e.PicturedAt, e.StartPaused
	}
	if e.StartFailure != "" {
		s.failure = e.StartFailure
	}
}

// experience is the row's experience: start time from the first request
// to the first picture, a failed start only if no session ever pictured,
// and buffering summed over the sessions.
func (s viewingStart) experience(t viewingPart) *core.PlayExperience {
	if !s.requested {
		return nil
	}
	e := &core.PlayExperience{Requested: true, StartTime: -1, RequestedAt: s.requestedAt, PicturedAt: s.picturedAt, BufferEvents: t.bufferEvents, Buffering: t.buffering}
	if !s.picturedAt.IsZero() {
		e.Pictured = true
		if !s.requestedAt.IsZero() {
			e.StartTime = max(0, s.picturedAt.Sub(s.requestedAt)-s.startPaused)
		}
	} else {
		e.StartFailure = s.failure
	}
	return e
}

type viewing struct {
	row     string // stats_plays.id: the first session's id
	k       viewingKey
	started time.Time
	last    time.Time
	live    map[string]viewingPart
	// ended folds sessions that stopped; endedIDs keeps their ids (bounded)
	// so a late sample does not reopen the viewing as a new session.
	ended        viewingPart
	endedIDs     []string
	watched      bool // a timeline said playing
	start        viewingStart
	problem      bool
	written      bool
	deliveredVOD bool
}

func (v *viewing) totals() viewingPart {
	t := v.ended
	for _, p := range v.live {
		t = t.add(p)
	}
	return t
}

func (v *viewing) endedPart(id string) bool {
	for _, e := range v.endedIDs {
		if e == id {
			return true
		}
	}
	return false
}

// liveViewing snapshots a live session's coalesced row and totals without
// mutating viewing state on a read request.
type liveViewing struct {
	row     string
	started time.Time
	totals  viewingPart
	exp     *core.PlayExperience
}

// viewings maps playback sessions onto rows. The caller holds Service.vmu.
type viewings struct {
	byKey     map[viewingKey]*viewing
	bySession map[string]*viewing
}

func newViewings() *viewings {
	return &viewings{byKey: map[viewingKey]*viewing{}, bySession: map[string]*viewing{}}
}

// lookup finds the viewing a live session belongs to (by session id, or by
// viewer/client/title when a live session has not yet been sampled). Ended
// secondary sessions return ok=false so they never masquerade as rows.
func (vs *viewings) lookup(id string, live *core.PlaySession, now time.Time) (liveViewing, bool) {
	v := vs.bySession[id]
	if v == nil && live != nil {
		k := makeViewingKey(*live)
		if cur := vs.byKey[k]; cur != nil && !cur.endedPart(id) && !now.After(cur.last.Add(viewingWindow)) {
			v = cur
		}
	}
	if v == nil {
		return liveViewing{}, false
	}
	t := v.ended
	seen := false
	for sid, part := range v.live {
		if live != nil && sid == live.ID {
			seen = true
			part.bytes = max(part.bytes, live.BytesServed)
			part.watchedMS = max(part.watchedMS, liveWatchedMS(*live, now), vodWatchedMS(*live))
			part.completed = part.completed || vodCompleted(*live)
			part.failovers = max(part.failovers, live.Failovers)
			part.downFailovers = max(part.downFailovers, live.DownFailovers)
			if e := live.Experience; e != nil {
				part.bufferEvents = max(part.bufferEvents, e.BufferEvents)
				part.buffering = max(part.buffering, e.Buffering)
			}
		}
		t = t.add(part)
	}
	if live != nil && !seen {
		part := viewingPart{
			bytes:         live.BytesServed,
			watchedMS:     max(liveWatchedMS(*live, now), vodWatchedMS(*live)),
			completed:     vodCompleted(*live),
			failovers:     live.Failovers,
			downFailovers: live.DownFailovers,
		}
		if e := live.Experience; e != nil {
			part.bufferEvents = e.BufferEvents
			part.buffering = e.Buffering
		}
		t = t.add(part)
	}
	start := v.start
	if live != nil {
		start.observe(live.Experience)
	}
	started := v.started
	if live != nil && !live.StartedAt.IsZero() && (started.IsZero() || live.StartedAt.Before(started)) {
		started = live.StartedAt
	}
	return liveViewing{row: v.row, started: started, totals: t, exp: start.experience(t)}, true
}

// observe folds one session observation into its viewing. It returns the
// row-level record to write, the viewing's canonical row ID, and ok=false
// when nothing should be written yet (a probe, a prepared source nobody
// read) or the observation is stale (a sample of a session that already
// stopped).
func (vs *viewings) observe(p core.PlaySession, now time.Time, ended bool, problem string) (playRecord, string, bool) {
	isLive := p.LiveChannel != nil
	begin := p.StartedAt
	if begin.IsZero() {
		begin = now
	}
	at := now
	if isLive && ended && !p.LastActive.IsZero() && p.LastActive.Before(at) && !p.LastActive.Before(begin) {
		at = p.LastActive
	}
	v := vs.bySession[p.ID]
	if v == nil {
		k := makeViewingKey(p)
		if cur := vs.byKey[k]; cur != nil {
			if cur.endedPart(p.ID) {
				return playRecord{}, cur.row, false
			}
			if !begin.Before(cur.started.Add(-viewingWindow)) && !begin.After(cur.last.Add(viewingWindow)) {
				v = cur
			}
		}
		if v == nil {
			if cur := vs.byKey[k]; cur != nil {
				vs.forget(cur)
			}
			vs.evict()
			v = &viewing{row: p.ID, k: k, started: begin, last: at, live: map[string]viewingPart{}}
			vs.byKey[k] = v
		}
		// A stop can be the first word of a session that started and ended
		// between samples; it is folded in without being tracked as live.
		if !ended {
			vs.bySession[p.ID] = v
		}
	}
	if begin.Before(v.started) {
		v.started = begin
	}
	if at.After(v.last) {
		v.last = at
	}
	part := v.live[p.ID]
	part.bytes = max(part.bytes, p.BytesServed)
	if isLive {
		part.watchedMS = max(part.watchedMS, liveWatchedMS(p, at))
	} else {
		part.watchedMS = max(part.watchedMS, vodWatchedMS(p))
		part.completed = part.completed || vodCompleted(p)
	}
	part.failovers = max(part.failovers, p.Failovers)
	part.downFailovers = max(part.downFailovers, p.DownFailovers)
	if e := p.Experience; e != nil {
		part.bufferEvents = max(part.bufferEvents, e.BufferEvents)
		part.buffering = max(part.buffering, e.Buffering)
	}
	v.start.observe(p.Experience)
	if ended {
		delete(v.live, p.ID)
		delete(vs.bySession, p.ID)
		v.ended = v.ended.add(part)
		v.endedIDs = append(v.endedIDs, p.ID)
		if len(v.endedIDs) > maxEndedParts {
			v.endedIDs = v.endedIDs[len(v.endedIDs)-maxEndedParts:]
		}
	} else {
		v.live[p.ID] = part
	}
	if p.ViewerState == "playing" {
		v.watched = true
	}
	if problem != "" {
		v.problem = true
	}
	t := v.totals()
	if !v.written && !v.problem && !v.watched && t.bytes < viewingMinBytes {
		// A probe or an unread preparation: no history yet. The viewing is
		// kept for the window so the open that plays continues it.
		return playRecord{}, v.row, false
	}
	v.written = true
	deliveredVOD := !v.deliveredVOD && !isLive && p.Key.Valid() &&
		(p.Client.Protocol == "stremio" || p.Client.Protocol == "xtream") && t.bytes >= viewingMinBytes
	v.deliveredVOD = v.deliveredVOD || deliveredVOD
	row := p
	row.ID, row.UserID, row.Key, row.ClientID = v.row, v.k.user, v.k.key, v.k.client
	row.StartedAt = v.started
	row.BytesServed, row.Failovers, row.DownFailovers = t.bytes, t.failovers, t.downFailovers
	row.Experience = v.start.experience(t)
	if isLive {
		row.Key = 0
		row.Info.Duration = 0
		if row.TitleName == "" {
			row.TitleName = p.LiveChannel.Name
		}
	}
	row.Source, row.Resolution = nil, nil
	return playRecord{p: row, at: at, ended: len(v.live) == 0, problem: problem, watchedMS: t.watchedMS, completed: t.completed, deliveredVOD: deliveredVOD}, v.row, true
}

func (vs *viewings) forget(v *viewing) {
	if vs.byKey[v.k] == v {
		delete(vs.byKey, v.k)
	}
	for id := range v.live {
		if vs.bySession[id] == v {
			delete(vs.bySession, id)
		}
	}
}

// evict keeps the map bounded: ended viewings past the window go first,
// then the least recently active ended one. Live viewings are never
// dropped; the server's stream limits bound them.
func (vs *viewings) evict() {
	if len(vs.byKey) < maxViewings {
		return
	}
	var oldest *viewing
	for _, v := range vs.byKey {
		if len(v.live) > 0 {
			continue
		}
		if oldest == nil || v.last.Before(oldest.last) {
			oldest = v
		}
	}
	if oldest != nil {
		vs.forget(oldest)
	}
}

// prune drops ended viewings whose window has passed.
func (vs *viewings) prune(now time.Time) {
	for _, v := range vs.byKey {
		if len(v.live) == 0 && now.Sub(v.last) > viewingWindow {
			vs.forget(v)
		}
	}
}
