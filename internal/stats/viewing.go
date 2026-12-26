package stats

import (
	"cmp"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
)

// One press of Play is one history row, as on a real PMS. Clients do not
// open media once: Apple TV, Plex HTPC and Android TV send HEAD and range
// probes, a decision and a start, and reopen after a seek, a track change
// or a stalled read. Each of those may prepare its own playback session.
// A viewing coalesces the sessions of one viewer, client and title that
// open within viewingWindow of its last activity into a single row unless
// a separate failed attempt or a new Plex play breaks continuity. A row is
// written only once the viewing has delivered media or failed.
const (
	// viewingWindow is the play-session window: a session that opens this
	// soon after the viewing's last activity continues it.
	viewingWindow = 5 * time.Minute
	// Match the event bus retry window, anchored to the first failure.
	refusalWindow = 45 * time.Second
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
	refusal  bool
	canceled bool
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

func refusalKey(k viewingKey) viewingKey {
	k.refusal = true
	return k
}

func liveWatchedMS(p core.PlaySession, end time.Time) int64 {
	if p.LiveChannel == nil || (p.ViewerState != "playing" && !p.MediaDelivered()) {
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
	redirectConfirmed bool
	bytes             int64
	watchedMS         int64
	completed         bool
	failovers         int
	downFailovers     int
	// Mid-play buffering of the session (its counters only grow).
	bufferEvents int
	buffering    time.Duration
}

func (p viewingPart) add(o viewingPart) viewingPart {
	p.bytes += o.bytes
	p.redirectConfirmed = p.redirectConfirmed || o.redirectConfirmed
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
	// newPlayAt is the latest Play pressed again after an attempt that
	// never showed a picture; earlier requests are that attempt's.
	newPlayAt      time.Time
	pictured       bool
	startupStalled bool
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
	if reason == s.failure && !hasOutcomeCause(s.failureOutcome) && hasOutcomeCause(outcome) {
		s.failureOutcome = outcome
		return true
	}
	return false
}

func hasOutcomeCause(outcome core.AttemptOutcome) bool {
	return outcome.Code != "" || outcome.Detail != ""
}

func (s viewingStart) hasFailureCause() bool {
	return s.failure != "" || hasOutcomeCause(s.failureOutcome)
}

func (s viewingStart) matchesFailureCause(reason string, outcome core.AttemptOutcome) bool {
	if s.failureOutcome.Code != "" && outcome.Code != "" {
		return s.failureOutcome.Code == outcome.Code
	}
	reason = cmp.Or(reason, outcome.Detail)
	return reason != "" && reason == cmp.Or(s.failure, s.failureOutcome.Detail)
}

func (s *viewingStart) observe(e *core.PlayExperience, outcome core.AttemptOutcome) {
	if e == nil {
		return
	}
	if e.NewPlayAt.After(s.newPlayAt) && (s.picturedAt.IsZero() || s.picturedAt.After(e.NewPlayAt)) {
		// The viewer pressed Play again after an attempt that showed no
		// picture: the row's start counts from that Play, not from the
		// abandoned attempt's first request. A row that already showed a
		// picture before it keeps its measured start.
		s.newPlayAt, s.requestedAt = e.NewPlayAt, time.Time{}
	}
	s.requested = s.requested || e.Requested
	s.pictured = s.pictured || e.Pictured
	s.startupStalled = s.startupStalled || e.StartupStalled || e.Buffering >= 3*time.Second
	if !e.RequestedAt.IsZero() && !e.RequestedAt.Before(s.newPlayAt) && (s.requestedAt.IsZero() || e.RequestedAt.Before(s.requestedAt)) {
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
	row           string // stats_plays.id: the first session's id
	k             viewingKey
	started       time.Time
	last          time.Time
	plexStoppedAt time.Time
	live          map[string]viewingPart
	// ended folds sessions that stopped; endedIDs keeps their ids (bounded)
	// so a late sample does not reopen the viewing as a new session.
	ended    viewingPart
	endedIDs []string
	watched  bool // a timeline said playing
	// wakeChecked records that a paused-wake continuation lookup already
	// ran for this viewing with a known position and found no row to
	// continue, so later samples do not query again.
	wakeChecked      bool
	start            viewingStart
	problem          bool
	written          bool
	latest           playSnapshot
	recoverCancel    *cancellationRecovery
	lastFailedOpen   failedOpen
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

func (v *viewing) advancedPlayback() bool {
	return v.latest.watchedMS > 0 || v.latest.completed
}

func sessionAdvancedPlayback(p core.PlaySession) bool {
	// Watched accumulates verified playhead motion. PlayedTo can also
	// establish completion, but a resume offset alone is not motion.
	return p.Watched > 0 || vodCompleted(p)
}

func sessionStartedPlayback(p core.PlaySession) bool {
	return sessionAdvancedPlayback(p) || (p.Experience != nil && p.Experience.Pictured)
}

func requestedAt(p core.PlaySession) time.Time {
	if p.Experience != nil {
		return p.Experience.RequestedAt
	}
	return time.Time{}
}

func startFailureReason(p core.PlaySession, problem string) string {
	if p.Experience != nil {
		problem = cmp.Or(problem, p.Experience.StartFailure)
	}
	return cmp.Or(problem, p.AttemptOutcome.Detail)
}

func failedBeforePlayback(p core.PlaySession, ended bool, problem string) bool {
	return !sessionAdvancedPlayback(p) &&
		(startFailureReason(p, problem) != "" || hasOutcomeCause(p.AttemptOutcome) || p.AttemptOutcome.State == core.AttemptFailed ||
			(ended && p.PlaybackInfoRead && !p.MediaDelivered() && (p.Experience == nil || !p.Experience.PausedOpen)))
}

func continuesViewing(cur, burst *viewing, p core.PlaySession, begin time.Time, ended bool, problem string) bool {
	if cur == nil || begin.Before(cur.started.Add(-viewingWindow)) || begin.After(cur.last.Add(viewingWindow)) {
		return false
	}
	if p.Client.Protocol == "plex" && p.LiveChannel == nil {
		// A new explicit pick after the previous source ended is a new play
		// even if Apple TV didn't send a stop before closing that source.
		newPick := cur.latest.ended && cur.written && begin.After(cur.last) &&
			p.VersionPick != "" && p.VersionPick != cur.latest.p.VersionPick
		if newPick || (!cur.plexStoppedAt.IsZero() && begin.After(cur.plexStoppedAt)) {
			return false
		}
	}
	if burst != nil && cur.started.Before(burst.started) && !begin.Before(burst.started) {
		return false
	}
	failed := failedBeforePlayback(p, ended, problem)
	if cur.advancedPlayback() {
		return !failed
	}
	if cur.start.hasFailureCause() {
		if failed {
			// Repeated terminal failures with the same cause form one burst.
			return begin.Before(cur.started.Add(refusalWindow)) &&
				cur.start.matchesFailureCause(startFailureReason(p, problem), p.AttemptOutcome)
		}
		if ended && p.Experience != nil && p.Experience.PausedOpen {
			return false
		}
		// Keep folding reopen churn that never advances. A separate play
		// that advances gets its own row and its own startup timing.
		return !sessionAdvancedPlayback(p)
	}
	if cur.latest.historyFailedStart() {
		return !failed && begin.Before(cur.last.Add(refusalWindow))
	}
	return true
}

type failedOpen struct {
	id, clientAttempt   string
	started, begin, end time.Time
}

func failedOpenFrom(p core.PlaySession, begin, at time.Time) failedOpen {
	return failedOpen{id: strings.TrimPrefix(p.ID, refusalRowPrefix), clientAttempt: p.Client.ClientAttemptID, started: begin, begin: cmp.Or(requestedAt(p), begin), end: at}
}

// The viewing key already identifies the viewer, device and title. Match
// reports of one open by session ID or by overlapping request times, even
// when playback and admission classify the failure differently.
func (f failedOpen) matches(other failedOpen) bool {
	if f.id == "" {
		return false
	}
	return f.id == other.id || f.started.Unix() == other.started.Unix() || f.begin.Unix() == other.begin.Unix() ||
		(!f.begin.After(other.end) && !other.begin.After(f.end) &&
			other.begin.Before(f.begin.Add(refusalWindow)) && f.begin.Before(other.begin.Add(refusalWindow)))
}

func (f failedOpen) sameDelivery(other failedOpen) bool {
	return f.clientAttempt != "" && f.clientAttempt == other.clientAttempt &&
		f.end.Sub(other.end).Abs() < refusalWindow
}

func cancellationMatchesRetry(request, canceledAt time.Time) bool {
	return !request.Before(canceledAt) && request.Before(canceledAt.Add(refusalWindow))
}

func (v *viewing) endedPart(id string) bool {
	for _, e := range v.endedIDs {
		if e == id {
			return true
		}
	}
	return false
}

// Find the other report even if one surface used a different protocol label
// for the same device. Keep protocol in ordinary playback and retry keys.
func (vs *viewings) matchingFailedViewing(key viewingKey, open failedOpen) *viewing {
	matches := func(v *viewing) bool {
		return v != nil && !v.start.pictured && !v.advancedPlayback() && v.lastFailedOpen.matches(open)
	}
	if v := vs.byKey[key]; matches(v) {
		return v
	}
	if key.client == "" || key.user == 0 {
		return nil
	}
	key.protocol = ""
	var best *viewing
	for k, v := range vs.byKey {
		k.protocol = ""
		if k == key && matches(v) && (best == nil || v.lastFailedOpen.end.After(best.lastFailedOpen.end)) {
			best = v
		}
	}
	return best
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
		if cur := vs.byKey[k]; cur != nil && !cur.endedPart(id) && !now.After(cur.last.Add(viewingWindow)) &&
			(!cur.start.hasFailureCause() || cur.advancedPlayback()) &&
			continuesViewing(cur, vs.byKey[refusalKey(k)], *live, cmp.Or(live.StartedAt, now), false, "") {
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
			part.redirectConfirmed = part.redirectConfirmed || live.RedirectConfirmed()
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
			bytes:             live.BytesServed,
			redirectConfirmed: live.RedirectConfirmed(),
			watchedMS:         max(liveWatchedMS(*live, now), vodWatchedMS(*live)),
			completed:         vodCompleted(*live),
			failovers:         live.Failovers,
			downFailovers:     live.DownFailovers,
		}
		if e := live.Experience; e != nil {
			part.bufferEvents = e.BufferEvents
			part.buffering = e.Buffering
		}
		t = t.add(part)
	}
	start := v.start
	if live != nil {
		start.pictured = start.pictured || live.Watched > 0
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
	pausedOpen := p.Experience != nil && p.Experience.PausedOpen
	begin := p.StartedAt
	if begin.IsZero() {
		begin = now
	}
	at := now
	if isLive && ended && !p.LastActive.IsZero() && p.LastActive.Before(at) && !p.LastActive.Before(begin) {
		at = p.LastActive
	}
	v := vs.bySession[p.ID]
	k := makeViewingKey(p)
	rk := refusalKey(k)
	cancelKey := rk
	cancelKey.canceled = true
	cancel := vs.byKey[cancelKey]
	open := failedOpenFrom(p, begin, at)
	burst := vs.byKey[rk]
	if refusal && p.AttemptOutcome.Code == core.PlaybackAlreadyStoppedCode &&
		burst == nil && cancel != nil && cancel.lastFailedOpen.sameDelivery(open) {
		// A late stream request supplies the reason for this same canceled
		// delivery. Upgrade its History row so it records the actual refusal.
		delete(vs.byKey, cancelKey)
		cancel.k = rk
		if retry := vs.byKey[k]; retry != nil && retry.recoverCancel == cancel.recoverCancel {
			retry.recoverCancel = nil
		}
		cancel.recoverCancel = nil
		vs.byKey[rk] = cancel
		if at.Before(cancel.last) {
			at = cancel.last
		}
		return cancel.refusalRecord(p, at, problem), cancel.row, nil, true
	}
	if refusal && canceledBeforeDelivery(p, problem) {
		if burst != nil && burst.start.failureOutcome.Code == core.PlaybackAlreadyStoppedCode && burst.lastFailedOpen.sameDelivery(open) {
			return playSnapshot{}, burst.row, nil, false
		}
		sessionID := strings.TrimPrefix(p.ID, refusalRowPrefix)
		if bound := vs.bySession[sessionID]; bound != nil && bound.live[sessionID].bytes > 0 {
			return playSnapshot{}, "", nil, false
		}
		vs.detachCanceledProbe(sessionID)
		retry := vs.byKey[k]
		retryMatches := retry != nil && cancellationMatchesRetry(cmp.Or(retry.start.requestedAt, retry.started), at)
		if retryMatches && retry.advancedPlayback() {
			// An attempt event can arrive after the retry already played.
			return playSnapshot{}, "", nil, false
		}
		// Cancellations have their own burst, even when an actual refusal
		// is reported for the same title and device.
		if cancel == nil || (p.ID != cancel.row && (at.Before(cancel.started) || !at.Before(cancel.started.Add(refusalWindow)))) {
			vs.evict()
			cancel = &viewing{row: p.ID, k: cancelKey, started: begin, last: at, recoverCancel: &cancellationRecovery{id: p.ID}}
			vs.byKey[cancelKey] = cancel
		}
		if retryMatches {
			retry.recoverCancel = cancel.recoverCancel
		}
		r := cancel.refusalRecord(p, at, problem)
		r.cancellation = cancel.recoverCancel
		return r, cancel.row, nil, true
	}
	var matchingRefusal *viewing
	if !refusal && failedBeforePlayback(p, ended, problem) && (v == nil || !v.written) {
		matchingRefusal = vs.matchingFailedViewing(rk, open)
		if v != nil && matchingRefusal != nil {
			// A prepared session may be bound before either failure report.
			// Its unread row can still adopt the already-recorded refusal.
			v.row, v.started = matchingRefusal.row, matchingRefusal.started
			v.start.noteFailure(matchingRefusal.start.failure, matchingRefusal.start.failureOutcome)
			vs.forget(matchingRefusal)
		}
	}
	if v == nil {
		cur := vs.byKey[k]
		burst := vs.byKey[rk]
		if refusal {
			// A session failure and an admission refusal can describe the
			// same failed start. Enrich that row if playback never began.
			if matched := vs.matchingFailedViewing(k, open); matched != nil && matched.latest.measure.startFailed == 1 {
				cur := matched
				if !cur.start.noteFailure(problem, p.AttemptOutcome) {
					return playSnapshot{}, cur.row, nil, false
				}
				vs.version++
				cur.latest.version = vs.version
				cur.latest.problem, cur.latest.measure.startFailure = cur.start.failure, cur.start.failure
				cur.latest.p.AttemptOutcome = cur.start.failureOutcome
				return cur.latest, cur.row, cur, true
			}
			if burst != nil && p.ID != burst.row && at.Before(burst.started) {
				return attemptSnapshot(p, at, problem), p.ID, nil, true
			}
			restarted := burst != nil && cur != nil && cur.advancedPlayback() &&
				cur.started.After(burst.started) && !begin.Before(cur.started)
			if burst == nil || (p.ID != burst.row && (restarted || !at.Before(burst.started.Add(refusalWindow)))) {
				vs.evict()
				burst = &viewing{row: p.ID, k: rk, started: begin, last: at}
				vs.byKey[rk] = burst
			}
			return burst.refusalRecord(p, at, problem), burst.row, nil, true
		}
		if cur != nil && cur.endedPart(p.ID) {
			return playSnapshot{}, cur.row, nil, false
		}
		boundary := burst
		if cancel != nil && (boundary == nil || cancel.started.After(boundary.started)) {
			boundary = cancel
		}
		if matchingRefusal == nil && continuesViewing(cur, boundary, p, begin, ended, problem) {
			if !ended && !failedBeforePlayback(p, ended, problem) &&
				((cur.start.hasFailureCause() && !cur.advancedPlayback()) ||
					(!sessionStartedPlayback(p) && (cur.advancedPlayback() || !p.MediaDelivered()))) {
				// Wait to alias a new open until it delivers or stops. A
				// startup error on that open needs its own row and timeline.
				return playSnapshot{}, "", nil, false
			}
			v = cur
		}
		if v == nil {
			vs.evict()
			rowID := p.ID
			started := begin
			var start viewingStart
			// A refusal can arrive before its matching failed session.
			// Only a failed start may adopt the refusal's row.
			if matchingRefusal != nil {
				rowID, started, start = matchingRefusal.row, matchingRefusal.started, matchingRefusal.start
				vs.forget(matchingRefusal)
			}
			v = &viewing{row: rowID, k: k, started: started, last: at, start: start, live: map[string]viewingPart{}}
			// Superseded live parts remain bound by session ID until they stop.
			vs.byKey[k] = v
		}
		// A stop can be the first word of a session that started and ended
		// between samples; it is folded in without being tracked as live.
		if !ended {
			vs.bySession[p.ID] = v
		}
	}
	if cancel != nil {
		request := cmp.Or(requestedAt(p), begin)
		if cancellationMatchesRetry(request, cancel.last) &&
			!v.started.Before(cancel.started) {
			v.recoverCancel = cancel.recoverCancel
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
	part.redirectConfirmed = part.redirectConfirmed || p.RedirectConfirmed()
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
	// Measured progress also proves delivery when the snapshot missed the
	// first picture signal. Leave the first-picture timestamp unset.
	v.start.pictured = v.start.pictured || p.Watched > 0
	if v.advancedPlayback() && !sessionStartedPlayback(p) && failedBeforePlayback(p, ended, problem) {
		// A startup error from an already bound session is stale once
		// delivery is known. An error with delivery evidence can still
		// describe a genuine interruption during playback.
		problem, p.AttemptOutcome = "", core.AttemptOutcome{}
		if p.Experience != nil {
			e := *p.Experience
			e.StartFailure = ""
			p.Experience = &e
		}
	}
	v.start.observe(p.Experience, p.AttemptOutcome)
	if !v.advancedPlayback() && failedBeforePlayback(p, ended, problem) {
		v.start.noteFailure(startFailureReason(p, problem), p.AttemptOutcome)
		v.lastFailedOpen = failedOpenFrom(p, begin, at)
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
	if !isLive && p.Client.Protocol == "plex" && p.ViewerState == "stopped" &&
		(sessionStartedPlayback(p) || p.MediaDelivered()) && v.plexStoppedAt.IsZero() {
		v.plexStoppedAt = at
	}
	if p.ViewerState == "playing" {
		v.watched = true
	}
	if problem != "" || p.InputFailure != "" {
		v.problem = true
	}
	t := v.totals()
	adapterDelivered := core.MediaDelivered(t.bytes, t.redirectConfirmed) && strings.HasPrefix(string(p.Client.Protocol), "plugin:")
	if !adapterDelivered && !v.written && !v.problem && !v.start.hasFailureCause() && !v.watched && !v.start.pictured && !t.redirectConfirmed && t.bytes < viewingMinBytes && !(ended && p.PlaybackInfoRead) {
		// A probe or an unread preparation: no history yet. The viewing is
		// kept for the window so the open that plays continues it.
		return playSnapshot{}, v.row, nil, false
	}
	if !isLive && !ended && !adapterDelivered && !v.written && !v.problem && !v.start.hasFailureCause() &&
		!v.watched && !v.start.pictured && (pausedOpen || p.ViewerState == "paused") {
		// A player that opened paused — including a sleeping device's tab
		// re-opening on a wake — has not played yet. Bytes buffered for a
		// paused player are not a play: no History row until playback
		// actually starts or the session ends. This also leaves the
		// viewing unwritten so resumePausedWake can still bind it to the
		// paused session it continues.
		return playSnapshot{}, v.row, nil, false
	}
	v.written = true

	row := p
	row.SourceRedirected, row.SourceRedirectPending = t.redirectConfirmed, false
	if row.DeliveredOutput == nil {
		row.DeliveredOutput = v.latest.p.DeliveredOutput
	}
	if output := row.DeliveredOutput; output != nil {
		row.Decision, row.DecisionAudioCopy = output.Decision, output.AudioCopy
	}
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
		// Only a missing observation inherits the previous source kind.
		sourceKind: cmp.Or(playSourceKind(&p), v.latest.sourceKind),
		delivery:   v.latest.delivery,
	}
	if isLive {
		r.channelID = cmp.Or(p.LiveChannel.ID, p.LiveChannel.Name)
		r.channelName = cmp.Or(p.LiveChannel.Name, row.TitleName)
		r.channelNumber = p.LiveChannel.Number
		if provider := p.LiveChannel.Provider; provider != nil {
			r.liveSourceName, r.liveLoginLabel, r.liveLoginNumber = provider.SourceName, provider.LoginLabel, provider.LoginNumber
		}
	}
	if r.measure.pictured == 0 && (v.start.hasFailureCause() || failedBeforePlayback(p, ended, problem) ||
		(p.PlaybackInfoRead && r.ended && !row.MediaDelivered() && !pausedOpen)) {
		r.measure.startFailed = 1
	}
	r.problem = clampTimelineText(r.measure.startFailure)
	advanced := r.watchedMS > 0 || r.completed
	if advanced {
		r.recoverCancel = v.recoverCancel
	}
	if r.measure.pictured == 1 {
		r.problem = problem
		if r.measure.played != 0 && !isLive && row.Origin != "Catch-up" && !adapterDelivered && !advanced {
			// The first picture did not turn into playback. Keep the
			// original stall cause, including a cause from an earlier open.
			r.problem = cmp.Or(r.problem, v.start.failure)
			if r.problem != "" || v.start.hasFailureCause() {
				r.measure.startFailed = 1
				row.AttemptOutcome = v.start.failureOutcome
			}
		}
	}
	if r.problem == "" && !(v.latest.measure.startFailed == 1 && advanced) {
		r.problem = v.latest.problem
	}
	stalledPicture := v.start.startupStalled && r.measure.pictured != 0 && r.measure.played != 0 && r.ended && !advanced &&
		!isLive && row.Origin != "Catch-up" && !adapterDelivered
	if !advanced && !v.start.hasFailureCause() &&
		(r.problem == stalledPictureReason || (stalledPicture && r.problem == "")) {
		r.problem = stalledPictureReason
		r.measure.startFailed = 1
		row.AttemptOutcome = core.AttemptOutcome{State: core.AttemptFailed, Stage: "playback", Code: stalledPictureCode, Detail: r.problem}
	}
	// Keep the input failure even when another encoder or release recovered
	// the play. Recovery still uses the ordinary start and completion rules.
	if p.InputFailure != "" {
		r.problem = clampTimelineText(p.InputFailure)
	}
	if pausedOpen && r.ended && !v.watched &&
		r.measure.pictured == 0 && r.measure.startFailed == 0 && r.problem == "" && !advanced {
		// A sample taken before the pause may have counted a play request.
		// Clear it for this viewing so History's inferred failure stays off.
		r.measure.played = 0
		row.AttemptOutcome = core.AttemptOutcome{State: core.AttemptSucceeded, Stage: "playback", Code: "opened_while_paused"}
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
		ViewerState:     row.ViewerState,
		AttemptOutcome:  row.AttemptOutcome,
		DeliveredOutput: row.DeliveredOutput,
		Decision:        row.Decision, DecisionAudioCopy: row.DecisionAudioCopy, QualityFallback: row.QualityFallback,
		AudioEffects:     row.AudioEffects | row.ObservedAudioEffects | v.latest.p.AudioEffects,
		TranscodeNodeID:  cmp.Or(row.TranscodeNodeID, v.latest.p.TranscodeNodeID),
		SourceRedirected: row.SourceRedirected,
		BytesServed:      row.BytesServed, Failovers: row.Failovers, DownFailovers: row.DownFailovers,
		Info: core.MediaInfo{Duration: row.Info.Duration}, Origin: row.Origin, SourceIndexer: row.SourceIndexer,
		Client: core.ClientCaps{
			ClientID: row.Client.ClientID, Device: row.Client.Device, DeviceName: row.Client.DeviceName,
			Product: row.Client.Product, Platform: row.Client.Platform, Protocol: row.Client.Protocol,
			Model: row.Client.Model, ClientIP: row.Client.ClientIP,
		},
	}
	if row.ViewOffset != nil {
		r.p.ViewOffset = new(*row.ViewOffset)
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
	if !at.Before(v.last) {
		v.last = at
		v.lastFailedOpen = failedOpenFrom(p, p.StartedAt, at)
	}
	p.ID, p.StartedAt = v.row, v.started
	// Keep the row anchored to the first request, including its timeline.
	elapsed := max(0, at.Sub(v.started).Milliseconds())
	v.start.noteFailure(cmp.Or(problem, p.Experience.StartFailure), p.AttemptOutcome)
	p.AttemptOutcome = v.start.failureOutcome
	p.Experience = &core.PlayExperience{AttemptMS: &elapsed, StartFailure: v.start.failure}
	return attemptSnapshot(p, at, v.start.failure)
}

// A pre-delivery cancellation is recorded separately from an unread probe.
func (vs *viewings) detachCanceledProbe(id string) {
	if v := vs.bySession[id]; v != nil && !v.written {
		delete(vs.bySession, id)
		delete(v.live, id)
		if len(v.live) == 0 {
			vs.forget(v)
		}
	}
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
