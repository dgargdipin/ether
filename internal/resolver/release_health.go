package resolver

import (
	"context"
	"errors"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/debrid"
	"github.com/braedonsaunders/ether/internal/debuggate"
	"github.com/braedonsaunders/ether/internal/logredact"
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
	if s.ExecutableRelease(rel) {
		return nil, core.ErrNotMediaFile
	}
	ctx = releasehealth.WithLookupBudget(ctx)
	enabled := !core.IsOwnerPinnedRelease(ctx, rel.ID) && s.releaseHealth != nil && protocolOf(rel) == core.ProtocolUsenet
	if enabled {
		if err := s.releaseHealth.CheckSearch(ctx, rel); err != nil {
			return nil, err
		}
		ctx = debrid.WithOriginalUsenetCheck(ctx, s.releaseHealth.CheckNZB)
	}
	started := time.Now()
	data, err := fetch(ctx, rel)
	if errors.Is(err, core.ErrNotMediaFile) && ctx.Value(cachedFitReadKey{}) == nil {
		s.rememberExecutableRelease(ctx, rel)
	}
	if debuggate.Enabled(ctx, s.logger()) {
		s.logger().DebugContext(ctx, "playback release payload fetched", "release_ref", logredact.Fingerprint(rel.ID),
			"protocol", protocolOf(rel), "fetch_ms", time.Since(started).Milliseconds(), "bytes", len(data),
			"outcome", logredact.ErrorKind(err))
	}
	if err == nil && enabled {
		err = s.releaseHealth.CheckSelectedNZB(ctx, data)
		if err != nil {
			return nil, err
		}
	}
	return data, err
}

// CheckSelectedPlaybackNZB applies content policy after a caller prepares
// a selection from the original playback descriptor.
func (s *Service) CheckSelectedPlaybackNZB(ctx context.Context, rel core.Release, data []byte) error {
	if s.releaseHealth == nil || core.IsOwnerPinnedRelease(ctx, rel.ID) {
		return nil
	}
	return s.releaseHealth.CheckSelectedNZB(ctx, data)
}

// OpenPlaybackNZB covers native Usenet opens outside the video playback
// manager. The caller supplies the descriptor being opened.
func (s *Service) OpenPlaybackNZB(ctx context.Context, rel core.Release, data []byte, open func(context.Context) (core.MediaSource, error)) (core.MediaSource, error) {
	if s.releaseHealth == nil || !s.releaseHealth.Observing() {
		return open(ctx)
	}
	ctx, evidence := core.WithReleaseEvidence(ctx)
	src, err := open(ctx)
	s.releaseHealth.ObserveOpen(ctx, rel, data, evidence, err, src != nil, false, core.StagedHealthFrom(ctx))
	return src, err
}
