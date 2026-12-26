package app

import (
	"context"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/clusterbus"
	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/resolver"
)

func (a *App) connectBadReleaseBus() {
	a.badReleaseBus = clusterbus.NewInvalidator(a.clusterNode(), "bad-release", a.log, func(_ context.Context, _ []string, _ bool) {
		a.wakeBadReleaseWorker()
	})
	a.closers = append(a.closers, a.badReleaseBus.Close)
}

func (a *App) wakeBadReleaseWorker() {
	select {
	case a.badReleaseWake <- struct{}{}:
	default:
	}
}

func (a *App) notifyTitleBlockSwitches() {
	a.wakeBadReleaseWorker()
	a.badReleaseBus.Notify("title-block-switch")
}

func (a *App) titleBlockSwitchNodes(ctx context.Context) ([]string, error) {
	self := a.clusterNodeID()
	nodes := []string{self}
	if !a.clustered() {
		return nodes, nil
	}
	members, err := a.cluster.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, node := range members {
		if node.ID != self && node.Caps.Roles.Has(config.RoleSource) {
			nodes = append(nodes, node.ID)
		}
	}
	return nodes, nil
}

func (a *App) badReleaseCacheNodes(ctx context.Context) ([]string, error) {
	self := a.clusterNodeID()
	nodes := []string{self}
	if !a.clustered() {
		return nodes, nil
	}
	members, err := a.cluster.AllNodes(ctx)
	if err != nil {
		return nil, err
	}
	for _, node := range members {
		// Include offline source nodes: their local cache may still contain
		// this release when they return.
		if node.ID != self && node.Caps.Roles.Has(config.RoleSource) {
			nodes = append(nodes, node.ID)
		}
	}
	return nodes, nil
}

func (a *App) blockBadRelease(ctx context.Context, req resolver.BlockRequest, reason string) (resolver.BlockEntry, error) {
	if reason == "" {
		reason = "Blocked from Activity"
	}
	nodes, err := a.badReleaseCacheNodes(ctx)
	if err != nil {
		return resolver.BlockEntry{}, err
	}
	entry, err := a.resolver.BlockAndQueueCleanup(ctx, req, reason, nodes)
	if err != nil {
		return entry, err
	}
	if err := a.resolver.ForgetReleasePicks(ctx, req.ReleaseID); err != nil {
		a.log.Warn("forget blocked release choices", "release", req.ReleaseID, "err", err)
	}
	if entry.TitleKey != 0 {
		if a.catalog != nil {
			if title, err := a.catalog.Get(ctx, entry.TitleKey); err == nil && title != nil {
				if err := a.resolver.Forget(ctx, title); err != nil {
					a.log.Warn("forget blocked release search", "release", req.ReleaseID, "err", err)
				}
			}
		}
		if a.playback != nil {
			a.playback.InvalidateTitleEverywhere(entry.TitleKey)
		}
	}
	if svc := a.problemsService(); svc != nil {
		if err := svc.ResolveReleaseReport(ctx, req.ReleaseID); err != nil {
			a.log.Warn("resolve viewer report", "release", req.ReleaseID, "err", err)
		}
	}
	a.wakeBadReleaseWorker()
	a.badReleaseBus.Notify(req.ReleaseID)
	return entry, nil
}

// runBadReleaseCleanups reads only this node's due queue. Notifications wake
// it immediately; it sleeps until the next stored due time, and with nothing
// queued it reads nothing until the next notification or bus resync.
func (a *App) runBadReleaseCleanups(ctx context.Context) {
	const parallel = 2
	const idlePoll = time.Minute
	node := a.clusterNodeID()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.badReleaseWake:
			timer.Stop()
		case <-timer.C:
		}
		a.runTitleBlockSwitches(ctx, node, parallel)
		jobs, err := a.resolver.DueBadReleaseCleanups(ctx, node, time.Now(), parallel)
		if err != nil {
			if ctx.Err() == nil {
				a.log.Warn("read pending cache cleanups", "err", err)
			}
			timer.Reset(idlePoll)
			continue
		}
		var batch sync.WaitGroup
		for _, job := range jobs {
			batch.Go(func() { a.runBadReleaseCleanup(ctx, node, job) })
		}
		batch.Wait()
		next, err := a.resolver.NextBadReleaseCleanup(ctx, node)
		switch {
		case err != nil:
			timer.Reset(idlePoll)
		case !next.IsZero():
			timer.Reset(max(time.Second, time.Until(next)))
		}
		// Otherwise nothing is queued: sleep until a block or a bus wake
		// (a bus resync re-wakes after a missed one).
	}
}

func (a *App) runTitleBlockSwitches(ctx context.Context, node string, limit int) {
	if a.playback == nil {
		return
	}
	jobs, err := a.resolver.TakeTitleBlockSwitches(ctx, node, limit)
	if err != nil {
		if ctx.Err() == nil {
			a.log.Warn("read pending title block switches", "err", err)
		}
		return
	}
	var batch sync.WaitGroup
	for _, job := range jobs {
		batch.Go(func() { a.switchOffBlockedRelease(ctx, job.TitleKey, job.ReleaseID) })
	}
	batch.Wait()
	if len(jobs) == limit {
		a.wakeBadReleaseWorker()
	}
}

func (a *App) switchOffBlockedRelease(ctx context.Context, key core.RatingKey, releaseID string) {
	switchCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	if key != 0 {
		a.playback.SwitchOffTitleRelease(switchCtx, key, releaseID)
	} else {
		a.playback.SwitchOffRelease(switchCtx, releaseID)
	}
}

func (a *App) runBadReleaseCleanup(ctx context.Context, node string, job resolver.BadReleaseCleanup) {
	blocked, err := a.resolver.OwnerReleaseBlocked(ctx, job.ReleaseID)
	var retryAt time.Time
	if err != nil || blocked && !a.tryBadReleaseCleanup(ctx, node, job) {
		backoff := min(time.Minute, 5*time.Second<<job.Attempts)
		retryAt = time.Now().Add(backoff)
	}
	if ctx.Err() != nil {
		return
	}
	if err := a.resolver.FinishBadReleaseCleanup(ctx, node, job, retryAt); err != nil && ctx.Err() == nil {
		a.log.Warn("update pending cache cleanup", "release", job.ReleaseID, "err", err)
	}
}

func (a *App) tryBadReleaseCleanup(ctx context.Context, node string, job resolver.BadReleaseCleanup) bool {
	if !job.SwitchAttempted && a.playback != nil {
		claimed, err := a.resolver.BeginBadReleaseSwitch(ctx, node, job)
		if err != nil || !claimed {
			return false
		}
		a.switchOffBlockedRelease(ctx, 0, job.ReleaseID)
		// A concurrent unblock can cancel a cleanup while failover is opening
		// an alternate. Recheck before retiring any more cached files.
		blocked, err := a.resolver.OwnerReleaseBlocked(ctx, job.ReleaseID)
		if err != nil || !blocked {
			return err == nil
		}
	}
	if ctx.Err() != nil {
		return false
	}
	protection := a.cachePlaybackProtection(ctx, job.ReleaseID)
	return !protection.playing && a.evictCachedRelease(ctx, job.ReleaseID, blockReleaseCache, protection.ids).complete()
}
