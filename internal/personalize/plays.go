package personalize

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/state"
)

// Play tracking: watch-state events become plays (start, furthest point,
// completion, abandon), each attributed to the row the viewer most
// plausibly started it from.
const (
	// playGap ends a play: progress after this much silence is a new play.
	playGap = 30 * time.Minute
	// attributionWindow is how recently a title must have been shown for a
	// play of it to count for that row.
	attributionWindow = 48 * time.Hour
	// contextWindow is how recently the viewer's device context must have
	// been seen to label a play with it.
	contextWindow = 6 * time.Hour
)

type playKey struct {
	user            int64
	key             core.RatingKey
	app             core.Protocol
	session, client string
	device          int64
	offline         bool
}

func (k playKey) origin() state.Origin {
	return state.Origin{Surface: k.app, SessionID: k.session, ClientID: k.client, DeviceID: k.device}
}

func matchingPlayKey[V any](plays map[playKey]V, key playKey) playKey {
	if _, ok := plays[key]; ok {
		return key
	}
	match := key
	for k := range plays {
		if k.user == key.user && k.key == key.key && k.offline == key.offline && state.SameViewing(k.origin(), key.origin()) {
			if match != key {
				return key // ambiguous when the incoming report omits an identifier
			}
			match = k
		}
	}
	return match
}

type closedPlay struct {
	at        time.Time
	completed bool
}

type activePlay struct {
	rec  playRecord
	last time.Time
}

// onEvent is the state subscription: it must not block the writer, so
// events are queued for the event loop.
func (e *Engine) onEvent(ev state.Event) {
	select {
	case e.events <- ev:
	default:
		e.log.Debug("personalize: event queue full; dropping", "kind", ev.Kind, "user", ev.UserID)
	}
}

// eventLoop processes watch-state events in order.
func (e *Engine) eventLoop(ctx context.Context) {
	ctx = perftrace.WithOrigin(ctx, "personalize playback events")
	defer e.wg.Done()
	for {
		select {
		case <-ctx.Done():
			return
		case ev := <-e.events:
			e.handleEvent(ctx, ev)
		case play := <-e.deliveries:
			e.trackDeliveredPlay(ctx, play)
		case done := <-e.evSync:
			// Everything queued before the barrier is handled first.
			for {
				select {
				case ev := <-e.events:
					e.handleEvent(ctx, ev)
					continue
				case play := <-e.deliveries:
					e.trackDeliveredPlay(ctx, play)
					continue
				default:
				}
				break
			}
			close(done)
		}
	}
}

// syncEvents returns once every event queued so far has been handled.
func (e *Engine) syncEvents(ctx context.Context) {
	if flusher, ok := e.opts.Events.(interface{ Flush(context.Context) error }); ok {
		if err := flusher.Flush(ctx); err != nil {
			return
		}
	}
	done := make(chan struct{})
	select {
	case e.evSync <- done:
	case <-ctx.Done():
		return
	}
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// handleEvent updates play tracking and schedules a model rebuild when the
// event changes what we know about the viewer's taste.
func (e *Engine) handleEvent(ctx context.Context, ev state.Event) {
	if ev.At.IsZero() {
		ev.At = e.now()
	}
	switch ev.Kind {
	case state.EventProgress, state.EventPlayback, state.EventCompleted:
		e.trackProgress(ctx, ev)
		if ev.Completed || ev.Kind == state.EventCompleted || ev.State == "stopped" || ev.Imported || ev.Account || ev.Offline {
			e.debounceBuild(ev.UserID, false)
		}
	case state.EventScrobble, state.EventUnscrobble, state.EventRated:
		e.debounceBuild(ev.UserID, false)
	}
}

func (e *Engine) trackProgress(ctx context.Context, ev state.Event) {
	completed, stopped, observed := ev.PlaybackOutcome()
	if !observed {
		return
	}
	fraction := ev.Fraction
	if ev.HasOffset && ev.Duration > 0 && !completed {
		fraction = float64(ev.Offset) / float64(ev.Duration)
	}
	fraction = clamp(fraction, 0, 1)
	if completed && fraction == 0 {
		fraction = 1
	}
	o := ev.Origin
	pk := playKey{user: ev.UserID, key: ev.Key, app: o.Surface, session: o.SessionID, client: o.ClientID, device: o.DeviceID, offline: ev.Offline}
	e.playMu.Lock()
	defer e.playMu.Unlock()
	// Expire quiet sessions relative to the report being reduced, capped
	// at the local clock. A delayed delivery can still join its own play.
	now := ev.At
	if wall := e.now(); wall.Before(now) {
		now = wall
	}
	for k, ap := range e.active {
		if now.Sub(ap.last) > playGap {
			delete(e.active, k)
		}
	}
	for k, p := range e.closedPlays {
		if now.Sub(p.at) > playGap {
			delete(e.closedPlays, k)
		}
	}
	previousKey := matchingPlayKey(e.active, pk)
	ap := e.active[previousKey]
	if ap != nil && (ev.At.Before(ap.last) || ev.At.Sub(ap.last) > playGap) {
		if ev.At.Before(ap.last) {
			return
		}
		delete(e.active, previousKey)
		ap = nil
	}
	if ap != nil && previousKey != pk {
		// Keep identifiers learned from subsequent reports. A second
		// session from the same client must then open its own play.
		if pk.app == "" {
			pk.app = previousKey.app
		}
		if pk.session == "" {
			pk.session = previousKey.session
		}
		if pk.client == "" {
			pk.client = previousKey.client
		}
		if pk.device == 0 {
			pk.device = previousKey.device
		}
		delete(e.active, previousKey)
		e.active[pk] = ap
	}
	if ap == nil {
		closedKey := matchingPlayKey(e.closedPlays, pk)
		if p, ok := e.closedPlays[closedKey]; ok && ev.At.Sub(p.at) <= playGap {
			// State publishes both a playback sample and a durable completion
			// at the same instant. Also ignore a follow-up stop or end beat.
			if !ev.At.After(p.at) || !completed && (stopped || p.completed && fraction >= 0.9) {
				return
			}
			delete(e.closedPlays, closedKey)
		}
		if stopped && !completed && ev.Kind == state.EventPlayback {
			return // a stop observation can close a play but cannot start one
		}
		rec := playRecord{
			userID: ev.UserID, key: ev.Key, tasteKey: tasteKey(ev.Key),
			started: ev.At, updated: ev.At, duration: ev.Duration,
			startFraction: fraction, maxFraction: fraction,
		}
		if completed {
			rec.startFraction = 0
		}
		var keys []core.RatingKey
		if !ev.Offline && o.Surface != "stremio" && o.Surface != "xtream" {
			keys = attributionKeys(ev.Key)
			e.flushAttribution(ctx, ev.UserID)
		}
		e.mu.Lock()
		hc, ok := e.lastCtx[ev.UserID]
		e.mu.Unlock()
		if !ev.Offline && ok && ev.At.Sub(hc.Now) <= contextWindow && ev.At.Sub(hc.Now) >= -time.Minute {
			rec.device = hc.Device
		}
		local := ev.At.In(e.loc)
		rec.daypart, rec.weekend = core.DaypartAt(local), core.IsWeekend(local)
		if err := e.store.insertPlay(ctx, &rec, keys, ev.Origin.Surface); err != nil {
			e.log.Warn("personalize: recording play failed", "err", err)
			return
		}
		if len(keys) > 0 {
			e.rankerLabelPlay(ctx, &rec) // label the serve it came from (servelog.go)
		}
		ap = &activePlay{rec: rec}
		e.active[pk] = ap
	}
	ap.last = ev.At
	ap.rec.updated = ev.At
	if ev.Duration > 0 {
		ap.rec.duration = ev.Duration
	}
	ap.rec.maxFraction = max(ap.rec.maxFraction, fraction)
	if completed {
		ap.rec.completed = true
		ap.rec.abandoned = false
	}
	if stopped && !ev.Offline {
		ap.rec.abandoned = !ap.rec.completed && ap.rec.maxFraction < abandonFraction
	}
	if err := e.store.updatePlay(ctx, &ap.rec); err != nil {
		e.log.Warn("personalize: updating play failed", "err", err)
		return
	}
	if completed || stopped {
		delete(e.active, pk)
		e.closedPlays[pk] = closedPlay{at: ev.At, completed: completed}
		if ap.rec.abandoned {
			e.recordAbandonBounce(ctx, ev.UserID, ap.rec.tasteKey, ev.At)
		}
	}
}

type deliveredPlay struct {
	id      string
	viewer  int64
	key     core.RatingKey
	app     core.Protocol
	started time.Time
}

// ObserveDeliveredPlay records proven VOD delivery from a client without a
// watch timeline. It shares the attribution worker and leaves progress unknown.
func (e *Engine) ObserveDeliveredPlay(id string, viewer int64, key core.RatingKey, app core.Protocol, started time.Time) {
	if id == "" || viewer <= 0 || !key.Valid() {
		return
	}
	select {
	case e.deliveries <- deliveredPlay{id, viewer, key, app, started}:
	default:
		e.log.Debug("personalize: delivery queue full; dropping observation")
	}
}

func (e *Engine) trackDeliveredPlay(ctx context.Context, play deliveredPlay) {
	e.flushAttribution(ctx, play.viewer)
	if err := e.store.insertDeliveredPlay(ctx, play); err != nil {
		e.log.Warn("personalize: recording delivered play failed", "err", err)
	}
}

func attributionKeys(key core.RatingKey) []core.RatingKey {
	if show := tasteKey(key); show != key {
		return []core.RatingKey{key, show, key.Parent()}
	}
	return []core.RatingKey{key}
}

func (e *Engine) flushAttribution(ctx context.Context, viewer int64) {
	// Make sure the impressions served just before this play are on disk.
	fctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	e.rec.flushViewer(fctx, viewer)
}

// scheduleRebuild rebuilds a viewer's model shortly after their state
// changes, coalescing bursts (a season scrobble, a flurry of stops).
func (e *Engine) scheduleRebuild(userID int64) {
	e.debounceBuild(userID, true)
}

func (e *Engine) debounceBuild(userID int64, force bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.closed {
		return
	}
	e.debounceForce[userID] = e.debounceForce[userID] || force
	if t, ok := e.debounce[userID]; ok {
		if t.Stop() {
			t.Reset(e.opts.RebuildDebounce)
		}
		return
	}
	e.work.Add()
	e.debounce[userID] = time.AfterFunc(e.opts.RebuildDebounce, func() {
		defer e.work.Done()
		e.mu.Lock()
		delete(e.debounce, userID)
		force := e.debounceForce[userID]
		delete(e.debounceForce, userID)
		e.mu.Unlock()
		if force {
			e.request(userID)
		} else {
			// A peer may already have built this exact committed watch revision.
			e.queueModel(userID, false, true, false, time.Time{})
		}
	})
}
