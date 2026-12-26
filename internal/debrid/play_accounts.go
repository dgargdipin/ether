package debrid

import (
	"context"
	"iter"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type playAccount struct {
	entry     *entry
	torrentID string
	marked    bool
	skipReadd bool
}

// Interactive acquisition can use an in-memory holding account or a cache
// hint immediately. The provider still reconciles its own account when needed
// before adding. A cold inventory on a different account cannot delay that
// first attempt. The other accounts can check their inventory in parallel
// and are still tried in holding and hint order if that attempt fails.
func (s *Service) playAccountOrder(ctx context.Context, entries []*entry, rel core.Release, wait *time.Duration) iter.Seq[playAccount] {
	return func(yield func(playAccount) bool) {
		started := time.Now()
		var first *entry
		var firstID string
		var ordered []*entry
		var held map[*entry]string
		var marked map[*entry]bool
		var inventory <-chan map[*entry]string
		if len(entries) > 1 && rel.InfoHash != "" && core.ExplicitPlay(ctx) && !lowPriority(ctx) && !core.IsReleaseHealthCheck(ctx) {
			held = make(map[*entry]string)
			for _, e := range entries {
				if e.blocked(s.now()) != nil {
					continue
				}
				switch p := e.p.(type) {
				case knownTorrentFinder:
					held[e] = p.findKnown(rel.InfoHash)
				case *realDebrid:
					held[e], _ = p.list.known(p.opts.Now(), rel.InfoHash)
				}
				if held[e] == "" {
					delete(held, e)
				}
			}
			ordered, marked = s.orderMarkedAccounts(ctx, entries, rel, held)
			first = ordered[0]
			firstID = held[first]
			others := slices.DeleteFunc(slices.Clone(entries), func(e *entry) bool { return e == first })
			lookupCtx, cancel := context.WithCancel(ctx)
			result := make(chan map[*entry]string, 1)
			done := make(chan struct{})
			inventory = result
			go func() {
				defer close(done)
				result <- s.lookupAccountTorrents(lookupCtx, others, rel.InfoHash)
			}()
			defer func() {
				cancel()
				<-done
			}()
			*wait += time.Since(started)
			if !yield(playAccount{entry: first, torrentID: firstID, marked: marked[first], skipReadd: len(held) > 1}) || ctx.Err() != nil {
				return
			}
			started = time.Now()
		}
		if inventory != nil {
			select {
			case held = <-inventory:
				ordered, marked = s.orderMarkedAccounts(ctx, entries, rel, held)
			case <-ctx.Done():
				return
			}
		} else {
			ordered, held, marked = s.markedFirst(ctx, entries, rel)
		}
		*wait += time.Since(started)
		for _, e := range ordered {
			id := held[e]
			if e == first {
				continue
			}
			if canCheckAccount(ctx, e, held) && !yield(playAccount{entry: e, torrentID: id, marked: marked[e], skipReadd: len(held) > 1}) {
				return
			}
		}
		// An atomic cached-only provider normally discovers duplicate items while
		// creating. When it could not create, look for an existing item once as
		// the final fallback, without rerunning a failed create.
		if first != nil && firstID == "" && ctx.Err() == nil {
			if _, ok := first.p.(knownTorrentFinder); ok {
				if id := s.lookupAccountTorrents(ctx, []*entry{first}, rel.InfoHash)[first]; id != "" {
					yield(playAccount{entry: first, torrentID: id, skipReadd: true})
				}
			}
		}
	}
}
