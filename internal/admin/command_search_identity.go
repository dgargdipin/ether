package admin

import (
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
)

type commandTitleIdentity struct {
	key     core.RatingKey
	item    core.ItemRef
	typ     core.MediaType
	tmdb    int64
	imdb    string
	season  int
	episode int
	order   core.EpisodeOrder
}

// Keep the first ranked row for each entity. A row with both provider IDs
// can link two earlier rows that each carry just one of those IDs.
func distinctCommandTitles(items []core.Title) []core.Title {
	parents := make([]int, len(items))
	first := make(map[commandTitleIdentity]int, len(items))
	root := func(i int) int {
		for parents[i] != i {
			parents[i] = parents[parents[i]]
			i = parents[i]
		}
		return i
	}
	for i, title := range items {
		parents[i] = i
		for _, identity := range commandTitleIdentities(title) {
			if identity == (commandTitleIdentity{}) {
				continue
			}
			if j, exists := first[identity]; exists {
				a, b := root(i), root(j)
				parents[max(a, b)] = min(a, b)
			} else {
				first[identity] = i
			}
		}
	}
	out := items[:0]
	for i, title := range items {
		if parents[i] == i {
			out = append(out, title)
		}
	}
	return out
}

func commandTitleIdentities(t core.Title) [6]commandTitleIdentity {
	ids := [6]commandTitleIdentity{{key: t.Key}, {item: t.ItemRef}}
	identity := commandTitleIdentity{typ: t.Type}
	tmdb := t.IDs.TMDB
	imdb := strings.ToLower(strings.TrimSpace(t.IDs.IMDB))
	switch t.Type {
	case core.TypeMovie, core.TypeShow:
		if tmdb == 0 && (t.Type == core.TypeMovie && t.Key.Kind() == core.KindMovie ||
			t.Type == core.TypeShow && t.Key.Kind() == core.KindShow) {
			tmdb = t.Key.TMDB()
		}
	case core.TypeEpisode:
		if !t.HasEpisodeNumbering() || t.Episode <= 0 {
			return ids
		}
		// Episode IDs can contain the show's IDs, so match within its order
		// and coordinates. Different episodes can share the same display name.
		identity.season, identity.episode = t.Season, t.Episode
		identity.order = t.EpisodeOrder.Normalized()
		showTMDB := t.ShowIDs.TMDB
		showIMDB := strings.ToLower(strings.TrimSpace(t.ShowIDs.IMDB))
		if show := t.EpisodeShowKey(); showTMDB == 0 && show.Kind() == core.KindShow {
			showTMDB = show.TMDB()
		}
		// An episode ID known to differ from the show's can also link copies
		// indexed under different episode orders.
		if tmdb > 0 && showTMDB > 0 && tmdb != showTMDB {
			ids[4] = commandTitleIdentity{typ: t.Type, tmdb: tmdb}
		}
		if imdb != "" && showIMDB != "" && imdb != showIMDB {
			ids[5] = commandTitleIdentity{typ: t.Type, imdb: imdb}
		}
		tmdb, imdb = showTMDB, showIMDB
	default:
		return ids
	}
	if tmdb > 0 {
		ids[2] = identity
		ids[2].tmdb = tmdb
	}
	if imdb != "" {
		ids[3] = identity
		ids[3].imdb = imdb
	}
	return ids
}
