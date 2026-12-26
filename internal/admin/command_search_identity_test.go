package admin

import (
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestDistinctCommandTitlesKeepsFirstRankedEntity(t *testing.T) {
	movie := core.Title{Key: core.MovieKey(42), Type: core.TypeMovie, Title: "Love Actually"}
	local := core.Title{Key: core.LocalKey(1), Type: core.TypeMovie, Title: movie.Title, IDs: core.IDs{IMDB: "TT0000042"}}
	plugin := core.Title{Key: core.PluginKey(1), Type: core.TypeMovie, Title: movie.Title, IDs: core.IDs{TMDB: 42, IMDB: "tt0000042"}}
	namesake := core.Title{Key: core.MovieKey(43), Type: core.TypeMovie, Title: movie.Title}
	show := core.Title{Key: core.ShowKey(42), Type: core.TypeShow, Title: "Keane"}
	episode := core.Title{Key: core.EpisodeKey(42, 1, 2), Type: core.TypeEpisode, Title: movie.Title, ShowKey: show.Key, Season: 1, Episode: 2}
	localEpisode := episode
	localEpisode.Key = core.LocalKey(2)
	laterEpisode := episode
	laterEpisode.Key, laterEpisode.Episode = core.EpisodeKey(42, 1, 3), 3
	ref := core.NewItemRef("test", "movies", "other")
	pluginOnly := core.Title{Key: core.PluginKey(2), Type: core.TypeMovie, ItemRef: ref}
	otherLibrary := pluginOnly
	otherLibrary.Key = core.PluginKey(3)

	items := distinctCommandTitles([]core.Title{movie, local, plugin, namesake, show, episode, localEpisode, episode, laterEpisode, pluginOnly, otherLibrary})
	var keys []core.RatingKey
	for _, item := range items {
		keys = append(keys, item.Key)
	}
	want := []core.RatingKey{movie.Key, namesake.Key, show.Key, episode.Key, laterEpisode.Key, pluginOnly.Key}
	if !slices.Equal(keys, want) {
		t.Fatalf("got %v, want %v", keys, want)
	}
}
