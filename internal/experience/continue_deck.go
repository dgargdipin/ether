package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
)

// ContinueDeck owns request-scoped history candidate selection. Loads may use
// lightweight episode records; selection always restores full metadata before
// checking availability or returning a title to a caller's visibility policy.
// It is used serially within one viewer request, never shared between viewers.
type ContinueDeck struct {
	LoadStoredHome      func(context.Context, []core.RatingKey) (map[core.RatingKey][]core.Title, map[core.RatingKey]core.WatchStatus, bool)
	PrepareOrder        func(context.Context, []core.RatingKey) context.Context
	Load                func(context.Context, []core.RatingKey) (map[core.RatingKey][]core.Title, map[core.RatingKey]core.WatchStatus)
	Order               func(context.Context, core.RatingKey, []core.Title) ([]core.Title, error)
	Hydrate             func(context.Context, []core.RatingKey) []core.Title
	Unavailable         func(context.Context, *core.Title) bool
	PrepareAvailability func(context.Context, []core.Title) func(*core.Title) bool
	PrepareFallback     func(context.Context, []core.RatingKey) context.Context
	// Fallback receives an ordered batch when state loading failed; it must
	// retain that snapshot while retrying state rather than reloading episodes.
	Fallback    func(context.Context, core.RatingKey, []core.Title, bool) (*core.Title, map[core.RatingKey]core.WatchStatus)
	episodes    map[core.RatingKey][]core.Title
	states      map[core.RatingKey]core.WatchStatus
	resolved    map[core.RatingKey]*core.Title
	unavailable func(*core.Title) bool
	storedHome  bool
}

func (d *ContinueDeck) full(ctx context.Context, t *core.Title) *core.Title {
	if t == nil {
		return nil
	}
	if full, ok := d.resolved[t.Key]; ok {
		return full
	}
	for _, full := range d.Hydrate(ctx, []core.RatingKey{t.Key}) {
		d.resolved[full.Key] = &full
	}
	return d.resolved[t.Key]
}

// Prepare applies presentation to the actual batch, so cache invalidation
// between reads cannot restore hidden specials or discard episode ordering.
// Pass the returned context to Select for the same history window.
func (d *ContinueDeck) Prepare(ctx context.Context, shows []core.RatingKey) context.Context {
	selectCtx := ctx
	d.resolved = map[core.RatingKey]*core.Title{}
	d.unavailable = nil
	d.storedHome = false
	if d.LoadStoredHome != nil {
		d.episodes, d.states, d.storedHome = d.LoadStoredHome(ctx, shows)
		if d.storedHome {
			for _, episodes := range d.episodes {
				for i := range episodes {
					d.resolved[episodes[i].Key] = &episodes[i]
				}
			}
			d.prepareStoredAvailability(ctx)
			return selectCtx
		}
	}
	d.episodes, d.states = d.Load(ctx, shows)
	if d.Order != nil {
		if d.PrepareOrder != nil && len(d.episodes) > 0 {
			keys := make([]core.RatingKey, 0, len(d.episodes))
			for key := range d.episodes {
				keys = append(keys, key)
			}
			ctx = d.PrepareOrder(ctx, keys)
		}
		for show, eps := range d.episodes {
			ordered, err := d.Order(ctx, show, eps)
			if err != nil {
				delete(d.episodes, show)
				continue
			}
			d.episodes[show] = ordered
		}
	}
	var keys []core.RatingKey
	for _, eps := range d.episodes {
		if t := ShowOnDeck(eps, d.states, func(*core.Title) bool { return false }); t != nil {
			keys = append(keys, t.Key)
		}
	}
	titles := d.Hydrate(ctx, keys)
	for _, k := range keys {
		d.resolved[k] = nil
	}
	for _, t := range titles {
		d.resolved[t.Key] = &t
	}
	if d.PrepareAvailability != nil {
		d.unavailable = d.PrepareAvailability(ctx, titles)
	}
	if d.PrepareFallback != nil {
		var missing []core.RatingKey
		for _, show := range shows {
			if _, covered := d.episodes[show]; !covered {
				missing = append(missing, show)
			}
		}
		if len(missing) > 1 {
			return d.PrepareFallback(selectCtx, missing)
		}
	}
	return selectCtx
}

// Check the first successor across all shows, then batch the alternatives
// only for shows whose first successor is held by availability.
func (d *ContinueDeck) prepareStoredAvailability(ctx context.Context) {
	if d.PrepareAvailability == nil || d.states == nil {
		return
	}
	first := make(map[core.RatingKey]*core.Title)
	var titles []core.Title
	for show, eps := range d.episodes {
		if ep := ShowOnDeck(eps, d.states, nil); ep != nil && !d.states[ep.Key].CurrentResume() {
			first[show] = ep
			titles = append(titles, *ep)
		}
	}
	if len(titles) == 0 {
		return
	}
	available := make(map[core.RatingKey]bool, len(titles))
	unavailable := d.PrepareAvailability(ctx, titles)
	var alternatives []core.Title
	for show, ep := range first {
		if unavailable(ep) {
			alternatives = append(alternatives, d.episodes[show]...)
		} else {
			available[ep.Key] = true
		}
	}
	if len(alternatives) > 0 {
		unavailable = d.PrepareAvailability(ctx, alternatives)
		for i := range alternatives {
			ep := &alternatives[i]
			available[ep.Key] = !unavailable(ep)
		}
	}
	d.unavailable = func(t *core.Title) bool { return !available[t.Key] }
}

func (d *ContinueDeck) Select(ctx context.Context, show core.RatingKey) (*core.Title, map[core.RatingKey]core.WatchStatus) {
	if eps, ok := d.episodes[show]; ok && d.states != nil {
		// Recency must come only from this show's state, not its batch neighbors.
		states := make(map[core.RatingKey]core.WatchStatus, len(eps))
		for _, ep := range eps {
			if st, ok := d.states[ep.Key]; ok {
				states[ep.Key] = st
			}
		}
		selected := ShowOnDeck(eps, states, func(t *core.Title) bool {
			full := d.full(ctx, t)
			if full == nil {
				return true
			}
			if d.unavailable != nil {
				return d.unavailable(full)
			}
			return !d.storedHome && d.Unavailable(ctx, full)
		})
		return d.full(ctx, selected), states
	}
	if d.storedHome {
		return nil, nil
	}
	eps, prepared := d.episodes[show]
	return d.Fallback(ctx, show, eps, prepared)
}

// ContinueFilter composes persisted removals with optional personal preferences.
// Surfaces can omit the composed filter for library-scoped resume listings.
func ContinueFilter(state core.State, personal func(context.Context, *core.User, []core.Title) []core.Title) func(context.Context, *core.User, []core.Title) []core.Title {
	return func(ctx context.Context, viewer *core.User, items []core.Title) []core.Title {
		filtered, ok := (Continue{State: state}).filterHidden(ctx, viewer, items)
		if !ok {
			return nil
		}
		if personal != nil {
			return personal(ctx, viewer, filtered)
		}
		return filtered
	}
}

// filterHidden applies persisted viewer removals before optional personal
// preferences on every surface. A failed read must not redisplay removed items.
func (c Continue) filterHidden(ctx context.Context, viewer *core.User, items []core.Title) ([]core.Title, bool) {
	hidden, ok := c.State.(interface {
		ContinueHidden(context.Context, int64, []core.RatingKey) (map[core.RatingKey]bool, error)
	})
	if !ok {
		return items, true
	}
	if viewer == nil {
		return nil, false
	}
	keys := make([]core.RatingKey, 0, len(items))
	for _, item := range items {
		key := item.Key
		if item.Type == core.TypeEpisode {
			if show := seriesOfTitle(item); show != 0 {
				key = show
			}
		}
		keys = append(keys, key)
	}
	blocked, err := hidden.ContinueHidden(ctx, viewer.ID, keys)
	if err != nil {
		return nil, false
	}
	out := items[:0]
	for i, item := range items {
		if !blocked[keys[i]] {
			out = append(out, item)
		}
	}
	return out, true
}
