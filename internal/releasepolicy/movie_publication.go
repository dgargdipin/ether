package releasepolicy

import (
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/releaseparse"
)

const (
	PostedBeforeScreening   = "Posted before the film was shown anywhere"
	PostedBeforeHomeRelease = "Posted before the film was released for home viewing. This copy is likely fake."

	moviePublicationGrace = 24 * time.Hour
	// homeReleaseGrace is how long before its first known home date a film's
	// genuine copies appear. The earliest country is not always listed.
	homeReleaseGrace   = 3 * 24 * time.Hour
	recentCinemaWindow = 30 * 24 * time.Hour
)

// MoviePublication captures the date rules for evaluating copies of a film.
type MoviePublication struct {
	ScreeningCutoff    time.Time
	HomeCutoff         time.Time
	AwaitingHomeDate   bool
	HomeReleasePending bool
	// DatesUnknown marks a recent film whose release dates have not been
	// read yet. Only a known date refuses a copy, so it refuses none.
	DatesUnknown bool
}

func MoviePublicationFor(t *core.Title, now time.Time) MoviePublication {
	var policy MoviePublication
	if t.Type != core.TypeMovie {
		return policy
	}
	released, screening, home := firstDate(t, t.Released), firstDate(t, t.FirstPublicScreening), firstDate(t, t.HomeVideoReleased)
	if !screening.IsZero() {
		policy.ScreeningCutoff = screening.Add(-moviePublicationGrace)
	}
	// Released normally holds the theatrical date. A premiere can be
	// the only known screening, or precede a much later cinema release.
	cinema := released
	if screening.After(cinema) {
		cinema = screening
	}
	// More than a year after it a home date is a new edition's, and says
	// nothing about when the film first came home.
	first := cinema.IsZero() || !home.After(cinema.AddDate(1, 0, 0))
	if !home.IsZero() && first {
		policy.HomeCutoff = home.Add(-homeReleaseGrace)
		policy.HomeReleasePending = now.Before(policy.HomeCutoff)
	} else if !cinema.IsZero() && !cinema.Before(now.Add(-recentCinemaWindow)) {
		// A film that never ran in cinemas, such as one first shown on
		// TV, has no home release to wait for.
		policy.AwaitingHomeDate = t.HomeReleaseChecked && t.TheatricalReleaseKnown
		policy.DatesUnknown = !t.HomeReleaseChecked
	}
	return policy
}

// firstDate drops a date more than two years after the film's year. It is a new
// edition's or a return to cinemas: the film itself came out before.
func firstDate(t *core.Title, date time.Time) time.Time {
	if t.Year > 0 && date.Year() > t.Year+2 {
		return time.Time{}
	}
	return date
}

func IsHomeVideoSource(source core.Source) bool {
	switch source {
	case core.SourceDVD, core.SourceBluRay, core.SourceRemux, core.SourceWEBDL, core.SourceWEBRip, core.SourceHDTV:
		return true
	default:
		return false
	}
}

func (p MoviePublication) Reject(r core.Release) string {
	// Native local releases use their modification time as PubDate.
	if p == (MoviePublication{}) || r.GrantedLocalFile() {
		return ""
	}
	if p.AwaitingHomeDate || !p.HomeCutoff.IsZero() {
		source := r.Info.Source
		if source == core.SourceUnknown {
			source = releaseparse.Parse(r.Name).Source
		}
		if IsHomeVideoSource(source) {
			if p.AwaitingHomeDate || (r.PubDate.IsZero() && p.HomeReleasePending) ||
				(!r.PubDate.IsZero() && r.PubDate.Before(p.HomeCutoff)) {
				return PostedBeforeHomeRelease
			}
			if !p.HomeCutoff.IsZero() {
				return ""
			}
		}
	}
	if !p.ScreeningCutoff.IsZero() && !r.PubDate.IsZero() && r.PubDate.Before(p.ScreeningCutoff) {
		return PostedBeforeScreening
	}
	return ""
}
