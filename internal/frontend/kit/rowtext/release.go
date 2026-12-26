package rowtext

import (
	"strings"
	"time"
)

func Phrase(source, locale string) string {
	return Template(source).Render(locale, source)
}

var weekdays = [...]string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}

func RelativeReleaseDate(date, now time.Time, locale string) string {
	year, month, day := now.Date()
	today := time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
	y, m, d := date.Date()
	releaseDay := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	if !releaseDay.Before(today) && !releaseDay.After(today.AddDate(0, 0, 7)) {
		return Phrase(weekdays[releaseDay.Weekday()], locale)
	}
	if locale == "en" {
		return date.Format("Jan 2")
	}
	if strings.HasPrefix(locale, "zh") || locale == "ja" || locale == "ko" {
		return date.Format("01/02")
	}
	return date.Format("02/01")
}

func ReleaseDateLabel(date, now time.Time, lang string) string {
	locale := Locale(lang)
	return Template("Releases {date}", "date", RelativeReleaseDate(date, now, locale)).
		Render(locale, "Releases "+RelativeReleaseDate(date, now, "en"))
}
