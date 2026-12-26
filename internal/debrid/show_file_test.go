package debrid

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// A pack with files of several shows gives the wanted show's file, and only
// when the names leave no doubt. In every other case the order stays.
func TestPackOfSeveralShowsGivesTheOwnFile(t *testing.T) {
	const small, large = 1 << 30, 2 << 30
	for _, tc := range []struct {
		name, want string
		titles     []string
		aliases    []core.EpisodeNumber
		files      []File
	}{
		{name: "own file is smaller", want: "Copper.Harbor.S01E03.mkv", files: []File{
			{Path: "Copper.Harbor.S01E03.mkv", Size: small}, {Path: "Willow.Station.S01E03.mkv", Size: large}}},
		{name: "own file under another known title", want: "[Grp] Kupferhafen - S01E03.mkv", files: []File{
			{Path: "[Grp] Kupferhafen - S01E03.mkv", Size: small}, {Path: "Willow.Station.S01E03.mkv", Size: large}}},
		{name: "two own files", want: "Willow.Station.S01E03.mkv", files: []File{
			{Path: "Copper.Harbor.S01E03.720p.mkv", Size: small}, {Path: "Copper.Harbor.S01E03.1080p.mkv", Size: small + 1}, {Path: "Willow.Station.S01E03.mkv", Size: large}}},
		{name: "a file without a show title", want: "S01E03.mkv", files: []File{
			{Path: "Copper.Harbor.S01E03.mkv", Size: small}, {Path: "S01E03.mkv", Size: large}}},
		{name: "a third file without a show title", want: "Willow.Station.S01E03.mkv", files: []File{
			{Path: "Copper.Harbor.S01E03.mkv", Size: small}, {Path: "S01E03.mkv", Size: small}, {Path: "Willow.Station.S01E03.mkv", Size: large}}},
		{name: "only a group tag in front", want: "[Harbor] S01E03.mkv", files: []File{
			{Path: "Copper.Harbor.S01E03.mkv", Size: small}, {Path: "[Harbor] S01E03.mkv", Size: large}}},
		{name: "no own file", want: "Willow.Station.S01E03.mkv", files: []File{
			{Path: "Copper.Harbor.S01E01.mkv", Size: small}, {Path: "Willow.Station.S01E03.mkv", Size: large}}},
		{name: "episode named like the show", titles: []string{"Home"}, want: "Home/Season 1/03.Pilot.mkv", files: []File{
			{Path: "Willow Station/Season 1/03.Home.mkv", Size: small}, {Path: "Home/Season 1/03.Pilot.mkv", Size: large}}},
		{name: "numbered episode named like the show", titles: []string{"Home"}, want: "Home/S01E03.Pilot.mkv", files: []File{
			{Path: "Willow Station/S01E03.Home.mkv", Size: small}, {Path: "Home/S01E03.Pilot.mkv", Size: large}}},
		{name: "own title on a weaker number", want: "Willow.Station.S01E03.mkv", files: []File{
			{Path: "Season 1/Copper Harbor - 003.mkv", Size: small}, {Path: "Willow.Station.S01E03.mkv", Size: large}}},
		{name: "own title on another numbering", want: "Willow.Station.S01E03.mkv", aliases: []core.EpisodeNumber{{Season: 2, Episode: 1}}, files: []File{
			{Path: "Copper.Harbor.S02E01.mkv", Size: small}, {Path: "Willow.Station.S01E03.mkv", Size: large}}},
		{name: "own file not selected at the provider", want: "Willow.Station.S01E03.mkv", files: []File{
			{Path: "Copper.Harbor.S01E03.mkv", Size: small}, {Path: "Willow.Station.S01E03.mkv", Size: large, selected: true}}},
		{name: "both selected at the provider", want: "Copper.Harbor.S01E03.mkv", files: []File{
			{Path: "Copper.Harbor.S01E03.mkv", Size: small, selected: true}, {Path: "Willow.Station.S01E03.mkv", Size: large, selected: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			titles := tc.titles
			if titles == nil {
				titles = []string{"Copper Harbor", "", "Kupferhafen"}
			}
			target := &core.ReleaseTarget{Season: 1, Episode: 3, ShowYear: 2019, EpisodeTitle: "Low Tide", Aliases: tc.aliases, PackTitles: titles}
			got, err := ChooseFile(tc.files, target)
			if err != nil || got.Path != tc.want {
				t.Fatalf("got %q, %v, want %q", got.Path, err, tc.want)
			}
		})
	}
}

// The titles only order files: stored targets and digests stay as they were.
func TestPackTitlesAreNotStored(t *testing.T) {
	b, err := json.Marshal(core.ReleaseTarget{Season: 1, Episode: 3, PackTitles: []string{"Copper Harbor"}})
	if err != nil || strings.Contains(string(b), "Copper") {
		t.Fatalf("got %s, %v", b, err)
	}
}
