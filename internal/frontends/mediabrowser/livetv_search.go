package mediabrowser

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/route"
)

const (
	liveSearchLimit  = 100
	liveSearchBudget = 100 * time.Millisecond
)

type liveSearchSources struct {
	channels, programmes, catchUp bool
}

func planLiveSearch(r *http.Request, q frontend.ItemQuery) liveSearchSources {
	if !unscopedLibraryRequest(r) || (q.Favorite != nil && *q.Favorite) {
		return liveSearchSources{}
	}
	all := len(q.Types) == 0 && len(q.UnservedTypes) == 0
	wants := func(types ...string) bool {
		included := all
		for _, kind := range types {
			if slices.Contains(q.ExcludedTypes, frontend.MediaType(kind)) {
				return false
			}
			included = included || slices.Contains(q.UnservedTypes, kind)
		}
		return included
	}
	return liveSearchSources{
		channels:   wants("livetvchannel", "tvchannel"),
		programmes: wants("livetvprogram", "program"),
		catchUp: firstLibraryParent(r) == "" && (all || slices.Contains(q.Types, frontend.TypeShow)) &&
			!slices.Contains(q.ExcludedTypes, frontend.TypeShow),
	}
}

func (i *instance) liveSearchItems(r *http.Request, viewer *frontend.Viewer, token, query string, sources liveSearchSources) []any {
	if sources == (liveSearchSources{}) {
		return nil
	}
	ctx, cancel := context.WithTimeout(r.Context(), liveSearchBudget)
	defer cancel()
	var out []any
	var results frontend.LiveSearchResults
	if search, ok := i.host.LiveTV.(frontend.LiveTVSearch); ok && (sources.channels || sources.programmes) {
		found, err := search.SearchLiveTV(ctx, viewer, query, liveSearchLimit)
		if err == nil {
			results = found
		} else {
			i.logSearchSourceFailure("guide", err)
		}
	}
	if sources.channels {
		for _, c := range results.Channels {
			if dto, ok := i.channelDTO(r, token, frontend.LiveChannel{ID: c.ID, Number: c.Number, Name: c.Name, Kind: c.Kind, Logo: c.Logo, Rating: c.Rating, Group: c.Group}); ok {
				out = append(out, dto)
			}
		}
	}
	if lib, ok := i.host.LiveTV.(frontend.CatchUpLibrary); ok && sources.catchUp && query != "" {
		page, err := lib.CatchUpItems(ctx, viewer, frontend.CatchUpQuery{Search: query, Limit: liveSearchLimit})
		if err == nil {
			for _, item := range page.Items {
				out = append(out, i.catchUpDTO(r, item, token))
			}
		} else {
			i.logSearchSourceFailure("catch-up", err)
		}
	}
	if sources.programmes {
		for _, p := range results.Programmes {
			if dto, ok := i.programmeDTO(r, token, frontend.LiveProgramme{ID: p.ID, ChannelID: p.ChannelID, Start: p.Start, End: p.End, Title: p.Item.Title, Summary: p.Item.Summary, Rating: p.Item.Rating, EpisodeTitle: p.Item.EpisodeTitle, ShowTitle: p.Item.ShowTitle, Genres: p.Item.Genres, MediaType: p.Item.MediaType, Season: p.Item.Season, Episode: p.Item.Episode}, frontend.LiveChannel{}); ok {
				out = append(out, dto)
			}
		}
	}
	return out
}

func (i *instance) logSearchSourceFailure(source string, err error) {
	if i.host.Log != nil && !errors.Is(err, frontend.ErrNotAvailable) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		i.host.Log.Warn("mediabrowser search source unavailable", "frontend", i.protocol, "source", source, "err", err)
	}
}

func liveSearchTypesOnly(r *http.Request) bool {
	include := route.Query(r.URL.Query(), "IncludeItemTypes")
	for _, value := range include {
		for _, kind := range splitCSV(value) {
			switch strings.ToLower(kind) {
			case "livetvchannel", "tvchannel", "livetvprogram", "program":
			default:
				return false
			}
		}
	}
	return len(include) > 0 && len(splitCSV(strings.Join(include, ","))) > 0
}
