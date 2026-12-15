package app

import (
	"encoding/binary"
	"fmt"
	"time"

	"golang.org/x/sys/windows"
)

// Windows exposes the selected zone and its recurring rules through the
// system API. Reload those rules only when the selected zone changes.
func newHostZoneChecker() func() (*time.Location, bool) {
	var previous windows.Timezoneinformation
	var location *time.Location
	return func() (*time.Location, bool) {
		var zone windows.Timezoneinformation
		if _, err := windows.GetTimeZoneInformation(&zone); err != nil {
			return location, false
		}
		if location != nil && previous == zone {
			return location, false
		}
		previous = zone
		location = windowsScheduleLocation(zone)
		return location, true
	}
}

func windowsScheduleLocation(zone windows.Timezoneinformation) *time.Location {
	name := windows.UTF16ToString(zone.StandardName[:])
	if zone.StandardDate.Month == 0 || zone.DaylightDate.Month == 0 {
		return time.FixedZone(name, -int(zone.Bias)*60)
	}
	standard := zone.Bias + zone.StandardBias
	daylight := zone.Bias + zone.DaylightBias
	offset := func(minutes int32) string {
		sign := "+"
		if minutes < 0 {
			sign, minutes = "-", -minutes
		}
		return fmt.Sprintf("%s%d:%02d", sign, minutes/60, minutes%60)
	}
	rule := func(d windows.Systemtime) string {
		return fmt.Sprintf("M%d.%d.%d/%d:%02d:%02d", d.Month, d.Day, d.DayOfWeek, d.Hour, d.Minute, d.Second)
	}

	// A TZif v2 file with one base zone and a POSIX footer lets Go handle
	// offset changes and repeated or skipped local hours in every year.
	block := make([]byte, 44+6+4)
	copy(block, "TZif2")
	binary.BigEndian.PutUint32(block[36:], 1) // zone type count
	binary.BigEndian.PutUint32(block[40:], 4) // abbreviation length
	binary.BigEndian.PutUint32(block[44:], uint32(-standard*60))
	copy(block[50:], "STD")
	data := append(append([]byte{}, block...), block...)
	footer := fmt.Sprintf("\nSTD%sDST%s,%s,%s\n", offset(standard), offset(daylight), rule(zone.DaylightDate), rule(zone.StandardDate))
	loc, err := time.LoadLocationFromTZData(name, append(data, footer...))
	if err != nil {
		return time.Local
	}
	return loc
}
