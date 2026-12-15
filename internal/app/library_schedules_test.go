package app

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/libraries"
)

func TestLibrarySchedulesArmsOnlyNextBoundary(t *testing.T) {
	now := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	var delay time.Duration
	var fire func()
	stops := 0
	s := &librarySchedules{
		now:  func() time.Time { return now },
		libs: &libraries.Service{},
		afterFunc: func(d time.Duration, f func()) func() {
			delay, fire = d, f
			return func() { stops++ }
		},
	}
	s.rearm(now, true, false)
	if fire != nil {
		t.Fatal("armed a timer with no schedules")
	}
	s.schedules = map[scheduledLibrary]libraryScheduleEntry{
		{"plugin", "first"}:  {spec: &core.Schedule{Dates: []core.DateRange{{From: "2027-01-01", To: "2027-01-01"}}}},
		{"plugin", "second"}: {spec: &core.Schedule{Dates: []core.DateRange{{From: "2027-04-01", To: "2027-04-01"}}}},
	}
	s.rearm(now, true, false)
	if delay != 24*24*time.Hour || s.libs.Generation() != 0 {
		t.Fatalf("initial delay %v, generation %d", delay, s.libs.Generation())
	}
	now = now.Add(delay)
	fire()
	if delay != 24*time.Hour || s.libs.Generation() != 1 {
		t.Fatalf("after opening, delay %v, generation %d", delay, s.libs.Generation())
	}
	now = now.Add(delay)
	fire()
	if delay != 89*24*time.Hour || s.libs.Generation() != 2 {
		t.Fatalf("after closing, delay %v, generation %d", delay, s.libs.Generation())
	}
	s.close()
	fire()
	if s.libs.Generation() != 2 || stops != 3 {
		t.Fatalf("after shutdown, generation %d, stopped timers %d", s.libs.Generation(), stops)
	}
}
