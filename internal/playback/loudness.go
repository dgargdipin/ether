package playback

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func (m *Manager) queueVideoLoudness(s *session, before, at time.Duration) {
	if m.deps.QueueVideoLoudness == nil || s.ident.userID <= 0 || s.caps.Download {
		return
	}
	s.mu.Lock()
	g, decision := s.cur, s.deliveryDecision
	delivered := s.mediaDeliveredLocked()
	s.mu.Unlock()
	if g == nil || g.src == nil || (decision == nil && !delivered) {
		return
	}
	g.mu.Lock()
	duration := g.info.Duration
	if !core.ReachedWatchedThreshold(at, duration) || core.ReachedWatchedThreshold(before, duration) ||
		g.info.Estimated || g.info.DurationEstimated || g.info.Video() == nil {
		g.mu.Unlock()
		return
	}

	defaultIndex := g.info.DefaultEmbeddedAudioIndex()
	index := defaultIndex
	if decision != nil {
		for _, stream := range g.info.Streams {
			if stream.Type == "audio" && !stream.External && stream.Index == decision.AudioStream {
				index = stream.Index
				break
			}
		}
	}
	g.mu.Unlock()
	if index < 0 {
		return
	}
	m.deps.QueueVideoLoudness(core.VideoLoudnessInput{
		Key: s.ident.key, Size: g.src.Size(), Stream: index, Default: index == defaultIndex, Duration: duration,
		Open: func() (core.MediaSource, func(), bool) {
			if !g.acquire() {
				return nil, nil, false
			}
			return g.src, g.release, true
		},
	})
}
