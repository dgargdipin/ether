package resolver

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/releasehealth"
)

func (s *Service) checkReleaseChoice(ctx context.Context, rel core.Release, data []byte) error {
	if s.releaseHealth == nil || protocolOf(rel) != core.ProtocolUsenet {
		return nil
	}
	if err := s.releaseHealth.CheckSearch(ctx, rel); err != nil {
		return err
	}
	return s.releaseHealth.CheckNZB(ctx, rel, data)
}

// FetchPlaybackNZB also serves playback's direct alternate path, which
// bypasses resolver ranking and validation.
func (s *Service) FetchPlaybackNZB(ctx context.Context, rel core.Release, fetch func(context.Context, core.Release) ([]byte, error)) ([]byte, error) {
	ctx = releasehealth.WithLookupBudget(ctx)
	enabled := s.releaseHealth != nil && protocolOf(rel) == core.ProtocolUsenet
	if enabled {
		if err := s.releaseHealth.CheckSearch(ctx, rel); err != nil {
			return nil, err
		}
		ctx = debrid.WithOriginalUsenetCheck(ctx, s.releaseHealth.CheckNZB)
	}
	data, err := fetch(ctx, rel)
	if err == nil && enabled {
		err = s.releaseHealth.CheckNZB(ctx, rel, data)
		if err != nil {
			return nil, err
		}
	}
	return data, err
}

// OpenPlaybackNZB covers native Usenet opens outside the video playback
// manager. The caller supplies both the original NZB and its open operation.
func (s *Service) OpenPlaybackNZB(ctx context.Context, rel core.Release, data []byte, open func(context.Context) (core.MediaSource, error)) (core.MediaSource, error) {
	if s.releaseHealth == nil || !s.releaseHealth.Observing() {
		return open(ctx)
	}
	ctx, evidence := core.WithReleaseEvidence(ctx)
	src, err := open(ctx)
	s.releaseHealth.Observe(ctx, rel, nil, data, evidence, err, src != nil, true, true)
	return src, err
}
