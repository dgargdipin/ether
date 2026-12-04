package playback

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Event contains a playback snapshot; subscribers must not retain live Sources.
type Event struct {
	Kind    string
	Session *core.PlaySession
	At      time.Time
	Error   string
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
	ev := Event{Kind: kind, At: m.now()}
	if s != nil {
		ev.Session = s.snapshot(ev.At)
		ev.Session.Source = nil
		ev.Session.Resolution = nil
	}
	if err != nil {
		ev.Error = OwnerError(err)
	}
	if kind == "error" && s != nil && ev.Error != "" {
		m.recordTimeline(s, TimelineEvent{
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
		m.emitSessionFailed(s, ev.Session, "playback", err)
	}
	m.publishEvent(ev)
}

func (m *Manager) noteStreamRefusal(ctx context.Context, user *core.User, key core.RatingKey, title *core.Title, caps core.ClientCaps, started time.Time, err error) {
	if started.IsZero() || caps.NoPlaybackTelemetry || core.IsBackgroundAnalysis(ctx) || core.IsPlaybackProbe(ctx) {
		return
	}
	if title == nil {
		if lookup, ok := m.deps.Catalog.(core.StoredTitleLookup); ok {
			title, _ = lookup.StoredTitle(ctx, key)
		}
	}
	m.publishPlaybackAttempt(user, key, title, caps, started, m.now(), OwnerError(err), "refusal")
}

// NotePlaybackAttempt records a frontend refusal before a source session exists.
func (m *Manager) NotePlaybackAttempt(user *core.User, title *core.Title, caps core.ClientCaps, started time.Time, err error) {
	if title != nil {
		m.notePlaybackAttempt(user, title.Key, title, caps, started, m.now(), err)
	}
}

// NoteRefusedAttempt records an admission refusal before a session exists.
func (m *Manager) NoteRefusedAttempt(user *core.User, title *core.Title, caps core.ClientCaps, started time.Time, reason string) {
	if title != nil && reason != "" {
		m.publishPlaybackAttempt(user, title.Key, title, caps, started, m.now(), OwnerError(errors.New(reason)), "refusal")
	}
}

func (m *Manager) notePlaybackAttempt(user *core.User, key core.RatingKey, title *core.Title, caps core.ClientCaps, started, ended time.Time, err error) {
	if err != nil {
		m.publishPlaybackAttempt(user, key, title, caps, started, ended, OwnerError(err), "attempt")
	}
}

func (m *Manager) publishPlaybackAttempt(user *core.User, key core.RatingKey, title *core.Title, caps core.ClientCaps, started, ended time.Time, reason, kind string) {
	if user == nil || caps.NoPlaybackTelemetry || started.IsZero() {
		return
	}
	elapsed := max(0, ended.Sub(started).Milliseconds())
	p := &core.PlaySession{
		ID: randomID(16), UserID: user.ID, Username: userLabel(user), ClientID: caps.ClientID,
		Key: key, Client: caps, StartedAt: started, LastActive: ended,
		Experience: &core.PlayExperience{Requested: true, RequestedAt: started, StartTime: -1, StartFailure: reason, AttemptMS: &elapsed},
	}
	if title != nil {
		p.TitleName = displayTitle(title)
	}
	m.publishEvent(Event{Kind: kind, At: ended, Session: p, Error: reason})
}

func (f *flight) noteAttempt(ctx context.Context, caps core.ClientCaps, play bool, at time.Time) {
	f.canceledAt = time.Time{}
	if play && !caps.NoPlaybackTelemetry && !core.IsBackgroundAnalysis(ctx) && !core.IsPlaybackProbe(ctx) && f.attemptAt.IsZero() {
		f.attemptAt = at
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
