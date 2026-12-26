package releasepolicy

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestOnlyKnownDatesRefuseAHomeCopy(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)
	day := func(n int) time.Time { return now.AddDate(0, 0, n) }
	const film, web = "Harbor.Lights.2026.1080p.WEB-DL.H.264-GRP", core.SourceWEBDL
	for name, tc := range map[string]struct {
		title  core.Title
		posted time.Time
		refuse bool
	}{
		"dates never read":            {core.Title{Released: day(-7)}, day(-2), false},
		"in cinemas, no home date":    {core.Title{Released: day(-7), HomeReleaseChecked: true, TheatricalReleaseKnown: true}, day(-2), true},
		"a month after the cinema":    {core.Title{Released: day(-31), HomeReleaseChecked: true, TheatricalReleaseKnown: true}, day(-2), false},
		"never in cinemas":            {core.Title{Released: day(-7), HomeReleaseChecked: true}, day(-2), false},
		"three days before home":      {core.Title{Released: day(-50), HomeReleaseChecked: true, TheatricalReleaseKnown: true, HomeVideoReleased: day(-1)}, day(-4), false},
		"four days before home":       {core.Title{Released: day(-50), HomeReleaseChecked: true, TheatricalReleaseKnown: true, HomeVideoReleased: day(-1)}, day(-5), true},
		"no post date, home far away": {core.Title{Released: day(-7), HomeReleaseChecked: true, TheatricalReleaseKnown: true, HomeVideoReleased: day(30)}, time.Time{}, true},
	} {
		t.Run(name, func(t *testing.T) {
			tc.title.Type = core.TypeMovie
			policy := MoviePublicationFor(&tc.title, now)
			reason := policy.Reject(core.Release{Name: film, Info: core.ReleaseInfo{Source: web}, PubDate: tc.posted})
			if (reason != "") != tc.refuse {
				t.Fatalf("refused with %q, want refused=%v", reason, tc.refuse)
			}
			if policy.DatesUnknown != (name == "dates never read") {
				t.Fatalf("dates unknown = %v", policy.DatesUnknown)
			}
		})
	}
}

// A home date more than a year after the cinema date is a new edition's: what
// was posted before it is real. Any other home date still marks fakes.
func TestMoviePublicationHomeDate(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	day := func(n int) time.Time { return now.AddDate(0, 0, n) }
	old, never := time.Date(1985, 6, 1, 0, 0, 0, 0, time.UTC), time.Time{}
	cinema := now.AddDate(-3, 0, 0)
	for _, tc := range []struct {
		name                 string
		cinema, home, posted time.Time
		want                 string
	}{
		{"old film, new edition ahead", old, day(90), now.AddDate(-10, 0, 0), ""},
		{"old film, new edition ahead, no posting date", old, day(90), never, ""},
		{"old film, new edition out", old, day(-90), now.AddDate(-10, 0, 0), ""},
		{"old film, its first home date", old, old.AddDate(0, 8, 0), now.AddDate(-10, 0, 0), ""},
		{"old film, no home date", old, never, now.AddDate(-10, 0, 0), ""},
		{"13 months after cinemas", now.AddDate(0, -13, 0), day(14), day(-1), ""},
		{"a year after cinemas", now.AddDate(0, -11, 0), now.AddDate(0, 1, 0), day(-1), PostedBeforeHomeRelease},
		{"new film, home date ahead", day(-150), day(21), day(-1), PostedBeforeHomeRelease},
		{"new film, home date ahead, no posting date", day(-150), day(21), never, PostedBeforeHomeRelease},
		{"posted in its cinema weeks, home date long past", cinema, cinema.AddDate(0, 4, 0), cinema.AddDate(0, 0, 7), PostedBeforeHomeRelease},
		{"posted after its home date", cinema, cinema.AddDate(0, 4, 0), cinema.AddDate(0, 5, 0), ""},
		{"in cinemas, no home date", day(-10), never, day(-1), PostedBeforeHomeRelease},
		{"in cinemas, only a far home date", day(-10), now.AddDate(2, 0, 0), day(-1), PostedBeforeHomeRelease},
		{"only a home date, ahead", never, day(21), day(-1), PostedBeforeHomeRelease},
		{"no date", never, never, day(-1), ""},
	} {
		title := &core.Title{Type: core.TypeMovie, Released: tc.cinema, HomeVideoReleased: tc.home,
			HomeReleaseChecked: true, TheatricalReleaseKnown: !tc.cinema.IsZero()}
		for _, name := range []string{"Paper.Harbour.1080p.BluRay.x264-GRP", "Paper.Harbour.1080p.WEB-DL.H264-GRP"} {
			if got := MoviePublicationFor(title, now).Reject(core.Release{Name: name, PubDate: tc.posted}); got != tc.want {
				t.Errorf("%s: %s: %q, want %q", tc.name, name, got, tc.want)
			}
		}
	}
}

// TMDB can list only a new edition or a return to cinemas for an old film. Its
// year tells that the film came out long before.
func TestOldFilmWithOnlyNewDates(t *testing.T) {
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	old, digital, again := time.Date(1985, 6, 1, 0, 0, 0, 0, time.UTC), now.AddDate(0, 3, 0), now.AddDate(0, 0, -7)
	copyOf := core.Release{Name: "Paper.Harbour.1080p.BluRay.x264-GRP", PubDate: now.AddDate(0, 0, -3)}
	for name, title := range map[string]core.Title{
		"only a new digital date":  {Released: old, FirstPublicScreening: digital, HomeVideoReleased: digital},
		"only a return to cinemas": {Released: again, FirstPublicScreening: again},
	} {
		title.Type, title.HomeReleaseChecked, title.TheatricalReleaseKnown = core.TypeMovie, true, true
		for year, refuse := range map[int]bool{1985: false, 2026: true, 0: true} {
			title.Year = year
			if reason := MoviePublicationFor(&title, now).Reject(copyOf); (reason != "") != refuse {
				t.Errorf("%s, year %d: refused with %q, want refused=%v", name, year, reason, refuse)
			}
		}
	}
}
