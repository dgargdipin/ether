package playback

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

const (
	startupStallEvidence = 6 * time.Second
	startupStallDeadline = 12 * time.Second
	startupRecoveryLimit = 25 * time.Second
)

var errStartupSourceUnavailable = errors.New("playback could not start: no playable source")
var errChosenSourceTooSlow = errors.New("the source is too slow to play the version you chose")

// checkStartupStarvation gives a blocked startup read a recovery window.
// Once armed, the deadline belongs to the playback session: encoder retries,
// short gaps between reads and provisional selections cannot renew it.
func (m *Manager) checkStartupStarvation(s *session, g *generation, b core.RecoveryBuffer, blocked time.Duration, now time.Time) bool {
	s.mu.Lock()
	if s.closed || s.cur != g {
		s.mu.Unlock()
		return true
	}
	if b.ReadyUntil > b.Position || !s.exp.pictureAt.IsZero() || s.mediaBytes.Load() > 0 {
		s.startupReady = true
	}
	if s.startupReady {
		s.mu.Unlock()
		return false
	}
	if s.startupDeadline.IsZero() && blocked >= startupStallEvidence {
		s.startupDeadline = now.Add(startupStallDeadline - blocked)
	}
	armed := !s.startupDeadline.IsZero()
	if !armed || now.Before(s.startupDeadline) || s.startupRecovering {
		s.mu.Unlock()
		return armed
	}
	s.startupRecovering = true
	s.mu.Unlock()

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return true
	}
	m.wg.Add(1)
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		ctx, cancel := context.WithTimeout(s.stopCtx, min(m.opts.FailoverTimeout, startupRecoveryLimit))
		defer cancel()
		_, err := m.failoverWith(ctx, s, g, b.Position, failoverOpts{
			reason: "source stalled before first playable media",
			down:   true, startup: true, stopOnFailure: true, followPlayer: true,
		})
		if err != nil && !errors.Is(err, errRequireRemux) {
			if !m.startupHasOutput(s) {
				m.failStarvedStartup(s, s.current(), errStartupSourceUnavailable)
			}
		}
	}()
	return true
}

func (m *Manager) startupHasOutput(s *session) bool {
	s.mu.Lock()
	ready := s.startupReady || !s.exp.pictureAt.IsZero() || s.mediaBytes.Load() > 0
	s.mu.Unlock()
	if !ready {
		hls, _ := m.deps.HLSLookup(s.id)
		if source, ok := hls.(core.RecoveryBufferSource); ok {
			b := source.RecoveryBuffer()
			ready = b.ReadyUntil > b.Position
		}
	}
	return ready
}

func (m *Manager) failStarvedStartup(s *session, observed *generation, err error) {
	s.mu.Lock()
	if s.closed || s.cur != observed || s.startupFailed {
		s.mu.Unlock()
		return
	}
	s.startupFailed = true
	s.mu.Unlock()
	if hls, ok := m.deps.HLSLookup(s.id); ok {
		if sink, ok := hls.(interface{ FailPlaybackStart() }); ok {
			sink.FailPlaybackStart()
		}
	}
	m.NoteFailedStart(s.id, err.Error())
	m.emitEvent("error", s, err)
	m.Stop(s.id)
}

// Sample demand reads at the intended handoff. This is a short admission
// trial (including cache hits), not a provider capacity estimate.
func (m *Manager) trialReplacementRead(ctx context.Context, g *generation, at time.Duration, bps float64) (float64, error) {
	const trialLimit = 3 * time.Second
	ctx, cancel := context.WithTimeout(ctx, trialLimit)
	defer cancel()
	ctx = core.WithReadOrigin(ctx, "playback.failover", "replacement throughput trial")

	size := g.src.Size()
	sample := min(size, int64(max(512<<10, min(bps, 16<<20))))
	off := max(0, min(g.timeMapSnapshot().KeyframeOffsetAt(at), size-sample))
	reader, contextual := g.src.(core.ContextReaderAt)
	if !g.acquire() {
		return 0, errRetired
	}
	type result struct {
		rate float64
		err  error
	}
	done := make(chan result, 1)
	select {
	case readProducers <- struct{}{}:
	case <-ctx.Done():
		g.release()
		return 0, ctx.Err()
	}
	go func() {
		defer g.release()
		defer func() { <-readProducers }()
		p := make([]byte, min(sample, 1<<20))
		start := time.Now()
		for pos := off; pos < off+sample; {
			if err := ctx.Err(); err != nil {
				done <- result{err: err}
				return
			}
			chunk := p[:min(int64(len(p)), off+sample-pos)]
			var n int
			var err error
			if contextual {
				n, err = reader.ReadAtContext(ctx, chunk, pos)
			} else {
				n, err = g.src.ReadAt(chunk, pos)
			}
			if n != len(chunk) || (err != nil && !errors.Is(err, io.EOF)) {
				done <- result{err: errors.Join(core.ErrSourceUnavailable, err)}
				return
			}
			pos += int64(n)
		}
		done <- result{rate: float64(sample) / time.Since(start).Seconds()}
	}()
	select {
	case r := <-done:
		return r.rate, r.err
	case <-ctx.Done():
		return 0, ctx.Err()
	}
}
