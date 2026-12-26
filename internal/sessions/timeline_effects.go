package sessions

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type timelineEffect struct {
	session  brokerSession
	viewer   core.Viewer
	timeline frontend.Timeline
	notify   func()
}

// Queue only accepted telemetry. One lazy worker and at most 256 pending
// accepted reports bound work while a hook is slow. The worker never owns
// the broker lifecycle gate or a session UI lock.
func (b *Broker) enqueueTimelineEffect(s *brokerSession, v *core.Viewer, t frontend.Timeline, notify func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		b.timelineReserved--
		return
	}
	effect := timelineEffect{session: *s, viewer: *v, timeline: t, notify: notify}
	b.timelineEffects = append(b.timelineEffects, effect)
	if b.timelineRunning {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	b.timelineCancel, b.timelineDone, b.timelineRunning = cancel, make(chan struct{}), true
	done := b.timelineDone
	go b.runTimelineEffects(ctx, done)
}
func (b *Broker) runTimelineEffects(ctx context.Context, done chan struct{}) {
	defer close(done)
	for {
		b.mu.Lock()
		if b.closed || ctx.Err() != nil || len(b.timelineEffects) == 0 {
			b.timelineReserved -= len(b.timelineEffects)
			b.timelineEffects = nil
			b.timelineRunning = false
			b.mu.Unlock()
			return
		}
		effect := b.timelineEffects[0]
		b.timelineEffects[0] = timelineEffect{}
		b.timelineEffects = b.timelineEffects[1:]
		b.mu.Unlock()
		if effect.notify != nil {
			effect.notify()
		}
		if !b.currentTimelineEffect(effect) {
			b.mu.Lock()
			b.timelineReserved--
			b.mu.Unlock()
			continue
		}
		workCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		b.applyTimelineEffects(workCtx, &effect.session, &effect.viewer, effect.timeline)
		notifyCtx, cancelNotify := context.WithTimeout(ctx, time.Second)
		b.publishTimelineEffect(notifyCtx, effect)
		cancelNotify()
		if effect.timeline.State == "playing" {
			b.enqueueSubtitleWork(&effect.session)
		}
		cancel()
		b.mu.Lock()
		b.timelineReserved--
		b.mu.Unlock()
	}
}
func (b *Broker) currentTimelineEffect(effect timelineEffect) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	current := b.sessions[effect.session.public.ID]
	return current != nil && !current.queued && !current.outgoing &&
		current.playID == effect.session.playID && current.streamPosition == effect.session.streamPosition &&
		(effect.timeline.Sequence == 0 || current.sequence <= effect.timeline.Sequence)
}

// Hooks run outside the owner gate. Recheck the binding under that gate
// before publishing so a delayed callback cannot follow its terminal event.
func (b *Broker) publishTimelineEffect(ctx context.Context, effect timelineEffect) {
	s := &effect.session
	unlock, err := b.gates.Acquire(ctx, ownerGateKey(s.public.ViewerID, s.clientID))
	if err != nil {
		return
	}
	defer unlock()
	if b.currentTimelineEffect(effect) {
		b.publish(ctx, activePlaybackEvent("SessionUpdated", s, &effect.timeline))
	}
}

func (b *Broker) applyTimelineEffects(ctx context.Context, s *brokerSession, v *core.Viewer, t frontend.Timeline) {
	NotifyTranscodeActivity(b.deps.Transcoder, s.public.ID, t.State)
	if hs, ok := b.transcodeSession(s.public.ID); ok {
		if observer, ok := hs.(interface{ ObservePlaybackPosition(time.Duration, string) }); ok {
			observer.ObservePlaybackPosition(t.Position, t.State)
		}
	}
	if s.public.Protocol == "vela" && (t.State == "playing" || t.State == "buffering") && frontend.ValidClientThroughput(t.ThroughputBps) {
		if observer, ok := b.deps.Playback.(interface{ ObserveClientThroughput(string, float64) }); ok {
			observer.ObserveClientThroughput(s.playID, t.ThroughputBps)
		}
	}
	userAction := t.UserAction || t.Started
	plex, hasPlexProgress := b.deps.Playback.(interface {
		PlexSessionProgress(string, time.Duration, string, bool, bool)
	})
	if s.public.Protocol == "plex" && hasPlexProgress {
		plex.PlexSessionProgress(s.playID, t.Position, t.State, userAction, t.SuppressWatch || t.SourceError || t.DecoderError || t.UserAction)
	} else {
		switch progress := b.deps.Playback.(type) {
		case interface {
			PlaybackSessionProgressAction(string, time.Duration, string, bool)
		}:
			if !b.applyJellyfinTimeline(s, t) {
				progress.PlaybackSessionProgressAction(s.playID, t.Position, t.State, userAction)
			}
		case interface {
			PlaybackSessionProgress(string, time.Duration, string)
		}:
			if !b.applyJellyfinTimeline(s, t) {
				progress.PlaybackSessionProgress(s.playID, t.Position, t.State)
			}
		case interface {
			PlaybackProgressAction(int64, string, core.RatingKey, time.Duration, string, bool)
		}:
			progress.PlaybackProgressAction(s.public.ViewerID, s.clientID, s.public.Item, t.Position, t.State, userAction)
		case core.PlaybackTimeline:
			progress.PlaybackProgress(s.public.ViewerID, s.clientID, s.public.Item, t.Position, t.State)
		}
	}
	if t.State == "playing" && t.Position >= core.StartupSuccessProgress && !t.DecoderError && !t.SourceError {
		b.noteStartupVideoSuccess(ctx, s)
	}
	b.onTimeline(ctx, v, s.public.Item, t)
}

func (b *Broker) applyJellyfinTimeline(s *brokerSession, t frontend.Timeline) bool {
	if s.live || s.public.Protocol != "jellyfin" {
		return false
	}
	if progress, ok := b.deps.Playback.(interface {
		JellyfinSessionProgressAction(string, time.Duration, string, bool, bool)
	}); ok {
		progress.JellyfinSessionProgressAction(s.playID, t.Position, t.State, t.Started, t.UserAction)
		return true
	}
	progress, ok := b.deps.Playback.(interface {
		JellyfinSessionProgress(string, time.Duration, string, bool)
	})
	if ok {
		progress.JellyfinSessionProgress(s.playID, t.Position, t.State, t.Started)
	}
	return ok
}

func (b *Broker) onTimeline(ctx context.Context, viewer *core.Viewer, item core.RatingKey, t frontend.Timeline) {
	if b.deps.OnTimelineContext != nil {
		b.deps.OnTimelineContext(ctx, viewer, item, t.Position, t.Duration, t.State)
	} else if b.deps.OnTimeline != nil {
		b.deps.OnTimeline(viewer, item, t.Position, t.Duration, t.State)
	}
}
