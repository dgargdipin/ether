package usenet

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type bodyCapacitySpillKey struct{}
type bodySpillClaimKey struct{}

var errBodyCapacitySpill = errors.New("usenet: BODY moved to a provider with a free connection")

func claimBodySpill(ctx context.Context, primary *pool, prio core.Priority, pools []*pool, known []string) (int, func()) {
	assist := core.UsenetThroughputRouteFrom(ctx)
	if assist.PrimaryOnly != nil && assist.PrimaryOnly() {
		return -1, nil
	}
	until := burstUntil(ctx)
	hint := core.ProviderMissHintFrom(ctx)
	for i, p := range pools {
		if p.cfg.Backfill || p.cfg.Metered && core.IsStartupArticle(ctx) ||
			p.cfg.Priority <= primary.cfg.Priority || slices.Contains(known, p.key) {
			continue
		}
		if hint != nil && !hint.LacksWholeFile(primary.key) && hint.LacksWholeFile(p.key) {
			continue
		}
		for {
			claims := p.bodySpillClaims.Load()
			if prio == core.PriorityLive && p.spare(prio, until) <= 0 ||
				prio != core.PriorityLive && !p.quiet(prio, until) {
				break
			}
			if p.bodySpillClaims.CompareAndSwap(claims, claims+1) {
				return i, sync.OnceFunc(func() {
					p.bodySpillClaims.Add(-1)
					p.sockets.signalBodyCapacity()
				})
			}
		}
	}
	return -1, nil
}

// Cross-tier spillover. Priority tiers are strict while the first usable
// primary provider can start a request at once. When it cannot (every slot
// held or already spoken for by queued work), the request goes to the first
// lower-priority, non-backfill provider that can, instead of queueing behind
// the busy one while a second account idles. Viewer (live) requests spill to
// any such provider with a free slot. Speculative readahead and prefetch
// spill only onto a quiet provider: no viewer work and nothing queued there,
// and at least half its slots still free after this request, so a spill can
// never crowd out the live requests the secondary exists to absorb. Backfill
// accounts stay out of ordinary spill routing. Playback assist can promote
// them under the separate rules below.

// serves reports whether a request could be answered here at all, by the
// same checks get makes: idle sockets may be used (no credential lockout or
// command backoff), and either new dials are allowed or an idle socket is
// left (connect backoff pauses dials only).
func (p *pool) serves() bool {
	if p.brk.idleAllowed() != nil {
		return false
	}
	if p.brk.allow() == nil {
		return true
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.idle) > 0
}

// spare is how many more requests at prio this pool could start right now
// without queueing: free semaphore slots minus queued BODY work at the same
// or a more urgent priority. It is zero when the pool cannot serve (see
// serves), and while a handshake backoff would make a fresh connection wait
// and no idle connection is left. until is the readahead burst deadline
// (see BodyPartBurst), zero otherwise.
func (p *pool) spare(prio core.Priority, until time.Time) int {
	if !p.serves() {
		return 0
	}
	prio = clampPriority(prio)
	n := p.sem.available(prio, until) - int(p.bodySpillClaims.Load())
	if n <= 0 {
		return 0
	}
	p.bodyMu.Lock()
	for q := core.PriorityLive; q <= prio; q++ {
		n -= len(p.bodyQueue[q])
	}
	p.bodyMu.Unlock()
	if n <= 0 {
		return 0
	}
	p.mu.Lock()
	if len(p.idle) == 0 && time.Now().Before(p.limit.dialAfter) {
		n = 0
	}
	p.mu.Unlock()
	return n
}

// quiet reports whether speculative work at prio may borrow this pool: it
// serves no live request, nothing waits or is queued on it, and at least
// half its slots stay free after one more request.
func (p *pool) quiet(prio core.Priority, until time.Time) bool {
	s := p.sem.stats()
	if s.Live > 0 || s.Waiting[0]+s.Waiting[1]+s.Waiting[2] > 0 || 2*(s.InUse+int(p.bodySpillClaims.Load())+1) > s.Size {
		return false
	}
	p.bodyMu.Lock()
	queued := len(p.bodyQueue[0]) + len(p.bodyQueue[1]) + len(p.bodyQueue[2])
	p.bodyMu.Unlock()
	return queued == 0 && p.spare(prio, until) > 0
}

// routeReq describes one request for route.
type routeReq struct {
	prio core.Priority // the slot priority the request will take
	// health marks STAT/availability routing: providers whose STAT has been
	// failing real BODY downloads are ordered behind STAT-trusted providers.
	health bool
	// joinable, when set, reports that a pool already has this article in
	// flight; a request joins that work rather than spill away from it.
	joinable func(*pool) bool
	// race, when set, asks several providers for a BODY at once and keeps
	// the winner's part (startup_race.go).
	race func(ctx context.Context, rest []*pool, known []string) raceOutcome
}

// route returns the providers to try for one request: order(), with a
// lower-tier provider moved to the front when the first usable primary is
// saturated (see above). spill is that provider, or nil when tiers stayed
// strict. known lists pool keys already known to lack the article; those
// and providers that cannot serve are not considered usable.
func (f *Fetcher) route(ctx context.Context, req routeReq, known []string) (pools []*pool, spill *pool) {
	pools, balanced := f.orderSnapshot()
	return routePools(ctx, req, known, pools, balanced)
}

// promotePool preserves the fallback order behind the selected pool.
func promotePool(pools []*pool, i int) []*pool {
	if i == 0 {
		return pools
	}
	out := make([]*pool, 0, len(pools))
	out = append(out, pools[i])
	out = append(out, pools[:i]...)
	return append(out, pools[i+1:]...)
}

func routePools(ctx context.Context, req routeReq, known []string, pools []*pool, balanced bool) ([]*pool, *pool) {
	prio := req.prio
	// Providers past their learned retention for this post go behind the
	// others first; the STAT-trust and miss-hint orderings below are stable.
	pools, _ = demoteBeyondRetention(postAge(core.PostedAtFrom(ctx)), pools)
	if req.health {
		pools = demoteUntrustedStatPools(pools)
	}
	var hint *core.ProviderMissHint
	if !req.health && !core.IsBackgroundCheck(ctx) {
		hint = core.ProviderMissHintFrom(ctx)
		pools = demoteMissed(hint, pools, balanced)
	}
	usable := func(p *pool) bool {
		return !slices.Contains(known, p.key) && p.serves()
	}
	head := -1
	for i, p := range pools {
		if p.cfg.Backfill {
			break
		}
		if usable(p) {
			head = i
			break
		}
	}
	if head < 0 {
		return pools, nil
	}
	until := burstUntil(ctx)
	first := pools[head]
	if req.joinable != nil && req.joinable(first) {
		return promotePool(pools, head), nil
	}
	if !req.health && prio != core.PriorityPrefetch && !core.IsBackgroundCheck(ctx) {
		assist := core.UsenetThroughputRouteFrom(ctx)
		if assist.PrimaryOnly != nil && assist.PrimaryOnly() {
			// Keep the fallback chain for missing articles and provider errors.
			return promotePool(pools, head), nil
		}
		if assist.PreferBackup {
			// Try extra capacity before the ordinary busy-primary spill. A
			// lower tier can contribute while the primary still has slots.
			// Only the playback lane's normal spare slots are eligible.
			regularSpare := false
			unmeteredExists := false
			pick := -1
			var tier core.UsenetAssistTier
			age := postAge(core.PostedAtFrom(ctx))
			for i := head + 1; i < len(pools); i++ {
				p := pools[i]
				candidate := core.UsenetAssistRegular
				switch {
				case p.cfg.Metered:
					if !assist.AllowBlock {
						continue
					}
					candidate = core.UsenetAssistMetered
				case p.cfg.Backfill:
					if !assist.Starting && !assist.AllowBackfill {
						continue
					}
					candidate = core.UsenetAssistBackfill
				}
				sameTier := candidate == core.UsenetAssistRegular && samePoolTier(first, p, balanced)
				// An unmetered tier can exist even when all its slots are busy
				// or this one article cannot use it.
				if candidate != core.UsenetAssistMetered && !sameTier && p.serves() {
					unmeteredExists = true
				}
				if !usable(p) || p.retention.lacks(age) || (hint != nil && hint.Demoted(p.key)) ||
					p.spare(prio, until) <= 0 {
					continue
				}
				if sameTier {
					regularSpare = true
					continue
				}
				if pick < 0 || candidate < tier {
					pick, tier = i, candidate
				}
				if tier == core.UsenetAssistRegular {
					break
				}
			}
			if pick >= 0 && (tier != core.UsenetAssistMetered || (!regularSpare && (!assist.Starting || !unmeteredExists))) {
				p := pools[pick]
				if assist.UseBackup == nil || assist.UseBackup(providerLabel(first.cfg), providerLabel(p.cfg), tier) {
					return promotePool(pools, pick), p
				}
			}
			if assist.PrimaryOnly != nil && assist.PrimaryOnly() {
				return promotePool(pools, head), nil
			}
		}
	}
	if first.spare(prio, until) > 0 {
		return promotePool(pools, head), nil
	}
	preferred := hint != nil && !hint.Demoted(first.key)
	for i := head + 1; i < len(pools); i++ {
		p := pools[i]
		if p.cfg.Backfill {
			break
		}
		if !usable(p) {
			continue
		}
		if req.health && !first.statTrust.isUntrusted() && p.statTrust.isUntrusted() {
			continue
		}
		sameTier := samePoolTier(p, first, balanced) && (!req.health || p.statTrust.isUntrusted() == first.statTrust.isUntrusted())
		if hint != nil && ((!hint.LacksWholeFile(first.key) && hint.LacksWholeFile(p.key)) ||
			(sameTier && preferred && hint.Demoted(p.key))) {
			continue
		}
		ok := p.spare(prio, until) > 0
		if !sameTier && prio != core.PriorityLive {
			ok = p.quiet(prio, until)
		}
		if !ok {
			continue
		}
		out := promotePool(pools, i)
		if sameTier {
			// Load balancing inside a tier, not a spill.
			return out, nil
		}
		return out, p
	}
	return promotePool(pools, head), nil
}

// routePriority is the slot priority a BODY request will actually take:
// background health checks run at prefetch whatever the caller asked (STAT
// uses commandPriority).
func routePriority(ctx context.Context, prio core.Priority) core.Priority {
	if core.IsBackgroundCheck(ctx) {
		return core.PriorityPrefetch
	}
	return prio
}
