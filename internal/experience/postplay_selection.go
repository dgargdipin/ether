package experience

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// PostPlaySelection preserves the established owner selection semantics while
// restricted viewers use inherited visibility before deduplication and limits.
// Unrestricted is a trusted host policy decision, never a request option.
type PostPlaySelection struct {
	Visibility   Visibility
	Unrestricted bool
	Picks        func(context.Context, int) []core.PostPlayPick
	Related      func(context.Context, int) ([]core.Hub, error)
}

func (s PostPlaySelection) Row(ctx context.Context, viewer *core.User, count int, seen map[core.RatingKey]bool) PostPlayRow {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if !s.Unrestricted {
		return LoadPostPlay(ctx, viewer, s.Visibility, count, seen, s.Picks)
	}
	picks := s.Picks(ctx, count)
	items := make([]core.Title, 0, len(picks))
	for _, pick := range picks {
		if !seen[pick.Title.Key] {
			seen[pick.Title.Key] = true
			items = append(items, pick.Title)
		}
	}
	kept := items[:0:0]
	for _, item := range items {
		if s.Visibility.TitleAllowedContext(ctx, viewer, &item) {
			kept = append(kept, item)
		}
	}
	return PostPlayRow{Purpose: "recommendation", Items: kept}
}

// PrepareRelatedRows reads candidates while the picks are loading. Apply
// policy and deduplication later, when the higher-priority keys are known.
func (s PostPlaySelection) PrepareRelatedRows(ctx context.Context, viewer *core.User, count int) func(map[core.RatingKey]bool) ([]core.Hub, error) {
	if s.Related == nil {
		return func(map[core.RatingKey]bool) ([]core.Hub, error) { return nil, nil }
	}
	ctx = core.WithCatalogViewer(ctx, viewer)
	sourceCtx := ctx
	cancel := func() {}
	if deadline, ok := ctx.Deadline(); ok {
		sourceCtx, cancel = context.WithDeadline(ctx, deadline.Add(-time.Until(deadline)/4))
	}
	load := s.Related
	hubs, err := load(sourceCtx, count)
	cancel()
	s.Related = func(ctx context.Context, fetch int) ([]core.Hub, error) {
		if fetch == count {
			return hubs, err
		}
		sourceCtx := ctx
		cancel := func() {}
		if deadline, ok := ctx.Deadline(); ok {
			sourceCtx, cancel = context.WithDeadline(ctx, deadline.Add(-time.Until(deadline)/2))
		}
		next, err := load(sourceCtx, fetch)
		expired := sourceCtx.Err() != nil
		cancel()
		if err != nil || expired {
			// The first page is still usable if the backfill timed out.
			return hubs, nil
		}
		hubs = next
		return hubs, nil
	}
	return func(seen map[core.RatingKey]bool) ([]core.Hub, error) {
		return s.RelatedRows(ctx, viewer, count, seen)
	}
}

func (s PostPlaySelection) RelatedRows(ctx context.Context, viewer *core.User, count int, seen map[core.RatingKey]bool) ([]core.Hub, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if s.Related == nil {
		return nil, nil
	}
	if s.Unrestricted {
		hubs, err := s.Related(ctx, count)
		if err != nil {
			return nil, err
		}
		var out []core.Hub
		for _, hub := range hubs {
			items := hub.Items[:0:0]
			for _, item := range hub.Items {
				if !seen[item.Key] {
					seen[item.Key] = true
					items = append(items, item)
				}
			}
			if len(items) > 0 {
				hub.Items = items
				out = append(out, hub)
			}
		}
		return out, nil
	}
	var hubs []core.Hub
	rows, err := LoadRelated(ctx, viewer, s.Visibility, count, seen, func(ctx context.Context, fetch int) ([]RelatedCandidate, error) {
		var err error
		hubs, err = s.Related(ctx, fetch)
		if err != nil {
			return nil, err
		}
		rows := make([]RelatedCandidate, len(hubs))
		for i, hub := range hubs {
			rows[i] = RelatedCandidate{Index: i, Items: hub.Items}
		}
		return rows, nil
	})
	if err != nil {
		return nil, err
	}
	var out []core.Hub
	for _, row := range rows {
		hub := hubs[row.Index]
		hub.Items = row.Items
		out = append(out, hub)
	}
	return out, nil
}
