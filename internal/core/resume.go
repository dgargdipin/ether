package core

import "time"

const (
	// StartedThreshold is the default fraction before shared progress is saved.
	StartedThreshold = 0.05
	// PlexResumeAfter preserves the one-minute boundary measured on PMS.
	PlexResumeAfter = time.Minute
)

// ResumeEligible applies the owner's inclusive override. Without an
// override, Plex uses its measured boundary and shared progress uses 5%.
func ResumeEligible(offset, duration, configured time.Duration, plex bool) bool {
	if configured > 0 {
		return offset >= configured
	}
	if plex {
		return offset > PlexResumeAfter
	}
	return duration <= 0 || float64(offset) >= StartedThreshold*float64(duration)
}
