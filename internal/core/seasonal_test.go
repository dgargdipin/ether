package core

import (
	"testing"
	"time"
)

func TestSeasonalActive(t *testing.T) {
	cfg := SeasonalConfig{Holidays: []SeasonalHoliday{
		{ID: HolidayChristmas, Enabled: true, DaysBefore: 1, DaysAfter: 8},
		{ID: HolidayNewYear, Enabled: true, DaysAfter: 2},
	}}
	local := time.FixedZone("server", -5*60*60)
	for _, tt := range []struct{ date, want string }{
		{"2026-11-29", ""},
		{"2026-11-30", HolidayChristmas},
		{"2026-12-25", HolidayChristmas},
		{"2026-12-26", HolidayNewYear},
		{"2027-01-03", HolidayNewYear},
		{"2027-01-04", ""},
	} {
		at, err := time.ParseInLocation("2006-01-02", tt.date, local)
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.Active(at).ID; got != tt.want {
			t.Errorf("%s: active = %q, want %q", tt.date, got, tt.want)
		}
	}
	cfg.Holidays[1].DaysBefore = 26
	if got := cfg.Active(time.Date(2026, 12, 25, 12, 0, 0, 0, local)).ID; got != HolidayChristmas {
		t.Errorf("equal starts: active = %q, want %q", got, HolidayChristmas)
	}
}
