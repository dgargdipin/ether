package debrid

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// rdLists keeps a Real-Debrid account's recent page and, for an account
// larger than that page, a scan of its list, each for listTTL from the start of
// its read. Each list is read once for all callers, detached from the
// caller that started it, so a caller giving up does not fail the others.
// Adds and confirmed deletes made here are applied to the lists held and to
// reads in flight. A delete of a listed torrent drops that list: the hash
// may have another copy on the account that the list does not name.
type rdLists struct {
	mu     sync.Mutex
	recent rdList
	full   rdList
	// A failed whole-list read briefly suppresses retries by its lane.
	unsettled, keepUnsettled listFailure
	// published, when set, runs after a read is kept and before its
	// waiters wake (tests only).
	published func()
}

type rdList struct {
	at         time.Time
	byHash     map[string]string
	downloaded map[string]bool // by torrent id
	mutations  int
	// second names, for a hash with more than one row, the row byHash
	// would name without its own; rest holds the hash of every row
	// neither names, by id.
	second map[string]string
	rest   map[string]string
	more   bool // a scan that did not show the whole account
	flight *rdRead
}

type listFailure struct {
	err   error
	until time.Time
}

// Keep its retry hold private even after the list flight has completed.
func (c *rdLists) failure(ctx context.Context) *listFailure {
	if core.KeepWork(ctx) {
		return &c.keepUnsettled
	}
	return &c.unsettled
}

// rdRead is a list read in flight.
type rdRead struct {
	cancelKeep context.CancelFunc
	done       chan struct{}
	err        error
	reported   bool              // a caller has already returned err
	background bool              // started by a low-priority lookup
	dropped    bool              // finished but not kept: it named a deleted torrent
	waiting    int               // callers waiting for the read
	added      map[string]string // adds made while the read was in flight
	removed    map[string]bool   // ids deleted while the read was in flight
}

// rdRereads bounds how often one lookup reads a list again, beyond the
// recent page and the whole list once each, whatever made it look again: a
// read dropped for a delete, a list dropped after it was kept, or a read
// that failed at background priority.
const rdRereads = 2

// rdUnsettledHold is how long a whole list that did not add up answers
// misses before it is read again.
const rdUnsettledHold = 5 * time.Second

// errRDListUnknown is a lookup that only lists already read could answer
// and they could not: no add may follow it.
var errRDListUnknown = fmt.Errorf("real-debrid: torrent list not read recently: %w", core.ErrForegroundOnly)

// errListNotCounted marks a list failure that does not count against the
// account's health: the list moved while it was read, or another caller
// already returned the same failed read.
var errListNotCounted = errors.New("real-debrid: list failure already counted")

type notCountedError struct{ error }

func (e notCountedError) Unwrap() []error { return []error{e.error, errListNotCounted} }

func (l *rdList) fresh(now time.Time) bool {
	return l.byHash != nil && now.Sub(l.at) <= listTTL
}

// other returns a row of hash other than stale, and whether l lists stale
// for hash, in any state.
func (l *rdList) other(hash, stale string) (string, bool) {
	if id := l.byHash[hash]; id != stale {
		return id, id == "" && l.rest[stale] == hash
	}
	return l.second[hash], true
}

// known answers from fresh lists only and never reads: a hash is absent
// only when a fresh list shows the whole account without it.
func (c *rdLists) known(now time.Time, hash string) (string, error) {
	hash = strings.ToLower(hash)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.recent.fresh(now) {
		if id := c.recent.byHash[hash]; c.recent.downloaded[id] || !c.recent.more {
			return id, nil
		}
	}
	if c.full.fresh(now) {
		if id := c.full.byHash[hash]; id != "" || !c.full.more {
			return id, nil
		}
	}
	if c.recent.fresh(now) && c.recent.byHash[hash] != "" {
		return c.recent.byHash[hash], nil
	}
	return "", errRDListUnknown
}

// Play can proceed after a bounded scan. Keep must never treat a miss
// from that cached prefix as evidence that another add is safe.
func (l *rdList) missError(ctx context.Context, id string) error {
	if id == "" && l.more && core.KeepWork(ctx) {
		return errRDListUnknown
	}
	return nil
}

// warmRecentForPlay starts the same bounded inventory read Find uses. Take
// a free account slot before publishing the shared flight so a Find holding
// the last available slot can never wait on a warm-up queued behind it.
func (p *realDebrid) warmRecentForPlay(ctx context.Context, e *entry) {
	now := p.opts.Now()
	c := &p.list
	c.mu.Lock()
	defer c.mu.Unlock()
	if ctx.Err() != nil || c.recent.fresh(now) || c.recent.flight != nil || !e.sem.tryAcquire(0) {
		return
	}
	c.read(ctx, p.opts.Now, now, &c.recent, func(ctx context.Context) (rdList, error) {
		defer e.release()
		return p.loadRecent(ctx)
	})
}

// find looks in the recent page and, when the account holds more than it
// showed, in the whole list, reading each when it is not fresh.
func (c *rdLists) find(ctx context.Context, clock func() time.Time, hash string, recent, all func(context.Context) (rdList, error)) (string, error) {
	hash = strings.ToLower(hash)
	now := clock()
	reads := 0
	for {
		c.mu.Lock()
		l, load := &c.recent, recent
		if l.fresh(now) {
			if id := l.byHash[hash]; l.downloaded[id] || !l.more {
				c.mu.Unlock()
				return id, nil
			}
			l, load = &c.full, all
			if l.fresh(now) {
				id := l.byHash[hash]
				err := l.missError(ctx, id)
				c.mu.Unlock()
				return id, err
			}
			if l.flight == nil && now.Before(c.failure(ctx).until) {
				err := c.failure(ctx).err
				c.mu.Unlock()
				return "", err
			}
		}
		if reads == 2+rdRereads {
			c.mu.Unlock()
			return "", notCountedError{fmt.Errorf("%w: %w", ErrListIncomplete, errListUnsettled)}
		}
		reads++
		if err := c.await(ctx, c.read(ctx, clock, now, l, load)); err != nil {
			return "", err
		}
	}
}

// findSince looks the hash up in a whole list read after since: the one
// held when it is, otherwise one read as in find. since may be stored to
// the second, so a list whose read began in that second counts only when
// this lookup began it.
func (c *rdLists) findSince(ctx context.Context, clock func() time.Time, hash string, since time.Time, all func(context.Context) (rdList, error)) (string, error) {
	hash = strings.ToLower(hash)
	now := clock()
	after := since.Truncate(time.Second).Add(time.Second)
	if now.Before(after) {
		after = now
	}
	for reads := 0; ; reads++ {
		c.mu.Lock()
		l := &c.full
		if l.fresh(now) && !l.at.Before(after) {
			id := l.byHash[hash]
			err := l.missError(ctx, id)
			c.mu.Unlock()
			return id, err
		}
		if l.flight == nil && now.Before(c.failure(ctx).until) {
			err := c.failure(ctx).err
			c.mu.Unlock()
			return "", err
		}
		if reads == 1+rdRereads {
			c.mu.Unlock()
			return "", notCountedError{fmt.Errorf("%w: %w", ErrListIncomplete, errListUnsettled)}
		}
		if err := c.await(ctx, c.read(ctx, clock, now, l, all)); err != nil {
			return "", err
		}
	}
}

// findOther looks for a row of hash other than stale, a torrent that
// turned out gone, in lists whose read began when this lookup did or
// later: the recent page and, when the account holds more than it showed,
// the whole list. listed reports that those lists name stale for hash.
func (c *rdLists) findOther(ctx context.Context, clock func() time.Time, hash, stale string, recent, all func(context.Context) (rdList, error)) (id string, listed bool, err error) {
	hash = strings.ToLower(hash)
	now := clock()
	for reads := 0; ; reads++ {
		c.mu.Lock()
		l, load := &c.recent, recent
		if l.fresh(now) && !l.at.Before(now) {
			id, listed = l.other(hash, stale)
			if l.downloaded[id] || !l.more {
				c.mu.Unlock()
				return id, listed, nil
			}
			l, load = &c.full, all
			if l.fresh(now) && !l.at.Before(now) {
				id, inFull := l.other(hash, stale)
				err = l.missError(ctx, id)
				c.mu.Unlock()
				return id, listed || inFull, err
			}
			if l.flight == nil && now.Before(c.failure(ctx).until) {
				err := c.failure(ctx).err
				c.mu.Unlock()
				return "", listed, err
			}
		}
		if reads == 2+rdRereads {
			c.mu.Unlock()
			return "", listed, notCountedError{fmt.Errorf("%w: %w", ErrListIncomplete, errListUnsettled)}
		}
		if err := c.await(ctx, c.read(ctx, clock, now, l, load)); err != nil {
			return "", listed, err
		}
	}
}

// await waits for the read f; c.mu is held on entry and released on
// return. It returns nil when f was kept, and when the caller should look
// again: f was not kept for a delete, or a foreground lookup joined a read
// started at background priority that failed (it reads at its own
// priority instead).
func (c *rdLists) await(ctx context.Context, f *rdRead) error {
	f.waiting++
	c.mu.Unlock()
	select {
	case <-ctx.Done():
	case <-f.done:
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	f.waiting--
	if err := ctx.Err(); err != nil {
		return err
	}
	if f.dropped || f.err != nil && f.background && !yieldsToPlay(ctx) {
		return nil
	}
	if err := f.err; err != nil {
		if f.reported {
			err = notCountedError{err}
		}
		f.reported = true
		return err
	}
	return nil
}

// read joins the read of l in flight or starts one. c.mu is held.
func (c *rdLists) read(ctx context.Context, clock func() time.Time, now time.Time, l *rdList, load func(context.Context) (rdList, error)) *rdRead {
	if active := l.flight; active != nil {
		if active.cancelKeep == nil || yieldsToPlay(ctx) {
			return active
		}
		// Foreground work starts its own read. The old result must never
		// replace a newer listing, even if the transport ignores cancellation.
		active.cancelKeep()
	}
	f := &rdRead{done: make(chan struct{}), background: yieldsToPlay(ctx)}
	l.flight = f
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), providerOpTimeout)
	if f.background && (core.KeepAdd(ctx) || core.KeptBackground(ctx)) {
		f.cancelKeep = cancel
	}
	go func() {
		defer cancel()
		got, err := load(ctx)
		c.mu.Lock()
		if l.flight != f {
			f.err = core.ErrBudgetExhausted
			c.mu.Unlock()
			close(f.done)
			return
		}
		l.flight = nil
		switch {
		case errors.Is(err, errRDListBudget):
			err = notCountedError{err}
			*c.failure(ctx) = listFailure{err, clock().Add(listTTL)}
		case errors.Is(err, errListUnsettled):
			err = notCountedError{err}
			*c.failure(ctx) = listFailure{err, clock().Add(rdUnsettledHold)}
		case err == nil && (f.dropped || names(got.byHash, f.removed)):
			f.dropped = true
		case err == nil:
			for hash, id := range f.added {
				got.rememberDownloaded(hash, id)
			}
			got.at = now
			got.mutations = len(f.added)
			*l = got
		}
		f.err = err
		published := c.published
		c.mu.Unlock()
		if published != nil && err == nil && !f.dropped {
			published()
		}
		close(f.done)
	}()
	return f
}

// names reports whether m lists any of ids.
func names(m map[string]string, ids map[string]bool) bool {
	if len(ids) == 0 {
		return false
	}
	for _, id := range m {
		if ids[id] {
			return true
		}
	}
	return false
}

// Only keep a fixed amount of overlay data from concurrent operations.
// Discard a snapshot that can no longer safely record a mutation.
const (
	rdListMaxMutations  = 256
	rdListMutationBytes = 256
)

func (l *rdList) rememberDownloaded(hash, id string) {
	l.byHash[hash] = id
	l.downloaded[id] = true
}

// remember records a torrent this server verified as downloaded.
func (c *rdLists) remember(hash, id string) {
	hash = strings.ToLower(hash)
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range []*rdList{&c.recent, &c.full} {
		oversized := len(hash)+len(id) > rdListMutationBytes
		if l.byHash != nil {
			if oversized || l.mutations == rdListMaxMutations {
				*l = rdList{flight: l.flight}
			} else {
				l.rememberDownloaded(hash, id)
				l.mutations++
			}
		}
		if f := l.flight; f != nil && !f.dropped {
			if oversized || len(f.added) == rdListMaxMutations {
				f.dropped = true
				continue
			}
			if f.added == nil {
				f.added = map[string]string{}
			}
			f.added[hash] = id
		}
	}
}

// forget drops every list that names a torrent this server deleted.
func (c *rdLists) forget(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, l := range []*rdList{&c.recent, &c.full} {
		for _, v := range l.byHash {
			if v == id {
				*l = rdList{flight: l.flight}
				break
			}
		}
		if f := l.flight; f != nil && !f.dropped {
			if len(id) > rdListMutationBytes || len(f.removed) == rdListMaxMutations {
				f.dropped = true
				continue
			}
			if f.removed == nil {
				f.removed = map[string]bool{}
			}
			f.removed[id] = true
			for hash, v := range f.added {
				if v == id {
					delete(f.added, hash)
				}
			}
		}
	}
}
