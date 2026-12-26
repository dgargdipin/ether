package playback

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// prepareReadAheadAlternate gets one head start per playing generation. Live
// damage keeps its own preparation opportunity, even if it arrives while this
// work is still running or after the lookup failed.
func (m *Manager) prepareReadAheadAlternate(g *generation, offset int64) bool {
	s, d := g.sess, &g.damage
	s.mu.Lock()
	playing := s.viewerState == "playing" || (s.viewerState == "" && s.mediaDeliveredLocked())
	if !playing || s.closed || s.cur != g || s.preparedOnly || s.stoppedBySurface || !s.stopAt.IsZero() ||
		s.failingOver.Load() || g.ctx.Err() != nil {
		s.mu.Unlock()
		return false
	}
	if d.aheadStarted {
		d.mu.Lock()
		handled := d.aheadCancel != nil || d.aheadPrepared != nil
		d.mu.Unlock()
		s.mu.Unlock()
		return handled
	}
	ctx, cancel := context.WithTimeout(g.ctx, min(m.opts.FailoverTimeout, 20*time.Second))
	d.aheadStarted, d.aheadCancel = true, cancel
	tried := append(slices.Clone(s.tried), g.releaseID())
	alternates := slices.Clone(s.alternates)
	direct := s.decision == core.DecisionDirectPlay && !isTransportStream(s.container, s.name)
	s.mu.Unlock()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		cancel()
		s.mu.Lock()
		d.aheadCancel = nil
		s.mu.Unlock()
		return false
	}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		defer cancel()
		defer func() {
			s.mu.Lock()
			d.aheadCancel = nil
			s.mu.Unlock()
		}()
		stop := context.AfterFunc(s.stopCtx, cancel)
		defer stop()
		if ctx.Err() != nil || s.stopCtx.Err() != nil {
			return
		}

		tm := g.timeMapSnapshot()
		var detail string
		if tm.Valid() {
			seconds := int64(tm.TimeAt(offset) / time.Second)
			detail = fmt.Sprintf("%d:%02d", seconds/60, seconds%60)
		}
		m.recordTimeline(s, TimelineEvent{
			Kind: "read_ahead_gap", Level: "warn", Detail: detail,
			Message: "Found a gap ahead. Looking for another copy.",
		})

		alternates = slices.DeleteFunc(alternates, func(alt core.Release) bool {
			return alt.OpensOnDemand()
		})
		alternates = s.orderFallbackQuality(alternates)
		if direct {
			current := g.res.Release
			current.Size = g.src.Size()
			alternates = orderExactSizeFirst(alternates, current)
		}
		attempts := 3
		if m.opts.MaxAttempts > 0 {
			attempts = min(attempts, m.opts.MaxAttempts)
		}
		res, err := m.nextResolutionWithBudget(ctx, s, &tried, nil, alternates, searchReadAheadAlternate, &failoverBudget{remaining: attempts})
		if s.stopCtx.Err() != nil || g.ctx.Err() != nil || ctx.Err() == context.Canceled {
			return
		}
		if err != nil || ctx.Err() != nil || res == nil || len(res.NZB) == 0 {
			m.recordTimeline(s, TimelineEvent{
				Kind: "read_ahead_no_backup", Level: "info",
				Message: "Could not prepare another copy in advance.",
			})
			return
		}
		s.mu.Lock()
		if s.cur != g || s.closed || ctx.Err() != nil {
			s.mu.Unlock()
			return
		}
		d.mu.Lock()
		d.aheadPrepared = res
		d.mu.Unlock()
		s.mu.Unlock()
		m.recordTimeline(s, TimelineEvent{
			Kind: "read_ahead_backup", Level: "info",
			Message: "Found another copy to try if playback needs it.",
		})

		_ = m.deps.Engine.Prefetch(ctx, res.Release.ID, res.NZB, 0, 256<<10)
		if tm.Size > 0 && offset > 0 && res.Release.Size > 0 && ctx.Err() == nil {
			// Warm the likely cutover area. Normal failover aligns the actual
			// timestamp and checks that the replacement fits.
			start := int64(float64(res.Release.Size) * float64(offset) / float64(tm.Size))
			_ = m.deps.Engine.Prefetch(ctx, res.Release.ID, res.NZB, max(0, start-(2<<20)), 4<<20)
		}
	}()
	return true
}

type readAheadAlternateKey struct{}

// Reuse the fetched bytes only when the regular candidate path reaches this
// release. This preserves the path's ordering, eligibility and health checks.
func (g *generation) withReadAheadAlternate(ctx context.Context) context.Context {
	g.damage.mu.Lock()
	res := g.damage.aheadPrepared
	g.damage.mu.Unlock()
	if res == nil {
		return ctx
	}
	return context.WithValue(ctx, readAheadAlternateKey{}, res)
}

// Caller holds s.mu.
func (s *session) cancelReadAheadPreparationLocked() {
	if s.cur != nil && s.cur.damage.aheadCancel != nil {
		s.cur.damage.aheadCancel()
		s.cur.damage.aheadCancel = nil
	}
}
