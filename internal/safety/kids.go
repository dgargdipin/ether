package safety

import (
	"slices"
	"strings"

	"github.com/braedonsaunders/ether/internal/contentrating"
	"github.com/braedonsaunders/ether/internal/core"
)

// Kids account defaults by age group. The groups are KidsPreset's age
// bands: "preschool" (ages 2 to 5), "family" (6 to 12, the default) and
// "teens" (13 to 17). The Kids account switch fills these into a viewer's
// settings, only where the owner set nothing, so setup is one click and
// every value stays the owner's to change.

// KidsAgeGroups are the age groups, youngest first.
var KidsAgeGroups = []string{"preschool", "family", "teens"}

// DefaultKidsAge is the age group the switch uses when none is chosen.
const DefaultKidsAge = "family"

// Default texts the switch fills in.
const (
	KidsWarningText     = "Time's up in {minutes} min"
	KidsBedtimeStopText = "BEDTIME"
	KidsWatchStopText   = "Screen time is over for today"
	kidsWakeTime        = "06:00"
)

// KidsDefaults are one age group's starting settings.
type KidsDefaults struct {
	// Rating is the rating limit's canonical key (G, PG or PG-13).
	Rating              string
	SchoolDayMinutes    int
	WeekendMinutes      int
	Bedtime             string // school nights
	WeekendBedtime      string // weekend nights (see core.WeekendNightOf)
	EpisodesInARow      int
	Warnings            []LimitWarning
	PausedStopMinutes   int
	ContentGuideMax     map[string]string
	ContentGuideUnknown string
}

// NormalizeKidsAge returns age when it is an age group, else the default.
func NormalizeKidsAge(age string) string {
	age = strings.TrimSpace(age)
	if slices.Contains(KidsAgeGroups, age) {
		return age
	}
	return DefaultKidsAge
}

func kidsWarnings(minutes ...int) []LimitWarning {
	out := make([]LimitWarning, 0, len(minutes))
	for _, m := range minutes {
		out = append(out, LimitWarning{Minutes: m, Text: KidsWarningText})
	}
	return out
}

// KidsDefaultsFor is age's defaults. Limits follow common pediatric
// guidance: about an hour a day for ages 2 to 5, consistent limits and no
// screens close to bedtime for older children.
func KidsDefaultsFor(age string) KidsDefaults {
	switch NormalizeKidsAge(age) {
	case "preschool":
		return KidsDefaults{Rating: contentrating.AllAges.Key(), SchoolDayMinutes: 60, WeekendMinutes: 90, Bedtime: "19:30", WeekendBedtime: "20:00", EpisodesInARow: 2, Warnings: kidsWarnings(10, 5, 1), PausedStopMinutes: 15, ContentGuideMax: guideLimitsForAge("preschool"), ContentGuideUnknown: GuideUnknownBlock}
	case "teens":
		return KidsDefaults{Rating: contentrating.Teen.Key(), SchoolDayMinutes: 180, WeekendMinutes: 240, Bedtime: "22:00", WeekendBedtime: "23:00", EpisodesInARow: 4, Warnings: kidsWarnings(5, 1), PausedStopMinutes: 30, ContentGuideMax: guideLimitsForAge("teens"), ContentGuideUnknown: GuideUnknownBlock}
	}
	return KidsDefaults{Rating: contentrating.Parental.Key(), SchoolDayMinutes: 120, WeekendMinutes: 180, Bedtime: "20:30", WeekendBedtime: "21:30", EpisodesInARow: 3, Warnings: kidsWarnings(10, 5, 1), PausedStopMinutes: 15, ContentGuideMax: guideLimitsForAge("family"), ContentGuideUnknown: GuideUnknownBlock}
}

func fillGuideLimits(current, want, prev map[string]string, hasPrev bool) (map[string]string, bool) {
	out := cloneGuideLimits(current)
	if out == nil {
		out = map[string]string{}
	}
	changed := false
	for _, category := range GuideCategories {
		value, exists := out[category]
		previous, hadPrevious := prev[category]
		if next, ok := want[category]; ok && (!exists || (hasPrev && hadPrevious && value == previous)) && value != next {
			out[category] = next
			changed = true
		}
	}
	if len(out) == 0 {
		out = nil
	}
	return out, changed
}

// KidsRatingOK reports whether rating is a kids account's rating limit: set,
// and no higher than the oldest age group's (PG-13 and TV-14).
func KidsRatingOK(rating string) bool {
	if strings.TrimSpace(rating) == "" {
		return false
	}
	l := contentrating.LevelOf(rating)
	return l >= contentrating.AllAges && l <= contentrating.Teen
}

// KidsRating is the rating limit after the switch fills age's defaults in:
// age's rating when there is no usable limit, when the limit is looser than
// age's (a kids account never gets a looser limit than its age group), or
// when it is still at prev's default. A stricter limit the owner chose
// stays. prev is the age group filled in before, "" for none.
func KidsRating(current, prev, age string) string {
	want := KidsDefaultsFor(age).Rating
	level := contentrating.LevelOf(current)
	wantLevel := contentrating.LevelOf(want)
	switch {
	case strings.TrimSpace(current) == "" || level == contentrating.Unrated:
		return want
	case level > wantLevel:
		return want
	case prev != "" && level == contentrating.LevelOf(KidsDefaultsFor(prev).Rating):
		return want
	}
	return current
}

// fillInt fills *v from want when unset (0) or still at the previous
// group's default.
func fillInt(v *int, want, prevDefault int, hasPrev bool) bool {
	if *v == want {
		return false
	}
	if *v == 0 || (hasPrev && *v == prevDefault) {
		*v = want
		return true
	}
	return false
}

func fillClock(v *string, want, prevDefault string, hasPrev bool) bool {
	if *v == want {
		return false
	}
	if *v == "" || (hasPrev && *v == prevDefault) {
		*v = want
		return true
	}
	return false
}

// ApplyKidsDefaults fills age's defaults into p where the owner set nothing.
// When the age group changes (prev is the group filled in before), a value
// still at prev's default moves to age's; a value the owner changed stays.
// It records age in p.KidsAge and returns the changed settings' names. The
// rating limit lives on the user record: see KidsRating.
func ApplyKidsDefaults(p *Policy, prev, age string) []string {
	age = NormalizeKidsAge(age)
	hasPrev := prev != "" && prev != age
	if hasPrev {
		prev = NormalizeKidsAge(prev)
	}
	want, was := KidsDefaultsFor(age), KidsDefaultsFor(prev)
	var changes []string
	note := func(changed bool, name string) {
		if changed && !slices.Contains(changes, name) {
			changes = append(changes, name)
		}
	}
	note(fillInt(&p.DailyMinutesSchoolDay, want.SchoolDayMinutes, was.SchoolDayMinutes, hasPrev), "dailyLimit")
	note(fillInt(&p.DailyMinutesWeekend, want.WeekendMinutes, was.WeekendMinutes, hasPrev), "dailyLimit")
	note(fillInt(&p.EpisodesInARow, want.EpisodesInARow, was.EpisodesInARow, hasPrev), "episodesInARow")
	note(fillInt(&p.PausedStopMinutes, want.PausedStopMinutes, was.PausedStopMinutes, hasPrev), "pausedStop")
	if next, changed := fillGuideLimits(p.ContentGuideMax, want.ContentGuideMax, was.ContentGuideMax, hasPrev); changed {
		p.ContentGuideMax = next
		note(true, "contentGuide")
	}
	if p.ContentGuideUnknown == "" || (hasPrev && p.ContentGuideUnknown == was.ContentGuideUnknown) {
		if p.ContentGuideUnknown != want.ContentGuideUnknown {
			p.ContentGuideUnknown = want.ContentGuideUnknown
			note(true, "contentGuide")
		}
	}
	switch {
	case p.Bedtime == nil && len(p.AllowedHours) == 0:
		// Old hourly schedules are the owner's own allowed times.
		p.Bedtime = &core.Bedtime{Time: want.Bedtime, WeekendTime: want.WeekendBedtime, WakeTime: kidsWakeTime, Timezone: p.Timezone}
		p.StopAtBedtime = true
		note(true, "bedtime")
	case p.Bedtime != nil:
		b := cloneBedtime(p.Bedtime)
		changed := fillClock(&b.Time, want.Bedtime, was.Bedtime, hasPrev)
		// An owner's bedtime without a weekend time is the same every
		// night on purpose; it gets one only when its time was a default.
		if b.WeekendTime == "" {
			if changed {
				b.WeekendTime = want.WeekendBedtime
			}
		} else if fillClock(&b.WeekendTime, want.WeekendBedtime, was.WeekendBedtime, hasPrev) {
			changed = true
		}
		if changed {
			p.Bedtime = b
			note(true, "bedtime")
		}
	}
	if !p.LimitWarningsOff && (len(p.LimitWarnings) == 0 || (hasPrev && sameWarnings(p.LimitWarnings, was.Warnings))) && !sameWarnings(p.LimitWarnings, want.Warnings) {
		p.LimitWarnings = slices.Clone(want.Warnings)
		note(true, "warnings")
	}
	if p.BedtimeStopMessage == "" {
		p.BedtimeStopMessage = KidsBedtimeStopText
		note(true, "stopMessage")
	}
	if p.LimitStopMessage == "" {
		p.LimitStopMessage = KidsWatchStopText
		note(true, "stopMessage")
	}
	p.KidsAge = age
	return changes
}

// ClearKidsDefaults takes back what ApplyKidsDefaults filled in for age:
// every value still at age's default. Values the owner changed stay.
func ClearKidsDefaults(p *Policy, age string) []string {
	want := KidsDefaultsFor(age)
	var changes []string
	note := func(name string) {
		if !slices.Contains(changes, name) {
			changes = append(changes, name)
		}
	}
	if p.DailyMinutesSchoolDay == want.SchoolDayMinutes {
		p.DailyMinutesSchoolDay = 0
		note("dailyLimit")
	}
	if p.DailyMinutesWeekend == want.WeekendMinutes {
		p.DailyMinutesWeekend = 0
		note("dailyLimit")
	}
	if p.EpisodesInARow == want.EpisodesInARow {
		p.EpisodesInARow = 0
		note("episodesInARow")
	}
	if p.PausedStopMinutes == want.PausedStopMinutes {
		p.PausedStopMinutes = 0
		note("pausedStop")
	}
	for category, level := range want.ContentGuideMax {
		if p.ContentGuideMax[category] == level {
			delete(p.ContentGuideMax, category)
			note("contentGuide")
		}
	}
	if len(p.ContentGuideMax) == 0 {
		p.ContentGuideMax = nil
	}
	if p.ContentGuideUnknown == want.ContentGuideUnknown {
		p.ContentGuideUnknown = ""
		note("contentGuide")
	}
	if b := p.Bedtime; b != nil && b.Time == want.Bedtime && b.WeekendTime == want.WeekendBedtime && (b.WakeTime == "" || b.WakeTime == kidsWakeTime) && len(b.Days) == 0 {
		p.Bedtime = nil
		p.StopAtBedtime = false
		note("bedtime")
	}
	if sameWarnings(p.LimitWarnings, want.Warnings) {
		p.LimitWarnings = nil
		note("warnings")
	}
	if p.BedtimeStopMessage == KidsBedtimeStopText {
		p.BedtimeStopMessage = ""
		note("stopMessage")
	}
	if p.LimitStopMessage == KidsWatchStopText {
		p.LimitStopMessage = ""
		note("stopMessage")
	}
	p.KidsAge = ""
	return changes
}

func sameWarnings(a, b []LimitWarning) bool {
	a, b = normalizeLimitWarnings(a), normalizeLimitWarnings(b)
	return slices.Equal(a, b)
}
