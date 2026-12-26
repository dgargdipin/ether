package stats

import (
	"cmp"
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A paused player whose device slept is reaped once the paused-stream
// retention passes. When the device later wakes, the still-open tab asks
// to start the same title at the same position: that is the same play
// continuing, not a new one. resumePausedWake binds such a session to the
// reaped session's History row — the same continuation resumeSource
// (restart_play.go) performs across a server restart, without the restart
// gates. The previous row qualifies only when it ended while its last
// timeline said "paused" (never an explicit stop) and no newer play of
// the title on this client has progressed since.

// pausedWakePositionToleranceMS is how far the re-opened playhead may sit
// from the position the previous paused session ended at. A wake resumes
// at the paused frame; the slack covers timeline rounding only.
const pausedWakePositionToleranceMS = 10_000

func (s *Service) resumePausedWake(ctx context.Context, p *core.PlaySession, now time.Time, refusal bool) {
	if refusal || p.LiveChannel != nil || p.Archive != nil || sessionAdvancedPlayback(*p) {
		return
	}
	// Only a player that reports itself paused (or opened paused) at a
	// known position can be continuing a paused session. Media bytes
	// alone do not prove it: a fresh play press looks the same.
	if p.ViewerState != "paused" && (p.Experience == nil || !p.Experience.PausedOpen) {
		return
	}
	pos := playbackPositionMS(p)
	if pos < 0 {
		return
	}
	k := makeViewingKey(*p)
	if k.mvGroup != "" || k.client == "" || k.key == 0 {
		return
	}
	s.vmu.Lock()
	bound := s.viewings.bySession[p.ID]
	known := bound != nil && (bound.written || bound.row != p.ID || bound.wakeChecked) ||
		s.viewings.byKey[k] != nil && s.viewings.byKey[k].written && s.viewings.byKey[k] != bound
	s.vmu.Unlock()
	if known {
		return
	}

	// Match rows by the client id record() writes (Client.ClientID first).
	scope := restartScope{p.UserID, p.Key, p.Client.Protocol, cmp.Or(p.Client.ClientID, p.ClientID)}
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	match, err := s.pausedWakePlay(ctx, scope, p.ID, pos, p.SourceReleaseID())
	s.vmu.Lock()
	defer s.vmu.Unlock()
	if v := s.viewings.bySession[p.ID]; v != nil && v != bound {
		// Bound (or replaced) while the lookup ran; leave it alone.
		return
	}
	if v := s.viewings.byKey[k]; v != nil && v.written && v != bound {
		return
	}
	if err != nil || match == nil {
		if err == nil && bound != nil {
			// Checked with a known position; do not query on every sample.
			bound.wakeChecked = true
		}
		return
	}
	s.bindResumedViewing(p, k, match, now)
}

// pausedWakePlay finds the History row a paused wake-up continues: this
// node's latest play by the same viewer, client, and title that pictured,
// ended with its last timeline state "paused" at (within tolerance) the
// position the new session opened at, with no other active play and no
// newer play that progressed since. It selects the same columns as
// interruptedPlay and shares its scan.
func (s *Service) pausedWakePlay(ctx context.Context, scope restartScope, sessionID string, position int64, releaseID string) (*interruptedPlay, error) {
	if scope.client == "" || scope.key == 0 || position < 0 {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT p.id,p.username,p.title,p.platform,p.device,p.decision,p.started,
		p.bytes,p.watched_ms,p.duration_ms,p.failovers,p.down_failovers,p.buffer_events,p.buffer_ms,p.ttff_ms,
		p.release_name,p.release_id
		FROM stats_plays p
		WHERE p.node_id=? AND p.user_id=? AND p.rating_key=? AND p.client_protocol=?
		AND (p.playback_client_id=? OR (p.playback_client_id='' AND EXISTS (
			SELECT 1 FROM stats_device_registry d WHERE d.client_identifier=? AND d.latest_play_id=p.id)))
		AND p.id<>? AND p.channel_id='' AND p.error='' AND p.completed=0 AND p.pictured=1
		AND p.ended<>0 AND p.timeline_state='paused'
		AND COALESCE(NULLIF(p.timeline_position,-1),p.playback_position_ms)>=0
		AND ? BETWEEN COALESCE(NULLIF(p.timeline_position,-1),p.playback_position_ms)-?
			AND COALESCE(NULLIF(p.timeline_position,-1),p.playback_position_ms)+?
		AND (?='' OR p.release_id='' OR p.release_id=?)
		AND NOT EXISTS (SELECT 1 FROM stats_plays active WHERE active.user_id=p.user_id
			AND active.rating_key=p.rating_key AND active.ended=0 AND active.id<>p.id
			AND active.client_protocol=p.client_protocol AND active.playback_client_id=?)
		AND NOT EXISTS (SELECT 1 FROM stats_plays newer WHERE newer.user_id=p.user_id
			AND newer.rating_key=p.rating_key AND newer.client_protocol=p.client_protocol
			AND newer.playback_client_id=? AND newer.id<>p.id AND newer.id<>?
			AND newer.started>p.started
			AND (newer.pictured=1 OR newer.watched_ms>0 OR newer.completed=1))
		ORDER BY p.started DESC LIMIT 2`,
		s.opts.NodeID, scope.viewer, int64(scope.key), scope.protocol, scope.client, scope.client,
		sessionID, position, pausedWakePositionToleranceMS, pausedWakePositionToleranceMS,
		releaseID, releaseID, scope.client, scope.client, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return readInterruptedPlay(rows, scope)
}
