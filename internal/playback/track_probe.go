package playback

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// startMatroskaTrackRead overlaps the selected file's header read with FFprobe.
// Hold the source until the read releases it, even if playback stops waiting.
func (m *Manager) startMatroskaTrackRead(ctx context.Context, g *generation, src core.MediaSource) <-chan []core.StreamInfo {
	if ctx.Err() != nil || !g.acquire() {
		return nil
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		g.release()
		return nil
	}
	m.wg.Add(1)
	m.mu.Unlock()
	result := make(chan []core.StreamInfo, 1)
	go func() {
		defer g.release()
		defer m.wg.Done()
		ctx := core.WithReadOrigin(ctx, "playback.probe", "Matroska tracks")
		result <- m.deps.ReadMatroskaTracks(ctx, src, src.Size())
	}()
	return result
}

// A slow header read may use the FFprobe window, with at most this much
// additional time when FFprobe needs help identifying the subtitle streams.
const matroskaTrackReadGrace = 25 * time.Millisecond

func awaitMatroskaTracks(ctx context.Context, result <-chan []core.StreamInfo) []core.StreamInfo {
	if result == nil {
		return nil
	}
	select {
	case tracks := <-result:
		return tracks
	default:
	}
	timer := time.NewTimer(matroskaTrackReadGrace)
	defer timer.Stop()
	select {
	case tracks := <-result:
		return tracks
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return nil
	}
}

// startTrackProbe gives a playable Plex source whose first probe ran out of
// facts one more chance to enumerate its tracks. Its media URL and generation
// stay valid while later metadata and decisions read the refreshed snapshot.
func (m *Manager) startTrackProbe(parent context.Context, g *generation) {
	if parent.Err() != nil || core.IsBackgroundAnalysis(parent) || !g.acquire() {
		return
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		g.release()
		return
	}
	g.fills.Add(1)
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer g.release()
		defer m.wg.Done()
		defer g.fills.Done()
		ctx, cancel := context.WithTimeout(parent, m.opts.ProbeTimeout)
		defer cancel()
		if core.IsWarmExtras(ctx) {
			g.mu.Lock()
			g.warmTrackProbe = ctx
			g.mu.Unlock()
			defer func() {
				g.mu.Lock()
				g.warmTrackProbe = nil
				g.mu.Unlock()
			}()
		}
		info, _, err := m.probeMedia(ctx, g, g.src, true)
		if err != nil || ctx.Err() != nil || info == nil || info.Estimated ||
			info.StreamListIncomplete || !info.HasPlayableMedia() {
			return
		}
		s := g.sess
		info = new(core.CloneMediaInfo(*info))
		info.PreferredAudioLanguage = s.profileAudioLanguage
		info.FileSize = g.src.Size()
		if info.Size <= 0 {
			info.Size = info.FileSize
		}
		correctReversedSubtitleDispositions(info.Streams)
		if m.deps.AugmentMedia != nil {
			m.deps.AugmentMedia(ctx, s.title, &s.user, g.res, g.src, info)
		}

		g.mu.Lock()
		if g.retired || ctx.Err() != nil {
			g.mu.Unlock()
			return
		}
		// Preserve the opened source's seek index and playback timeline.
		if g.info.Duration > 0 && !g.info.DurationEstimated {
			info.Duration, info.DurationEstimated = g.info.Duration, false
		}
		info.Keyframes, info.KeyframesSource = g.info.Keyframes, g.info.KeyframesSource
		g.info = core.CloneMediaInfo(*info)
		g.mu.Unlock()
		m.persistReleaseProbe(ctx, g.res.Release, g.res.NZB, *info)
	}()
}
