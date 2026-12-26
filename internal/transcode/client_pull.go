package transcode

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type pullRequestKey struct{}

type pullRequest struct {
	at, seek time.Time
	input    string
	epoch    uint64
}

type pullSegment struct {
	request        pullRequest
	end            time.Time
	media          time.Duration
	bytes          int64
	track, segment int
}

// recordClientPullLocked keeps consecutive complete segments that were ready
// at request time. Partial ranges and internal preparation reads never enter
// this window. The active video track (or muxed track) supplies the samples.
func (s *Session) recordClientPullLocked(req pullRequest, end time.Time, t, n int, bytes int64) {
	if req.epoch != s.clientPullEpoch || req.at.IsZero() || req.seek != s.recoverySeekAt || req.input != s.input ||
		t != s.wantTrack || (s.isDASH() && t == s.audioTrackLocked()) {
		return
	}
	window := &s.clientPull
	prev := window[len(window)-1]
	if prev.request.input == req.input && prev.request.seek == req.seek && prev.track == t && n <= prev.segment {
		return
	}
	if prev.request.input != req.input || prev.request.seek != req.seek || prev.track != t ||
		n != prev.segment+1 || !req.at.After(prev.request.at) || end.Sub(prev.end) > 45*time.Second {
		*window = [4]pullSegment{}
	}
	media := s.segStart(n+1) - s.segStart(n)
	if media <= 0 {
		return
	}
	copy(window[:], window[1:])
	window[len(window)-1] = pullSegment{req, end, media, bytes, t, n}
}

func (s *Session) ClientPull(position time.Duration) core.ClientPull {
	s.mu.Lock()
	defer s.mu.Unlock()
	b := s.recoveryBufferLocked()
	out := core.ClientPull{SeekAt: b.SeekAt}
	if s.closed || s.liveInput || s.stoppedAt.Load() != 0 || position > b.ReadyUntil {
		return out
	}
	// Start at the latest segment request, where contiguous publication
	// is known. An encoder far ahead of both clocks has supply to spare.
	out.ReadyAhead = max(0, b.ReadyUntil-max(position, b.Position))
	first, last := s.clientPull[0], s.clientPull[len(s.clientPull)-1]
	if first.request.at.IsZero() || last.request.input != s.input ||
		last.request.seek != b.SeekAt || last.track != s.wantTrack ||
		time.Since(last.end) > 45*time.Second || last.segment < s.lastReq-2 {
		return out
	}
	var bytes int64
	var media time.Duration
	for _, sample := range s.clientPull {
		bytes += sample.bytes
		media += sample.media
	}
	span := last.end.Sub(first.request.at)
	if span < 3*time.Second || bytes < 256<<10 {
		return out
	}
	out.PullKbps = int(float64(bytes) * 8 / 1000 / span.Seconds())
	out.MediaKbps = int(float64(bytes) * 8 / 1000 / media.Seconds())
	return out
}

func (s *Session) resetClientPullLocked() {
	s.clientPull = [4]pullSegment{}
	s.copyDelivery = copyDeliveryWindow{}
	s.clientPullEpoch++
}

func withPullRequest(ctx context.Context, req pullRequest) context.Context {
	return context.WithValue(ctx, pullRequestKey{}, req)
}
