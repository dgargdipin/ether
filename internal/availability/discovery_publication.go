package availability

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Keep a bounded set of changed discoveries for the monitor. Repeated
// requests coalesce by title, and file and feed ingestion remain independent.
func (s *Service) queueDiscoveryPublication(titles map[core.RatingKey]*core.Title, keys []core.RatingKey) {
	if len(keys) == 0 {
		return
	}
	s.visibilityMu.Lock()
	defer s.visibilityMu.Unlock()
	if s.closed {
		return
	}
	if s.discoveryPending == nil {
		s.discoveryPending = make(map[core.RatingKey]core.Title)
	}
	for _, key := range keys {
		if title := titles[key]; title != nil {
			if _, queued := s.discoveryPending[key]; queued || len(s.discoveryPending) < 8192 {
				s.discoveryPending[key] = *title
			}
		}
	}
	if !s.discoveryPublishing {
		s.discoveryPublishing = true
		s.bg.Go(s.publishQueuedDiscovery)
	}
}

func (s *Service) publishQueuedDiscovery() {
	for s.bgCtx.Err() == nil {
		// Merge concurrent page assembly without holding up a response.
		timer := time.NewTimer(time.Second)
		select {
		case <-timer.C:
		case <-s.bgCtx.Done():
			timer.Stop()
			return
		}
		s.visibilityMu.Lock()
		pending := s.discoveryPending
		s.discoveryPending = nil
		if len(pending) == 0 {
			s.discoveryPublishing = false
			s.visibilityMu.Unlock()
			return
		}
		s.visibilityMu.Unlock()
		if err := s.publishDiscovery(s.bgCtx, pending); err != nil && s.bgCtx.Err() == nil {
			s.log.Warn("availability discovery publication failed", "error", err)
		}
	}
}

func (s *Service) publishDiscovery(ctx context.Context, pending map[core.RatingKey]core.Title) error {
	ctx = offRequest(core.WithLocalResponse(ctx))
	input := s.discoverySnapshot()
	titles := make(map[core.RatingKey]*core.Title, len(pending))
	for key, title := range pending {
		if input.needsEvidence(title) {
			titles[key] = &title
		}
	}
	accepted := make(map[core.RatingKey]bool)
	if err := s.reopenRetainedGates(ctx, titles, input.sources.byID, input, accepted); err != nil {
		return err
	}
	for key := range accepted {
		delete(titles, key)
	}
	s.matchRetainedAndOpenGate(ctx, titles, input.sources.byID, input, accepted)
	return nil
}
