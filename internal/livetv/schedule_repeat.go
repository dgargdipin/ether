package livetv

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A repeat period starts on a channel-local calendar date. It is long enough
// that its first repeat window cannot be affected by the following period.
// This lets us reserve the first airings of the next period without replaying
// the channel's history or dropping cooldowns where periods meet.
type repeatPeriod struct {
	anchor time.Time
	days   int
	gap    time.Duration
}

func channelRepeatPeriod(c Channel, loc *time.Location) repeatPeriod {
	programmeGap := programmeRepeatGap(c)
	period := repeatPeriod{anchor: civilDay(c.Epoch, loc), gap: programmeGap}
	hasReel := false
	addLook := func(look *ChannelLook, reel *ReelSnapshot) {
		if look == nil || c.clipDuration == nil {
			return
		}
		if reel != nil && len(reel.Clips) > 0 {
			hasReel = true
			period.gap = max(period.gap, reel.Repeat)
		}
		if pattern := look.BreakPattern; pattern != nil && reel != nil && len(reel.Clips) > 0 {
			period.gap = max(period.gap, time.Duration(pattern.NoRepeatMinutes)*time.Minute, 30*time.Minute)
		} else if look.BreakEvery > 0 {
			period.gap = max(period.gap, time.Duration(look.BreakEvery)*time.Minute)
		}
	}
	addLook(c.Look, c.reel)
	for _, b := range c.Blocks {
		if b.Breaks != nil {
			addLook(b.Breaks, c.programmingReels[b.Breaks.ReelID])
		}
	}
	for _, pin := range c.Pins {
		if pin.Breaks != nil {
			addLook(pin.Breaks, c.programmingReels[pin.Breaks.ReelID])
		}
	}
	if programmeGap == 0 && hasReel && c.reel != nil && c.reel.Anchor.Unix() > 0 {
		period.anchor = civilDay(c.reel.Anchor, loc)
	}
	if period.gap > 0 || hasReel {
		// Leave room for changes in the UTC offset and for full-day rendering.
		// A multiple of the configured repeat days keeps simple loops in phase.
		gapDays := int((period.gap + 24*time.Hour - 1) / (24 * time.Hour))
		days := max(7, 2*gapDays+3)
		repeatDays := max(1, int(programmeGap/(24*time.Hour)))
		period.days = ((days + repeatDays - 1) / repeatDays) * repeatDays
	}
	return period
}

func civilDay(at time.Time, loc *time.Location) time.Time {
	y, m, d := at.In(loc).Date()
	return time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
}

func (p repeatPeriod) start(day time.Time) time.Time {
	days := (day.Unix() - p.anchor.Unix()) / 86400
	offset := (days%int64(p.days) + int64(p.days)) % int64(p.days)
	return day.AddDate(0, 0, -int(offset))
}

type repeatLimits[K comparable] struct {
	before  map[K]time.Time
	reserve map[K]time.Time
	seam    time.Time
}

func (l repeatLimits[K]) allows(key K, at time.Time) bool {
	deadline, reserved := l.before[key]
	return !reserved || !at.After(deadline)
}

func (l repeatLimits[K]) record(key K, at time.Time, gap time.Duration) {
	if l.reserve == nil || gap <= 0 {
		return
	}
	deadline := at.Add(-gap)
	if !deadline.Before(l.seam) {
		return
	}
	if previous, ok := l.reserve[key]; !ok || deadline.Before(previous) {
		l.reserve[key] = deadline
	}
}

type programmeHistory struct {
	last   map[core.RatingKey]time.Time
	limits repeatLimits[core.RatingKey]
}

func (h programmeHistory) eligible(key core.RatingKey, at time.Time, gap time.Duration) bool {
	last, played := h.last[key]
	return h.limits.allows(key, at) && (gap <= 0 || !played || !last.Add(gap).After(at))
}

func (h programmeHistory) ready(key core.RatingKey, at time.Time, gap time.Duration) time.Time {
	ready := h.last[key].Add(gap)
	if gap > 0 && ready.After(at) && h.limits.allows(key, ready) {
		return ready
	}
	return time.Time{}
}

func scheduleCalendar(c Channel, from, until time.Time, loc *time.Location) []Programme {
	period := channelRepeatPeriod(c, loc)
	first := civilDay(from, loc)
	anchor := stripAnchor(c, loc, period)
	if anchor.IsZero() {
		return scheduleRepeatCalendar(c, from, until, loc, period)
	}
	start := broadcastDay(anchor, loc)
	if !until.After(start) {
		return scheduleRepeatCalendar(c, from, until, loc, period)
	}
	var out []Programme
	if first.Before(anchor) {
		before := c
		if c.momentHistory != nil {
			before.momentHistory = &momentHistory{last: map[string]time.Time{}}
		}
		out = scheduleRepeatCalendar(before, from, start, loc, period)
		first = anchor
	}

	checkpointDay := stripWeek(anchor, first)
	var checkpoint stripCheckpoint
	if c.stripPlan != nil {
		checkpoint = c.stripPlan.weeks[checkpointDay.Unix()]
	}
	if checkpointDay.After(anchor) && checkpoint.Positions == nil {
		// Raw callers can render newly anchored channels. Older windows must
		// arrive with a checkpoint so a cold read never replays channel history.
		if first.After(anchor.AddDate(0, 0, stripCheckpointDays)) {
			return out
		}
		checkpointDay = anchor
	}
	history, positions := checkpoint.resume(&c)
	return scheduleDays(out, c, checkpointDay, from, until, loc, history, positions)
}

func scheduleRepeatCalendar(c Channel, from, until time.Time, loc *time.Location, period repeatPeriod) []Programme {
	first := civilDay(from, loc)
	if period.days == 0 {
		return scheduleDays(nil, c, first, from, until, loc, programmeHistory{last: map[core.RatingKey]time.Time{}}, make(stripPositions))
	}
	var out []Programme
	for day := period.start(first); len(out) < 20000; {
		next := day.AddDate(0, 0, period.days)
		seam := broadcastDay(next, loc)
		recent := programmeHistory{last: map[core.RatingKey]time.Time{}}
		if c.momentHistory != nil {
			c.momentHistory = &momentHistory{last: map[string]time.Time{}}
		}

		// Render the next period's head only if the requested span reaches
		// the overlap. Its earliest airtimes constrain this period's tail.
		end := until
		if seam.Before(end) {
			end = seam
		}
		lastDayEnd := broadcastDay(civilDay(end.Add(-time.Nanosecond), loc).AddDate(0, 0, 1), loc)
		if period.gap > 0 && lastDayEnd.After(seam.Add(-period.gap)) {
			items := map[core.RatingKey]time.Time{}
			moments := map[string]time.Time{}
			preview := c
			if c.momentHistory != nil {
				preview.momentHistory = &momentHistory{last: map[string]time.Time{}, limits: repeatLimits[string]{reserve: moments, seam: seam}}
				c.momentHistory.limits.before = moments
			}
			history := programmeHistory{last: map[core.RatingKey]time.Time{}, limits: repeatLimits[core.RatingKey]{reserve: items, seam: seam}}
			scheduleDays(nil, preview, next, seam.Add(period.gap), seam.Add(period.gap), loc, history, make(stripPositions))
			recent.limits.before = items
		}

		out = scheduleDays(out, c, day, from, end, loc, recent, make(stripPositions))
		if !seam.Before(until) {
			break
		}
		day = next
	}
	return out
}

// A civil date is kept in UTC as a calendar label, so advancing one day
// cannot get stuck on a skipped local midnight.
func broadcastDay(date time.Time, loc *time.Location) time.Time {
	y, m, d := date.Date()
	day := time.Date(y, m, d, 0, 0, 0, 0, loc)
	if civilDay(day, loc).Before(date) {
		_, end := day.ZoneBounds()
		if end.After(day) {
			return end.In(loc)
		}
	}
	return day
}
