package frontend

import (
	"context"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// SeriesNextUpLimit is the indexed window for one series' next-up listing.
// The lookup is keyed by the series, never the library.
const SeriesNextUpLimit = 1000

// SeriesNextUpQuery is the bounded children request for one series' episodes.
func SeriesNextUpQuery() ItemQuery {
	return ItemQuery{Recursive: true, Types: []MediaType{core.TypeEpisode}, Limit: SeriesNextUpLimit, RegularEpisodesOnly: true}
}

// SeriesNextUp selects that series' next regular episode. Specials are skipped.
// When resumable, an in-progress episode wins; otherwise the first unwatched
// episode after the last completed one is returned, or S1E1 when none are watched.
// Episodes of any other series are ignored.
func SeriesNextUp(eps []Title, st map[RatingKey]WatchStatus, series RatingKey, resumable bool, unavailable func(*Title) bool) *Title {
	return SelectNextEpisode(regularSeriesEpisodes(eps, series), st, resumable, unavailable)
}

// IsTVEpisode distinguishes TV episodes from plugin items projected as episodes.
func IsTVEpisode(t *Title) bool {
	return t != nil && t.Type == TypeEpisode && (!t.Key.IsPluginKey() ||
		(t.Key.IsPluginItemKey() && t.MediaClass == MediaClassVideo && t.MediaRole == MediaRoleEpisode))
}

// SelectNextEpisode selects from episodes in the viewer's order. It resumes
// the most recently viewed unfinished episode, or starts after the most
// recently completed one.
func SelectNextEpisode(eps []Title, st map[RatingKey]WatchStatus, resumable bool, unavailable func(*Title) bool) *Title {
	var selection nextEpisodeSelection
	start := 0
	for i := range eps {
		selection.add(&eps[i], st[eps[i].Key], resumable)
		if selection.completed == &eps[i] {
			start = i + 1
		}
	}
	if selection.resume != nil || unavailable == nil {
		return selection.next()
	}
	for i := start; i < len(eps); i++ {
		ep := &eps[i]
		if ep.Season > 0 && ep.Episode > 0 && !st[ep.Key].ContinueFinished() && !unavailable(ep) {
			return ep
		}
	}
	return nil
}

// nextEpisodeSelection consumes episodes in presentation order, retaining the
// latest completion, its first eligible successor, and the best resume.
type nextEpisodeSelection struct {
	completed, resume, successor *Title
	completedState, resumeState  WatchStatus
}

func (s *nextEpisodeSelection) add(ep *Title, ws WatchStatus, resumable bool) {
	if ep.Season == 0 && IsTVEpisode(ep) {
		return
	}
	ws.Key = ep.Key
	if resumable && ws.MoreRecentResume(s.resumeState) {
		s.resume, s.resumeState = ep, ws
	}
	if ws.ContinueFinished() {
		if s.completed == nil || !ws.LastViewedAt.Before(s.completedState.LastViewedAt) {
			s.completed, s.completedState, s.successor = ep, ws, nil
		}
	} else if s.successor == nil && ep.Season > 0 && ep.Episode > 0 {
		s.successor = ep
	}
}

func (s *nextEpisodeSelection) next() *Title {
	if s.resume != nil {
		return s.resume
	}
	return s.successor
}

// LoadSeriesNextUp loads one series' episodes through exp.Children and selects
// the next episode. Children is invoked only with that series key.
func LoadSeriesNextUp(ctx context.Context, exp Experience, viewer *Viewer, device Device, series RatingKey, resumable bool) (*Title, error) {
	return loadSeriesNextUp(ctx, exp, viewer, device, series, resumable, false, false)
}

// LoadSeriesNextUpWithOrder allows a film after the latest completed episode.
func LoadSeriesNextUpWithOrder(ctx context.Context, exp Experience, viewer *Viewer, device Device, series RatingKey, resumable, mixed bool) (*Title, error) {
	return loadSeriesNextUp(ctx, exp, viewer, device, series, resumable, true, mixed)
}

func loadSeriesNextUp(ctx context.Context, exp Experience, viewer *Viewer, device Device, series RatingKey, resumable, curated, mixed bool) (*Title, error) {
	if exp == nil || series == 0 || (series.Kind() != KindShow && !series.IsPluginItemKey()) {
		return nil, nil
	}
	q := SeriesNextUpQuery()
	if series.IsPluginItemKey() {
		q.ChildScanLimit = SeriesNextUpLimit
		q.SuppressExpand = true
	}
	if !series.IsPluginItemKey() {
		q.Sort = core.SortEpisodeSequence
		q.NoTotal = true
	}
	var selection nextEpisodeSelection
	for {
		page, err := exp.Children(ctx, viewer, device, series, q)
		if err != nil {
			return nil, err
		}
		episodes := regularSeriesEpisodes(page.Items, series)
		if len(episodes) > 0 {
			keys := make([]RatingKey, 0, len(episodes))
			for _, title := range episodes {
				keys = append(keys, title.Key)
			}
			state, err := exp.UserData(ctx, viewer, keys)
			if err != nil {
				return nil, err
			}
			for i := range episodes {
				selection.add(&episodes[i], state[episodes[i].Key], resumable)
			}
		}
		if series.IsPluginItemKey() {
			// Plugin trees retain their existing remote expansion budget.
			break
		}
		consumed := len(page.Items)
		if !page.TotalExact && page.Total >= q.Offset+q.Limit {
			// An indexed window can lose items to the final visibility check.
			consumed = max(consumed, q.Limit)
		}
		q.Offset += consumed
		if consumed == 0 || (page.TotalExact && q.Offset >= page.Total) || (!page.TotalExact && consumed < q.Limit) {
			break
		}
	}
	next := selection.next()
	if !curated || selection.resume != nil || selection.completed == nil {
		return next, nil
	}
	last := selection.completed.Key
	successor, handled := WatchOrderNext(ctx, exp, viewer, last, mixed)
	if !handled {
		return next, nil
	}
	if successor != nil && successor.Type == TypeEpisode && successor.Season == 0 {
		return next, nil
	}
	if successor == nil || successor.Type != TypeMovie {
		return successor, nil
	}
	filmState, err := exp.UserData(ctx, viewer, []RatingKey{successor.Key})
	if err != nil {
		return nil, err
	}
	film := filmState[successor.Key]
	if film.ContinueFinished() && !film.LastViewedAt.Before(selection.completedState.LastViewedAt) {
		following, _ := WatchOrderNext(ctx, exp, viewer, successor.Key, mixed)
		if following != nil && following.Type == TypeEpisode && following.Season == 0 {
			return next, nil
		}
		return following, nil
	}
	return successor, nil
}

func regularSeriesEpisodes(eps []Title, series RatingKey) []Title {
	out := make([]Title, 0, len(eps))
	for _, ep := range eps {
		if ep.Key.Kind() != KindEpisode && !(ep.Key.IsPluginItemKey() && ep.Type == core.TypeEpisode && ep.ShowKey == series) {
			continue
		}
		// Use the presented season so explicitly interleaved episodes stay in order.
		if ep.Season == 0 || (!ep.Released.IsZero() && ep.Released.After(time.Now())) {
			continue
		}
		if ep.Type != "" && ep.Type != core.TypeEpisode {
			continue
		}
		show := ep.ShowKey
		if show == 0 {
			show = ep.Key.Parent().Parent()
		}
		if series != 0 && show != series {
			continue
		}
		if ep.Type == "" {
			ep.Type = core.TypeEpisode
		}
		out = append(out, ep)
	}
	slices.SortStableFunc(out, core.CompareEpisodeSequence)
	return out
}
