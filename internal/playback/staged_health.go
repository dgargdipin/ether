package playback

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/logredact"
)

// Staged health (usenet.stagedHealth): the resolver may answer a Play's
// Usenet check after its first stage while the rest of the same sample is
// checked in the background (core.StagedHealth). Playback is where the
// background verdict must land before the viewer could be hurt by it.
//
// Only a session Ether will transcode can move to another release mid-play
// without the viewer seeing an error: its HLS output restarts at a segment
// boundary through the ordinary failover. A direct-play (or direct-stream)
// client holds the original file's bytes and size, and a replacement file
// ends its response. So every other session waits, after its release is
// opened and probed (which overlaps the background stage), for the
// background verdict before Play answers; a damaged release then fails like
// any release that cannot open, and the next candidate is tried.

// Only Play requests whose session can replace its source may stage validation.
func allowStagedHealth(ctx context.Context, s *session) context.Context {
	if s.exact || s.isKind() || s.offlineOriginal != nil || s.caps.Download || s.caps.OriginalDownload ||
		s.caps.BroadcastBitrateKbps > 0 || s.switchFrom != "" || core.DiscNavigation(ctx) {
		return ctx
	}
	return core.AllowStagedHealth(ctx)
}

func (m *Manager) stagedHealthGate(ctx context.Context, s *session, g *generation) error {
	check := g.res.StagedHealth
	if check == nil {
		return nil
	}
	// Direct play and remux keep their full check. With a video transcode,
	// the usual failover can replace the input at an HLS segment boundary.
	dec, _ := m.probedNeedsVideoTranscode(g.infoSnapshot(), s.caps)
	if core.StagedHealthAllowed(ctx) && dec.Kind == core.DecisionTranscode && !dec.VideoCopy {
		if err, done := check.Verdict(); !done || !errors.Is(err, core.ErrArticleMissing) {
			return nil
		}
	}
	if errors.Is(check.Await(ctx), core.ErrArticleMissing) {
		return core.ErrArticleMissing
	}
	return ctx.Err()
}

// watchStagedHealth follows the background verdict of a session that
// started before it (stagedMidPlay). Damage fails the session over through
// the ordinary path, as a failed read of that release would, at the
// viewer's position so the switch lands at a segment boundary before the
// damaged part is reached.
func (m *Manager) watchStagedHealth(s *session, g *generation) {
	if g == nil || g.res.StagedHealth == nil {
		return
	}
	check := g.res.StagedHealth
	if err, done := check.Verdict(); done && !errors.Is(err, core.ErrArticleMissing) {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		ctx := g.ctx
		if ctx == nil {
			ctx = s.stopCtx
		}
		err := check.Await(ctx)
		if !errors.Is(err, core.ErrArticleMissing) {
			return
		}
		release := logredact.String(g.res.Release.Name)
		if s.isClosed() || s.current() != g {
			m.log.Info("release health stage 2 found damage after play started; session already moved on", "session", s.id, "release", release)
			return
		}
		g.noteReadFailure(err)
		position, _, known := m.repairHorizon(g, core.RepairEvent{Offset: -1})
		if !known {
			s.mu.Lock()
			position = s.viewerPosition
			s.mu.Unlock()
		}
		fctx, cancel := context.WithTimeout(s.stopCtx, m.opts.FailoverTimeout)
		started := time.Now()
		ng, ferr := m.failoverWith(fctx, s, g, position, failoverOpts{
			reason:       "background health check found missing articles",
			followPlayer: true, preserveBuffer: true, inputFailure: true,
		})
		cancel()
		switched := ferr == nil && ng != nil && ng != g
		m.log.Warn("release health stage 2 found damage after play started", "session", s.id, "release", release,
			"at", position, "failover", switched, "failover_ms", time.Since(started).Milliseconds(), "err", ferr)
	}()
}
