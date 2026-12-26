package transcode

import (
	"github.com/braedonsaunders/ether/internal/core"
)

// velaOpeningBase changes the base before continuation admission so the first
// encoder and every advertised alternative share the selected rung's clock.
func velaOpeningBase(rungs []rung, policy *core.VelaOpeningPolicy) int {
	best, outsideViewport, lowest := -1, -1, -1
	for i, r := range rungs {
		if r.outsideRealtimeLadder || r.peakKbps <= 0 {
			continue
		}
		if !r.decision.VideoCopy && (lowest < 0 || r.peakKbps < rungs[lowest].peakKbps) {
			lowest = i
		}
		if r.decision.VideoCopy && policy.Uncertain || !policy.Fits(r.peakKbps) ||
			(policy.SeedHeight > 0 && (r.height > policy.SeedHeight || r.width > policy.SeedHeight*16/9)) {
			continue
		}
		if r.decision.VideoCopy {
			return i
		}
		if (policy.MaxWidth > 0 && r.width > policy.MaxWidth) || (policy.MaxHeight > 0 && r.height > policy.MaxHeight) {
			if outsideViewport < 0 || r.peakKbps < rungs[outsideViewport].peakKbps {
				outsideViewport = i
			}
			continue
		}
		if best < 0 || betterVelaOpening(r, rungs[best]) {
			best = i
		}
	}
	if best >= 0 {
		return best
	}
	if outsideViewport >= 0 {
		return outsideViewport
	}
	return lowest
}

func betterVelaOpening(a, b rung) bool {
	ap, bp := a.width*a.height, b.width*b.height
	if ap != bp {
		return ap > bp
	}
	if a.decision.VideoCopy != b.decision.VideoCopy {
		return a.decision.VideoCopy
	}
	return a.peakKbps > b.peakKbps
}

func (s *Session) VelaOpeningVariant() (core.HLSRung, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.velaOpening == nil || s.closed || len(s.rungs) == 0 {
		return core.HLSRung{}, ""
	}
	r := s.rungsLocked()[0]
	r.Width, r.Height = s.adaptiveBaseSizeLocked()
	reason := "measured"
	if s.velaOpening.SeedHeight > 0 {
		reason = "seed"
	}
	s.preferredOpeningRendition = r.ID
	return r, reason
}
