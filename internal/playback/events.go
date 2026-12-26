package playback

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/perftrace"
	"github.com/braedonsaunders/ether/internal/store"
)

// Event contains a playback snapshot; subscribers must not retain live Sources.
type Event struct {
	Kind          string
	Session       *core.PlaySession
	At            time.Time
	Error         string
	ConsoleReason string
	queryStats    context.Context
}

// WithQueryStats carries the event producer's database accounting and origin into an observer.
func (ev Event) WithQueryStats(ctx context.Context) context.Context {
	ctx = store.CarryQueryStats(perftrace.WithOrigin(ctx, perftrace.Origin(ev.queryStats)), ev.queryStats)
	return perftrace.CarryBackgroundWork(ctx, ev.queryStats)
}

func playbackEventAttribution(ctx context.Context) context.Context {
	base := perftrace.WithOrigin(context.Background(), perftrace.Origin(ctx))
	return perftrace.CarryBackgroundWork(store.CarryQueryStats(base, ctx), ctx)
}

type eventBus struct {
	mu   sync.RWMutex
	next int
	subs map[int]func(Event)
}

// Subscribe observes prepared sessions, decisions, failovers, errors and stops.
// It runs after session locks have been released. Unsubscribe during shutdown.
func (m *Manager) Subscribe(fn func(Event)) func() {
	m.events.mu.Lock()
	if m.events.subs == nil {
		m.events.subs = map[int]func(Event){}
	}
	id := m.events.next
	m.events.next++
	m.events.subs[id] = fn
	m.events.mu.Unlock()
	return func() { m.events.mu.Lock(); delete(m.events.subs, id); m.events.mu.Unlock() }
}
func (m *Manager) emitEvent(kind string, s *session, err error) {
	m.emitEventContext(context.Background(), kind, s, err)
}

func (m *Manager) emitEventContext(ctx context.Context, kind string, s *session, err error) {
	if s != nil && s.decisionPending.Load() {
		if kind != "error" || s.ident.decisionHead {
			return
		}
		m.publishDecisionPreparation(ctx, s)
	}
	if kind == "error" && s != nil && !s.ident.decisionHead {
		s.decisionLogs.Publish(ctx, s.id)
	}
	ev := Event{Kind: kind, At: m.now(), queryStats: playbackEventAttribution(ctx)}
	if s != nil {
		ev.Session = s.snapshot(ev.At)
		ev.Session.PlaybackSource = frontend.PlayingSourceDisplay(ev.Session)
		ev.Session.Source = nil
		ev.Session.Resolution = nil
	}
	if err != nil {
		ev.Error = OwnerError(err)
		ev.ConsoleReason = events.PlaybackConsoleReason(err)
		if ev.Session != nil {
			ev.Session.AttemptOutcome = events.ClassifyAttempt("playback", err, s.title, ev.Error)
			if events.DetailedPlaybackFailure(err) {
				ev.Session.AttemptOutcome = events.PlaybackStartOutcome("playback", err, s.title, ev.Error, &s.user)
				ev.Error = ev.Session.AttemptOutcome.Detail
			}
		}
	}
	if kind == "error" && s != nil && ev.Error != "" {
		m.recordTimelineContext(ctx, s, TimelineEvent{
			At:      ev.At,
			Kind:    "error",
			Level:   "error",
			Failing: true,
			Message: "Playback failed",
			Detail:  ev.Error,
		})
	}
	switch kind {
	case "start":
		m.emitSessionStarted(s, ev.Session)
	case "stop":
		m.emitSessionStopped(s, ev.Session)
	case "error":
		m.emitSessionFailedContext(ctx, s, ev.Session, "playback", err)
	}
	m.publishEvent(ev)
}

func (m *Manager) noteStreamRefusal(ctx context.Context, user *core.User, key core.RatingKey, title *core.Title, caps core.ClientCaps, started time.Time, err error) {
	if started.IsZero() || caps.NoPlaybackTelemetry || core.IsBackgroundAnalysis(ctx) || core.IsPlaybackProbe(ctx) || core.PlexDecisionHEAD(ctx) {
		return
	}
	if title == nil {
		if lookup, ok := m.deps.Catalog.(core.StoredTitleLookup); ok {
			title, _ = lookup.StoredTitle(ctx, key)
		}
	}
	m.reportPlaybackFailure(ctx, user, key, title, caps, err, started)
	m.publishPlaybackAttempt(ctx, user, key, title, caps, started, m.now(), err, "", "refusal")
}

// ReportPlaybackFailure publishes a terminal failure that has no source session.
func (m *Manager) ReportPlaybackFailure(ctx context.Context, user *core.User, key core.RatingKey, title *core.Title, caps core.ClientCaps, err error) {
	if core.PlexDecisionHEAD(ctx) {
		return
	}
	if m.deps.Events == nil && events.DetailedPlaybackFailure(err) && events.ReportablePlaybackFailure(ctx, caps, err) {
		now := m.now()
		m.notePlaybackAttempt(ctx, user, key, title, caps, now, now, err)
		return
	}
	m.reportPlaybackFailure(ctx, user, key, title, caps, err, time.Time{})
}

func (m *Manager) reportPlaybackFailure(ctx context.Context, user *core.User, key core.RatingKey, title *core.Title, caps core.ClientCaps, err error, requested time.Time) {
	if m.deps.Events == nil || (user == nil && !errors.Is(err, core.ErrPlexSignInRejected)) || !events.ReportablePlaybackFailure(ctx, caps, err) {
		return
	}
	if core.ClientConversionDisabled(ctx) {
		err = frontend.ReportClientConversionRefusal(err, m.videoTranscodingOff())
	}
	if user != nil && title == nil && key != 0 {
		if lookup, ok := m.deps.Catalog.(core.StoredTitleLookup); ok {
			title, _ = lookup.StoredTitle(ctx, key)
		}
	}
	m.deps.Events.PublishPlaybackAttemptFailure(ctx, "admission", user, key, title, caps, err, OwnerError(err), requested)
}

// NotePlaybackAttempt records a frontend refusal before a source session exists.
func (m *Manager) NotePlaybackAttempt(user *core.User, title *core.Title, caps core.ClientCaps, started time.Time, err error) {
	if title != nil {
		m.notePlaybackAttempt(context.Background(), user, title.Key, title, caps, started, m.now(), err)
	}
}

// NoteRefusedAttempt records an admission refusal before a session exists.
func (m *Manager) NoteRefusedAttempt(ctx context.Context, user *core.User, title *core.Title, caps core.ClientCaps, started time.Time, err error, reason string) {
	if title != nil && err != nil {
		m.publishPlaybackAttempt(ctx, user, title.Key, title, caps, started, m.now(), err, reason, "refusal")
	}
}

func (m *Manager) notePlaybackAttempt(ctx context.Context, user *core.User, key core.RatingKey, title *core.Title, caps core.ClientCaps, started, ended time.Time, err error) {
	if err != nil {
		m.publishPlaybackAttempt(ctx, user, key, title, caps, started, ended, err, "", "attempt")
	}
}

func (m *Manager) publishPlaybackAttempt(ctx context.Context, user *core.User, key core.RatingKey, title *core.Title, caps core.ClientCaps, started, ended time.Time, err error, reason, kind string) {
	if user == nil || caps.NoPlaybackTelemetry || started.IsZero() {
		return
	}
	if reason == "" {
		reason = OwnerError(err)
	} else {
		reason = OwnerError(errors.New(reason))
	}
	outcome := events.ClassifyAttempt("open", err, title, reason)
	if events.DetailedPlaybackFailure(err) {
		outcome = events.PlaybackStartOutcome("open", err, title, reason, user)
		reason = outcome.Detail
	}
	if kind == "refusal" {
		outcome.Stage = "admission"
	}
	elapsed := max(0, ended.Sub(started).Milliseconds())
	p := &core.PlaySession{
		ID: randomID(16), UserID: user.ID, Username: userLabel(user), ClientID: caps.ClientID,
		Key: key, Client: caps, StartedAt: started, LastActive: ended, AttemptOutcome: outcome,
		Experience: &core.PlayExperience{Requested: true, RequestedAt: started, StartTime: -1, StartFailure: reason, AttemptMS: &elapsed},
	}
	if title != nil {
		p.TitleName = displayTitle(title)
	}
	if trace := core.PlaybackRequestTrace(ctx); trace != "" {
		m.recordTimelineByID(ctx, p.ID, TimelineEvent{
			At: started, Kind: "started", Level: "info", Message: "Playback requested", Detail: trace,
		})
	}
	m.publishEvent(Event{Kind: kind, At: ended, Session: p, Error: reason, ConsoleReason: events.PlaybackConsoleReason(err), queryStats: playbackEventAttribution(ctx)})
}

func (f *flight) noteAttempt(ctx context.Context, caps core.ClientCaps, play bool, at time.Time) {
	f.canceledAt = time.Time{}
	if play && !caps.NoPlaybackTelemetry && !core.IsBackgroundAnalysis(ctx) && !core.IsPlaybackProbe(ctx) && !core.PlexDecisionHEAD(ctx) && f.attemptAt.IsZero() {
		f.attemptAt = at
		f.attemptTrace = core.PlaybackRequestTrace(ctx)
	}
}

func (f *flight) noteCancellation(err error, at time.Time) {
	if !f.attemptAt.IsZero() && errors.Is(err, context.Canceled) {
		f.canceledAt = at
	}
}

func (m *Manager) publishEvent(ev Event) {
	m.events.mu.RLock()
	fns := make([]func(Event), 0, len(m.events.subs))
	for _, fn := range m.events.subs {
		fns = append(fns, fn)
	}
	m.events.mu.RUnlock()
	for _, fn := range fns {
		func() {
			defer func() {
				if v := recover(); v != nil {
					m.log.Warn("playback subscriber panicked", "recover", v)
				}
			}()
			fn(ev)
		}()
	}
}
