package safety

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

// The limit enforcer: warnings before a time limit stops playback, and the
// stop itself. The app calls EnforceLimits for every viewer with a visible
// stream on a short server-clock tick; it delivers the returned messages
// to the streams and stops the ones marked Stop through the owner stop path.

// Default texts. Placeholders: {minutes} (minutes left, rounded up),
// {limit} (what stops playback) and {time} (local HH:MM of the stop, or of
// when playback is allowed again).
const (
	defaultBedtimeWarnStop   = "Bedtime in {minutes} min. Playback stops at {time}."
	defaultBedtimeWarnFinish = "Bedtime in {minutes} min. What is playing can finish; nothing new can start after {time}."
	defaultDailyWarn         = "{minutes} min of watch time left today."
	defaultLastItem          = "This is the last episode for now. Take a break after it."
	defaultBedtimeStop       = "It is bedtime. Playback is allowed again at {time}."
	defaultDailyStop         = "Today's watch time is used up. You can watch again tomorrow."
	defaultInARowStop        = "That is enough episodes in a row. Take a break and watch again after {time}."
	defaultPausedStop        = "Playback stopped after {minutes} min paused."
)

// LimitPaused is the limit code of the paused-stream stop.
const LimitPaused = "paused"

// stopRepeat is how often a stream that keeps playing after a limit stop is
// stopped again.
const stopRepeat = 2 * time.Minute

// LimitStream is one of a viewer's streams as the limit enforcer sees it.
type LimitStream struct {
	ID string
	// Key is the title playing; 0 for Live TV and other items that are
	// not episodes or movies.
	Key core.RatingKey
	// Playing is true while the stream plays (not paused or starting).
	Playing bool
	// PausedFor is how long the viewer has had the stream paused; 0 when
	// it is not paused.
	PausedFor time.Duration
}

// LimitAction is a message for one stream, and whether to stop it.
type LimitAction struct {
	StreamID string
	Message  string
	// Limit is the limit's code: "bedtime", "daily_watch_time",
	// "episodes_in_a_row" or "paused".
	Limit string
	Stop  bool
}

func limitLabel(limit string) string {
	switch limit {
	case core.TimeLimitDailyWatch:
		return "today's watch time"
	case core.TimeLimitItemsInARow:
		return "episodes in a row"
	case LimitPaused:
		return "paused playback"
	}
	return "bedtime"
}

// renderLimitText fills a warning or stop text's placeholders.
func renderLimitText(text string, minutes int, limit string, at time.Time, loc *time.Location) string {
	clock := ""
	if !at.IsZero() {
		clock = at.In(loc).Format("15:04")
	}
	return strings.NewReplacer("{minutes}", strconv.Itoa(minutes), "{limit}", limitLabel(limit), "{time}", clock).Replace(text)
}

// minutesLeft rounds a positive duration up to whole minutes.
func minutesLeft(d time.Duration) int {
	m := int((d + time.Minute - 1) / time.Minute)
	return max(1, m)
}

// claimNotice records that notice was sent to stream and reports whether
// this call is the first to do so. A storage error does not claim: the
// message waits for the next tick rather than risk repeating.
func (s *Service) claimNotice(ctx context.Context, stream, notice string, now time.Time) bool {
	if s == nil || s.db == nil || stream == "" {
		return false
	}
	res, err := s.db.ExecContext(ctx, `INSERT INTO safety_limit_notices(session_id, notice, sent_at) VALUES(?,?,?) ON CONFLICT(session_id, notice) DO NOTHING`, stream, notice, now.Unix())
	if err != nil {
		return false
	}
	n, err := res.RowsAffected()
	return err == nil && n == 1
}

// PruneLimitNotices forgets notices sent before before. With none, the idle
// case, it takes no writer turn.
func (s *Service) PruneLimitNotices(ctx context.Context, before time.Time) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := store.ExecIfAny(ctx, s.db, `SELECT 1 FROM safety_limit_notices WHERE sent_at<?`, []any{before.Unix()},
		`DELETE FROM safety_limit_notices WHERE sent_at<?`, before.Unix())
	return err
}

// warnFor picks the latest warning whose time has come for a stop left
// away, so a stream that starts with seven minutes left still gets the
// ten-minute warning once, then the five-minute one.
func warnFor(warnings []LimitWarning, left time.Duration) (LimitWarning, bool) {
	var hit LimitWarning
	found := false
	for _, w := range warnings {
		if left <= time.Duration(w.Minutes)*time.Minute {
			hit, found = w, true
		}
	}
	return hit, found
}

// EnforceLimits records u's playback since from (the previous tick) and
// returns the messages and stops due now for streams. Streams are u's
// visible streams; at least one Playing stream counts watch time.
func (s *Service) EnforceLimits(ctx context.Context, u *core.User, p Policy, streams []LimitStream, from, now time.Time) ([]LimitAction, error) {
	if s == nil || u == nil || u.IsOwner || !p.KidProfile || len(streams) == 0 {
		return nil, nil
	}
	var playing []core.RatingKey
	anyPlaying := false
	for _, st := range streams {
		if st.Playing {
			anyPlaying = true
			if st.Key != 0 {
				playing = append(playing, st.Key)
			}
		}
	}
	if p.HasWatchLimits() && anyPlaying && from.Before(now) {
		if err := s.RecordWatch(ctx, u.ID, p, from, now, playing); err != nil {
			return nil, err
		}
	}
	var status WatchStatus
	if p.HasWatchLimits() {
		var err error
		status, err = s.WatchStatus(ctx, u.ID, p, now)
		if err != nil {
			return nil, err
		}
	}
	loc := PolicyLocation(p)
	stopText := func(custom, def string) string {
		if custom != "" {
			return custom
		}
		return def
	}
	var out []LimitAction
	stopped := map[string]bool{}
	stop := func(st LimitStream, limit, text string, at time.Time) {
		if stopped[st.ID] {
			return
		}
		stopped[st.ID] = true
		bucket := strconv.FormatInt(now.Unix()/int64(stopRepeat/time.Second), 10)
		if !s.claimNotice(ctx, st.ID, "stop:"+limit+":"+bucket, now) {
			return
		}
		out = append(out, LimitAction{StreamID: st.ID, Limit: limit, Stop: true, Message: renderLimitText(text, 0, limit, at, loc)})
	}
	warn := func(st LimitStream, limit, notice, text string, left time.Duration, at time.Time) {
		if stopped[st.ID] || !s.claimNotice(ctx, st.ID, notice, now) {
			return
		}
		out = append(out, LimitAction{StreamID: st.ID, Limit: limit, Message: renderLimitText(text, minutesLeft(left), limit, at, loc)})
	}

	clock := PlaybackTimeState(u, p, now)
	// Stops first: a stopped stream gets no warning.
	for _, st := range streams {
		switch {
		case clock.Active && p.StopAtBedtime:
			at := now
			if clock.NextAllowedAt != nil {
				at = *clock.NextAllowedAt
			}
			stop(st, "bedtime", stopText(p.BedtimeStopMessage, defaultBedtimeStop), at)
		case status.Exhausted:
			stop(st, core.TimeLimitDailyWatch, stopText(p.LimitStopMessage, defaultDailyStop), status.ResetsAt)
		case p.EpisodesInARow > 0 && st.Key != 0 && len(status.items) > p.EpisodesInARow && !slices.Contains(status.items[:p.EpisodesInARow], st.Key):
			stop(st, core.TimeLimitItemsInARow, defaultInARowStop, *status.BreakUntil)
		case p.PausedStopMinutes > 0 && !st.Playing && st.PausedFor >= time.Duration(p.PausedStopMinutes)*time.Minute:
			// The text counts the minutes paused, not minutes left.
			stopped[st.ID] = true
			bucket := strconv.FormatInt(now.Unix()/int64(stopRepeat/time.Second), 10)
			if s.claimNotice(ctx, st.ID, "stop:"+LimitPaused+":"+bucket, now) {
				out = append(out, LimitAction{StreamID: st.ID, Limit: LimitPaused, Stop: true, Message: renderLimitText(defaultPausedStop, p.PausedStopMinutes, LimitPaused, now, loc)})
			}
		}
	}
	warnings := p.warnings()
	for _, st := range streams {
		if stopped[st.ID] {
			continue
		}
		if !clock.Active && clock.StartsAt != nil {
			left := clock.StartsAt.Sub(now)
			if w, ok := warnFor(warnings, left); ok {
				text := w.Text
				if text == "" {
					text = defaultBedtimeWarnFinish
					if p.StopAtBedtime {
						text = defaultBedtimeWarnStop
					}
				}
				notice := "bedtime:" + strconv.FormatInt(clock.StartsAt.Unix(), 10) + ":" + strconv.Itoa(w.Minutes)
				warn(st, "bedtime", notice, text, left, *clock.StartsAt)
			}
		}
		if status.Limited && !status.Exhausted {
			left := time.Duration(status.LeftSeconds) * time.Second
			if w, ok := warnFor(warnings, left); ok {
				text := w.Text
				if text == "" {
					text = defaultDailyWarn
				}
				// A new bonus re-arms the warnings for the new budget.
				notice := "daily:" + status.Day + ":" + strconv.Itoa(status.LimitMinutes+status.BonusMinutes) + ":" + strconv.Itoa(w.Minutes)
				warn(st, core.TimeLimitDailyWatch, notice, text, left, now.Add(left))
			}
		}
		if p.EpisodesInARow > 0 && st.Key != 0 && len(status.items) == p.EpisodesInARow && status.items[p.EpisodesInARow-1] == st.Key && len(warnings) > 0 {
			notice := "last:" + strconv.FormatInt(status.sittingFrom.Unix(), 10) + ":" + strconv.FormatInt(int64(st.Key), 10)
			warn(st, core.TimeLimitItemsInARow, notice, defaultLastItem, time.Minute, time.Time{})
		}
	}
	return out, nil
}
