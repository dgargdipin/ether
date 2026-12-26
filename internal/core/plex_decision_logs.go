package core

import (
	"context"
	"sync"
	"sync/atomic"
)

type plexDecisionLogsKey struct{}

// PlexDecisionLogs holds per-play log entries until a source delivers media
// or reports a terminal failure. Entries carry their timestamps and fields.
type PlexDecisionLogs struct {
	mu      sync.Mutex
	pending atomic.Bool
	entries []func(context.Context, string)
}

func WithPlexDecisionLogs(ctx context.Context, logs *PlexDecisionLogs) context.Context {
	return context.WithValue(ctx, plexDecisionLogsKey{}, logs)
}

func PlexDecisionLogsFrom(ctx context.Context) *PlexDecisionLogs {
	logs, _ := ctx.Value(plexDecisionLogsKey{}).(*PlexDecisionLogs)
	return logs
}

func (l *PlexDecisionLogs) Add(entries ...func(context.Context, string)) {
	if len(entries) == 0 {
		return
	}
	const limit = 128
	l.mu.Lock()
	l.entries = append(l.entries, entries...)
	if excess := len(l.entries) - limit; excess > 0 {
		copy(l.entries, l.entries[excess:])
		clear(l.entries[limit:])
		l.entries = l.entries[:limit]
	}
	l.pending.Store(true)
	l.mu.Unlock()
}

func (l *PlexDecisionLogs) Take() []func(context.Context, string) {
	if !l.pending.Load() {
		return nil
	}
	l.mu.Lock()
	entries := l.entries
	l.entries = nil
	l.pending.Store(false)
	l.mu.Unlock()
	return entries
}

func (l *PlexDecisionLogs) Publish(ctx context.Context, playID string) {
	for _, entry := range l.Take() {
		entry(ctx, playID)
	}
}
