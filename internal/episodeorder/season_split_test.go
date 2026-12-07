package episodeorder

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type splitSource []tmdb.EpisodeGroup

func (s splitSource) EpisodeGroups(context.Context, int64) ([]tmdb.EpisodeGroupSummary, error) {
	var out []tmdb.EpisodeGroupSummary
	for _, g := range s {
		out = append(out, g.EpisodeGroupSummary)
	}
	return out, nil
}

func (s splitSource) EpisodeGroup(_ context.Context, id string) (*tmdb.EpisodeGroup, error) {
	for _, g := range s {
		if g.ID == id {
			return &g, nil
		}
	}
	return nil, core.ErrNotFound
}

// seasonGroup divides season 1 into consecutive subgroups of the given sizes,
// aired weekly with half a year between them.
func seasonGroup(id string, names []string, sizes ...int) tmdb.EpisodeGroup {
	g := tmdb.EpisodeGroup{EpisodeGroupSummary: tmdb.EpisodeGroupSummary{ID: id, GroupCount: len(sizes)}}
	number := 1
	aired := time.Date(2024, 1, 6, 0, 0, 0, 0, time.UTC)
	for i, size := range sizes {
		sub := tmdb.EpisodeSubgroup{ID: fmt.Sprint(id, i), Name: names[i], Order: i + 1}
		for n := range size {
			sub.Episodes = append(sub.Episodes, tmdb.OrderedEpisode{Order: n, Episode: tmdb.Episode{SeasonNumber: 1, EpisodeNumber: number, Name: fmt.Sprint("Title ", number), AirDate: aired.Format(time.DateOnly)}})
			number++
			aired = aired.AddDate(0, 0, 7)
		}
		aired = aired.AddDate(0, 6, 0)
		g.EpisodeCount += size
		g.Groups = append(g.Groups, sub)
	}
	return g
}

func singleSeason(count int) core.EpisodeLayout {
	l := core.EpisodeLayout{Numbers: map[core.EpisodeNumber]int{}, Seasons: map[int]bool{1: true}, Complete: map[int]bool{1: true}}
	for n := 1; n <= count; n++ {
		l.Numbers[core.EpisodeNumber{Season: 1, Episode: n}] = n
	}
	return l
}

func TestSeasonSplit(t *testing.T) {
	ctx := context.Background()
	db, err := store.OpenMemory(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	names := []string{"Season 1", "Season 2 -Second Tide-"}
	seasons := seasonGroup("seasons", names, 12, 13)
	arcs := seasonGroup("arcs", []string{"First Arc", "Second Arc"}, 6, 19)
	check := func(source splitSource, layout core.EpisodeLayout, want core.SeasonSplit) {
		t.Helper()
		if _, err := db.ExecContext(ctx, `DELETE FROM episodeorder_groups`); err != nil {
			t.Fatal(err)
		}
		parts, err := New(db, source, fakeCatalog{}).SeasonSplits(ctx, core.ShowKey(10), layout)
		if err != nil {
			t.Fatal(err)
		}
		if want.Season == 0 && len(parts) == 0 {
			return
		}
		if len(parts) != 1 || parts[0].Season != want.Season || parts[0].Offset != want.Offset || parts[0].Length != want.Length {
			t.Fatalf("got %+v, want %+v", parts, want)
		}
		if parts[0].Titles[13] != "Title 13" {
			t.Fatalf("titles: %v", parts[0].Titles)
		}
	}
	second := core.SeasonSplit{Season: 2, Offset: 12, Length: 13}
	none := core.SeasonSplit{}
	check(splitSource{arcs, seasons}, singleSeason(25), second)
	check(splitSource{seasons}, singleSeason(25), second)
	check(splitSource{arcs}, singleSeason(25), none) // parts not named as seasons
	check(splitSource{}, singleSeason(25), none)
	check(splitSource{seasons}, singleSeason(26), none) // group behind the catalogue
	check(splitSource{seasons, seasonGroup("other", names, 13, 12)}, singleSeason(25), none)
	check(splitSource{seasons, seasonGroup("same", []string{"Staffel 1", "Staffel 2"}, 12, 13)}, singleSeason(25), second)
	check(splitSource{seasonGroup("misnumbered", []string{"Season 1", "Season 3"}, 12, 13)}, singleSeason(25), none)
	unbroken := seasonGroup("unbroken", names, 12, 13)
	unbroken.Groups[1].Episodes[0].AirDate = "2024-03-30" // a week after episode 12
	check(splitSource{unbroken}, singleSeason(25), none)
	undated := seasonGroup("undated", names, 12, 13)
	undated.Groups[1].Episodes[0].AirDate = ""
	check(splitSource{undated}, singleSeason(25), none)

	twoSeasons := singleSeason(25)
	twoSeasons.Seasons[2] = true
	check(splitSource{seasons}, twoSeasons, none)
	incomplete := singleSeason(25)
	incomplete.Complete[1] = false
	check(splitSource{seasons}, incomplete, none)
}
