package updater

import (
	"time"

	"github.com/braedonsaunders/ether/internal/config"
)

type maintenanceWindow struct {
	start, end int // local minutes past midnight
}

func maintenanceBounds(cfg config.Updates) maintenanceWindow {
	s, e := windowBounds(cfg)
	start, _ := parseClock(s)
	end, _ := parseClock(e)
	return maintenanceWindow{start, end}
}

func (w maintenanceWindow) contains(t time.Time) bool {
	minute := t.Hour()*60 + t.Minute()
	switch {
	case w.start == w.end:
		return true
	case w.start < w.end:
		return minute >= w.start && minute < w.end
	default:
		return minute >= w.start || minute < w.end
	}
}

// nextTransition walks actual instants. Within a fixed zone offset the next
// boundary is a wall-clock endpoint. At an offset change, membership may
// change immediately or the clock may skip an endpoint or cross it twice.
func (w maintenanceWindow) nextTransition(t time.Time) time.Time {
	if w.start == w.end {
		return time.Time{}
	}
	open := w.contains(t)
	for {
		endpoint := w.start
		if open {
			endpoint = w.end
		}
		minutes := endpoint - (t.Hour()*60 + t.Minute())
		if minutes <= 0 {
			minutes += 24 * 60
		}
		next := t.Add(time.Duration(minutes)*time.Minute -
			time.Duration(t.Second())*time.Second - time.Duration(t.Nanosecond()))
		if _, zoneEnd := t.ZoneBounds(); zoneEnd.After(t) && zoneEnd.Before(next) {
			next = zoneEnd
		}
		if w.contains(next) != open {
			return next
		}
		t = next
	}
}

// InMaintenanceWindow reports whether the shared maintenance window is open.
func InMaintenanceWindow(t time.Time, cfg config.Updates) bool {
	return maintenanceBounds(cfg).contains(t)
}

// NextMaintenanceOpening returns t if the window is open, or its next opening.
func NextMaintenanceOpening(t time.Time, cfg config.Updates) time.Time {
	w := maintenanceBounds(cfg)
	if w.contains(t) {
		return t
	}
	return w.nextTransition(t)
}

// MaintenanceWindowClose returns when the current window closes, or zero
// if the window is closed or always open.
func MaintenanceWindowClose(t time.Time, cfg config.Updates) time.Time {
	w := maintenanceBounds(cfg)
	if !w.contains(t) {
		return time.Time{}
	}
	return w.nextTransition(t)
}

// MaintenanceWindowEnds counts actual window closes in (from, now], capped
// at 100. An always-open window never closes.
func MaintenanceWindowEnds(from, now time.Time, cfg config.Updates) int {
	w := maintenanceBounds(cfg)
	if w.start == w.end || from.IsZero() || !now.After(from) {
		return 0
	}
	t := from.In(now.Location())
	count := 0
	for count < 100 {
		next := w.nextTransition(t)
		if next.After(now) {
			break
		}
		if w.contains(t) {
			count++
		}
		t = next
	}
	return count
}
