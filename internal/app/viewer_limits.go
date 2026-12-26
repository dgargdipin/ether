package app

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/safety"
)

// limitTick is how often the server clock checks viewers' time limits:
// counting watch time, warning playing streams and stopping them.
const limitTick = 15 * time.Second

// runViewerLimits enforces viewers' time limits and paused-stream stops on
// this node's streams.
// Every node runs it for its own streams, so warnings and stops reach the
// node that serves the stream; notices are claimed in the shared database,
// so a restart or another node does not repeat them.
func (a *App) runViewerLimits(ctx context.Context) {
	if a == nil || a.safety == nil || a.users == nil {
		return
	}
	t := time.NewTicker(limitTick)
	defer t.Stop()
	last := time.Now()
	var pruned time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			from := last
			// A stalled tick (a suspended host, a long pause) counts as one
			// tick: time the server did not see playing is not watch time.
			if now.Sub(from) > 2*limitTick {
				from = now.Add(-limitTick)
			}
			last = now
			a.enforceViewerLimits(ctx, from, now)
			if now.Sub(pruned) > time.Hour {
				_ = a.safety.PruneLimitNotices(ctx, now.Add(-48*time.Hour))
				pruned = now
			}
		}
	}
}

// enforceViewerLimits runs one tick over this node's console-visible streams
// (including away sessions so kid PausedStopMinutes still terminates them).
func (a *App) enforceViewerLimits(ctx context.Context, from, now time.Time) {
	byViewer := map[int64][]safety.LimitStream{}
	for _, s := range (ownerPlayback{Playback: a.playback, app: a}).localConsoleSessions() {
		if s == nil || s.UserID <= 0 || s.PreparedOnly || liveProgrammeSource(s) {
			continue
		}
		key := s.Key
		if s.LiveChannel != nil {
			key = 0 // Live TV counts watch time, not episodes
		}
		var pausedFor time.Duration
		if s.ViewerState == "paused" && !s.PausedAt.IsZero() && now.After(s.PausedAt) {
			pausedFor = now.Sub(s.PausedAt)
		}
		playing := core.SessionActiveStream(s) && s.ViewerState != "paused"
		byViewer[s.UserID] = append(byViewer[s.UserID], safety.LimitStream{ID: s.ID, Key: key, Playing: playing, PausedFor: pausedFor})
	}
	for viewerID, streams := range byViewer {
		p := a.safety.Get(viewerID)
		if !p.KidProfile || (!p.HasWatchLimits() && !p.StopAtBedtime && p.PausedStopMinutes == 0 && len(p.LimitWarnings) == 0) {
			continue
		}
		u, err := a.users.ActiveUser(ctx, viewerID)
		if err != nil || u == nil || u.IsOwner {
			continue
		}
		actions, err := a.safety.EnforceLimits(ctx, u, p, streams, from, now)
		if err != nil {
			if a.log != nil {
				a.log.Debug("viewer limits: tick failed", "viewer", viewerID, "err", err)
			}
			continue
		}
		for _, act := range actions {
			if act.Stop {
				a.stopForLimit(ctx, viewerID, act)
				continue
			}
			a.messagePlayback(ctx, act.StreamID, viewerID, 0, act.Message, "warning", false)
		}
	}
}

// stopForLimit stops the stream through the owner stop path, which hands
// the text to Plex as the termination reason, then shows it where the app
// can show one.
func (a *App) stopForLimit(ctx context.Context, viewerID int64, act safety.LimitAction) {
	a.stopThenMessage(ctx, act.StreamID, viewerID, 0, act.Message, "warning", func() error {
		return a.terminateSession(ctx, act.StreamID, "safety", act.Limit, act.Message)
	})
}
