package core

import (
	"context"
	"sync"
	"sync/atomic"
	"time"
)

type searchPendingKey struct{}
type searchLocalOnlyKey struct{}
type scopedSearchKey struct{}
type searchLibraryFilterKey struct{}
type coldSearchKey struct{}

// WithColdSearch lets the catalogue briefly check for missing search results
// while the rest of the request keeps its local-response budget.
func WithColdSearch(ctx context.Context) context.Context {
	return context.WithValue(ctx, coldSearchKey{}, true)
}

func ColdSearch(ctx context.Context) bool {
	allowed, _ := ctx.Value(coldSearchKey{}).(bool)
	return allowed
}

// WithSearchLocalOnly lets a search use only locally held catalogue results.
// Unlike LocalResponse, it also suppresses detached provider lookups.
func WithSearchLocalOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, searchLocalOnlyKey{}, true)
}

func SearchLocalOnly(ctx context.Context) bool {
	localOnly, _ := ctx.Value(searchLocalOnlyKey{}).(bool)
	return localOnly
}

// WithScopedSearch includes the literal substring matches of a library's search.
func WithScopedSearch(ctx context.Context) context.Context {
	return context.WithValue(ctx, scopedSearchKey{}, true)
}

func ScopedSearch(ctx context.Context) bool {
	scoped, _ := ctx.Value(scopedSearchKey{}).(bool)
	return scoped
}

// WithSearchLibraryFilter supplies the indexed membership predicate for a
// library search, independently of the viewer's visibility context.
func WithSearchLibraryFilter(ctx context.Context, f Filter) context.Context {
	return context.WithValue(ctx, searchLibraryFilterKey{}, f)
}

func SearchLibraryFilter(ctx context.Context) (Filter, bool) {
	f, ok := ctx.Value(searchLibraryFilterKey{}).(Filter)
	return f, ok
}

// SearchPending collects, for one search request, whether a source answered
// from what it already holds while a slower lookup (a plugin's remote
// catalogue) is still running in the background. The response then tells
// the client that asking again shortly returns more.
type SearchPending struct {
	pending atomic.Bool
	mu      sync.Mutex
	live    []liveLookup
}

// liveLookup is one plugin live search still running when a source
// answered: done closes when it finishes, started bounds how long a waiting
// client may still give it, and superseded closes on a newer keystroke.
type liveLookup struct {
	done, superseded <-chan struct{}
	started          time.Time
}

// WithSearchPending makes the search in ctx answer without waiting on remote
// lookups: sources start them in the background, return local results, and
// mark the returned SearchPending. A ctx that already carries one is kept.
func WithSearchPending(ctx context.Context) (context.Context, *SearchPending) {
	if p, ok := ctx.Value(searchPendingKey{}).(*SearchPending); ok {
		return ctx, p
	}
	p := &SearchPending{}
	return context.WithValue(ctx, searchPendingKey{}, p), p
}

// SearchPendingFrom returns the request's collector, or nil when the search
// may wait on remote lookups (the default).
func SearchPendingFrom(ctx context.Context) *SearchPending {
	if ctx == nil {
		return nil
	}
	p, _ := ctx.Value(searchPendingKey{}).(*SearchPending)
	return p
}

// Mark records that a lookup is still running.
func (p *SearchPending) Mark() {
	if p != nil {
		p.pending.Store(true)
	}
}

// Pending reports whether any lookup was still running when the search
// answered.
func (p *SearchPending) Pending() bool { return p != nil && p.pending.Load() }

// MarkLive is Mark for a plugin live search a client may wait for
// (WaitLive). AI-search lookups use Mark: nothing ever waits on them.
func (p *SearchPending) MarkLive(done <-chan struct{}, started time.Time, superseded <-chan struct{}) {
	if p == nil {
		return
	}
	p.pending.Store(true)
	p.mu.Lock()
	p.live = append(p.live, liveLookup{done: done, superseded: superseded, started: started})
	p.mu.Unlock()
}

// WaitLive waits for the live lookups MarkLive recorded, each until it
// finishes or limit after it started, whichever is sooner; a newer
// keystroke or ctx ends the wait at once. It reports whether any lookup
// finished, so the search has something new to read. Clients that never
// re-ask a pending answer (Jellyfin, Emby, Plex) use it only when the
// answer is otherwise empty.
func (p *SearchPending) WaitLive(ctx context.Context, limit time.Duration) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	live := append([]liveLookup(nil), p.live...)
	p.mu.Unlock()
	superseded := SearchSuperseded(ctx)
	cancelled := func(l liveLookup) bool {
		select {
		case <-ctx.Done():
		case <-superseded:
		case <-l.superseded:
		default:
			return false
		}
		return true
	}
	deadline := time.Now().Add(limit)
	finished := false
	for _, l := range live {
		if cancelled(l) {
			return false
		}
		end := l.started.Add(limit)
		if deadline.Before(end) {
			end = deadline
		}
		wait := time.Until(end)
		if wait <= 0 {
			select {
			case <-l.done:
				finished = true
			default:
			}
			continue
		}
		t := time.NewTimer(wait)
		select {
		case <-l.done:
			finished = true
		case <-t.C:
		case <-l.superseded:
			t.Stop()
			return false
		case <-superseded:
			t.Stop()
			return false
		case <-ctx.Done():
			t.Stop()
			return false
		}
		t.Stop()
	}
	for _, l := range live {
		if cancelled(l) {
			return false
		}
	}
	return finished
}
