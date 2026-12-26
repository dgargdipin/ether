package playback

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/transcode"
)

const androidAdmissionIndexWait = 1500 * time.Millisecond

// snapshotForAdmission joins only the index task already owned by this
// generation. It performs no provider or database reads and does not restart
// indexing. Slow/unsupported indexes retain the ordinary unindexed fallback.
func (m *Manager) snapshotForAdmission(ctx context.Context, s *session, caps core.ClientCaps, started time.Time, prepareBudget time.Duration) (*core.PlaySession, core.SourceRetirement, error) {
	// Adapters that select delivery after admission can request a bounded join.
	if caps.AwaitAdmissionIndex {
		if g := s.current(); g != nil {
			info := g.infoSnapshot()
			if info.Video() != nil && len(info.Keyframes) == 0 && (info.Container == "mkv" || info.Container == "matroska" || info.Container == "mp4" || info.Container == "mov") {
				// Decision, Auto Play and manifest calls can share this
				// generation. Give them one wait window for the same work.
				now := time.Now()
				g.mu.Lock()
				if g.admissionIndexDeadline.IsZero() {
					wait := 300 * time.Millisecond
					if (info.Container == "mkv" || info.Container == "matroska") && transcode.AndroidMatroskaHLS(caps) {
						wait = androidAdmissionIndexWait
						g.admissionIndexExtended = true
					}
					g.admissionIndexDeadline = now.Add(wait)
				}
				budget := g.admissionIndexDeadline.Sub(now)
				g.mu.Unlock()
				if prepareBudget > 0 {
					budget = min(budget, prepareBudget-time.Since(started))
				}
				if budget > 0 {
					waitStarted := time.Now()
					timer := time.NewTimer(budget)
					select {
					case <-g.indexReady:
					case <-ctx.Done():
						timer.Stop()
						return nil, s.sources, ctx.Err()
					case <-timer.C:
					}
					timer.Stop()
					m.log.DebugContext(ctx, "playback admission index wait", "session", s.id, "release", g.releaseID(),
						"wait_ms", time.Since(waitStarted).Milliseconds())
				}
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, s.sources, err
	}
	return s.snapshot(m.now()), s.sources, nil
}
