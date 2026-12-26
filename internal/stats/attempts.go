package stats

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/events"
	"github.com/braedonsaunders/ether/internal/store"
)

// ObservePlaybackFailure records terminal admission failures from all playback
// surfaces. Failures with a session already have their own viewing row.
func (s *Service) ObservePlaybackFailure(ctx context.Context, ev events.Envelope) {
	failure, err := events.DecodePayload[events.PlaybackSessionFailedPayload](ev)
	if err != nil || failure.SessionID != "" || failure.PlayID != "" || (failure.Viewer.ID == 0 && failure.ReasonCode != "plex_sign_in_rejected") {
		return
	}
	outcome := events.PlaybackHistoryOutcome(failure.AttemptOutcome(), failure.ConsoleReason)
	problem := clampTimelineText(cmp.Or(failure.ConsoleReason, failure.Reason, failure.Error))
	problem = preferPlaybackCause(problem, clampTimelineText(outcome.Detail))
	if problem == "" {
		return
	}
	key, _ := core.ParseRatingKey(failure.TitleKey)
	elapsed := max(int64(0), ev.OccurredAt.UnixMilli()-failure.RequestedAtMS)
	if failure.RequestedAtMS <= 0 {
		elapsed = 0
	}
	p := &core.PlaySession{
		UserID: failure.Viewer.ID, Username: cmp.Or(failure.Viewer.DisplayName, failure.Viewer.Username),
		Key: key, TitleName: failure.TitleName, ClientID: failure.Client.ID,
		Client: core.ClientCaps{
			ClientAttemptID: failure.Client.AttemptID, ClientID: failure.Client.ID, Device: failure.Client.Name, Product: failure.Client.Product,
			Platform: failure.Client.Platform, Protocol: core.Protocol(failure.Client.Protocol),
		},
		AttemptOutcome: outcome,
		StartedAt:      ev.OccurredAt.Add(-time.Duration(elapsed) * time.Millisecond), LastActive: ev.OccurredAt,
		Experience: &core.PlayExperience{AttemptMS: &elapsed, StartFailure: problem},
	}
	// A burst of client retries shares an ID. Older events still use their own ID.
	p.ID = refusalRowPrefix + cmp.Or(ev.Meta.PlaybackAttemptID, ev.ID)
	// The failure that coalesces the viewing owns the resulting timeline rekey.
	ctx = ev.CarryPlaybackQueryStats(ctx)
	if err := s.recordRefusal(context.WithValue(ctx, queuePlayObservation{}, true), *p, ev.OccurredAt, problem); err != nil {
		s.opts.Logger.Warn("record failed playback attempt", "err", err)
	}
}

const (
	refusalRowPrefix   = "refusal-"
	attemptSlotsPerDay = 64
	attemptRetention   = 30 * 24 * time.Hour
)

// Each viewer has a fixed set of diagnostic slots per UTC day. A device and
// title always pick the same slot that day, including on different nodes.
// Collisions keep one recent sample even if a client rotates devices or titles.
func attemptRowID(p *core.PlaySession, at time.Time) string {
	title := ""
	if p.Key == 0 {
		title = p.TitleName
	}
	key := fmt.Sprintf("%q/%q/%d/%q", p.Client.Protocol, cmp.Or(p.Client.ClientID, p.ClientID), p.Key, title)
	hash := sha256.Sum256([]byte(key))
	return fmt.Sprintf("attempt-%d-%s-%d", p.UserID, at.UTC().Format("2006-01-02"), int(hash[0])%attemptSlotsPerDay)
}

func (s *Service) writeAttempt(ctx context.Context, p *core.PlaySession, problem string) error {
	if unreportedInfuseRead(p) {
		return nil
	}
	now := s.opts.Now().UTC()
	attempt := *p
	attempt.ID = attemptRowID(p, now)
	return s.writePlayRecord(ctx, attemptSnapshot(attempt, now, problem))
}

func attemptSnapshot(p core.PlaySession, at time.Time, problem string) playSnapshot {
	experience := *p.Experience
	elapsed := *experience.AttemptMS
	experience.AttemptMS = &elapsed
	return playSnapshot{
		p: core.PlaySession{
			ID: p.ID, UserID: p.UserID, Key: p.Key, Username: p.Username, TitleName: p.TitleName,
			StartedAt: p.StartedAt, Experience: &experience, AttemptOutcome: p.AttemptOutcome,
			Client: core.ClientCaps{
				Device: p.Client.Device, DeviceName: p.Client.DeviceName, Platform: p.Client.Platform,
				ClientIP: p.Client.ClientIP, Remote: p.Client.Remote, Protocol: p.Client.Protocol,
			},
		},
		at: at, ended: true, problem: problem,
	}
}

// Refusals use their own retry burst unless they describe a failed start
// already observed by the playback manager.
func (s *Service) recordRefusal(ctx context.Context, p core.PlaySession, at time.Time, problem string) error {
	if unreportedInfuseRead(&p) || p.Experience == nil || p.Experience.AttemptMS == nil {
		return nil
	}
	if at.IsZero() {
		at = s.opts.Now().UTC()
	}
	if p.StartedAt.Before(s.opts.Now().Add(-attemptRetention)) {
		return nil
	}
	if !strings.HasPrefix(p.ID, refusalRowPrefix) {
		p.ID = refusalRowPrefix + p.ID
	}
	return s.recordViewing(ctx, &p, at, true, clampTimelineText(problem), true)
}

func (s *Service) recordAttempt(ctx context.Context, r playSnapshot, start time.Time, device, problem string) error {
	if start.Unix() < r.at.Add(-attemptRetention).Unix() {
		return nil
	}
	p := &r.p
	problem = cmp.Or(problem, clampTimelineText(p.Experience.StartFailure))
	failed := p.AttemptOutcome.Code != core.LivePreviewCanceled
	_, err := s.db.ExecContext(ctx, `INSERT INTO stats_plays
		(id,user_id,rating_key,username,title,platform,device,decision,started,updated,ended,error,start_failed,remote,client_ip,attempt_ms,attempt_outcome,client_protocol)
		VALUES(?,?,?,?,?,?,?,'',?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(id) DO UPDATE SET rating_key=excluded.rating_key,username=excluded.username,title=excluded.title,
		platform=excluded.platform,device=excluded.device,started=CASE WHEN stats_plays.updated=excluded.updated AND excluded.attempt_ms=0 THEN stats_plays.started ELSE excluded.started END,updated=excluded.updated,
		ended=excluded.ended,error=excluded.error,start_failed=excluded.start_failed,remote=excluded.remote,client_ip=excluded.client_ip,attempt_outcome=excluded.attempt_outcome,client_protocol=COALESCE(NULLIF(excluded.client_protocol,''),stats_plays.client_protocol),
		attempt_ms=CASE WHEN stats_plays.updated=excluded.updated AND excluded.attempt_ms=0 THEN stats_plays.attempt_ms ELSE excluded.attempt_ms END
		WHERE stats_plays.recovered_cancel=0 AND stats_plays.attempt_ms IS NOT NULL AND stats_plays.updated<=excluded.updated`,
		p.ID, p.UserID, int64(p.Key), p.Username, p.TitleName, p.Client.Platform, device,
		start.Unix(), r.at.Unix(), r.at.Unix(), problem, store.BoolInt(failed), store.BoolInt(p.Client.Remote), nullIP(p.Client.ClientIP), *p.Experience.AttemptMS, encodeAttemptOutcome(p.AttemptOutcome, problem, false, true), p.Client.Protocol)
	return err
}

const (
	stalledPictureCode   = "picture_stalled_at_start"
	stalledPictureReason = "The picture never moved past the start"
)

type cancellationRecovery struct {
	id   string
	done atomic.Bool
}

func canceledBeforeDelivery(p core.PlaySession, problem string) bool {
	if p.MediaDelivered() || p.InputFailure != "" || sessionStartedPlayback(p) {
		return false
	}
	outcome := p.AttemptOutcome
	if outcome.Code != "" {
		return outcome.Code == "canceled"
	}
	if reason := startFailureReason(p, problem); reason != "" {
		return reason == core.AppStoppedWaiting
	}
	return outcome.State == core.AttemptCanceled
}

func (s *Service) recordCancellation(ctx context.Context, p core.PlaySession, at time.Time) error {
	if strings.HasPrefix(p.ClientID, "channel-input/") || strings.HasPrefix(p.Client.ClientID, "channel-input/") {
		return nil
	}
	at = cmp.Or(at, s.opts.Now().UTC())
	p.StartedAt = cmp.Or(requestedAt(p), p.StartedAt, at)
	p.AttemptOutcome = core.AttemptOutcome{State: core.AttemptCanceled, Stage: "playback", Code: "canceled"}
	elapsed := max(0, at.Sub(p.StartedAt).Milliseconds())
	p.Experience = &core.PlayExperience{AttemptMS: &elapsed, StartFailure: core.AppStoppedWaiting}
	return s.recordRefusal(ctx, p, at, core.AppStoppedWaiting)
}

// Guide cancellations are retained as diagnostics using the session ID.
// They are neither refused plays nor failed-start observations.
func (s *Service) recordPreviewCancellation(ctx context.Context, p core.PlaySession) error {
	at := s.opts.Now().UTC()
	p.StartedAt = cmp.Or(p.StartedAt, at)
	elapsed := max(0, at.Sub(p.StartedAt).Milliseconds())
	p.Experience = &core.PlayExperience{AttemptMS: &elapsed}
	return s.writePlayRecord(ctx, attemptSnapshot(p, at, ""))
}

// Insert a hidden marker even if the cancellation's queued write has not
// arrived yet. The shared primary key orders concurrent writes to that row.
func markCancellationRecovered(ctx context.Context, tx *sql.Tx, r playSnapshot) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO stats_plays(id,user_id,rating_key,username,title,platform,device,decision,started,updated,ended,recovered_cancel)
		VALUES(?,?,?,'','','','','',?,?,?,1)
		ON CONFLICT(id) DO UPDATE SET recovered_cancel=1,attempt_ms=NULL,error='',start_failed=0,attempt_outcome=''`,
		r.recoverCancel.id, r.p.UserID, int64(r.p.Key), r.at.Unix(), r.at.Unix(), r.at.Unix())
	return err
}

func encodeAttemptOutcome(o core.AttemptOutcome, problem string, played, ended bool) string {
	if o.IsZero() {
		switch {
		case problem == core.AppStoppedWaiting:
			o = core.AttemptOutcome{State: core.AttemptCanceled, Stage: "playback", Code: "canceled"}
		case problem != "":
			o = core.AttemptOutcome{State: core.AttemptFailed, Stage: "playback", Detail: problem}
		case played:
			o = core.AttemptOutcome{State: core.AttemptSucceeded, Stage: "playback"}
		case ended:
			o = core.AttemptOutcome{State: core.AttemptFailed, Stage: "playback", Code: "left_before_picture"}
		default:
			o = core.AttemptOutcome{State: core.AttemptPending, Stage: "playback"}
		}
	}
	raw, _ := json.Marshal(o)
	return string(raw)
}

func decodeAttemptOutcome(raw string) core.AttemptOutcome {
	var outcome core.AttemptOutcome
	if raw != "" {
		_ = json.Unmarshal([]byte(raw), &outcome)
	}
	return outcome
}
