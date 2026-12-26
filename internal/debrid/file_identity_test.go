package debrid

import (
	"errors"
	"github.com/braedonsaunders/ether/internal/core"
	"testing"
)

func TestChooseFileRejectsSameNumberedReboot(t *testing.T) {
	target := &core.ReleaseTarget{Season: 2, Episode: 2, ShowYear: 2005, EpisodeTitle: "Stone and Sky"}
	files := []File{{ID: "wrong-year", Path: "Space.Pilot.2023.S02E02.Light.1080p.mkv", Size: 2000}, {ID: "wrong-title", Path: "Space.Pilot.S02E02.Light.1080p.mkv", Size: 1500}, {ID: "right", Path: "Space.Pilot.2005.S02E02.Stone.and.Sky.1080p.mkv", Size: 1000}}
	got, err := ChooseFile(files, target)
	if err != nil || got.ID != "right" {
		t.Fatalf("wrong episode file: %+v %v", got, err)
	}
	if _, err := ChooseFile(files[:2], target); err == nil || errors.Is(err, core.ErrReleaseRejected) {
		t.Fatalf("identity mismatch accepted or permanently poisoned other series: %v", err)
	}
}

func TestReportedSeriesIDsPermitAlternateEpisodeNamesButNotWrongFiles(t *testing.T) {
	target := &core.ReleaseTarget{Season: 2, Episode: 2, ShowYear: 2005, EpisodeTitle: "Stone and Sky", ExpectedIDs: core.IDs{TMDB: 123}, ReportedIDs: core.IDs{TMDB: 123}}
	files := []File{
		{ID: "wrong-episode", Path: "Pilote.Spatial.S02E03.1080p.mkv", Size: 4000},
		{ID: "wrong-year", Path: "Pilote.Spatial.2023.S02E02.1080p.mkv", Size: 3000},
		{ID: "right", Path: "Pilote.Spatial.S02E02.Pierre.et.Ciel.1080p.mkv", Size: 2000},
	}
	got, err := ChooseFile(files, target)
	if err != nil || got.ID != "right" {
		t.Fatalf("alternate episode title: %+v %v", got, err)
	}
	target.ReportedIDs.TMDB = 456
	if _, err := ChooseFile(files, target); err == nil {
		t.Fatal("conflicting series ID was accepted")
	}
}

func TestChooseFileInEpisodeRangePackPicksExactEpisode(t *testing.T) {
	files := []File{
		{ID: "e43", Path: "Running Man Episode 1-129 English Subbed 720P/[iSUBS]Running.Man.E43.720P.avi", Size: 2_748_515_170},
		{ID: "e02", Path: "Running Man Episode 1-129 English Subbed 720P/[iSUBS]Running.Man.E02.720P.avi", Size: 1_560_000_000},
		{ID: "e01", Path: "Running Man Episode 1-129 English Subbed 720P/[iSUBS]Running.Man.E01.720P.avi", Size: 1_491_294_208},
		{ID: "e129", Path: "Running Man Episode 1-129 English Subbed 720P/[iSUBS]Running.Man.E129.720P.avi", Size: 1_600_000_000},
	}
	t1 := &core.ReleaseTarget{Season: 1, Episode: 1, ShowYear: 2010, EpisodeTitle: "Times Square", ExpectedIDs: core.IDs{TMDB: 33238}, ReportedIDs: core.IDs{TMDB: 33238}}
	got, err := ChooseFile(files, t1)
	if err != nil || got.ID != "e01" {
		t.Fatalf("want e01 for S01E01, got %+v err=%v", got, err)
	}
	if chosenFileMatchesTarget(files[0].Path, t1) {
		t.Fatal("E43 file matched S01E01 target")
	}
	if !chosenFileMatchesTarget(files[2].Path, t1) {
		t.Fatal("E01 file rejected for S01E01 target")
	}
	t129 := &core.ReleaseTarget{Season: 1, Episode: 129, ShowYear: 2010, ExpectedIDs: core.IDs{TMDB: 33238}, ReportedIDs: core.IDs{TMDB: 33238}}
	got129, err := ChooseFile(files, t129)
	if err != nil || got129.ID != "e129" {
		t.Fatalf("want e129 for S01E129, got %+v err=%v", got129, err)
	}
}

func TestChooseFileMultiCourAnimePack(t *testing.T) {
	files := []File{
		{ID: "p1e1", Path: "[SubsPlease] Eighty-Six S01 Part 1 - 01 (1080p).mkv", Size: 1_500_000_000},
		{ID: "p2e1", Path: "[SubsPlease] Eighty-Six S01 Part 2 - 01 (1080p).mkv", Size: 1_400_000_000},
		{ID: "p2e2", Path: "[SubsPlease] Eighty-Six S01 Part 2 - 02 (1080p).mkv", Size: 1_300_000_000},
	}
	targetEp13 := &core.ReleaseTarget{Season: 1, Episode: 13, Cour: 2, CourEpisode: 1, ExpectedIDs: core.IDs{TMDB: 1000}, ReportedIDs: core.IDs{TMDB: 1000}}
	got, err := ChooseFile(files, targetEp13)
	if err != nil || got.ID != "p2e1" {
		t.Fatalf("want p2e1 for S01E13 (Cour 2 Ep 1), got %+v err=%v", got, err)
	}
	// Cour 1 Episode 1 must not pick Part 2 Episode 1 even when Part 2 is larger.
	filesPart2Larger := []File{
		{ID: "p2e1", Path: "[SubsPlease] Eighty-Six S01 Part 2 - 01 (1080p).mkv", Size: 2_000_000_000},
		{ID: "p1e1", Path: "[SubsPlease] Eighty-Six S01E01 (1080p).mkv", Size: 1_400_000_000},
	}
	targetEp1 := &core.ReleaseTarget{Season: 1, Episode: 1, ExpectedIDs: core.IDs{TMDB: 1000}, ReportedIDs: core.IDs{TMDB: 1000}}
	got1, err := ChooseFile(filesPart2Larger, targetEp1)
	if err != nil || got1.ID != "p1e1" {
		t.Fatalf("want p1e1 for S01E01, got %+v err=%v", got1, err)
	}
}

// A leading number counts only in a name that gives no episode itself: a list
// number or a "Part 3" next to S01E02 does not make the file episode 3.
func TestChooseFileOwnEpisodeBeforeListNumber(t *testing.T) {
	for _, tc := range []struct {
		file            string
		season, episode int
		want            bool
	}{
		{"Pack/03 - Boundary.Bay.S01E02.1080p.mkv", 1, 3, false},
		{"Pack/03 - Boundary.Bay.S01E02E04.1080p.mkv", 1, 3, false},
		{"Pack/03 - Boundary.Bay.S02E03.1080p.mkv", 1, 3, false},
		{"Pack/03 - Boundary.Bay.1x02.mkv", 1, 3, false},
		{"Pack/Boundary.Bay.S01E08.Homecoming.Part.3.mkv", 1, 3, false},
		{"Pack/03 - Boundary.Bay.S01E02.1080p.mkv", 1, 2, true},
		{"Pack/03 - Boundary.Bay.S01E02E04.1080p.mkv", 1, 4, true},
		{"Pack/03 - Boundary.Bay.S01E03.1080p.mkv", 1, 3, true},
		{"Pack/Boundary.Bay.S01E02-E04.1080p.mkv", 1, 3, true}, // one file for all three
		{"Pack/03 - The Third Bell.mkv", 1, 3, true},
		{"Pack/03. The Third Bell.mkv", 1, 3, true},
		{"Pack/103 - The Third Bell.avi", 1, 3, true},
		{"Pack/Part 3 - The Third Bell.mkv", 1, 3, true},
		{"Boundary Bay/Season 2/03 - The Third Bell.mkv", 2, 3, true},
		{"Boundary Bay/Season 2/203 - The Third Bell.mkv", 2, 3, true},
		{"Boundary Bay S01-S03/Season 2/03 - The Third Bell.mkv", 2, 3, true},
	} {
		ids := core.IDs{TMDB: 1396}
		target := &core.ReleaseTarget{Season: tc.season, Episode: tc.episode, ExpectedIDs: ids, ReportedIDs: ids}
		files := []File{{ID: "other", Path: "Pack/Boundary.Bay.S01E01.1080p.mkv", Size: 1100}, {ID: "file", Path: tc.file, Size: 1000}}
		if got, err := ChooseFile(files, target); (err == nil && got.ID == "file") != tc.want {
			t.Errorf("S%02dE%02d in a pack with %q: %q, %v", tc.season, tc.episode, tc.file, got.Path, err)
		}
		if got := chosenFileMatchesTarget(tc.file, target); got != tc.want {
			t.Errorf("S%02dE%02d opens %q: %v", tc.season, tc.episode, tc.file, got)
		}
	}
}
