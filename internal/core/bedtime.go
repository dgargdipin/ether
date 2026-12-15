package core

import (
	"context"
	"time"
)

// Bedtime days name the day the sleep window starts (Sunday=0).
// An empty list means every day. Empty wakeTime defaults to 06:00;
// empty timezone uses the server's local timezone. WeekendTime, when set,
// is the bedtime on weekend nights (the nights before a weekend day, see
// WeekendNightOf); Time is every other night's.
type Bedtime struct {
	Time        string `json:"time"`
	WeekendTime string `json:"weekendTime,omitempty"`
	WakeTime    string `json:"wakeTime"`
	Timezone    string `json:"timezone"`
	Days        []int  `json:"days,omitempty"`
	// Weekend is the viewer's weekend (WeekendSatSun or WeekendFriSat). It
	// is not stored with the bedtime: the viewer's policy holds it, and it
	// is filled in when the bedtime is evaluated or sent to an app.
	Weekend string `json:"weekend,omitempty"`
}

// A viewer's weekend: Saturday and Sunday (the default, also used for an
// empty value), or Friday and Saturday, as in Egypt and much of the Middle
// East.
const (
	WeekendSatSun = "sat-sun"
	WeekendFriSat = "fri-sat"
)

// ValidWeekend reports whether weekend is "" or one of the weekends.
func ValidWeekend(weekend string) bool {
	return weekend == "" || weekend == WeekendSatSun || weekend == WeekendFriSat
}

// WeekendDay reports whether day is a weekend day for weekend.
func WeekendDay(day time.Weekday, weekend string) bool {
	if weekend == WeekendFriSat {
		return day == time.Friday || day == time.Saturday
	}
	return day == time.Saturday || day == time.Sunday
}

// WeekendNightOf reports whether a bedtime starting on day is a weekend
// night: the night before a weekend day. With Saturday and Sunday those are
// Friday and Saturday nights; with Friday and Saturday, Thursday and Friday
// nights.
func WeekendNightOf(day time.Weekday, weekend string) bool {
	return WeekendDay((day+1)%7, weekend)
}

// WeekendNight is WeekendNightOf for the default weekend, Saturday and
// Sunday: Friday and Saturday nights.
func WeekendNight(day time.Weekday) bool {
	return WeekendNightOf(day, WeekendSatSun)
}

type BedtimeState struct {
	Active        bool       `json:"active"`
	NextAllowedAt *time.Time `json:"nextAllowedAt,omitempty"`
	StartsAt      *time.Time `json:"startsAt,omitempty"`
}

// Time limits an ErrBedtime can name. Bedtime and allowed hours have no name
// of their own, so every older reader keeps treating them as bedtime.
const (
	TimeLimitBedtime     = ""
	TimeLimitDailyWatch  = "daily_watch_time"
	TimeLimitItemsInARow = "episodes_in_a_row"
)

// ErrBedtime is an admission refusal by one of a viewer's time limits:
// bedtime, allowed hours, the daily watch time or episodes in a row. Every
// frontend shows Error() to the viewer. It never interrupts an item by
// itself; the limit enforcer stops running streams separately.
type ErrBedtime struct {
	NextAllowedAt time.Time
	// Limit names the time limit that refused; empty is bedtime.
	Limit string
	// Message, when set, replaces the default text (it carries the local
	// time and the viewer's numbers).
	Message string
}

func (e *ErrBedtime) Error() string {
	if e.Message != "" {
		return e.Message
	}
	switch e.Limit {
	case TimeLimitDailyWatch:
		return "Today's watch time is used up. Playback is allowed again at " + e.NextAllowedAt.Format(time.RFC3339) + "."
	case TimeLimitItemsInARow:
		return "That is enough episodes in a row for now. Playback is allowed again at " + e.NextAllowedAt.Format(time.RFC3339) + "."
	}
	return "It is bedtime. Playback is allowed again at " + e.NextAllowedAt.Format(time.RFC3339) + "."
}
func (e *ErrBedtime) Unwrap() error { return ErrUnauthorized }

// Code is the stable reason code events and clients see: "bedtime" or the
// limit's name.
func (e *ErrBedtime) Code() string {
	if e.Limit != "" {
		return e.Limit
	}
	return "bedtime"
}

type admissionItemKey struct{}

// WithAdmissionItem records the title a playback admission is for, so a
// limit that counts items (episodes in a row) can tell the next item from
// the one already playing.
func WithAdmissionItem(ctx context.Context, key RatingKey) context.Context {
	if key == 0 {
		return ctx
	}
	return context.WithValue(ctx, admissionItemKey{}, key)
}

// AdmissionItem is the title WithAdmissionItem recorded, or 0.
func AdmissionItem(ctx context.Context) RatingKey {
	if ctx == nil {
		return 0
	}
	key, _ := ctx.Value(admissionItemKey{}).(RatingKey)
	return key
}
