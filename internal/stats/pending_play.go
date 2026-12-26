package stats

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/namematch"
)

func (s *Service) playStillPending(q queuedPlay) bool {
	if q.viewing == nil {
		return true
	}
	s.vmu.Lock()
	defer s.vmu.Unlock()
	return q.snapshot.version > q.viewing.persistedVersion
}

func (s *Service) pendingPlays() []playSnapshot {
	if s.playObservations == nil {
		return nil
	}
	writes := s.playObservations.PendingValues()
	out := make([]playSnapshot, 0, len(writes))
	for _, q := range writes {
		if (q.snapshot.cancellation == nil || !q.snapshot.cancellation.done.Load()) && s.playStillPending(q) {
			out = append(out, q.snapshot)
		}
	}
	return out
}

func (r playSnapshot) historyPlay() Play {
	p := &r.p
	start := p.StartedAt
	if start.IsZero() {
		start = r.at
	}
	row := Play{
		ID: p.ID, UserID: p.UserID, Key: int64(p.Key), Username: p.Username, Title: p.TitleName,
		Platform: p.Client.Platform, Device: cmp.Or(p.Client.DeviceName, p.Client.Device),
		Decision: string(p.Decision), ClientProtocol: p.Client.Protocol, DeliveryKind: sessionDeliveryKind(p), TranscodeNodeID: p.TranscodeNodeID, Started: start.Unix(), Updated: r.at.Unix(),
		Bytes: p.BytesServed, DurationMS: p.Info.Duration.Milliseconds(), Completed: r.completed,
		Failovers: p.Failovers, Error: r.problem, ReleaseID: r.releaseID, ReleaseName: r.measure.release,
		AudioEffects: p.AudioEffects, ReasonKind: r.measure.reasonKind, QualityFallback: p.QualityFallback, ChannelID: r.channelID, ChannelName: r.channelName,
		ChannelNumber: r.channelNumber, LiveSourceName: r.liveSourceName,
		LiveLoginLabel: r.liveLoginLabel, LiveLoginNumber: r.liveLoginNumber,
	}
	if r.sourceKind != nil {
		row.SourceKind = *r.sourceKind
		row.sourceKindKnown = true
	}
	if p.Client.ClientIP != "" {
		row.IP = &p.Client.ClientIP
	}
	if r.ended {
		row.Ended = row.Updated
	}
	m := r.measure
	if r.live || m.pictured != 0 {
		row.WatchedMS = r.watchedMS
	}
	if m.ttffMS >= 0 && m.pictured != 0 {
		row.StartMS = &m.ttffMS
	}
	row.FailedStart = r.historyFailedStart()
	outcome := p.AttemptOutcome
	if outcome.IsZero() {
		outcome = decodeAttemptOutcome(encodeAttemptOutcome(outcome, row.Error, m.pictured != 0 || row.Bytes > 0, r.ended))
	}
	row.AttemptOutcome = outcome
	return row
}

func (r playSnapshot) historyFailedStart() bool {
	m, p := r.measure, r.p
	return (m.startFailed != 0 ||
		m.pictured == 0 && r.ended && m.played != 0 && r.channelID == "" && p.Origin != "Catch-up" && r.watchedMS == 0 && !r.completed) &&
		!(p.MediaDelivered() && strings.HasPrefix(string(p.Client.Protocol), "plugin:"))
}

func (s *Service) pendingHistoryRows(pending []playSnapshot, since, until time.Time, user int64, needle string) []Play {
	rows := make([]Play, 0, len(pending))
	for _, r := range pending {
		row := r.historyPlay()
		row.TranscodeNodeID = s.effectiveTranscodeNodeID(&r.p)
		row.TranscodeNodeName = s.resolveNodeName(row.TranscodeNodeID)
		if row.Started < since.Unix() || row.Started >= until.Unix() || user != 0 && user != row.UserID {
			continue
		}
		if p := r.p.Experience; p != nil && p.AttemptMS != nil {
			if !strings.HasPrefix(row.ID, refusalRowPrefix) {
				continue
			}
			row.Error = cmp.Or(row.Error, p.StartFailure)
		} else if r.measure.pictured == 0 && row.Bytes == 0 && row.WatchedMS == 0 && !row.Completed && !row.FailedStart && row.Error == "" {
			continue
		}
		if needle != "" && !matchesPendingHistory(row, needle) {
			continue
		}
		rows = append(rows, row)
	}
	return rows
}

func matchesPendingHistory(row Play, needle string) bool {
	for _, label := range [...]string{
		row.Username, row.Title, strings.Join([]string{row.Device, row.Platform, row.Decision}, " "),
		strings.Join([]string{row.ChannelNumber, row.ChannelName, row.LiveSourceName, row.LiveLoginLabel}, " "),
	} {
		if strings.Contains(namematch.Fold(label), needle) {
			return true
		}
	}
	return false
}

func mergeHistory(rows, pending []Play, limit int) []Play {
	positions := make(map[string]int, len(rows))
	for i, row := range rows {
		positions[row.ID] = i
	}
	for _, row := range pending {
		if i, ok := positions[row.ID]; ok {
			old := rows[i]
			if old.Updated > row.Updated {
				continue
			}
			row.Bytes = max(row.Bytes, old.Bytes)
			row.WatchedMS = max(row.WatchedMS, old.WatchedMS)
			row.Completed = row.Completed || old.Completed
			row.ReleaseID = cmp.Or(row.ReleaseID, old.ReleaseID)
			row.ReleaseName = cmp.Or(row.ReleaseName, old.ReleaseName)
			if !row.sourceKindKnown {
				row.SourceKind = old.SourceKind
			}
			if row.TranscodeNodeID == "" {
				row.TranscodeNodeID = old.TranscodeNodeID
				row.TranscodeNodeName = old.TranscodeNodeName
			}
			rows[i] = row
			continue
		}
		positions[row.ID] = len(rows)
		rows = append(rows, row)
	}
	slices.SortStableFunc(rows, func(a, b Play) int { return cmp.Compare(b.Started, a.Started) })
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	return rows[:min(limit, len(rows))]
}

// The indexed totals remain authoritative for stored rows. Apply only the
// pending deltas against the same read snapshot, including viewers who have
// never had a stored play in this window.
func addPendingHistoryTotals(ctx context.Context, tx *sql.Tx, totals *historyTotals, where string, args []any, pending []Play) error {
	addedViewers := make(map[int64]bool)
	for _, row := range pending {
		var updated, watched int64
		var completed bool
		err := tx.QueryRowContext(ctx, `SELECT updated,watched_ms,completed FROM stats_plays
WHERE id=? AND (`+historyRecorded+` OR `+historyRefused+`) AND `+where,
			append([]any{row.ID}, args...)...).Scan(&updated, &watched, &completed)
		if errors.Is(err, sql.ErrNoRows) {
			totals.Plays++
			if !addedViewers[row.UserID] {
				var exists bool
				err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM stats_plays
WHERE user_id=? AND (`+historyRecorded+` OR `+historyRefused+`) AND `+where+`)`,
					append([]any{row.UserID}, args...)...).Scan(&exists)
				if err != nil {
					return err
				}
				if !exists {
					totals.UniqueViewers++
				}
				addedViewers[row.UserID] = true
			}
		} else if err != nil {
			return err
		}
		if row.Updated >= updated {
			totals.WatchedMS += max(0, row.WatchedMS-watched)
			if row.Completed && !completed {
				totals.Completed++
			}
		}
	}
	return nil
}

// PlaybackDeviceObservation is a recent playback's device as seen by the
// compatibility catalogue, including a row still waiting for persistence.
type PlaybackDeviceObservation struct {
	Identifier, Name, Platform, Device, Model, App, Viewer string
	At                                                     time.Time
}

func (s *Service) PendingPlaybackDevices() []PlaybackDeviceObservation {
	pending := s.pendingPlays()
	out := make([]PlaybackDeviceObservation, 0, len(pending))
	for _, r := range pending {
		p := r.p
		id := cmp.Or(p.Client.ClientID, p.ClientID)
		if id == "" || p.Experience != nil && p.Experience.AttemptMS != nil {
			continue
		}
		out = append(out, PlaybackDeviceObservation{
			Identifier: id, Name: cmp.Or(p.Client.DeviceName, p.Client.Device), Platform: p.Client.Platform,
			Device: cmp.Or(p.Client.Device, p.Client.DeviceName), Model: p.Client.Model,
			App: p.Client.Product, Viewer: p.Username, At: r.at,
		})
	}
	return out
}
