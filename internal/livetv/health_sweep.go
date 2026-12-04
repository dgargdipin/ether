package livetv

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

type sweepResult struct {
	signature string
	available bool
}

func sweepSignature(c Channel) string {
	if c.sweepKey != "" {
		return c.sweepKey
	}
	b, _ := json.Marshal(c.StreamSources)
	return stableID(c.StreamURL, string(b))
}

func (s *Service) sweepState(c Channel) string {
	if c.Kind != "iptv" {
		return ""
	}
	if s.o.HealthSweepMinutes != nil && s.o.HealthSweepMinutes() < 0 {
		return "unchecked"
	}
	s.healthMu.RLock()
	result, ok := s.channelHealth[c.ID]
	s.healthMu.RUnlock()
	if !ok || result.signature != sweepSignature(c) {
		return "unchecked"
	}
	if result.available {
		return "available"
	}
	return "unavailable"
}

func (s *Service) wakeHealthSweep() {
	if s.sweepWake != nil {
		select {
		case s.sweepWake <- struct{}{}:
		default:
		}
	}
}

func (s *Service) hasSweepableIPTV(ctx context.Context) bool {
	if s.transcoder() == nil {
		return false
	}
	if s.o.HealthSweepMinutes != nil && s.o.HealthSweepMinutes() < 0 {
		return false
	}
	cs, err := s.allChannels(ctx)
	if err != nil {
		return false
	}
	for _, c := range cs {
		if c.Kind != "iptv" || !c.Enabled || !s.channelSourceEnabled(ctx, c.SourceID) {
			continue
		}
		if !s.hasSweepableInput(ctx, c) {
			continue
		}
		return true
	}
	return false
}

// An enabled input that cannot be probed leaves the channel inconclusive.
func (s *Service) sweepInputAllowed(ctx context.Context, c Channel, in StreamSource) bool {
	if isPluginStreamURL(in.URL) {
		return false
	}
	entry, err := s.sourceEntry(ctx, providerSourceID(c, in))
	return err == nil && entry.limit <= 0
}

func (s *Service) hasSweepableInput(ctx context.Context, c Channel) bool {
	if normalizeStreamSources(&c) != nil {
		return false
	}
	for _, in := range c.StreamSources {
		if in.Enabled && s.autoDonorActive(in.AutoFrom) && s.sweepInputAllowed(ctx, c, in) {
			return true
		}
	}
	return false
}

func (s *Service) healthSweepLoop() {
	defer s.wg.Done()
	for {
		if !s.hasSweepableIPTV(s.serviceContext()) {
			select {
			case <-s.serviceContext().Done():
				return
			case <-s.sweepWake:
				continue
			}
		}
		minutes := 0
		if s.o.HealthSweepMinutes != nil {
			minutes = s.o.HealthSweepMinutes()
		}
		if minutes <= 0 {
			minutes = 15
		}
		if minutes > 24*60 {
			minutes = 24 * 60
		}
		timer := s.newTimer(time.Duration(minutes) * time.Minute)
		select {
		case <-s.serviceContext().Done():
			timer.Stop()
			return
		case <-s.sweepWake:
			timer.Stop()
			continue
		case <-timer.C:
		}
		if s.o.HealthSweepMinutes != nil && s.o.HealthSweepMinutes() < 0 {
			continue
		}
		if s.transcoder() != nil {
			s.sweepChannels(s.serviceContext())
		}
	}
}

// sweepChannels performs all network work away from viewer requests. A cancelled
// sweep leaves the previous complete snapshot in place.
func (s *Service) sweepChannels(ctx context.Context) {
	cs, err := s.allChannels(ctx)
	if err != nil {
		return
	}
	jobs := make(chan Channel)
	next := make(map[string]sweepResult)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for c := range jobs {
				signature := sweepSignature(c)
				var playable, inconclusive bool
				var dead int
				if normalizeStreamSources(&c) != nil {
					continue
				}
				for _, input := range c.StreamSources {
					if !input.Enabled || !s.autoDonorActive(input.AutoFrom) {
						continue
					}
					if !s.sweepInputAllowed(ctx, c, input) {
						inconclusive = true
						continue
					}
					var gone bool
					playable, gone = s.sweepProbe(ctx, c, input)
					if playable || ctx.Err() != nil {
						break
					}
					if gone {
						dead++
					} else {
						inconclusive = true
					}
				}
				if !playable && (inconclusive || dead == 0) {
					continue
				}
				mu.Lock()
				next[c.ID] = sweepResult{signature: signature, available: playable}
				mu.Unlock()
			}
		}()
	}
feed:
	for _, c := range cs {
		if c.Kind != "iptv" || !c.Enabled || !s.channelSourceEnabled(ctx, c.SourceID) {
			continue
		}
		select {
		case jobs <- c:
		case <-ctx.Done():
			break feed
		}
	}
	close(jobs)
	wg.Wait()
	if ctx.Err() != nil {
		return
	}
	s.healthMu.Lock()
	changed := !maps.Equal(s.channelHealth, next)
	s.channelHealth = next
	s.healthMu.Unlock()
	if changed {
		s.bumpHealthRevision()
		s.bumpLineup()
	}
}

// Only an explicit permanent removal of the root stream is definitive. A
// decoder error, an ambiguous HTTP error or no upstream response can all
// happen while a working provider is busy. Record evidence at the relay
// because the decoder's error cannot distinguish these cases reliably.
type sweepProbeEvidence struct{ responses atomic.Uint32 }

const (
	sweepRootGone = 1 << iota
	sweepRootOther
)

func (e *sweepProbeEvidence) noteRootStatus(status int) {
	if e == nil {
		return
	}
	if status == http.StatusGone {
		e.responses.Or(sweepRootGone)
	} else {
		e.responses.Or(sweepRootOther)
	}
}

func (s *Service) sweepProbe(ctx context.Context, c Channel, input StreamSource) (playable, gone bool) {
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	headers, err := s.upstreamHeaders(probeCtx, c, input)
	if err != nil {
		return false, false
	}
	evidence := &sweepProbeEvidence{}
	ss := &session{info: SessionInfo{Channel: c}, sweepEvidence: evidence}
	if err := s.grantInputForContext(probeCtx, ss, input, headers, false, 0); err != nil {
		return false, false
	}
	defer s.revokeInput(ss)
	relay, err := s.relayInput(ss)
	if err != nil {
		return false, false
	}
	info, err := s.probeLiveCached(probeCtx, sourceHealthKey(c.ID, input), relay)
	if probeCtx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false, false
	}
	if err == nil && info != nil && info.Video() != nil {
		return true, false
	}
	return false, evidence.responses.Load() == sweepRootGone
}
