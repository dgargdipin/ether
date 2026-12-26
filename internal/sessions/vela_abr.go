package sessions

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/transcode"
)

type velaDeliveryKey struct {
	viewer                   int64
	device, address, network string
}

type velaDeliveryLimit struct {
	kbps int
	at   time.Time
}

const velaDeliveryLifetime = 90 * time.Second

func (b *Broker) velaOpeningPolicy(s *brokerSession, ps *core.PlaySession, hint *frontend.VelaABRHint) *core.VelaOpeningPolicy {
	key := velaDeliveryKey{s.public.ViewerID, s.clientID, s.caps.ClientIP, hint.NetworkClass}
	policy := &core.VelaOpeningPolicy{EpisodeOffset: ps.SegmentStart}
	now := b.deps.Now()
	if !s.caps.NoPlaybackTelemetry && key.device != "" && key.address != "" {
		b.mu.Lock()
		last := b.velaDelivery[key]
		b.mu.Unlock()
		if now.Sub(last.at) < velaDeliveryLifetime {
			policy.RouteKbps = last.kbps
		}
		policy.ObserveDelivery = func(kbps int) { b.noteVelaDelivery(key, kbps) }
	}
	clientHistory := hint.EstimateSource == "history" && hint.SustainableBitrateKbps > 0
	// Keep the seed as a starting budget only while neither side has measured
	// the route. Fits applies both measured limits, including route headroom.
	if clientHistory || policy.RouteKbps <= 0 {
		policy.SustainableKbps = hint.SustainableBitrateKbps
	}
	policy.Uncertain = !clientHistory && policy.RouteKbps <= 0
	if policy.Uncertain {
		policy.SeedHeight = 1080
		if hint.NetworkClass == "metered" {
			policy.SeedHeight = 720
		}
	}
	return policy
}

func (b *Broker) velaSourceRouteKbps(ps *core.PlaySession) int {
	if meter, ok := b.deps.Playback.(interface{ RecentSourceRouteKbps(*core.PlaySession) int }); ok {
		return meter.RecentSourceRouteKbps(ps)
	}
	return 0
}

// VelaDirectOpeningFits checks whether the original file can open directly.
func (b *Broker) VelaDirectOpeningFits(ctx context.Context, access frontend.SessionAccess, id string, hint *frontend.VelaABRHint) (bool, frontend.VelaOpeningDecision) {
	s, _, err := b.access(ctx, access, id)
	if err != nil {
		return false, frontend.VelaOpeningDecision{}
	}
	ps, ok := b.deps.Playback.Session(s.playID)
	if !ok || ps == nil {
		return false, frontend.VelaOpeningDecision{}
	}
	video := ps.Info.Video()
	if video == nil {
		return false, frontend.VelaOpeningDecision{}
	}
	if hint == nil {
		hint = &frontend.VelaABRHint{NetworkClass: "unmetered"}
	}
	policy := b.velaOpeningPolicy(s, ps, hint)
	opening := frontend.VelaOpeningDecision{RouteKbps: policy.RouteKbps}
	// Remote UHD keeps its legacy HLS start when the client sends no hint.
	if policy.Uncertain && (hint.EstimateSource != "" ||
		s.caps.Remote && core.ResolutionTier(video.Width, video.Height) == 2160) {
		opening.Reason = "unmeasured"
		return false, opening
	}
	// Clients without a hint keep their ordinary transport when there is no
	// measured client route.
	if policy.Uncertain {
		opening.Reason = "no_estimate"
		return true, opening
	}
	// A progressive file can buffer across bitrate swings. Its delivery
	// budget covers the complete file without HLS segment and mux overhead.
	rate := transcode.SourceBitrateKbps(ps.Info)
	if rate <= 0 {
		opening.Reason = "unknown_source_rate"
		return false, opening
	}
	if !policy.Fits(rate) {
		opening.Reason = "bitrate_limit"
		return false, opening
	}
	opening.Reason = "direct_fits"
	return true, opening
}

func (b *Broker) noteVelaDelivery(key velaDeliveryKey, kbps int) {
	now := b.deps.Now()
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.velaDelivery == nil {
		b.velaDelivery = make(map[velaDeliveryKey]velaDeliveryLimit)
	}
	last, exists := b.velaDelivery[key]
	if !exists && len(b.velaDelivery) >= 1024 {
		for k, value := range b.velaDelivery {
			if now.Sub(value.at) >= velaDeliveryLifetime {
				delete(b.velaDelivery, k)
			}
		}
		if len(b.velaDelivery) >= 1024 {
			return
		}
	}
	// React to lower capacity immediately. Recover gradually as reads improve.
	if now.Sub(last.at) < velaDeliveryLifetime && kbps > last.kbps {
		kbps = last.kbps + (kbps-last.kbps)/4
	}
	b.velaDelivery[key] = velaDeliveryLimit{kbps, now}
}

func (b *Broker) velaOpeningSet(ps *core.PlaySession, s *brokerSession, request *core.HLSRequest, dec core.Decision, hint *frontend.VelaABRHint, hardCap int) (core.Decision, []core.QualityVariant, []core.QualityLimitation, string) {
	policy := b.velaOpeningPolicy(s, ps, hint)
	policy.SourceRouteKbps = b.velaSourceRouteKbps(ps)
	request.VelaOpening = policy

	// A viewport influences the opening encode selection. The ladder still
	// includes policy-eligible renditions at the source size.
	policy.MaxWidth, policy.MaxHeight = hint.Viewport.Width, hint.Viewport.Height
	if dec.VideoCopy {
		peak := transcode.VerifiedCopyPeakKbps(ps.Info, request.SegmentDuration)
		if !policy.Uncertain && !s.caps.Remote && hint.NetworkClass != "metered" && peak <= 0 {
			// When the switching clock is unverified, a measured fit can
			// keep the original on a standalone copy timeline.
			copyPeak := transcode.HLSCopyPeakKbps(ps.Info, request.SegmentDuration)
			if copyPeak > 0 && policy.Fits(copyPeak) && (hardCap == 0 || copyPeak <= hardCap) {
				return dec, nil, nil, "local_video_copy"
			}
		}
		if policy.Uncertain || peak <= 0 || !policy.Fits(peak) || (hardCap > 0 && peak > hardCap) {
			if encoded, ok := b.budgetedHLSEncode(ps, s, dec, hardCap); ok {
				if peak > 0 && (hardCap == 0 || peak <= hardCap) {
					encoded.ClientOpeningCopyKbps = peak
				}
				dec = encoded
			} else {
				return dec, nil, nil, "bitrate_limit"
			}
		}
	}
	if !dec.VideoCopy {
		copyPeak := dec.ClientOpeningCopyKbps
		dec = b.adaptiveVideoDecision(ps, s, dec)
		dec.ClientOpeningCopyKbps = copyPeak
	}
	return b.adaptiveVariants(ps, s, dec, hardCap)
}
