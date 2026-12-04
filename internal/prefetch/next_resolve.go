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

func (p *Prefetcher) queueNextEpisodeResolve(user *core.User, previous core.RatingKey) {
	caps, live, _ := p.deps.Hints.ClientCaps(user.ID, previous)
	if !live || caps.Protocol != "silo" || caps.ClientID == "" {
		return
	}
	viewer := *user
	id := fmt.Sprintf("%s:%d:%s:%d", nextResolveJobKind, user.ID, caps.ClientID, previous)
	if p.enqueue(job{
		id:       id,
		kind:     nextResolveJobKind,
		titleKey: previous,
		ttl:      20 * time.Minute,
		run: func(ctx context.Context) error {
			p.resolveNextEpisode(ctx, &viewer, previous, caps)
			return nil
		},
	}) {
		p.log.Info("next episode resolve queued", "previous", previous, "viewer", user.ID)
	}
}

// resolveNextEpisode warms search, link and health evidence. The ordinary
// Play request still chooses the release and holds all session authority.
func (p *Prefetcher) resolveNextEpisode(ctx context.Context, user *core.User, previous core.RatingKey, caps core.ClientCaps) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	ctx, profile := core.WithWaitProfile(ctx)
	started := time.Now()
	var key core.RatingKey
	var release string
	var debridCalls, sampleBytes atomic.Int64
	var capped atomic.Bool
	outcome := "disabled"
	defer func() {
		level := slog.LevelInfo
		switch outcome {
		case "catalog_lookup_failed", "resolve_failed", "provider_auth_failed":
			level = slog.LevelWarn
		}
		p.log.Log(ctx, level, "next episode resolve finished", "previous", previous, "item", key, "viewer", user.ID,
			"outcome", outcome, "release", release, "elapsed", time.Since(started), "request_id", profile.ID,
			"provider_calls", debridCalls.Load(), "sample_bytes", sampleBytes.Load(), "budget_capped", capped.Load(), "phases", profile.Snapshot())
	}()
	if cfg := p.config(); cfg.DisableSpeculation || cfg.SpeculativeWarming == "off" || cfg.Mode != "off" || !p.deps.ResolveNextSilo() {
		return
	}
	current, live, _ := p.deps.Hints.ClientCaps(user.ID, previous)
	if !live || current.Protocol != caps.Protocol || current.ClientID != caps.ClientID {
		outcome = "previous_session_ended"
		return
	}
	finishLookup := core.MeasureWait(ctx, "next_episode.lookup")
	next, err := p.deps.Catalog.NextEpisode(ctx, previous)
	finishLookup()
	if ctx.Err() != nil {
		outcome = "cancelled"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			outcome = "timeout"
		}
		return
	}
	if errors.Is(err, core.ErrNotFound) || (err == nil && next == nil) {
		outcome = "no_successor"
		return
	}
	if err != nil {
		outcome = "catalog_lookup_failed"
		return
	}
	key = next.Key
	if key == previous || key.Kind() != core.KindEpisode {
		outcome = "no_successor"
		return
	}
	if next.IsFutureRelease(p.now()) {
		outcome = "unreleased"
		return
	}
	ctx = core.WithIndexerPurpose(core.WithContinuationSearch(ctx), core.IndexerPurposeWarmup)
	ctx = core.WithNextEpisodePreparation(ctx, previous, nil)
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
	res, err := p.deps.Resolver.Resolve(ctx, core.ResolveRequest{Title: next, Client: current, User: user})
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
