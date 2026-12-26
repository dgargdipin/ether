package resolver

import (
	"slices"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	clientSampleInterval = 2 * time.Second
	clientSampleLifetime = 90 * time.Second
	clientSampleCount    = 5
	maxClientEstimates   = 1024
)

type clientDeliveryKey struct {
	viewerID int64
	device   string
	address  string
}

type clientDeliverySample struct {
	at  time.Time
	bps float64
}

type clientDeliveryState struct {
	mu      sync.Mutex
	samples map[clientDeliveryKey]clientDeliveryEvidence
}

type clientDeliveryEvidence struct {
	rates     [clientSampleCount]clientDeliverySample
	stallAt   time.Time
	copyLimit clientDeliverySample
}

func clientDeliveryIdentity(viewerID int64, caps core.ClientCaps) (clientDeliveryKey, bool) {
	return clientDeliveryKey{viewerID, string(caps.Protocol) + ":" + caps.ClientID, caps.ClientIP},
		!caps.NoPlaybackTelemetry && !caps.Download &&
			viewerID > 0 && caps.ClientID != "" && caps.ClientIP != ""
}

func (s *Service) ObserveClientThroughput(viewerID int64, caps core.ClientCaps, bps float64) {
	if core.ValidClientThroughput(bps) {
		s.observeClientDelivery(viewerID, caps, bps, false)
	}
}

func (s *Service) ObserveClientStall(viewerID int64, caps core.ClientCaps) {
	s.observeClientDelivery(viewerID, caps, 0, false)
}

// ObserveHLSCopyLimit receives a completed window of consecutive video segments.
func (s *Service) ObserveHLSCopyLimit(viewerID int64, caps core.ClientCaps, bps float64) {
	if core.ValidClientThroughput(bps) {
		s.observeClientDelivery(viewerID, caps, bps, true)
	}
}

func (s *Service) observeClientDelivery(viewerID int64, caps core.ClientCaps, bps float64, copyLimit bool) {
	if !copyLimit && caps.Protocol != "vela" {
		return
	}
	key, ok := clientDeliveryIdentity(viewerID, caps)
	if !ok {
		return
	}
	now := s.now()
	state := &s.clientDelivery
	state.mu.Lock()
	defer state.mu.Unlock()
	recent, exists := state.samples[key]
	if !copyLimit && bps > 0 && now.Sub(recent.rates[0].at) < clientSampleInterval {
		return
	}
	if !exists && len(state.samples) >= maxClientEstimates {
		for k, v := range state.samples {
			if now.Sub(v.rates[0].at) >= clientSampleLifetime && now.Sub(v.stallAt) >= clientSampleLifetime && now.Sub(v.copyLimit.at) >= clientSampleLifetime {
				delete(state.samples, k)
			}
		}
		if len(state.samples) >= maxClientEstimates {
			return
		}
	}
	if state.samples == nil {
		state.samples = make(map[clientDeliveryKey]clientDeliveryEvidence)
	}
	if copyLimit {
		recent.copyLimit = clientDeliverySample{at: now, bps: bps}
	} else if bps > 0 {
		copy(recent.rates[1:], recent.rates[:len(recent.rates)-1])
		recent.rates[0] = clientDeliverySample{at: now, bps: bps}
	} else {
		recent.stallAt = now
	}
	state.samples[key] = recent
}

func (s *Service) ClientDeliveryBudgetKbps(viewerID int64, caps core.ClientCaps) int {
	rate, stalled := s.recentClientDelivery(viewerID, caps)
	if rate == 0 || !stalled {
		return 0
	}
	// Keep source ranking advisory and bucketed for stable cache keys.
	floorKbps := 3500
	if caps.MaxHeight >= 2160 || caps.MaxHeight == 0 {
		floorKbps = 8000
	}
	return max(floorKbps, int(rate*.75/500_000)*500)
}

// ClientOpeningBudgetKbps is a temporary output budget. Unlike release
// ranking it can use recent goodput without a mid-play stall, because the
// selected release and its original output remain available.
func (s *Service) ClientOpeningBudgetKbps(viewerID int64, caps core.ClientCaps) int {
	rate, _ := s.recentClientDelivery(viewerID, caps)
	if key, ok := clientDeliveryIdentity(viewerID, caps); ok {
		state := &s.clientDelivery
		state.mu.Lock()
		limit := state.samples[key].copyLimit
		state.mu.Unlock()
		if s.now().Sub(limit.at) < clientSampleLifetime && (rate == 0 || limit.bps < rate) {
			rate = limit.bps
		}
	}
	return int(rate * .75 / 1000)
}

func (s *Service) recentClientDelivery(viewerID int64, caps core.ClientCaps) (float64, bool) {
	key, ok := clientDeliveryIdentity(viewerID, caps)
	if !ok {
		return 0, false
	}
	state := &s.clientDelivery
	state.mu.Lock()
	recent := state.samples[key]
	state.mu.Unlock()
	now := s.now()
	var rates [clientSampleCount]float64
	n := 0
	for _, sample := range recent.rates {
		if !sample.at.IsZero() && now.Sub(sample.at) < clientSampleLifetime {
			rates[n] = sample.bps
			n++
		}
	}
	if n < 3 {
		return 0, false
	}
	slices.Sort(rates[:n])
	return rates[(n-1)/2], !recent.stallAt.IsZero() && now.Sub(recent.stallAt) < clientSampleLifetime
}

func (s *Service) withClientDeliveryBudget(req core.ResolveRequest) core.ResolveRequest {
	if req.User != nil && !req.PreferredOnly && core.IsAutoVersionSelector(req.Prefer) {
		req.ClientDeliveryBudgetKbps = s.ClientDeliveryBudgetKbps(req.User.ID, req.Client)
	}
	return req
}

func applyClientDeliveryFit(bandwidth int, bps float64, budgetKbps int) int {
	if budgetKbps > 0 && bps > float64(budgetKbps)*1000 {
		return -1
	}
	return bandwidth
}

// Mark a connection preference only when a candidate that would otherwise
// outrank this pick was demoted by delivery evidence. Compare the same policy,
// language and quality keys so a fast but independently preferred pick does
// not get a bitrate explanation.
func markAutoDeliveryReasons(cands []candidate, title *core.Title) {
	withoutDelivery := func(c candidate) candidate {
		c.bandwidth = c.preDeliveryBandwidth
		return c
	}
	var demoted *candidate
	for n := range cands {
		c := &cands[n]
		if c.deliveryDemotion != "" && (demoted == nil || compareCandidates(withoutDelivery(*c), withoutDelivery(*demoted))) {
			demoted = c
		}
	}
	if demoted == nil {
		return
	}
	demotedRate := releaseBitsPerSecond(sizedForEpisode(demoted.rel), title)
	for n := range cands {
		c := &cands[n]
		if c.bandwidth >= 0 && compareCandidates(withoutDelivery(*demoted), withoutDelivery(*c)) &&
			compareCandidates(*c, *demoted) {
			rate := releaseBitsPerSecond(sizedForEpisode(c.rel), title)
			if rate > 0 && rate < demotedRate {
				c.autoReason = demoted.deliveryDemotion
			}
		}
	}
}
