package core

import (
	"testing"
	"time"
)

func TestScheduleNextTransition(t *testing.T) {
	toronto, err := time.LoadLocation("America/Toronto")
	if err != nil {
		t.Fatal(err)
	}
	one, two, three := 1, 2, 3
	for _, tc := range []struct {
		name      string
		spec      Schedule
		now, want string
	}{
		{"far future", Schedule{Dates: []DateRange{{From: "2050-04-01", To: "2050-04-01"}}}, "2026-12-08T00:00:00-05:00", "2050-04-01T00:00:00-04:00"},
		{"expired", Schedule{Dates: []DateRange{{To: "2026-12-01"}}}, "2026-12-08T00:00:00-05:00", ""},
		{"late Friday", Schedule{Days: []int{5}, Dayparts: []string{DaypartLate}}, "2026-12-11T23:00:00-05:00", "2026-12-12T05:00:00-05:00"},
		{"skipped hour", Schedule{FromHour: &two, ToHour: &three}, "2026-03-08T00:00:00-05:00", "2026-03-09T02:00:00-04:00"},
		{"repeated hour", Schedule{FromHour: &one, ToHour: &two}, "2026-11-01T01:30:00-04:00", "2026-11-01T02:00:00-05:00"},
		{"overlapping holidays", Schedule{Holidays: []string{HolidayChristmas, HolidayNewYear}}, "2026-12-25T00:00:00-05:00", "2027-01-02T00:00:00-05:00"},
		{"leap date", Schedule{Dates: []DateRange{{From: "02-29", To: "02-29", Yearly: true}}}, "2026-01-01T00:00:00-05:00", "2028-02-29T00:00:00-05:00"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parse := func(s string) time.Time {
				if s == "" {
					return time.Time{}
				}
				v, err := time.Parse(time.RFC3339, s)
				if err != nil {
					t.Fatal(err)
				}
				return v.In(toronto)
			}
			if got, want := tc.spec.NextTransition(parse(tc.now)), parse(tc.want); !got.Equal(want) {
				t.Fatalf("next boundary = %v, want %v", got, want)
			}
		})
	}
}
