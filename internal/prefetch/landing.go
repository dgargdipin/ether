package prefetch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
)

// The landing-page warmer prepares the source a Play would choose for the
// titles the owner's Silo home just delivered, so pressing Play does not pay
// for discovery, a TorBox link and a health probe. It runs a bounded cycle
// every LandingInterval, spends only background budgets, and never touches
// media.
const (
	landingResolveJobKind = "landing_resolve"
	// landingKeysLimit bounds the page snapshot; rows beyond it are ignored.
	landingKeysLimit = 120
)

type landingPage struct {
	user *core.User
	keys []core.RatingKey
	at   time.Time
}

// NoteLandingPage records the titles a Silo home row delivery put on screen.
// The periodic landing cycle prepares each one for the same viewer and the
// viewer's latest device caps. Shows and seasons are skipped: Play opens an
// episode or a movie, not a container.
func (p *Prefetcher) NoteLandingPage(user *core.User, keys []core.RatingKey) {
	if p == nil || user == nil || !user.IsOwner || len(keys) == 0 {
		return
	}
	out := make([]core.RatingKey, 0, min(len(keys), landingKeysLimit))
	seen := make(map[core.RatingKey]bool, len(keys))
	for _, key := range keys {
		if seen[key] {
			continue
		}
		switch key.Kind() {
		case core.KindMovie, core.KindEpisode:
		default:
			continue
		}
		seen[key] = true
		out = append(out, key)
		if len(out) >= landingKeysLimit {
			break
		}
	}
	if len(out) == 0 {
		return
	}
	u := *user
	p.landingMu.Lock()
	if p.landing == nil {
		p.landing = map[int64]*landingPage{}
	}
	p.landing[u.ID] = &landingPage{user: &u, keys: out, at: p.now()}
	p.landingMu.Unlock()
	select {
	case p.landingWake <- struct{}{}:
	default:
	}
}

func (p *Prefetcher) landingLoop() {
	defer p.wg.Done()
	timer := time.NewTimer(p.opts.LandingInterval)
	defer timer.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-p.landingWake:
			// A page was just delivered. Prepare it after the browse settles,
			// but do not keep restarting the cycle on every refresh.
			p.landingMu.Lock()
			last := p.landingLast
			p.landingMu.Unlock()
			if p.now().Sub(last) < p.opts.LandingInterval/3 {
				continue
			}
			if !timer.Stop() {
				select {
				case <-timer.C:
				default:
				}
			}
			timer.Reset(2 * time.Minute)
			continue
		case <-timer.C:
		}
		p.warmLanding(p.ctx)
		timer.Reset(p.opts.LandingInterval)
	}
}

// warmLanding prepares one title at a time, spaced so the shared background
// admission never sees a burst. The queue therefore holds at most one landing
// job and next-episode work keeps its place.
func (p *Prefetcher) warmLanding(ctx context.Context) {
	if p.deps.Hints == nil || p.deps.ResolveNextSilo == nil || !p.deps.ResolveNextSilo() {
		return
	}
	cfg := p.config()
	if cfg.DisableSpeculation || cfg.SpeculativeWarming == "off" {
		return
	}
	p.landingMu.Lock()
	pages := make([]*landingPage, 0, len(p.landing))
	for _, page := range p.landing {
		pages = append(pages, page)
	}
	p.landingMu.Unlock()
	if len(pages) == 0 {
		return
	}
	limit := p.opts.LandingLimit
	if limit <= 0 {
		limit = 60
	}
	started := p.now()
	var queued, skipped, capped int
	defer func() {
		p.landingMu.Lock()
		p.landingLast = p.now()
		p.landingMu.Unlock()
	}()
	for _, page := range pages {
		if ctx.Err() != nil {
			return
		}
		if len(page.keys) > limit {
			capped++
		}
		for i, key := range page.keys {
			if i >= limit {
				break
			}
			if ctx.Err() != nil {
				return
			}
			caps, live, ok := p.deps.Hints.ClientCaps(page.user.ID, key)
			if !ok || live || caps.ClientID == "" || caps.Product == "" {
				skipped++
				continue
			}
			title, err := p.landingTitle(ctx, key)
			if err != nil || title == nil || (title.Type != core.TypeMovie && title.Type != core.TypeEpisode) ||
				title.IsFutureRelease(p.now()) {
				skipped++
				continue
			}
			user := page.user
			if p.enqueue(job{
				id:       fmt.Sprintf("%s:%d:%s", landingResolveJobKind, user.ID, key),
				kind:     landingResolveJobKind,
				titleKey: key,
				ttl:      p.opts.LandingInterval,
				run: func(ctx context.Context) error {
					p.resolveLanding(ctx, user, title, caps)
					return nil
				},
			}) {
				queued++
			} else {
				skipped++
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(p.opts.LandingSpacing):
			}
		}
	}
	p.log.Info("landing resolve cycle finished", "pages", len(pages), "queued", queued, "skipped", skipped,
		"capped", capped, "limit", limit, "elapsed", p.now().Sub(started))
}

func (p *Prefetcher) landingTitle(ctx context.Context, key core.RatingKey) (*core.Title, error) {
	if lookup, ok := p.deps.Catalog.(core.StoredTitleLookup); ok {
		return lookup.StoredTitle(ctx, key)
	}
	return p.deps.Catalog.Get(ctx, key)
}

// resolveLanding runs the ordinary resolver for one landing title under the
// same budget as a next-episode warm-up. Play still chooses and validates its
// own release; this only leaves search, link and health evidence behind.
func (p *Prefetcher) resolveLanding(ctx context.Context, user *core.User, title *core.Title, caps core.ClientCaps) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ctx, profile := core.WithWaitProfile(ctx)
	started := time.Now()
	var release string
	var debridCalls, sampleBytes atomic.Int64
	var capped atomic.Bool
	outcome := "disabled"
	defer func() {
		level := slog.LevelInfo
		switch outcome {
		case "resolve_failed", "provider_auth_failed":
			level = slog.LevelWarn
		}
		p.log.Log(ctx, level, "landing resolve finished", "item", title.Key, "viewer", user.ID,
			"outcome", outcome, "release", release, "elapsed", time.Since(started), "request_id", profile.ID,
			"provider_calls", debridCalls.Load(), "sample_bytes", sampleBytes.Load(), "budget_capped", capped.Load(),
			"phases", profile.Snapshot())
	}()
	cfg := p.config()
	if cfg.DisableSpeculation || cfg.SpeculativeWarming == "off" || !p.deps.ResolveNextSilo() {
		return
	}
	// The next-episode marker is the background-preparation contract the
	// resolver and debrid pacing already enforce: torrent-only descriptors,
	// no availability or verified writes, and no added torrents.
	ctx = core.WithIndexerPurpose(ctx, core.IndexerPurposeWarmup)
	ctx = core.WithNextEpisodePreparation(ctx, title.Key, nil)
	ctx, _ = core.WithSpeculative(ctx)
	ctx = core.WithBackgroundBudget(ctx, func(ctx context.Context, resource, source string, amount int64) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch resource {
		case "hit":
			return nil // the indexer still enforces the unattended quota
		case "debrid":
			if debridCalls.Add(amount) <= 6 {
				return nil
			}
			debridCalls.Add(-amount)
			capped.Store(true)
		case "bytes":
			if source == "debrid" {
				if sampleBytes.Add(amount) <= 128<<10 {
					return nil
				}
				sampleBytes.Add(-amount)
				capped.Store(true)
			}
		}
		return core.ErrBudgetExhausted
	})
	res, err := p.deps.Resolver.Resolve(ctx, core.ResolveRequest{Title: title, Client: caps, User: user})
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		outcome = "timeout"
	case ctx.Err() != nil:
		outcome = "cancelled"
	case errors.Is(err, core.ErrDebridAuth):
		outcome = "provider_auth_failed"
	case errors.Is(err, core.ErrDebridThrottled):
		outcome = "provider_throttled"
	case errors.Is(err, core.ErrBudgetExhausted), err != nil && capped.Load():
		outcome = "budget_exhausted"
	case errors.Is(err, core.ErrForegroundOnly), errors.Is(err, core.ErrNotAvailable), errors.Is(err, core.ErrNotCached), errors.Is(err, core.ErrSourceUnavailable):
		outcome = "no_ready_source"
	case err != nil:
		outcome = "resolve_failed"
	case res == nil:
		outcome = "no_ready_source"
	default:
		outcome = "resolved_other_source"
		release = res.Release.ID
		if payload, err := debrid.DecodePayload(res.NZB); err == nil && payload.Kind == config.DebridTorBox && payload.Zip == nil && payload.URL != "" {
			outcome = "torbox_link_prepared"
		}
	}
}
