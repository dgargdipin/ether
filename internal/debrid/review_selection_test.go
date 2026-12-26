package debrid

import (
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestSelectNumberedEpisodeTitle(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target core.ReleaseTarget
		want   bool
	}{
		{"House - S06E14 - 5 to 9.mkv", core.ReleaseTarget{ShowTitles: []string{"House"}, ShowYear: 2004, Season: 6, Episode: 5, EpisodeTitle: "Lucky Thirteen"}, false},
		{"House - S06E14 - 5 to 9.mkv", core.ReleaseTarget{ShowTitles: []string{"House"}, ShowYear: 2004, Season: 6, Episode: 14, EpisodeTitle: "5 to 9"}, true},
		{"Black Mirror - S01E02 - 15 Million Merits.mkv", core.ReleaseTarget{ShowTitles: []string{"Black Mirror"}, ShowYear: 2011, Season: 1, Episode: 2, EpisodeTitle: "15 Million Merits"}, true},
		{"Black Mirror - S01E02 - 15 Million Merits.1080p.WEB-DL.mkv", core.ReleaseTarget{ShowTitles: []string{"Black Mirror"}, ShowYear: 2011, Season: 1, Episode: 2, EpisodeTitle: "15 Million Merits"}, true},
	} {
		got, err := ChooseFile([]File{{Path: tc.name, Size: 1 << 30}}, &tc.target)
		if tc.want && (err != nil || got.Path != tc.name) || !tc.want && !errors.Is(err, core.ErrWrongContent) {
			t.Errorf("%q for S%02dE%02d: got %q, %v, want match %t", tc.name, tc.target.Season, tc.target.Episode, got.Path, err, tc.want)
		}
	}
}

func TestSelectFeatureWithSupplementWords(t *testing.T) {
	for _, name := range []string{
		"Death.Proof.2007/Death.Proof.2007.mkv",
		"Death.Proof.mkv",
		"Interview.with.the.Vampire.S01E01.mkv",
		"The.Interview.2014.mkv",
		"Proof.of.Life.2000.mkv",
		"Trailer.Park.Boys.S01/Trailer.Park.Boys.S01E01.mkv",
		"Extras/Extras.S01E01.mkv",
	} {
		got, err := ChooseFile([]File{{Path: "Sample.mkv", Size: 2 << 30}, {Path: name, Size: 1 << 30}}, nil)
		if err != nil || got.Path != name {
			t.Errorf("%q: got %q, %v", name, got.Path, err)
		}
	}
	// A possible supplement is a last resort. A real feature wins even
	// when a clip occupies more bytes.
	files := []File{{Path: "Movie.2024.Interview.mkv", Size: 2 << 30}, {Path: "Movie.2024.mkv", Size: 1 << 30}}
	if got, err := ChooseFile(files, nil); err != nil || got.Path != files[1].Path {
		t.Fatalf("selected %q, %v", got.Path, err)
	}
	if got, err := ChooseFile(files, &core.ReleaseTarget{ExactFile: files[0].Path}); err != nil || got.Path != files[0].Path {
		t.Fatalf("explicit member: selected %q, %v", got.Path, err)
	}
	idx := 0
	if got, err := ChooseFile(files, &core.ReleaseTarget{FileIndex: &idx}); !errors.Is(err, errNoVideo) {
		t.Fatalf("index without exact member: selected %q, %v", got.Path, err)
	}
}
