package experience

import (
	"context"
	"sort"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	watchstate "github.com/braedonsaunders/ether/internal/state"
)

// Continue coordinates resume and next-episode selection using viewer-scoped dependencies.
type Continue struct {
	// ShowOnDeck provides the surface-specific selector for history-eligible shows.
	ShowOnDeck func(context.Context, core.RatingKey) (*core.Title, map[core.RatingKey]core.WatchStatus)
	// PrepareShowOnDeck batches the history candidates before selection. It
	// must preserve ShowOnDeck's per-show state and episode ordering.
	PrepareShowOnDeck func(context.Context, []core.RatingKey)
	// PrefetchTitles, when set, loads titles Visible will look up (the
	// walk's shows) in one batch for the rest of the request.
	PrefetchTitles func(context.Context, []core.RatingKey)

	Filter       func(context.Context, *core.User, []core.Title) []core.Title
	State        core.State
	EpisodeOrder interface {
		Grouped(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error)
	}
	Now           func() time.Time
	Grandchildren func(context.Context, core.RatingKey) ([]core.Title, error)
	NextEpisode   func(context.Context, core.RatingKey) (*core.Title, error)
	// NextEpisodes, when set, is NextEpisode for several episodes at once
	// (absent keys have none); it must agree with NextEpisode.
	NextEpisodes       func(context.Context, []core.RatingKey) (map[core.RatingKey]*core.Title, error)
	Visible            func(context.Context, *core.User, *core.Title) bool
	SameDayUnavailable func(context.Context, *core.Title) bool
	GetTitles          func(context.Context, []core.RatingKey) []core.Title
	SectionAllowed     func(*core.User, core.MediaType) bool
	OnError            func(error)
	FavoriteShows      func(context.Context, *core.User) (map[core.RatingKey]bool, error)
	// FavoriteShowsFor checks only the already-visible candidate series.
	FavoriteShowsFor func(context.Context, *core.User, []core.RatingKey) (map[core.RatingKey]bool, error)
	// Unrestricted is a trusted policy capability; nil fails closed. It is
	// supplied only when the catalogue and policy authorize the legacy path.
	Unrestricted func(*core.User) bool
}

func seriesOfTitle(t core.Title) core.RatingKey {
	if t.Type == core.TypeShow {
		return t.Key
	}
	if t.ShowKey != 0 {
		return t.ShowKey
	}
	if t.Type == core.TypeSeason {
		return t.Key.Parent()
	}
	return t.EpisodeShowKey()
}

func (c Continue) appendNext(ctx context.Context, viewer *core.User, titles []core.Title, state map[core.RatingKey]core.WatchStatus, limit int) []core.Title {
	ctx = core.WithCatalogViewer(ctx, viewer)
	// Prefer one completed anchor per series, so a binge or movie history
	// cannot crowd older unfinished shows out of the bounded candidate list.
	var history []core.HistoryEntry
	var err error
	if source, ok := c.State.(interface {
		ContinueSeriesHistory(context.Context, int64, int) ([]core.HistoryEntry, error)
	}); ok {
		history, err = source.ContinueSeriesHistory(ctx, viewer.ID, 200)
	} else {
		history, err = c.State.History(ctx, viewer.ID, time.Time{}, 200)
	}
	if err != nil {
		return titles
	}
	seen := map[core.RatingKey]bool{}
	for _, t := range titles {
		if t.Type == core.TypeEpisode {
			seen[seriesOfTitle(t)] = true
		}
	}
	showByEpisode := make(map[core.RatingKey]core.RatingKey, len(history))
	var unknown []core.RatingKey
	for _, h := range history {
		if !h.Completed || h.Key.Kind() != core.KindEpisode {
			continue
		}
		if h.Snapshot != nil && h.Snapshot.ShowKey != 0 {
			showByEpisode[h.Key] = h.Snapshot.ShowKey
		} else if show := h.Key.Parent().Parent(); show != 0 {
			showByEpisode[h.Key] = show
		} else {
			unknown = append(unknown, h.Key)
		}
	}
	if c.GetTitles != nil && len(unknown) > 0 {
		for _, title := range c.GetTitles(ctx, unknown) {
			showByEpisode[title.Key] = seriesOfTitle(title)
		}
	}
	var recent []core.HistoryEntry
	var keys, shows []core.RatingKey
	for _, h := range history {
		show := showByEpisode[h.Key]
		if !h.Completed || show == 0 || seen[show] {
			continue
		}
		seen[show] = true
		recent = append(recent, h)
		keys = append(keys, h.Key)
		shows = append(shows, show)
		if len(recent) >= min(max(limit, 1), 50) {
			break
		}
	}
	if c.PrefetchTitles != nil && len(shows) > 0 {
		c.PrefetchTitles(ctx, shows)
	}
	if c.ShowOnDeck != nil {
		if c.PrepareShowOnDeck != nil {
			c.PrepareShowOnDeck(ctx, shows)
		}
		for _, h := range recent {
			ep, states := c.ShowOnDeck(ctx, showByEpisode[h.Key])
			if ep == nil || !c.Visible(ctx, viewer, ep) || c.SameDayUnavailable(ctx, ep) {
				continue
			}
			st := states[ep.Key]
			if watchstate.ContinueFinished(st) {
				continue
			}
			for _, parentState := range states {
				if parentState.UpdatedAt.After(st.UpdatedAt) {
					st.UpdatedAt = parentState.UpdatedAt
				}
			}
			if st.LastViewedAt.Before(h.ViewedAt) {
				st.LastViewedAt = h.ViewedAt
			}
			state[ep.Key] = st
			titles = append(titles, *ep)
		}
		return titles
	}
	statuses, err := c.State.GetMany(ctx, viewer.ID, keys)
	if err != nil {
		return titles
	}
	grouped := map[core.RatingKey]bool{}
	if c.EpisodeOrder != nil {
		grouped, err = c.EpisodeOrder.Grouped(ctx, viewer, shows)
		if err != nil {
			return titles
		}
	}
	// Each show's first next episode and its watch state are read up front
	// in one batch; the walk below reads further only past a watched one.
	firstNext := map[core.RatingKey]*core.Title{}
	firstNextRead := false
	var walk []core.RatingKey
	for _, h := range recent {
		if ctx.Err() == nil && statuses[h.Key].ViewCount != 0 && !grouped[showByEpisode[h.Key]] {
			walk = append(walk, h.Key)
		}
	}
	if c.NextEpisodes != nil && len(walk) > 0 {
		if got, err := c.NextEpisodes(ctx, walk); err == nil {
			firstNext = got
			firstNextRead = true
		}
	} else {
		for _, k := range walk {
			if next, err := c.NextEpisode(ctx, k); err == nil && next != nil {
				firstNext[k] = next
			}
		}
	}
	var nextKeys []core.RatingKey
	for _, k := range walk {
		if next := firstNext[k]; next != nil {
			nextKeys = append(nextKeys, next.Key)
		}
	}
	nextStates := map[core.RatingKey]core.WatchStatus{}
	nextStatesRead := false
	if len(nextKeys) > 0 {
		if got, err := c.State.GetMany(ctx, viewer.ID, nextKeys); err == nil {
			nextStates = got
			nextStatesRead = true
		}
	}
	for _, h := range recent {
		if ctx.Err() != nil {
			break
		}
		if statuses[h.Key].ViewCount == 0 {
			continue
		} // subsequently marked unwatched
		current := h.Key
		show := showByEpisode[h.Key]
		var ordered []core.Title
		if grouped[show] {
			eps, e := c.Grandchildren(ctx, show)
			if e != nil {
				continue
			}
			for i := range eps {
				if eps[i].Key == current {
					ordered = eps[i+1:]
					break
				}
			}
		}
		for n := 0; n < 32; n++ {
			var next *core.Title
			var nextErr error
			if grouped[show] {
				if n >= len(ordered) {
					break
				}
				next = &ordered[n]
			} else {
				if n == 0 && (firstNextRead || firstNext[current] != nil) {
					next = firstNext[current]
				} else {
					next, nextErr = c.NextEpisode(ctx, current)
				}
				if nextErr != nil || next == nil || next.Key == current {
					break
				}
			}
			current = next.Key
			if next.Season == 0 {
				continue
			}
			if !next.Released.IsZero() && next.Released.After(c.Now()) {
				break
			}
			if !c.Visible(ctx, viewer, next) || c.SameDayUnavailable(ctx, next) {
				break
			}
			st, ok := nextStates[next.Key]
			if (!ok && (!nextStatesRead || grouped[show])) || n > 0 {
				var e error
				if st, e = c.State.Get(ctx, viewer.ID, next.Key); e != nil {
					break
				}
			}
			if watchstate.ContinueFinished(st) {
				continue
			}
			st.Key = next.Key
			if st.LastViewedAt.Before(h.ViewedAt) {
				st.LastViewedAt = h.ViewedAt
			}
			state[next.Key] = st
			titles = append(titles, *next)
			break
		}
	}
	return titles
}

func (c Continue) InProgress(ctx context.Context, viewer *core.User, t core.MediaType, limit int) ([]core.Title, map[core.RatingKey]core.WatchStatus) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if c.State == nil || viewer == nil {
		return nil, nil
	}
	if c.Unrestricted != nil && c.Unrestricted(viewer) {
		sts, err := c.State.InProgress(ctx, viewer.ID, limit*2+10)
		if err != nil {
			if c.OnError != nil {
				c.OnError(err)
			}
			return nil, nil
		}
		return c.inProgressBatchMode(ctx, viewer, t, limit, sts, true)
	}
	// State exposes a limit rather than an offset, so widen the prefix only
	// while filtering leaves gaps. Bound work for viewers with large histories.
	request := limit*2 + 10
	maxRequest := max(request, 1000)
	var previous []core.Title
	var previousState map[core.RatingKey]core.WatchStatus
	for {
		sts, err := c.State.InProgress(ctx, viewer.ID, request)
		if err != nil {
			if c.OnError != nil {
				c.OnError(err)
			}
			return previous, previousState
		}
		out, state := c.inProgressBatch(ctx, viewer, t, limit, sts)
		if limit <= 0 || len(out) >= limit || len(sts) < request || request >= maxRequest || ctx.Err() != nil {
			return out, state
		}
		previous, previousState = out, state
		request = min(request*2, maxRequest)
	}
}

func (c Continue) inProgressBatch(ctx context.Context, viewer *core.User, t core.MediaType, limit int, sts []core.WatchStatus) ([]core.Title, map[core.RatingKey]core.WatchStatus) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	return c.inProgressBatchMode(ctx, viewer, t, limit, sts, false)
}

func (c Continue) inProgressBatchMode(ctx context.Context, viewer *core.User, t core.MediaType, limit int, sts []core.WatchStatus, unrestricted bool) ([]core.Title, map[core.RatingKey]core.WatchStatus) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	keys := make([]core.RatingKey, 0, len(sts))
	state := make(map[core.RatingKey]core.WatchStatus, len(sts))
	for _, st := range sts {
		if watchstate.ContinueFinished(st) {
			continue
		}
		keys = append(keys, st.Key)
		state[st.Key] = st
	}
	candidates := c.GetTitles(ctx, keys)
	// Visibility checks the episode's parent. Preload all parents once, just
	// as appendNext does for completed episodes, before checking candidates.
	if c.PrefetchTitles != nil {
		seen := map[core.RatingKey]bool{}
		var shows []core.RatingKey
		for _, title := range candidates {
			if title.ShowKey != 0 && !seen[title.ShowKey] {
				seen[title.ShowKey] = true
				shows = append(shows, title.ShowKey)
			}
		}
		if len(shows) > 0 {
			c.PrefetchTitles(ctx, shows)
		}
	}
	titles := make([]core.Title, 0, len(candidates))
	for i := range candidates {
		if _, ok := state[candidates[i].Key]; !ok {
			continue
		}
		allowed := unrestricted || c.Visible(ctx, viewer, &candidates[i])
		if allowed {
			titles = append(titles, candidates[i])
		}
	}
	// Resume unfinished media and advance completed series. A
	// completed episode has no offset, so InProgress alone loses the show.
	if t != core.TypeMovie {
		titles = c.appendNext(ctx, viewer, titles, state, limit)
	}
	sort.SliceStable(titles, func(i, j int) bool {
		a, b := state[titles[i].Key], state[titles[j].Key]
		if !a.LastViewedAt.Equal(b.LastViewedAt) {
			return a.LastViewedAt.After(b.LastViewedAt)
		}
		if !a.UpdatedAt.Equal(b.UpdatedAt) {
			return a.UpdatedAt.After(b.UpdatedAt)
		}
		return titles[i].Key < titles[j].Key
	})
	if c.FavoriteShowsFor != nil {
		seen := map[core.RatingKey]bool{}
		var keys []core.RatingKey
		for _, title := range titles {
			if title.Type != core.TypeEpisode {
				continue
			}
			key := seriesOfTitle(title)
			if !seen[key] {
				seen[key] = true
				keys = append(keys, key)
			}
		}
		if favorites, err := c.FavoriteShowsFor(ctx, viewer, keys); err == nil {
			PrioritizeFavoriteShows(titles, favorites)
		}
	} else if c.FavoriteShows != nil {
		if favorites, err := c.FavoriteShows(ctx, viewer); err == nil {
			PrioritizeFavoriteShows(titles, favorites)
		}
	}
	seenShows := map[core.RatingKey]bool{}
	out := titles[:0:0]
	for _, ti := range titles {
		if t != "" {
			want := t
			if t == core.TypeShow {
				want = core.TypeEpisode
			}
			if ti.Type != want {
				continue
			}
		}
		allowed := unrestricted || c.Visible(ctx, viewer, &ti)
		if !c.SectionAllowed(viewer, ti.Type) || !allowed {
			continue
		}
		if ti.Type == core.TypeEpisode {
			if show := seriesOfTitle(ti); show != 0 {
				if seenShows[show] {
					continue
				}
				seenShows[show] = true
			}
		}
		out = append(out, ti)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	if unrestricted {
		return out, state
	}
	visibleState := make(map[core.RatingKey]core.WatchStatus, len(out))
	for _, title := range out {
		visibleState[title.Key] = state[title.Key]
	}
	return out, visibleState
}

// PrioritizeFavoriteShows stably promotes episodes of favorite shows without changing order within groups.
func PrioritizeFavoriteShows(titles []core.Title, favorites map[core.RatingKey]bool) {
	if len(favorites) == 0 {
		return
	}
	sort.SliceStable(titles, func(i, j int) bool {
		favorite := func(t core.Title) bool {
			if t.Type != core.TypeEpisode {
				return false
			}
			return favorites[seriesOfTitle(t)]
		}
		return favorite(titles[i]) && !favorite(titles[j])
	})
}

// Row applies the viewer's Continue Watching preferences after resume selection.
func (c Continue) Row(ctx context.Context, viewer *core.User, kind core.MediaType, limit int) ([]core.Title, map[core.RatingKey]core.WatchStatus) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	items, state := c.InProgress(ctx, viewer, kind, limit)
	if c.Filter != nil {
		items = c.Filter(ctx, viewer, items)
	}
	return items, state
}

// Shelf selects one overflow candidate before applying preferences and the shelf limit.
func (c Continue) Shelf(ctx context.Context, viewer *core.User, kind core.MediaType, limit int) ([]core.Title, map[core.RatingKey]core.WatchStatus, bool) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	items, state := c.Row(ctx, viewer, kind, limit+1)
	more := len(items) > limit
	if more {
		items = items[:limit]
	}
	return items, state, more
}

// WithoutFilter returns a copy with the personal filter disabled (the
// unfiltered Continue Watching shelf path).
func (c Continue) WithoutFilter() frontend.Continue {
	c.Filter = nil
	return c
}
