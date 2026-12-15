package app

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/plugins/clientlaunch"
)

type pluginItemActivity struct {
	ref core.ItemRef
	at  time.Time
}

// recentPluginActivity is the shared activity order for Continue playing and
// the plugin-owned view of a viewer's history.
func (a *App) recentPluginActivity(ctx context.Context, viewer int64, pluginID string) ([]pluginItemActivity, error) {
	watched, err := a.pluginsRT.pluginitems.WatchActivity(ctx, viewer, pluginID)
	if err != nil {
		return nil, err
	}
	launched, err := a.pluginsRT.launchResume.Activity(ctx, viewer, pluginID)
	if err != nil {
		var partial *clientlaunch.PartialResumeActivityError
		if !errors.As(err, &partial) {
			return nil, err
		}
		a.log.Warn("Could not read all resume activity", "viewer", viewer, "plugin", pluginID, "err", partial)
	}
	return orderPluginActivity(pluginID, watched, launched), nil
}

func orderPluginActivity(pluginID string, watched, launched map[core.ItemRef]time.Time) []pluginItemActivity {
	for ref, at := range launched {
		if at.After(watched[ref]) {
			watched[ref] = at
		}
	}
	items := make([]pluginItemActivity, 0, len(watched))
	for ref, at := range watched {
		if pluginID == "" || ref.Plugin() == pluginID {
			items = append(items, pluginItemActivity{ref, at})
		}
	}
	slices.SortFunc(items, func(a, b pluginItemActivity) int {
		if order := b.at.Compare(a.at); order != 0 {
			return order
		}
		return cmp.Compare(a.ref, b.ref)
	})
	return items
}

func (a *App) ownItemHistory(ctx context.Context, pluginID string, viewer int64, limit, offset int) (json.RawMessage, error) {
	if viewer <= 0 || pluginID == "" || limit <= 0 || limit > 200 || offset < 0 || offset > 2000 {
		return nil, core.ErrNotFound
	}
	items, err := a.recentPluginActivity(ctx, viewer, pluginID)
	if err != nil {
		return nil, err
	}
	type entry struct {
		ID        string    `json:"id"`
		Kind      string    `json:"kind"`
		Level     string    `json:"level"`
		WatchedAt time.Time `json:"watchedAt"`
	}
	out := make([]entry, 0, min(limit, len(items)))
	visible := a.adapterKindVisible()
	for start := 0; start < len(items) && len(out) < limit; start += 100 {
		batch := items[start:min(start+100, len(items))]
		byKind := make(map[string][]string)
		for _, activity := range batch {
			ref := activity.ref
			byKind[ref.Kind()] = append(byKind[ref.Kind()], ref.External())
		}
		allowed := make(map[core.ItemRef]bool)
		for kind, ids := range byKind {
			filtered, err := visible(ctx, pluginID, viewer, kind, ids)
			if err != nil {
				return nil, err
			}
			for _, id := range filtered {
				allowed[core.NewItemRef(pluginID, kind, id)] = true
			}
		}
		for _, activity := range batch {
			if !allowed[activity.ref] {
				continue
			}
			if offset > 0 {
				offset--
				continue
			}
			item, _, err := a.pluginsRT.pluginitems.GetByRef(ctx, activity.ref)
			if err != nil {
				continue
			}
			out = append(out, entry{activity.ref.External(), activity.ref.Kind(), item.Level, activity.at.UTC()})
			if len(out) == limit {
				break
			}
		}
	}
	return json.Marshal(out)
}
