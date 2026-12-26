package identify

import (
	"slices"
	"testing"
)

func TestParseSonarrEpisodeTitlesStartingWithDigits(t *testing.T) {
	for _, tc := range []struct {
		stem            string
		season, episode int
	}{
		{"The Pitt (2025) - S01E01 - 7-00 A.M", 1, 1},
		{"Mr. Robot (2015) - S04E01 - 401 Unauthorized", 4, 1},
		{"That '70s Show (1998) - S06E21 - 5-15", 6, 21},
		{"Castle (2009) - S03E06 - 3XK", 3, 6},
		{"Parks and Recreation (2009) - S07E01 - 2017", 7, 1},
		{"Alias (2001) - S05E02 - 1", 5, 2},
		{"Show - S01E01 - 24 Hours", 1, 1},
		{"Show - S01E01- 24 Hours", 1, 1},
		{"Show - S01E01 -24 Hours", 1, 1},
		{"Show - S01E01-3XK", 1, 1},
		{"Show - S01E01-7-00 A.M", 1, 1},
	} {
		t.Run(tc.stem, func(t *testing.T) {
			got := parseStem(tc.stem, "", 0, -1)
			if !got.IsTV || got.InvalidEpisodeRange || got.Season != tc.season || !slices.Equal(got.Episodes, []int{tc.episode}) {
				t.Fatalf("parsed %+v, want only S%02dE%02d", got, tc.season, tc.episode)
			}
		})
	}
}

func TestParseEpisodeRangeContinuations(t *testing.T) {
	for _, tc := range []struct {
		marker   string
		episodes []int
		invalid  bool
	}{
		{marker: "S01E01-02", episodes: []int{1, 2}},
		{marker: "S01E01-03.1080p", episodes: []int{1, 2, 3}},
		{marker: "S01E01-02E04", episodes: []int{1, 2, 4}},
		{marker: "S01E01-E02", episodes: []int{1, 2}},
		{marker: "S01E01E03", episodes: []int{1, 3}},
		{marker: "S01E01 - E03 - 24 Hours", episodes: []int{1, 2, 3}},
		{marker: "S01E08-02", invalid: true},
		{marker: "S01E01-E101", invalid: true},
		{marker: "S01E01-00002", invalid: true},
	} {
		t.Run(tc.marker, func(t *testing.T) {
			got := parseStem("Show - "+tc.marker, "", 0, -1)
			season := 1
			if tc.invalid {
				season = -1
			}
			if !got.IsTV || got.InvalidEpisodeRange != tc.invalid || got.Season != season || !slices.Equal(got.Episodes, tc.episodes) {
				t.Fatalf("parsed %+v, want season %d, episodes %v, invalid range %t", got, season, tc.episodes, tc.invalid)
			}
		})
	}
}
