package livetv

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

const stripCheckpointDays = 7

func init() {
	store.Register("livetv", 36, `CREATE TABLE livetv_strip_checkpoints (
		channel_id TEXT NOT NULL, recipe TEXT NOT NULL, day BIGINT NOT NULL, data TEXT NOT NULL,
		PRIMARY KEY(channel_id, recipe, day)
	);`)
}

// A checkpoint is the complete continuity state at local midnight. Repeats
// and interstitials can change which episodes fit, so their clocks must resume
// along with the per-source cursors.
type stripCheckpoint struct {
	Positions  map[string]int
	Last       map[core.RatingKey]time.Time
	Moments    map[string]time.Time
	NextMoment int
	LastBreak  time.Time
}

type stripPlan struct {
	recipe string
	weeks  map[int64]stripCheckpoint
}

func stripAnchor(c Channel, loc *time.Location, period repeatPeriod) time.Time {
	if c.Epoch.IsZero() {
		c.Epoch = time.Unix(0, 0).UTC()
		period = channelRepeatPeriod(c, loc)
	}
	anchor := firstRecurringStripDay(c, loc)
	if !anchor.IsZero() && period.days > 0 {
		anchor = period.start(anchor)
	}
	return anchor
}

func stripWeek(anchor, day time.Time) time.Time {
	days := max(0, (day.Unix()-anchor.Unix())/86400)
	return anchor.AddDate(0, 0, int(days/stripCheckpointDays*stripCheckpointDays))
}

func (c stripCheckpoint) resume(channel *Channel) (programmeHistory, stripPositions) {
	positions := make(stripPositions, len(c.Positions))
	for key, value := range c.Positions {
		positions[key] = &value
	}
	history := programmeHistory{last: make(map[core.RatingKey]time.Time, len(c.Last))}
	maps.Copy(history.last, c.Last)
	if channel.momentHistory != nil {
		channel.momentHistory = &momentHistory{last: make(map[string]time.Time, len(c.Moments)), next: c.NextMoment, lastBreak: c.LastBreak}
		maps.Copy(channel.momentHistory.last, c.Moments)
	}
	return history, positions
}

func captureStripCheckpoint(c Channel, history programmeHistory, positions stripPositions, cutoff time.Time) stripCheckpoint {
	checkpoint := stripCheckpoint{
		Positions: make(map[string]int, len(positions)),
		Last:      make(map[core.RatingKey]time.Time),
	}
	for key, value := range positions {
		checkpoint.Positions[key] = *value
	}
	for key, at := range history.last {
		if at.After(cutoff) {
			checkpoint.Last[key] = at
		} else {
			delete(history.last, key)
		}
	}
	if h := c.momentHistory; h != nil {
		checkpoint.Moments = make(map[string]time.Time)
		checkpoint.NextMoment, checkpoint.LastBreak = h.next, h.lastBreak
		for key, at := range h.last {
			if at.After(cutoff) {
				checkpoint.Moments[key] = at
			} else {
				delete(h.last, key)
			}
		}
	}
	return checkpoint
}

// The fingerprint makes a checkpoint from changed programming ineligible
// immediately, including on another node. Raw and graphics playout may
// consume different episodes and keep independent checkpoints.
func (s *Service) stripRecipe(c Channel) string {
	if c.clipDuration != nil {
		return "v1:graphics:" + s.snapshotFingerprintAt(c, 0)
	}
	return "v1:raw:" + snapshotInputFingerprint(c, 0)
}

func (s *Service) loadStripPlan(ctx context.Context, c Channel, recipe string, anchor, from, until time.Time) (*stripPlan, error) {
	plan := &stripPlan{recipe: recipe, weeks: make(map[int64]stripCheckpoint)}
	if from.Equal(anchor) && until.Equal(anchor) {
		return plan, nil
	}
	rows, err := s.o.DB.QueryContext(ctx, `SELECT day,data FROM livetv_strip_checkpoints
		WHERE channel_id=? AND recipe=? AND day BETWEEN ? AND ?`, c.ID, recipe, from.Unix(), until.Unix())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var day int64
		var data []byte
		if err := rows.Scan(&day, &data); err != nil {
			return nil, err
		}
		var checkpoint stripCheckpoint
		if err := json.Unmarshal(data, &checkpoint); err != nil {
			return nil, err
		}
		plan.weeks[day] = checkpoint
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for day := from; !day.After(until); day = day.AddDate(0, 0, stripCheckpointDays) {
		if !day.Equal(anchor) && plan.weeks[day.Unix()].Positions == nil {
			return nil, errVirtualGuidePreparing
		}
	}
	return plan, nil
}

// Only an admitted publication or preview worker advances old history. It
// commits each completed week, so cancellation and restarts retain progress.
func (s *Service) advanceStripCheckpoints(ctx context.Context, c Channel, recipe string, anchor, target time.Time) error {
	day := anchor
	var checkpoint stripCheckpoint
	var data []byte
	var label int64
	err := s.o.DB.QueryRowContext(ctx, `SELECT day,data FROM livetv_strip_checkpoints
		WHERE channel_id=? AND recipe=? AND day<=? ORDER BY day DESC LIMIT 1`, c.ID, recipe, target.Unix()).Scan(&label, &data)
	if err == nil {
		day = time.Unix(label, 0).UTC()
		if err := json.Unmarshal(data, &checkpoint); err != nil {
			return err
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if c.Epoch.IsZero() {
		c.Epoch = time.Unix(0, 0).UTC()
	}
	if c.clipDuration == nil {
		c.Look = nil
	}
	c.momentHistory = &momentHistory{}
	history, positions := checkpoint.resume(&c)
	loc := zoneOf(c.Timezone)
	gap := channelRepeatPeriod(c, loc).gap
	for day.Before(target) {
		next := day.AddDate(0, 0, stripCheckpointDays)
		end := broadcastDay(next, loc)
		for ; day.Before(next); day = day.AddDate(0, 0, 1) {
			if err := ctx.Err(); err != nil {
				return err
			}
			dayEnd := broadcastDay(day.AddDate(0, 0, 1), loc)
			scheduleDays(nil, c, day, dayEnd, dayEnd, loc, history, positions)
		}
		checkpoint := captureStripCheckpoint(c, history, positions, end.Add(-gap))
		raw, err := json.Marshal(checkpoint)
		if err != nil {
			return err
		}
		_, err = s.o.DB.ExecContext(ctx, `INSERT INTO livetv_strip_checkpoints(channel_id,recipe,day,data)
			VALUES(?,?,?,?) ON CONFLICT(channel_id,recipe,day) DO NOTHING`, c.ID, recipe, next.Unix(), string(raw))
		if err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) channelStripPlan(ctx context.Context, c Channel, from, until time.Time, publishing bool) (Channel, error) {
	if c.Kind != "virtual" || !until.After(from) {
		return c, nil
	}
	loc := zoneOf(c.Timezone)
	anchor := stripAnchor(c, loc, channelRepeatPeriod(c, loc))
	if anchor.IsZero() || !until.After(broadcastDay(anchor, loc)) {
		return c, nil
	}
	first := stripWeek(anchor, civilDay(from, loc))
	last := first
	if publishing || (len(c.Clock) > 0 && c.clipDuration != nil) {
		last = stripWeek(anchor, civilDay(until.Add(-time.Nanosecond), loc))
	}
	recipe := s.stripRecipe(c)
	plan, err := s.loadStripPlan(ctx, c, recipe, anchor, first, last)
	if errors.Is(err, errVirtualGuidePreparing) {
		if publishing {
			err = s.advanceStripCheckpoints(ctx, c, recipe, anchor, last)
		} else {
			err = s.waitForStripPreview(ctx, c, recipe, anchor, last)
		}
		if err == nil {
			plan, err = s.loadStripPlan(ctx, c, recipe, anchor, first, last)
		}
	}
	c.stripPlan = plan
	return c, err
}

// The owner can ask for a window outside published guide ranges. Share cold
// work with identical previews, use the normal prep concurrency limit, and
// bound the caller's wait independently of the amount of history to prepare.
func (s *Service) waitForStripPreview(ctx context.Context, c Channel, recipe string, anchor, target time.Time) error {
	key := "\x00strip:" + c.ID + ":" + recipe
	lifetime := s.serviceContext()
	if lifetime == nil || lifetime.Err() != nil {
		return errVirtualGuidePreparing
	}
	s.virtualGuide.prepOnce.Do(func() { s.virtualGuide.prepSem = make(chan struct{}, 2) })
	s.virtualGuide.mu.Lock()
	flight := s.virtualGuide.inflight[key]
	if flight == nil {
		select {
		case s.virtualGuide.prepSem <- struct{}{}:
		default:
			s.virtualGuide.mu.Unlock()
			return errVirtualGuidePreparing
		}
		if s.virtualGuide.inflight == nil {
			s.virtualGuide.inflight = make(map[string]*virtualGuideFlight)
		}
		flight = &virtualGuideFlight{done: make(chan struct{})}
		s.virtualGuide.inflight[key] = flight
		go func() {
			work, cancel := context.WithTimeout(lifetime, virtualGuideRefreshLimit)
			defer cancel()
			flight.err = s.advanceStripCheckpoints(work, c, recipe, anchor, target)
			s.virtualGuide.mu.Lock()
			<-s.virtualGuide.prepSem
			delete(s.virtualGuide.inflight, key)
			close(flight.done)
			s.virtualGuide.mu.Unlock()
		}()
	}
	s.virtualGuide.mu.Unlock()
	timer := s.newTimer(virtualGuideColdWait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return errVirtualGuidePreparing
	case <-flight.done:
		if flight.err != nil {
			return errVirtualGuidePreparing
		}
		return nil
	}
}

func (s *Service) scheduleWithStrips(ctx context.Context, c Channel, from, until time.Time) ([]Programme, error) {
	c, err := s.channelStripPlan(ctx, c, from, until, false)
	if err != nil {
		return nil, err
	}
	return Schedule(c, from, until), nil
}
