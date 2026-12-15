package playback

import (
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func (m *Manager) observeClientLinkStall(s *session, g *generation, hls core.HLSSession, pull core.ClientPull, now time.Time) {
	s.mu.Lock()
	if s.cur != g || s.closed || s.viewerState == "paused" || s.viewerState == "stopped" {
		s.mu.Unlock()
		return
	}
	g.stallTimes = [3]time.Time{}
	if !pull.BelowMediaRate() || pull.SeekAt != s.clientLinkSeekAt || now.Sub(s.clientLinkStallAt) > 2*time.Minute {
		s.clientLinkStalls = 0
	}
	s.clientLinkSeekAt = pull.SeekAt
	if !pull.BelowMediaRate() {
		s.mu.Unlock()
		return
	}
	s.clientLinkStallAt = now
	s.clientLinkStalls++
	budget := pull.PullKbps * 75 / 100
	for _, limit := range []int{s.clientCap.BitrateKbps, s.caps.MaxBitrateKbps, s.caps.UploadBudgetCapKbps, s.caps.QualityRuleMaxBitrateKbps} {
		if limit > 0 {
			budget = min(budget, limit)
		}
	}
	adapt := s.clientLinkStalls >= 3
	if adapt {
		s.clientLinkStalls = 0
	}
	s.mu.Unlock()
	reducer, ok := hls.(core.ClientBitrateReducer)
	if !adapt || !ok || budget <= 0 {
		return
	}
	// Serialize with source replacement. A subsequent stall can retry if
	// recovery is already in progress.
	select {
	case s.failSem <- struct{}{}:
		defer unlock(s.failSem)
	default:
		return
	}
	d, err := reducer.ReduceClientBitrate(g.ctx, m.urlFor(g), pull.SeekAt, budget)
	if err != nil {
		return
	}
	reason := fmt.Sprintf("%s (about %.1f Mbps available, %.1f Mbps needed), so Ether lowered the quality.",
		core.ClientLinkQualityPrefix, float64(pull.PullKbps)/1000, float64(pull.MediaKbps)/1000)
	s.mu.Lock()
	s.clientLinkQuality = reason
	s.mu.Unlock()
	d.Reason = reason
	s.resetSpeed(now, m.opts.SpeedGrace)
	m.SetDecision(s.id, d)
}
