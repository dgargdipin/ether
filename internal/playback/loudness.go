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
	s.mu.Unlock()
	if g == nil || g.src == nil || (decision == nil && s.mediaBytes.Load() == 0) {
		return
	}
	g.mu.Lock()
	duration := g.info.Duration
	if !core.ReachedWatchedThreshold(at, duration) || core.ReachedWatchedThreshold(before, duration) ||
		g.info.Estimated || g.info.DurationEstimated || g.info.Video() == nil {
		g.mu.Unlock()
		return
	}

	index := -1
	for _, stream := range g.info.Streams {
		if stream.Type != "audio" || stream.External {
			continue
		}
		if decision != nil && stream.Index == decision.AudioStream {
			index = stream.Index
			break
		}
		if index < 0 || stream.Default {
			index = stream.Index
		}
	}
	g.mu.Unlock()
	if index < 0 {
		return
	}
	m.deps.QueueVideoLoudness(core.VideoLoudnessInput{
		Key: s.ident.key, Size: g.src.Size(), Stream: index, Duration: duration,
		Open: func() (core.MediaSource, func(), bool) {
			if !g.acquire() {
				return nil, nil, false
			}
			return g.src, g.release, true
		},
	})
}
