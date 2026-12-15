package releaseparse

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestEpisodeTitleIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		ok         bool
	}{
		{"Space.Pilot.S02E02.Light.1080p.WEB.H264-GRP", "Stone and Sky", false},
		{"Example.Show.S01E01.Q.R.S.T.1080p.WEB-DL", "Q.R.S.T.", true},
		{"Example.Show.S01E01.Q.R.S.T.1080p.WEB-DL", "A Different Episode", false},
		{"Space.Pilot.S02E02.Stone.and.Sky.1080p.WEB.H264-GRP", "Stone & Sky", true},
		{"Space.Pilot.S02E02.1080p.WEB.H264-GRP", "Stone and Sky", true},
		{"Space.Pilot.S02E02.REPACK.1080p.WEB.H264-GRP", "Stone and Sky", true},
		{"Space.Pilot.S02E02.ENG.1080p.WEB.H264-GRP", "Stone and Sky", true},
		{"Space.Pilot.S02E02.Light.1080p.WEB.H264-GRP", "Episode 2", true},
		{"Space.Pilot.S02E02.Stone.and.Sky.Part.2.720p.WEB.H264-GRP", "Stone and Sky (2)", true},
		{"Space.Pilot.S02E02.Stone.and.Sky.Pt02.720p.WEB.H264-GRP", "Stone and Sky (2)", true},
		{"Space.Pilot.S02E02.Stone.and.Sky.2.720p.WEB.H264-GRP", "Stone and Sky Part 2", true},
		{"Space.Pilot.S02E02.Stone.and.Sky.Part.1.720p.WEB.H264-GRP", "Stone and Sky (2)", false},
		{"Space.Pilot.S02E02.A.Part.of.Me.720p.WEB.H264-GRP", "A Part of Me", true},
	} {
		if got := EpisodeTitleMatches(tc.name, tc.want); got != tc.ok {
			t.Errorf("%q vs %q: %v", tc.name, tc.want, got)
		}
	}
	if got := EpisodeSeriesYear("Space.Pilot.2005.S02E02.2006.1080p", 2005); got != 2005 {
		t.Fatalf("series year %d", got)
	}
	if got := EpisodeSeriesYear("Space.Pilot.S02E02.2006.1080p", 2006); got != 0 {
		t.Fatalf("episode title became series year: %d", got)
	}
}

func TestEpisodeSubtitleConflictCatalogueTitles(t *testing.T) {
	const name = "Example.Show.S01E02.The.13th.Earl.1080p.WEB"
	title := &core.Title{Key: 2, Title: "Death on the Aether (2)"}
	for _, sibling := range []string{
		"The 13th Earl (1)", "The 13th Earl (2)", "The 13th Earl Part 1", "The 13th Earl Pt. 2",
		"The 13th Earl / Beauty Costs", "Beauty Costs + The 13th Earl", "Beauty Costs; The 13th Earl (1)",
	} {
		if !EpisodeSubtitleConflict(name, title, func() map[core.RatingKey][]string {
			return map[core.RatingKey][]string{3: {sibling}}
		}) {
			t.Errorf("subtitle did not identify sibling %q", sibling)
		}
	}
}

// Streaming services split The Office (US) S04's hour-long episodes into
// "Part 1"/"Part 2" while TMDB keeps each one whole, so release S04E04 is
// the second half of catalogue E02. The part marker must not hide that.
func TestEpisodeSubtitleConflictReleasePartOfWholeEpisode(t *testing.T) {
	season := []string{"Fun Run", "Dunder Mifflin Infinity", "Launch Party", "Money", "Local Ad"}
	stored := map[core.RatingKey][]string{}
	for i, name := range season {
		stored[core.RatingKey(i+1)] = []string{name}
	}
	load := func() map[core.RatingKey][]string { return stored }
	money := &core.Title{Key: 4, Title: "Money"}
	for _, tc := range []struct {
		name     string
		conflict bool
	}{
		{"The.Office.Superfan.Episodes.S04E04.Dunder.Mifflin.Infinity.Part.2.Extended.Cut.1080p.PCOK.WEB-DL.DDP5.1.H.264-xblz", true},
		{"The.Office.US.S04E04.Dunder.Mifflin.Infinity.Part.2.EXTENDED.1080p.PCOK.WEB-DL.DDP5.1.H.264-TEPES", true},
		{"The.Office.US.S04E04.Dunder.Mifflin.Infinity.Part.2.1080p.Extended.Cut.AMZN.WEB-DL.DDP5.1.H.264-FLUX", true},
		{"The.Office.US.S04E04.Dunder-Mifflin.Infinity.Pt.2.1080p.AMZN.WEB-DL.DDP5.1.H.264-playWEB", true},
		{"The.Office.S04E04.Dunder-Mifflin.Infinity.-.Part.2.720p.MAX.WEB-DL.DDP2.0.H.264.DUAL-NeX", true},
		{"The.Office.US.S04E04.Dunder.Mifflin.Infinity.Pt02.1080p.WEB-DL.H.264-GRP", true},
		// The requested episode, whole or as one of its parts.
		{"The Office S04E04 Money 720p h264-CtrlHD", false},
		{"The.Office.US.S04E04.Money.Part.1.1080p.AMZN.WEB-DL.DDP5.1.H.264-GRP", false},
		// No subtitle: nothing to compare.
		{"The.Office.US.S04E04.EXTENDED.1080p.WEBRip.x265-RARBG", false},
	} {
		if got := EpisodeSubtitleConflict(tc.name, money, load); got != tc.conflict {
			t.Errorf("%s: conflict = %v, want %v", tc.name, got, tc.conflict)
		}
	}
	// A number that is part of a title is not a part marker.
	catch := &core.Title{Key: 2, Title: "Catch 22"}
	if EpisodeSubtitleConflict("Example.Show.S01E02.Catch.22.1080p.WEB", catch, func() map[core.RatingKey][]string {
		return map[core.RatingKey][]string{1: {"Catch"}, 2: {"Catch 22"}}
	}) {
		t.Error("title number read as a part marker")
	}
	other := &core.Title{Key: 3, Title: "Something Else"}
	if EpisodeSubtitleConflict("Example.Show.S01E03.Catch.22.1080p.WEB", other, func() map[core.RatingKey][]string {
		return map[core.RatingKey][]string{1: {"Catch"}, 3: {"Something Else"}}
	}) {
		t.Error("a title ending in a bare number was stripped to a sibling's title")
	}
}

func TestEpisodeSubtitleReleaseTags(t *testing.T) {
	for _, tag := range []string{"BW", "FiNAL", "REPACK2", "REPACK3", "PROPER2"} {
		name := "Example.Show.S01E02.Order." + tag + ".1080p.WEB"
		if _, subtitle, ok := EpisodeNameParts(name); !ok || subtitle != "Order" {
			t.Errorf("%q: subtitle = %q, parsed = %t", name, subtitle, ok)
		}
	}
}

// Titles that separate words with "×" ("A × Brutal × Battlefield") reach
// release names as a standalone "x" ("A.x.Brutal.x.Battlefield").
func TestEpisodeTitleCrossSeparator(t *testing.T) {
	const name = "Hunter.X.Hunter.S01E51.A.x.Brutal.x.Battlefield.AAC2.0.1080p.Bluray.x265-SiQ"
	if !EpisodeTitleEvidence(name, "A × Brutal × Battlefield") {
		t.Errorf("EpisodeTitleEvidence(%q) missed its own × title", name)
	}
	if !EpisodeTitleMatches(name, "A × Brutal × Battlefield") {
		t.Errorf("EpisodeTitleMatches(%q) rejected its own × title", name)
	}
	for _, audio := range []string{"AAC2.0", "DTS5.1", "Opus2.0", "FLAC2.0"} {
		n := "Space.Pilot.S02E02.Stone.and.Sky." + audio + ".1080p.WEB.H264-GRP"
		if !EpisodeTitleEvidence(n, "Stone and Sky") {
			t.Errorf("EpisodeTitleEvidence(%q) read the audio layout as part of the title", n)
		}
	}
	if EpisodeTitleMatches(name, "Spider × Yorknew × Assemble") {
		t.Errorf("EpisodeTitleMatches(%q) accepted another × title", name)
	}
	for in, want := range map[string]string{
		"A × Brutal × Battlefield": "A Brutal Battlefield",
		"A x Brutal x Battlefield": "A Brutal Battlefield",
		"Spy×Family":               "Spy Family",
		"Malcolm X":                "Malcolm X",
		"X Marks the Spot":         "X Marks the Spot",
		"Stone and Sky":            "Stone and Sky",
	} {
		if got := DropTitleCrosses(in); got != want {
			t.Errorf("DropTitleCrosses(%q) = %q, want %q", in, got, want)
		}
	}
}
