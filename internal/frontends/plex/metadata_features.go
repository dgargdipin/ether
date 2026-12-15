package plex

import (
	"context"
	"fmt"
	"sync"

	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/reqmemo"
	"github.com/braedonsaunders/ether/internal/frontends/plex/model"
)

func (s *Server) metadataTitle(ctx context.Context, pr *Request, k frontend.RatingKey) (*frontend.Title, error) {
	if t, ok := shelfMember(ctx, k); ok {
		return &t, nil
	}
	if _, _, ok := k.PluginArtist(); ok {
		return s.spokenAuthorTitle(ctx, pr, k)
	}
	if s.isExpKindKey(k) {
		return s.kindItem(ctx, pr, k)
	}
	if s.episodeOrder() != nil {
		return s.episodeOrder().Get(ctx, pr.User, k)
	}
	return s.catalog().Get(ctx, k)
}
func (s *Server) metadataChildren(ctx context.Context, pr *Request, k frontend.RatingKey) ([]frontend.Title, error) {
	if s.isExpKindKey(k) {
		return s.kindChildren(ctx, pr, k)
	}
	load := func() ([]frontend.Title, error) {
		if s.episodeOrder() != nil {
			return s.episodeOrder().Children(ctx, pr.User, k)
		}
		return s.catalog().Children(ctx, k)
	}
	if !reqmemo.Active(ctx) {
		return load()
	}
	var uid int64
	if pr != nil && pr.User != nil {
		uid = pr.User.ID
	}
	items, err := reqmemo.Do(ctx, fmt.Sprintf("plex:children:%p:%d:%d:%t", s, uid, k, frontend.ColdDetail(ctx, k)), load)
	if err != nil {
		return nil, err
	}
	out := make([]frontend.Title, len(items))
	copy(out, items)
	return out, nil
}

// maxGrandchildAlbumExpands caps how many empty child containers (e.g.
// never-opened albums under an artist when artist expansion only stored album
// shells) metadataGrandchildrenOf may expand on demand before returning.
const (
	maxGrandchildAlbumExpands = 3
	maxPluginExpandDepth      = 4
)

func (s *Server) metadataGrandchildren(ctx context.Context, pr *Request, k frontend.RatingKey) ([]frontend.Title, error) {
	if s.isExpKindKey(k) {
		parent, err := s.metadataTitle(frontend.WithNoContainerExpand(ctx), pr, k)
		if err != nil {
			return nil, err
		}
		return s.metadataGrandchildrenOf(ctx, pr, parent)
	}
	load := func() ([]frontend.Title, error) {
		if s.episodeOrder() != nil {
			return s.episodeOrder().Grandchildren(ctx, pr.User, k)
		}
		return s.catalog().Grandchildren(ctx, k)
	}
	if !reqmemo.Active(ctx) {
		return load()
	}
	var uid int64
	if pr != nil && pr.User != nil {
		uid = pr.User.ID
	}
	items, err := reqmemo.Do(ctx, fmt.Sprintf("plex:grandchildren:%p:%d:%d:%t", s, uid, k, frontend.CompleteEpisodeList(ctx, k)), load)
	return append([]frontend.Title(nil), items...), err
}

// metadataGrandchildrenOf expands a plugin container (e.g. artist -> albums ->
// tracks, album -> tracks, or 4-level league -> season -> round -> match) while
// respecting branching levels and container expansion:
//   - primary child listing excludes secondary branches (such as video concerts
//     under a music artist) so artist Play, All Tracks, and Shuffle stay on audio;
//   - when ctx allows expansion, opening a never-opened root container triggers
//     its single-flight, error-backed-off container expansion once;
//   - child containers are first read without expansion to avoid storms, and
//     only if zero playable leaves were stored are at most
//     maxGrandchildAlbumExpands empty child containers expanded until playable
//     leaves are found.
func (s *Server) metadataGrandchildrenOf(ctx context.Context, pr *Request, parent *frontend.Title) ([]frontend.Title, error) {
	if parent == nil {
		return nil, frontend.ErrNotFound
	}
	if !s.isExpKindKey(parent.Key) {
		return s.metadataGrandchildren(ctx, pr, parent.Key)
	}
	base, _ := s.kindSectionBaseForTitle(ctx, parent)
	excludeVideo := base == plexBaseArtist || (parent.MediaClass != "" && parent.MediaClass != frontend.MediaClassVideo)

	children, err := s.kindChildrenForParent(ctx, pr, parent)
	if err != nil {
		return nil, err
	}
	noExpandCtx := frontend.WithNoContainerExpand(ctx)
	var out []frontend.Title
	var emptyContainers []frontend.Title
	var walk func(walkCtx context.Context, items []frontend.Title, depth int, recordEmpty bool) error
	walk = func(walkCtx context.Context, items []frontend.Title, depth int, recordEmpty bool) error {
		for _, ch := range items {
			if err := ctx.Err(); err != nil {
				return err
			}
			if excludeVideo && ch.MediaClass == frontend.MediaClassVideo {
				continue
			}
			spokenAlbum := s.isSpokenAlbum(ctx, &ch)
			if ch.Type != frontend.TypeShow && ch.Type != frontend.TypeSeason && !spokenAlbum {
				out = append(out, ch)
				if len(out) >= maxExpand {
					out = out[:maxExpand]
					return nil
				}
				continue
			}
			if depth >= maxPluginExpandDepth {
				continue
			}
			before := len(out)
			var sub []frontend.Title
			var serr error
			if spokenAlbum {
				sub, serr = s.kindChildrenForParent(walkCtx, pr, &ch)
			} else {
				sub, serr = s.kindChildren(walkCtx, pr, ch.Key)
			}
			if serr != nil {
				continue
			}
			if err := walk(noExpandCtx, sub, depth+1, false); err != nil {
				return err
			}
			if len(out) >= maxExpand {
				out = out[:maxExpand]
				return nil
			}
			if recordEmpty && len(out) == before {
				emptyContainers = append(emptyContainers, ch)
			}
		}
		return nil
	}
	if err := walk(noExpandCtx, children, 1, true); err != nil {
		return nil, err
	}
	// If the root container expansion populated child container shells without
	// leaves yet and this request explicitly permits expansion, expand a
	// bounded number of empty child containers until leaves arrive.
	if len(out) == 0 && len(emptyContainers) > 0 && !frontend.NoContainerExpand(ctx) {
		limit := min(len(emptyContainers), maxGrandchildAlbumExpands)
		for _, ch := range emptyContainers[:limit] {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			sub, serr := s.kindChildren(ctx, pr, ch.Key)
			if serr != nil {
				continue
			}
			if err := walk(noExpandCtx, sub, 2, false); err != nil {
				return nil, err
			}
			if len(out) > 0 {
				break
			}
		}
	}
	return out, nil
}

// showEpisodes memoises shows' episodes for one response, so a show page
// counts its leaves, groups its seasons and picks On Deck from one load
// rather than one per feature and per season.
type showEpisodes map[frontend.RatingKey]showEpisodeList

type showEpisodeList struct {
	eps []frontend.Title
	err error
}

// episodesOfShow is metadataGrandchildren through memo (nil: not memoised).
func (s *Server) episodesOfShow(ctx context.Context, pr *Request, memo showEpisodes, show frontend.RatingKey) ([]frontend.Title, error) {
	if l, ok := memo[show]; ok {
		return l.eps, l.err
	}
	eps, err := s.metadataGrandchildren(ctx, pr, show)
	if memo != nil {
		memo[show] = showEpisodeList{eps, err}
	}
	return eps, err
}

// presentedSeasons groups a show's episodes by the season the viewer sees
// them in: their episode-order group, else their own season. Each group is
// what metadataChildren returns for that season.
func (s *Server) presentedSeasons(ctx context.Context, pr *Request, show frontend.RatingKey, eps []frontend.Title) map[int][]frontend.Title {
	grouped := false
	if s.episodeOrder() != nil {
		g, err := s.episodeOrder().Grouped(ctx, pr.User, []frontend.RatingKey{show})
		// If preferences cannot be read, ask for each episode's position.
		grouped = err != nil || g[show]
	}
	out := map[int][]frontend.Title{}
	for _, e := range eps {
		n := e.Season
		if grouped && viewerEpisodeOrder(&e) {
			if season, _, _, ok := s.episodeOrder().Position(ctx, pr.User, e.Key); ok {
				n = season
			}
		}
		out[n] = append(out[n], e)
	}
	return out
}

// episodeOrderView is a list's episode-order presentation, resolved before
// its items render. If preferences cannot be read, grouped is nil and each
// title consults the service itself. Detail pages still resolve show counts.
type episodeOrderView struct {
	detailedShows bool                        // detail pages still resolve canonical visible season counts
	grouped       map[frontend.RatingKey]bool // shows with an alternate episode group
	children      map[frontend.RatingKey]int  // visible children of those shows
}

// episodeOrderList resolves a list's episode orders in one preference query.
// Only shows with an alternate group load their layouts, concurrently; the
// rest keep the catalogue's season counts, so a row of shows never loads
// seasons tile by tile (each possibly a TMDB fetch). Loading a grouped show's
// children also caches the layout its episodes' positions come from.
func (s *Server) episodeOrderList(ctx context.Context, pr *Request, ts []frontend.Title, detail bool) episodeOrderView {
	var v episodeOrderView
	if s.episodeOrder() == nil {
		return v
	}
	var shows []frontend.RatingKey
	seen := map[frontend.RatingKey]bool{}
	for i := range ts {
		t := &ts[i]
		if (t.Type != frontend.TypeShow && t.Type != frontend.TypeEpisode) || !viewerEpisodeOrder(t) {
			continue
		}
		if k := titleShow(t); k != 0 && !seen[k] {
			seen[k] = true
			shows = append(shows, k)
		}
	}
	grouped, err := s.episodeOrder().Grouped(ctx, pr.User, shows)
	if err != nil {
		s.log.Warn("load episode orders", "err", err)
		return v
	}
	v.grouped, v.children = grouped, map[frontend.RatingKey]int{}
	if detail {
		v.detailedShows = true
		return v
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for k := range grouped {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// A cancelled request starts no further layout loads.
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			if kids, e := s.metadataChildren(ctx, pr, k); e == nil {
				n := len(s.visibleTitles(ctx, pr.User, kids))
				mu.Lock()
				v.children[k] = n
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	return v
}

// Viewer-specific TMDB groups only supplement an aired catalogue order.
func viewerEpisodeOrder(t *frontend.Title) bool {
	return !t.Key.IsPluginKey() && !t.Key.IsLocalPersonalKey() && (t.EpisodeOrder.Source == "" ||
		t.EpisodeOrder.Source == frontend.MetadataTMDB && t.EpisodeOrder.Kind == frontend.OrderAired)
}

func virtualPlexSeason(t *frontend.Title) bool {
	return t.Type == frontend.TypeSeason && t.Season >= 9000 && !t.Key.Allocated() && viewerEpisodeOrder(t)
}

// applyEpisodeOrder presents the viewer's TMDB group while retaining the
// episode's stable identity for playback and watch history.
func (s *Server) applyEpisodeOrder(ctx context.Context, pr *Request, t *frontend.Title, m *model.Metadata, v episodeOrderView) {
	if s.episodeOrder() == nil || !viewerEpisodeOrder(t) {
		return
	}
	if t.Type == frontend.TypeShow {
		if v.grouped != nil && !v.detailedShows {
			if n, ok := v.children[t.Key]; ok {
				m.ChildCount = model.Ptr(n)
			}
			return
		}
		if kids, e := s.metadataChildren(ctx, pr, t.Key); e == nil {
			m.ChildCount = model.Ptr(len(s.visibleTitles(ctx, pr.User, kids)))
		}
		return
	}
	if virtualPlexSeason(t) {
		m.GUID = "local://episode-order/" + t.Key.String()
		m.Index = model.Ptr(t.Season - 8999)
		return
	}
	if t.Type != frontend.TypeEpisode || v.grouped != nil && !v.grouped[titleShow(t)] {
		return
	}
	season, index, name, ok := s.episodeOrder().Position(ctx, pr.User, t.Key)
	if !ok {
		return
	}
	parent := viewerSeasonKey(t, season)
	if parent == 0 {
		return
	}
	m.Index = model.Ptr(index)
	m.ParentIndex = model.Ptr(season)
	if season >= 9000 {
		m.ParentIndex = model.Ptr(season - 8999)
	}
	m.ParentTitle = name
	m.ParentRatingKey = parent.String()
	m.ParentKey = "/library/metadata/" + parent.String()
	m.ParentThumb = "/library/metadata/" + titleShow(t).String() + "/thumb"
	// A group is local presentation metadata, not an invented TMDB season.
	m.ParentGUID = "local://episode-order/" + parent.String()
}

// A viewer group creates virtual seasons in a TMDB show's packed namespace.
func viewerSeasonKey(t *frontend.Title, season int) frontend.RatingKey {
	if t.ShowIDs.TMDB > 0 {
		return frontend.SeasonKey(t.ShowIDs.TMDB, season)
	}
	return 0
}

func (s *Server) presentedParent(ctx context.Context, pr *Request, t *frontend.Title) frontend.RatingKey {
	if t.Type == frontend.TypeEpisode && viewerEpisodeOrder(t) && s.episodeOrder() != nil {
		if n, _, _, ok := s.episodeOrder().Position(ctx, pr.User, t.Key); ok {
			if parent := viewerSeasonKey(t, n); parent != 0 {
				return parent
			}
		}
	}
	return titleParent(t)
}
