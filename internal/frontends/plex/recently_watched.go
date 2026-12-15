package plex

import (
	"context"
	"net/url"
	"strconv"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/rowtext"
)

// recentlyWatchedHub shares the listing parser and indexed query with See All,
// so a resumed rewatch cannot remain in the shelf after leaving its key listing.
func (s *Server) recentlyWatchedHub(ctx context.Context, pr *Request, sec Section, count int) (hubSpec, error) {
	kind := sec.Type
	prefix, title := "movie", "Recently Watched Movies"
	if kind == frontend.TypeShow {
		kind = frontend.TypeEpisode
		prefix, title = "tv", "Recently Watched Episodes"
	}
	q := url.Values{"sort": {"lastViewedAt:desc"}, "unwatched": {"0"}, "viewOffset": {"0"}}
	_, local := localLibraryScope(ctx)
	if kind == frontend.TypeEpisode || local && sec.Mixed {
		q.Set("type", strconv.Itoa(typeNumber(kind)))
	}
	br := s.parseBrowse(ctx, sec, kind, pr.User, q, q.Encode())
	if local {
		br.q.Filter, _ = s.sectionBrowseScope(ctx, sec, pr.User, br.q.Filter)
	}
	page := *pr
	page.HasPage = true
	page.Start = 0
	page.Size = min(max(count, 0)+1, 201)
	items, total, _, err := s.browse(ctx, &page, br)
	if err != nil {
		return hubSpec{}, err
	}
	more := len(items) > count
	if more {
		items = items[:max(count, 0)]
	}
	id := strconv.Itoa(sec.ID)
	secCopy := sec
	return hubSpec{Hub: frontend.Hub{ID: prefix + ".recentlyviewed." + id, Context: "hub." + prefix + ".recentlyviewed", Title: title, TitleMessage: rowtext.Label(title), Type: kind, Style: "shelf", Items: items, More: more || total > len(items)}, key: "/library/sections/" + id + "/all?" + q.Encode(), noPromoted: true, renderSec: &secCopy}, nil
}
