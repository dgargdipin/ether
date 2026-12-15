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
	user     int64
	client   string
	protocol core.Protocol
	key      core.RatingKey
	channel  string
	archive  core.PlaybackArchive
	mvGroup  string
	mvTile   int
}

func makeViewingKey(p core.PlaySession) viewingKey {
	k := viewingKey{
		user:     p.UserID,
		client:   cmp.Or(p.ClientID, p.Client.ClientID),
		protocol: p.Client.Protocol,
		key:      p.Key,
	}
	if p.Client.MultiviewGroup != "" {
		k.mvGroup = p.Client.MultiviewGroup
		k.mvTile = p.Client.MultiviewTile
	}
	if p.LiveChannel != nil {
		k.key = 0
		k.channel = cmp.Or(p.LiveChannel.ID, p.LiveChannel.Name, p.TitleName)
	} else if p.Archive != nil {
		k.archive = *p.Archive
		// A start-over window grows while the programme is still airing.
		if k.archive.ProgrammeID != "" {
			k.archive.Start, k.archive.End = time.Time{}, time.Time{}
		}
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
	if e := p.Experience; e != nil {
		if !e.Pictured && e.StartFailure != "" {
			return 0
		}
		if e.Pictured && e.PicturedAt.After(start) {
			start = e.PicturedAt
		}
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
	if p.LiveChannel != nil || p.Experience == nil || !p.Experience.Pictured {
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
	requested      bool
	requestedAt    time.Time
	pictured       bool
	picturedAt     time.Time
	startPaused    time.Duration
	failure        string
	failureOutcome core.AttemptOutcome
}

// Keep the outcome with the selected failure. A typed refusal can enrich an
// observation of the same failure even when its text is already present.
func (s *viewingStart) noteFailure(reason string, outcome core.AttemptOutcome) bool {
	if preferPlaybackCause(s.failure, reason) != s.failure {
		s.failure, s.failureOutcome = reason, outcome
		return true
	}
	if reason != "" && reason == s.failure && s.failureOutcome.Code == "" && outcome.Code != "" {
		s.failureOutcome = outcome
		return true
	}
	return false
}

func (s *viewingStart) observe(e *core.PlayExperience, outcome core.AttemptOutcome) {
	if e == nil {
		return
	}
	s.requested = s.requested || e.Requested
	s.pictured = s.pictured || e.Pictured
	if !e.RequestedAt.IsZero() && (s.requestedAt.IsZero() || e.RequestedAt.Before(s.requestedAt)) {
		s.requestedAt = e.RequestedAt
	}
	if e.Pictured && !e.PicturedAt.IsZero() && (s.picturedAt.IsZero() || e.PicturedAt.Before(s.picturedAt)) {
		s.picturedAt, s.startPaused = e.PicturedAt, e.StartPaused
	}
	s.noteFailure(e.StartFailure, outcome)
}

// experience is the row's experience: start time from the first request
// to the first picture, a failed start only if no session ever pictured,
// and buffering summed over the sessions.
func (s viewingStart) experience(t viewingPart) *core.PlayExperience {
	if !s.requested && !s.pictured && s.failure == "" {
		return nil
	}
	e := &core.PlayExperience{Requested: s.requested, StartTime: -1, RequestedAt: s.requestedAt, PicturedAt: s.picturedAt, BufferEvents: t.bufferEvents, Buffering: t.buffering}
	if s.pictured {
		e.Pictured = true
		if !s.requestedAt.IsZero() && !s.picturedAt.IsZero() {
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
	ended            viewingPart
	endedIDs         []string
	watched          bool // a timeline said playing
	start            viewingStart
	problem          bool
	written          bool
	refusalOnly      bool
	latest           playSnapshot
	pendingStops     map[string]uint64
	persistedVersion uint64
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
	byKey        map[viewingKey]*viewing
	bySession    map[string]*viewing
	pendingStops map[string]*viewing
	version      uint64
}

func newViewings() *viewings {
	return &viewings{byKey: map[viewingKey]*viewing{}, bySession: map[string]*viewing{}, pendingStops: map[string]*viewing{}}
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
		start.observe(live.Experience, live.AttemptOutcome)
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
func (vs *viewings) observe(p core.PlaySession, now time.Time, ended bool, problem string, refusal bool) (playSnapshot, string, *viewing, bool) {
	if v := vs.pendingStops[p.ID]; v != nil {
		// The stop was already folded. A retry writes the same cumulative
		// state or a later observation that includes it.
		return v.latest, v.row, v, ended
	}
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
			if refusal {
				// The event bus groups retries from the first failure.
				// Keep that window separate from normal viewing continuity.
				const refusalWindow = 45 * time.Second
				if cur.refusalOnly && (p.ID == cur.row || !at.Before(cur.started) && at.Before(cur.started.Add(refusalWindow))) {
					return cur.refusalRecord(p, at, problem), cur.row, nil, true
				}
				if !cur.refusalOnly && cur.written {
					if cur.latest.measure.startFailed == 1 && !cur.start.pictured &&
						!at.Before(cur.started) && !begin.After(cur.last.Add(refusalWindow)) {
						if !cur.start.noteFailure(problem, p.AttemptOutcome) {
							return playSnapshot{}, cur.row, nil, false
						}
						cur.latest.problem, cur.latest.measure.startFailure = cur.start.failure, cur.start.failure
						cur.latest.p.AttemptOutcome = cur.start.failureOutcome
						return cur.latest, cur.row, nil, true
					}
					// A separate refusal must not detach an existing active viewing.
					return attemptSnapshot(p, at, problem), p.ID, nil, true
				}
			}
			if cur.endedPart(p.ID) {
				return playSnapshot{}, cur.row, nil, false
			}
			if !refusal && !begin.Before(cur.started.Add(-viewingWindow)) && !begin.After(cur.last.Add(viewingWindow)) {
				v = cur
			}
		}
		if v == nil {
			if cur := vs.byKey[k]; cur != nil {
				vs.forget(cur)
			}
			vs.evict()
			v = &viewing{row: p.ID, k: k, started: begin, last: at, refusalOnly: refusal, live: map[string]viewingPart{}}
			vs.byKey[k] = v
		}
		if refusal {
			return v.refusalRecord(p, at, problem), v.row, nil, true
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
		if problem == "" || p.Experience != nil && p.Experience.Pictured {
			part.watchedMS = max(part.watchedMS, liveWatchedMS(p, at))
		}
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
	v.start.observe(p.Experience, p.AttemptOutcome)
	if problem != "" && !v.start.pictured {
		v.start.noteFailure(problem, p.AttemptOutcome)
	}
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
	if !v.written && !v.problem && v.start.failure == "" && !v.watched && t.bytes < viewingMinBytes && !(ended && p.PlaybackInfoRead) {
		// A probe or an unread preparation: no history yet. The viewing is
		// kept for the window so the open that plays continues it.
		return playSnapshot{}, v.row, nil, false
	}
	v.written = true
	v.refusalOnly = false

	row := p
	row.ID, row.UserID, row.Key, row.ClientID = v.row, v.k.user, v.k.key, v.k.client
	row.StartedAt = v.started
	row.BytesServed, row.Failovers, row.DownFailovers = t.bytes, t.failovers, t.downFailovers
	row.Experience = v.start.experience(t)
	if !v.start.pictured && !v.start.failureOutcome.IsZero() {
		row.AttemptOutcome = v.start.failureOutcome
	}
	if isLive {
		row.Key = 0
		row.Info.Duration = 0
		if row.TitleName == "" {
			row.TitleName = p.LiveChannel.Name
		}
	}
	vs.version++
	r := playSnapshot{
		at: at, version: vs.version, live: isLive, ended: len(v.live) == 0,
		watchedMS: t.watchedMS, completed: t.completed, chapters: p.ProbedChapterCount(),
		measure:   measure(&row, cmp.Or(liveRelease(&p), v.latest.measure.release)),
		releaseID: cmp.Or(p.SourceReleaseID(), v.latest.releaseID),
		delivery:  v.latest.delivery,
	}
	if isLive {
		r.channelID = cmp.Or(p.LiveChannel.ID, p.LiveChannel.Name)
		r.channelName = cmp.Or(p.LiveChannel.Name, row.TitleName)
		r.channelNumber = p.LiveChannel.Number
		if provider := p.LiveChannel.Provider; provider != nil {
			r.liveSourceName, r.liveLoginLabel, r.liveLoginNumber = provider.SourceName, provider.LoginLabel, provider.LoginNumber
		}
	}
	if p.PlaybackInfoRead && r.ended && row.BytesServed == 0 && r.measure.pictured == 0 {
		r.measure.startFailed = 1
	}
	r.problem = clampTimelineText(r.measure.startFailure)
	if r.measure.pictured == 1 {
		r.problem = problem
	}
	if r.problem == "" && !(v.latest.measure.startFailed == 1 && r.measure.pictured == 1) {
		r.problem = v.latest.problem
	}
	if r.delivery == nil && r.measure.startFailed == 0 && !isLive && row.Key.Valid() && t.bytes >= viewingMinBytes &&
		(row.Client.Protocol == "stremio" || row.Client.Protocol == "xtream") {
		r.delivery = &viewingDelivery{id: row.ID, viewer: row.UserID, key: row.Key, protocol: row.Client.Protocol, started: row.StartedAt}
	}
	// Keep only the session fields the SQL writer reads. Media and live
	// provider facts above are captured before their source can change.
	r.p = core.PlaySession{
		ID: row.ID, UserID: row.UserID, Key: row.Key, ClientID: row.ClientID,
		Username: row.Username, TitleName: row.TitleName, StartedAt: row.StartedAt,
		AttemptOutcome: row.AttemptOutcome,
		Screen:         row.Screen, Decision: row.Decision, DecisionAudioCopy: row.DecisionAudioCopy, QualityFallback: row.QualityFallback,
		BytesServed: row.BytesServed, Failovers: row.Failovers, DownFailovers: row.DownFailovers,
		Info: core.MediaInfo{Duration: row.Info.Duration}, Origin: row.Origin, SourceIndexer: row.SourceIndexer,
		Client: core.ClientCaps{
			ClientID: row.Client.ClientID, Device: row.Client.Device, DeviceName: row.Client.DeviceName,
			Product: row.Client.Product, Platform: row.Client.Platform, Protocol: row.Client.Protocol,
			Model: row.Client.Model, ClientIP: row.Client.ClientIP,
		},
	}
	v.latest = r
	if ended {
		if v.pendingStops == nil {
			v.pendingStops = make(map[string]uint64)
		}
		v.pendingStops[p.ID] = r.version
		vs.pendingStops[p.ID] = v
	}
	return r, v.row, v, true
}

func (vs *viewings) acknowledge(v *viewing, version uint64) {
	for id, stopVersion := range v.pendingStops {
		if stopVersion <= version {
			delete(v.pendingStops, id)
			delete(vs.pendingStops, id)
		}
	}
}

func (v *viewing) refusalRecord(p core.PlaySession, at time.Time, problem string) playSnapshot {
	if at.After(v.last) {
		v.last = at
	}
	p.ID, p.StartedAt = v.row, v.started
	// Keep the row anchored to the first request, including its timeline.
	elapsed := max(0, at.Sub(v.started).Milliseconds())
	v.start.noteFailure(cmp.Or(problem, p.Experience.StartFailure), p.AttemptOutcome)
	p.AttemptOutcome = v.start.failureOutcome
	p.Experience = &core.PlayExperience{AttemptMS: &elapsed, StartFailure: v.start.failure}
	return attemptSnapshot(p, at, v.start.failure)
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
