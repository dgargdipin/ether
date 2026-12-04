package stats

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/playback"
	"github.com/braedonsaunders/ether/internal/store"
)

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

func (s *Service) writeAttempt(ctx context.Context, p *core.PlaySession, problem string, refused bool) error {
	now := s.opts.Now().UTC()
	attempt := *p
	attempt.ID = attemptRowID(p, now)
	if refused {
		// Capacity refusals are visible in Activity and get their own
		// bounded slots so diagnostic-only retries cannot overwrite them.
		attempt.ID = refusalRowPrefix + attempt.ID
		s.ObserveTimeline(playback.TimelineEvent{
			SessionID: attempt.ID, At: p.LastActive,
			Kind: "error", Level: "error", Message: "Refused: " + problem, Failing: true,
		})
	}
	return s.writePlayRecord(ctx, playRecord{p: attempt, at: now, ended: true, problem: problem})
}

func (s *Service) recordAttempt(ctx context.Context, r playRecord, start time.Time, device, problem string) error {
	if start.Unix() < s.opts.Now().Add(-attemptRetention).Unix() {
		return nil
	}
	p := &r.p
	problem = cmp.Or(problem, clampTimelineText(p.Experience.StartFailure))
	_, err := s.db.ExecContext(ctx, `INSERT INTO stats_plays
		(id,user_id,rating_key,username,title,platform,device,decision,started,updated,ended,error,start_failed,remote,client_ip,attempt_ms)
		VALUES(?,?,?,?,?,?,?,'',?,?,?,?,1,?,?,?)
		ON CONFLICT(id) DO UPDATE SET rating_key=excluded.rating_key,username=excluded.username,title=excluded.title,
		platform=excluded.platform,device=excluded.device,started=excluded.started,updated=excluded.updated,
		ended=excluded.ended,error=excluded.error,remote=excluded.remote,client_ip=excluded.client_ip,attempt_ms=excluded.attempt_ms
		WHERE stats_plays.updated<=excluded.updated`,
		p.ID, p.UserID, int64(p.Key), p.Username, p.TitleName, p.Client.Platform, device,
		start.Unix(), r.at.Unix(), r.at.Unix(), problem, store.BoolInt(p.Client.Remote), nullIP(p.Client.ClientIP), *p.Experience.AttemptMS)
	return err
}
