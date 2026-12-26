package playback

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	encoderRecoveryProbeBudget = 3 * time.Second
	encoderRecoveryBaseDelay   = 30 * time.Second
	maxEncoderRecoveryAttempts = 3
	replacementRecoveryRunway  = 4 * time.Second
)

type encoderStatusSource interface{ EncoderStatus() *core.EncoderStatus }

func canSwapToVideoCopy(hls core.HLSSession) bool {
	if hls == nil {
		return false
	}
	if c, ok := hls.(interface{ CanSwapToVideoCopy() bool }); ok {
		return c.CanSwapToVideoCopy()
	}
	_, ok := hls.(interface{ SwapWouldCopyVideo(core.MediaInfo) bool })
	return ok
}

// checkEncoderSpeed uses fresh authenticated viewer telemetry, published
// contiguous output and two distinct ffmpeg progress reports. Low speed
// suppresses provider blame even before recovery is necessary.
func (m *Manager) checkEncoderSpeed(s *session, g *generation, hls core.HLSSession, now time.Time) bool {
	source, ok := hls.(encoderStatusSource)
	if !ok {
		return false
	}
	status := source.EncoderStatus()
	audioOnly := g != nil && g.videoAbsent()
	if status == nil || audioOnly || status.Decision.VideoCopy || status.Phase != "running" || status.Speed <= 0 || status.UpdatedAt.IsZero() || now.Sub(status.UpdatedAt) > 8*time.Second || now.Before(status.UpdatedAt) || now.Sub(status.StartedAt) < 6*time.Second {
		s.mu.Lock()
		s.encoderRecoveryReason, s.encoderRunway = "", nil
		s.mu.Unlock()
		s.speedMu.Lock()
		s.encoderSlowChecks = 0
		s.speedMu.Unlock()
		return false
	}
	slow := status.Speed < 0.95
	s.mu.Lock()
	viewerAt, position, state := s.viewerAt, s.viewerPosition, s.viewerState
	s.mu.Unlock()
	buffer, ok := hls.(core.RecoveryBufferSource)
	if !ok || state != "playing" || viewerAt.IsZero() || now.Before(viewerAt) || now.Sub(viewerAt) > 30*time.Second {
		s.mu.Lock()
		s.encoderRecoveryReason, s.encoderRunway = "", nil
		s.mu.Unlock()
		s.speedMu.Lock()
		s.encoderSlowChecks = 0
		s.speedMu.Unlock()
		return slow
	}
	b := buffer.RecoveryBuffer()
	if !viewerAt.After(b.SeekAt) || b.ReadyUntil <= 0 {
		s.mu.Lock()
		s.encoderRecoveryReason, s.encoderRunway = "", nil
		s.mu.Unlock()
		s.speedMu.Lock()
		s.encoderSlowChecks = 0
		s.speedMu.Unlock()
		return slow
	}
	position += now.Sub(viewerAt)
	lead := max(time.Duration(0), b.ReadyUntil-position)
	runway := time.Duration(0)
	if slow {
		runway = time.Duration(float64(lead) / (1 - status.Speed))
	}
	copyRecoverable := canSwapToVideoCopy(hls)
	s.speedMu.Lock()
	if s.encoderRunAt != status.StartedAt {
		s.encoderRunAt, s.encoderSampleAt = status.StartedAt, time.Time{}
		s.encoderSlowChecks = 0
	}
	if s.encoderSeekAt != b.SeekAt {
		s.encoderSeekAt, s.encoderSampleAt = b.SeekAt, time.Time{}
		s.encoderSlowChecks = 0
	}
	if status.UpdatedAt.After(s.encoderSampleAt) {
		s.encoderSampleAt = status.UpdatedAt
		if slow {
			s.encoderSlowChecks++
		} else {
			s.encoderSlowChecks = 0
		}
	}
	exhausted := s.encoderMisses >= maxEncoderRecoveryAttempts
	inFlight := g.backgroundFailover.Load()
	runwayLimit := 30 * time.Second
	if g.historyFailover {
		// Give the replacement and its quality controller the remaining
		// buffer. Search again only once it is about to run out.
		runwayLimit = replacementRecoveryRunway
	}
	trigger := slow && copyRecoverable && !exhausted && !inFlight && s.encoderSlowChecks >= 2 && runway <= runwayLimit && !now.Before(s.encoderRetryAt)
	if trigger {
		s.encoderSlowChecks = 0
		s.encoderRetryAt = now.Add(encoderRecoveryBaseDelay << s.encoderMisses)
	}
	s.speedMu.Unlock()
	s.mu.Lock()
	if slow {
		s.encoderRecoveryReason = "encoder output below real time"
		if exhausted {
			s.encoderRecoveryReason = "encoder output below real time; compatible-copy recovery exhausted"
		}
		r := runway
		s.encoderRunway = &r
		if trigger || inFlight {
			s.encoderRecoveryReason = "searching for a compatible video copy"
		}
	} else {
		s.encoderRecoveryReason, s.encoderRunway = "", nil
	}
	s.mu.Unlock()
	if trigger {
		m.backgroundEncoderFailover(s, g, position)
	}
	return slow
}

func (m *Manager) backgroundEncoderFailover(s *session, g *generation, at time.Duration) {
	if !g.backgroundFailover.CompareAndSwap(false, true) {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		g.backgroundFailover.Store(false)
		return
	}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		defer g.backgroundFailover.Store(false)
		ctx, cancel := context.WithTimeout(m.ctx, min(m.opts.FailoverTimeout, encoderRecoveryProbeBudget))
		defer cancel()
		if s.stopCtx != nil {
			stop := context.AfterFunc(s.stopCtx, cancel)
			defer stop()
		}
		stillSlow := func() bool {
			if s.current() != g {
				return false
			}
			s.mu.Lock()
			playing := s.viewerState == "playing"
			viewerAt, position := s.viewerAt, s.viewerPosition
			s.mu.Unlock()
			if !playing {
				return false
			}
			hls, ok := m.deps.HLSLookup(s.id)
			if !ok || hls == nil || !canSwapToVideoCopy(hls) {
				return false
			}
			source, ok := hls.(encoderStatusSource)
			if !ok {
				return false
			}
			status := source.EncoderStatus()
			audioOnly := g != nil && g.videoAbsent()
			now := m.now()
			if status == nil || audioOnly || status.Decision.VideoCopy || status.Phase != "running" || status.Speed <= 0 || status.Speed >= 0.95 ||
				status.UpdatedAt.IsZero() || now.Sub(status.UpdatedAt) > 8*time.Second {
				return false
			}
			if !g.historyFailover {
				return true
			}
			buffer, ok := hls.(core.RecoveryBufferSource)
			if !ok || viewerAt.IsZero() || now.Before(viewerAt) || now.Sub(viewerAt) > 30*time.Second {
				return false
			}
			b := buffer.RecoveryBuffer()
			lead := max(time.Duration(0), b.ReadyUntil-position-now.Sub(viewerAt))
			return viewerAt.After(b.SeekAt) && b.ReadyUntil > 0 && float64(lead) <= float64(replacementRecoveryRunway)*(1-status.Speed)
		}
		next, err := m.failoverWith(ctx, s, g, at, failoverOpts{encoder: true, reason: "encoder output slower than playback", followPlayer: true, preserveBuffer: true, quietFailure: true, stillNeeded: stillSlow})
		if err == nil && next != nil && next != g {
			s.speedMu.Lock()
			s.encoderMisses = 0
			s.speedMu.Unlock()
			return
		}
		if err != nil && m.ctx.Err() == nil && (s.stopCtx == nil || s.stopCtx.Err() == nil) {
			s.speedMu.Lock()
			s.encoderMisses++
			misses := s.encoderMisses
			exhausted := misses >= maxEncoderRecoveryAttempts
			s.speedMu.Unlock()
			s.mu.Lock()
			if s.cur == g {
				if exhausted {
					s.encoderRecoveryReason = "encoder output below real time; compatible-copy recovery exhausted"
				} else {
					s.encoderRecoveryReason = "encoder output below real time; compatible-copy recovery failed"
				}
			}
			s.mu.Unlock()
			if exhausted {
				m.log.Warn("stopping slow-encoder failover recovery after bounded attempts", "session", s.id, "attempts", misses, "err", err)
			} else {
				m.log.Info("no compatible copy available for slow encoder", "session", s.id, "attempt", misses, "maxAttempts", maxEncoderRecoveryAttempts, "err", err)
			}
		}
	}()
}
