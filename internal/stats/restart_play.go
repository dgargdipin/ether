package stats

import (
	"cmp"
	"context"
	"database/sql"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/state"
)

func playbackPositionMS(p *core.PlaySession) int64 {
	if p.ViewOffset == nil {
		return -1
	}
	return *p.ViewOffset
}

// Reports during this window can belong to a play interrupted by startup.
// Position matching allows for the time since the last persisted playhead.
const restartReportWindow = 5 * time.Minute
const restartReportIdle = time.Minute

// BeginShutdown distinguishes a process exit from the viewer stopping a play.
func (s *Service) BeginShutdown() {
	s.shuttingDown.Store(true)
}

type restartScope struct {
	viewer   int64
	key      core.RatingKey
	protocol core.Protocol
	client   string
}

type interruptedPlay struct {
	session   core.PlaySession
	totals    viewingPart
	start     viewingStart
	release   string
	releaseID string
}

func (s *Service) interruptedPlay(ctx context.Context, scope restartScope, now time.Time, position int64, sourceID, releaseID string) (*interruptedPlay, error) {
	if scope.client == "" || scope.key == 0 {
		return nil, nil
	}
	switch scope.protocol {
	case "plex", "jellyfin", "emby":
	default:
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT p.id,p.username,p.title,p.platform,p.device,p.decision,p.started,
		p.bytes,p.watched_ms,p.duration_ms,p.failovers,p.down_failovers,p.buffer_events,p.buffer_ms,p.ttff_ms,
		p.release_name,p.release_id
		FROM stats_plays p
		WHERE (p.node_id=? OR (?!='' AND p.id=?)) AND p.user_id=? AND p.rating_key=? AND p.client_protocol=?
		AND (p.playback_client_id=? OR (p.playback_client_id='' AND EXISTS (
			SELECT 1 FROM stats_device_registry d WHERE d.client_identifier=? AND d.latest_play_id=p.id)))
		AND p.error='' AND p.completed=0 AND p.restart_closed_at>=? AND p.restart_closed_at<=?
		AND (p.ended<>0 OR p.timeline>=?)
		AND p.updated*1000>=p.restart_closed_at-300000
		AND (p.id=? OR (CAST(? AS BIGINT)>=0 AND COALESCE(NULLIF(p.timeline_position,-1),p.playback_position_ms)>=0
			AND ? BETWEEN COALESCE(NULLIF(p.timeline_position,-1),p.playback_position_ms)-10000
			AND COALESCE(NULLIF(p.timeline_position,-1),p.playback_position_ms)+30000
				+CASE WHEN ?>p.updated*1000 THEN ?-p.updated*1000 ELSE 0 END))
		AND (?='' OR p.release_id='' OR p.release_id=?)
		AND NOT EXISTS (SELECT 1 FROM stats_plays active WHERE active.user_id=p.user_id
			AND active.rating_key=p.rating_key AND active.ended=0 AND active.id<>p.id
			AND active.client_protocol=p.client_protocol AND active.playback_client_id=?)
		LIMIT 2`, s.opts.NodeID, sourceID, sourceID, scope.viewer, int64(scope.key), scope.protocol, scope.client, scope.client,
		now.Add(-restartReportWindow).UnixMilli(), now.UnixMilli(), now.Add(-restartReportIdle).UnixMilli(),
		sourceID, position, position, now.UnixMilli(), now.UnixMilli(), releaseID, releaseID, scope.client)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return readInterruptedPlay(rows, scope)
}

// readInterruptedPlay reads the single row selected by interruptedPlay or
// pausedWakePlay (both select the same columns). More than one candidate
// row is ambiguous and resumes nothing.
func readInterruptedPlay(rows *sql.Rows, scope restartScope) (*interruptedPlay, error) {
	if !rows.Next() {
		return nil, rows.Err()
	}
	var p interruptedPlay
	var started, duration, buffer, ttff int64
	ps := &p.session
	t := &p.totals
	if err := rows.Scan(&ps.ID, &ps.Username, &ps.TitleName, &ps.Client.Platform, &ps.Client.DeviceName, &ps.Decision,
		&started, &t.bytes, &t.watchedMS, &duration, &t.failovers, &t.downFailovers, &t.bufferEvents, &buffer, &ttff,
		&p.release, &p.releaseID); err != nil {
		return nil, err
	}
	if rows.Next() {
		return nil, nil
	}
	ps.UserID, ps.Key, ps.ClientID = scope.viewer, scope.key, scope.client
	ps.Client.Protocol, ps.Client.ClientID = scope.protocol, scope.client
	ps.StartedAt, ps.Info.Duration = time.Unix(started, 0), time.Duration(duration)*time.Millisecond
	t.buffering = time.Duration(buffer) * time.Millisecond
	p.start = viewingStart{pictured: true, requested: true, requestedAt: ps.StartedAt}
	if ttff >= 0 {
		p.start.picturedAt = ps.StartedAt.Add(time.Duration(ttff) * time.Millisecond)
	}
	return &p, rows.Err()
}

func (s *Service) resumeTimeline(ctx context.Context, ev state.Event, now time.Time, position int64) error {
	scope := restartScope{ev.UserID, ev.Key, ev.Origin.Surface, ev.Origin.ClientID}
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	for k, ps := range s.restarted {
		if now.Sub(ps.LastActive) > restartReportIdle {
			delete(s.restarted, k)
		}
	}
	ps, active := s.restarted[scope]
	if !active && now.Sub(s.restartAt) > restartReportWindow {
		return nil
	}
	if active && now.Before(ps.LastActive) {
		return nil
	}
	if !active {
		if ev.State != "playing" || position < 0 {
			return nil
		}
		match, err := s.interruptedPlay(ctx, scope, now, position, "", "")
		if err != nil || match == nil {
			return err
		}
		ps = match.session
		ps.BytesServed = match.totals.bytes
		ps.Watched = time.Duration(match.totals.watchedMS) * time.Millisecond
	}
	if s.opts.NodeID != "" {
		if s.opts.HasRemotePlaybackOwner == nil {
			return nil
		}
		remote, err := s.opts.HasRemotePlaybackOwner(ctx, scope.viewer, scope.client, scope.key, scope.protocol)
		if err != nil {
			return err
		}
		if remote {
			delete(s.restarted, scope)
			return nil
		}
	}
	end := int64(0)
	if ev.State == "stopped" {
		end = now.Unix()
	}
	result, err := s.db.ExecContext(ctx, `UPDATE stats_plays SET ended=?,updated=?,playback_client_id=?,
		timeline=CASE WHEN ended<>0 THEN ? ELSE timeline END,
		timeline_state=CASE WHEN ended<>0 THEN ? ELSE timeline_state END,
		timeline_position=CASE WHEN ended<>0 THEN ? ELSE timeline_position END,
		timeline_ms=CASE WHEN ended<>0 THEN watched_ms ELSE timeline_ms END,
		restart_closed_at=CASE WHEN CAST(? AS BIGINT)<>0 THEN 0 ELSE restart_closed_at END
		WHERE id=? AND node_id=? AND restart_closed_at>0`,
		end, now.Unix(), scope.client, now.UnixMilli(), ev.State, position, end, ps.ID, s.opts.NodeID)
	if err != nil {
		return err
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 || end != 0 {
		delete(s.restarted, scope)
		return nil
	}
	if s.restarted == nil {
		s.restarted = make(map[restartScope]core.PlaySession)
	}
	if prev := ps.ViewOffset; active && prev != nil && position > *prev && ps.ViewerState == "playing" && ev.State == "playing" {
		elapsed := now.Sub(ps.LastActive)
		move := time.Duration(position-*prev) * time.Millisecond
		if elapsed > 0 && elapsed <= restartReportIdle && move <= elapsed+2*time.Second {
			ps.Watched += min(move, elapsed)
		}
	}
	ps.LastActive, ps.ViewerState = now, ev.State
	ps.Liveness = core.SessionLivenessPlaying
	if ev.State == "paused" {
		ps.Liveness = core.SessionLivenessPaused
	}
	if position >= 0 {
		ps.ViewOffset = &position
	}
	s.restarted[scope] = ps
	return nil
}

// RestartedSessions exposes reporting viewers while their source is absent.
func (s *Service) RestartedSessions() []*core.PlaySession {
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	now := s.opts.Now()
	var out []*core.PlaySession
	for _, ps := range s.restarted {
		if now.Sub(ps.LastActive) <= restartReportIdle {
			out = append(out, &ps)
		}
	}
	return out
}

// Bind a replacement source to the original History row. Its counters start
// at zero, so the old row becomes the baseline of the new viewing.
func (s *Service) resumeSource(ctx context.Context, p *core.PlaySession, now time.Time, ended, refusal bool) {
	if ended || refusal || p.LiveChannel != nil || p.Archive != nil || (!p.MediaDelivered() && p.Client.RestartSourceID == "" && p.ViewerState != "playing") ||
		now.Sub(s.restartAt) > restartReportWindow {
		return
	}
	k := makeViewingKey(*p)
	if k.mvGroup != "" {
		return
	}
	scope := restartScope{p.UserID, p.Key, p.Client.Protocol, cmp.Or(p.Client.ClientID, p.ClientID)}
	s.vmu.Lock()
	known := s.viewings.bySession[p.ID] != nil || s.viewings.byKey[k] != nil && s.viewings.byKey[k].written
	s.vmu.Unlock()
	if known {
		return
	}

	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	pos := playbackPositionMS(p)
	sourceID, releaseID := cmp.Or(p.Client.RestartSourceID, p.ID), p.SourceReleaseID()
	if pos < 0 && p.Client.RestartRangeStart > 0 && p.Decision == core.DecisionDirectPlay && releaseID != "" && !p.Info.Estimated {
		size := cmp.Or(p.Info.FileSize, p.Info.Size)
		if size > p.Client.RestartRangeStart && p.Info.Duration > 0 {
			pos = int64(float64(p.Client.RestartRangeStart) / float64(size) * float64(p.Info.Duration.Milliseconds()))
		}
	}
	if report, ok := s.restarted[scope]; ok && now.Sub(report.LastActive) <= restartReportIdle && pos < 0 {
		pos = playbackPositionMS(&report)
	}
	match, err := s.interruptedPlay(ctx, scope, now, pos, sourceID, releaseID)
	if err != nil || match == nil {
		return
	}
	s.vmu.Lock()
	defer s.vmu.Unlock()
	// Another media sample can arrive during the lookup.
	if v := s.viewings.byKey[k]; v != nil && v.written {
		return
	}
	s.bindResumedViewing(p, k, match, now)
	delete(s.restarted, scope)
}

// bindResumedViewing binds replacement session p to the interrupted play's
// History row: the row becomes the baseline of a new viewing keyed like p,
// so later observations upsert the original row instead of creating one.
// The caller holds s.vmu and has checked no written viewing owns the key.
func (s *Service) bindResumedViewing(p *core.PlaySession, k viewingKey, match *interruptedPlay, now time.Time) {
	s.viewings.evict()
	v := &viewing{
		row: match.session.ID, k: k, started: match.session.StartedAt, last: now,
		start: match.start, ended: match.totals, written: true,
		live: make(map[string]viewingPart),
	}
	v.latest.watchedMS = match.totals.watchedMS
	v.latest.measure.release = match.release
	v.latest.releaseID = match.releaseID
	s.viewings.byKey[k], s.viewings.bySession[p.ID] = v, v
}
