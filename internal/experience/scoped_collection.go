package experience

import (
	"context"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// ScopedCollection selects upcoming members only through an enabled,
// viewer-and-device-scoped collection capability.
type ScopedCollection struct {
	Collections core.Collections
	Visibility  Visibility
	Now         func() time.Time
	// Unrestricted is a trusted host capability; nil enforces inherited policy.
	Unrestricted func(*core.User) bool
	// TitleAllowed overrides Visibility.TitleAllowed when the host adds
	// protocol-specific rating checks (e.g. Plex overlay ratings).
	TitleAllowed   func(context.Context, *core.User, *core.Title) bool
	PreloadRatings func(context.Context, *core.User, []core.Title) context.Context
	// Openable overrides released-member admission with the host's batched
	// openable-title check so ChildCount and Page share identical filtering.
	Openable func(context.Context, *core.User, []core.Title) []core.Title
}

func (s ScopedCollection) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s ScopedCollection) titleAllowed(ctx context.Context, viewer *core.User, title *core.Title) bool {
	if s.TitleAllowed != nil {
		return s.TitleAllowed(ctx, viewer, title) && s.Visibility.TitleAllowedContext(ctx, viewer, title)
	}
	return s.Visibility.TitleAllowedContext(ctx, viewer, title)
}

func (s ScopedCollection) Items(ctx context.Context, viewer *core.User, key core.RatingKey, deviceClass string) ([]core.Title, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	placeholders, ok := s.Collections.(core.CollectionPlaceholder)
	if !ok || !placeholders.AllowsPlaceholders(ctx, viewer, key, deviceClass) {
		return nil, core.ErrNotFound
	}
	page, err := s.Collections.Items(ctx, viewer, key, 0, 5000)
	if err != nil {
		return nil, err
	}
	unrestricted := s.Unrestricted != nil && s.Unrestricted(viewer)
	if s.Openable == nil && !unrestricted {
		return s.Visibility.UpcomingItems(ctx, viewer, page.Items, s.Now), nil
	}
	if s.PreloadRatings != nil {
		ctx = s.PreloadRatings(ctx, viewer, page.Items)
	}
	if !unrestricted {
		ctx = s.Visibility.PrepareLocalMovies(ctx, viewer, page.Items)
	}
	nowVal := s.now()
	allowed := make([]bool, len(page.Items))
	future := make([]bool, len(page.Items))
	var released []core.Title
	for i := range page.Items {
		title := &page.Items[i]
		if title.Released.IsZero() || !s.titleAllowed(ctx, viewer, title) {
			continue
		}
		if !unrestricted && !s.Visibility.Playable(ctx, viewer, title) {
			continue
		}
		allowed[i] = true
		if title.IsFutureRelease(nowVal) {
			future[i] = true
		} else {
			released = append(released, *title)
		}
	}
	availSet := make(map[core.RatingKey]bool, len(released))
	if len(released) > 0 {
		var kept []core.Title
		if s.Openable != nil {
			kept = s.Openable(ctx, viewer, released)
		} else {
			kept = s.Visibility.Available(ctx, viewer, released)
		}
		for _, t := range kept {
			availSet[t.Key] = true
		}
	}
	seen := make(map[core.RatingKey]bool, len(page.Items))
	out := make([]core.Title, 0, len(page.Items))
	for i, title := range page.Items {
		if !allowed[i] || seen[title.Key] {
			continue
		}
		if !future[i] && !availSet[title.Key] {
			continue
		}
		seen[title.Key] = true
		out = append(out, title)
	}
	return out, nil
}

// Get authorizes a collection and optionally calculates its upcoming count.
func (s ScopedCollection) Get(ctx context.Context, viewer *core.User, key core.RatingKey, device string, count bool) (*core.Collection, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if s.Collections == nil {
		return nil, core.ErrNotFound
	}
	collection, err := s.Collections.Get(ctx, viewer, key)
	if err != nil {
		return nil, err
	}
	if !s.Visibility.CollectionAllowed(viewer, collection) {
		return nil, core.ErrNotFound
	}
	if count && collection.Upcoming {
		items, err := s.Items(ctx, viewer, key, device)
		if err != nil {
			return nil, err
		}
		collection.ChildCount = len(items)
	}
	return collection, nil
}

func (s ScopedCollection) Counts(ctx context.Context, viewer *core.User, collections []core.Collection, device string) []core.Collection {
	ctx = core.WithCatalogViewer(ctx, viewer)
	out := make([]core.Collection, 0, len(collections))
	for _, collection := range collections {
		if collection.Upcoming {
			items, err := s.Items(ctx, viewer, collection.Key, device)
			if err != nil || len(items) == 0 {
				continue
			}
			collection.ChildCount = len(items)
		}
		out = append(out, collection)
	}
	return out
}

func (s ScopedCollection) Page(ctx context.Context, viewer *core.User, collection *core.Collection, key core.RatingKey, device string, offset, size int) (core.Page, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if !collection.Upcoming {
		return s.Collections.Items(ctx, viewer, key, offset, size)
	}
	items, err := s.Items(ctx, viewer, key, device)
	if err != nil {
		return core.Page{}, err
	}
	start := min(max(offset, 0), len(items))
	end := min(start+max(size, 0), len(items))
	return core.Page{Items: items[start:end], Total: len(items)}, nil
}

// Placeholder resolves a collection-scoped future title and authorizes both
// the title and its containing library before returning the source record.
func (s ScopedCollection) Placeholder(ctx context.Context, viewer *core.User, key core.RatingKey, requested *core.RatingKey, device string) (*core.Title, core.RatingKey, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	source, ok := s.Collections.(core.CollectionPlaceholder)
	if !ok {
		return nil, 0, core.ErrNotFound
	}
	var title *core.Title
	var collection core.RatingKey
	var err error
	if requested != nil {
		collection = *requested
		title, err = source.Placeholder(ctx, viewer, collection, key, device)
	} else {
		title, collection, err = source.FindPlaceholder(ctx, viewer, key, device)
	}
	if err != nil || title == nil || !s.titleAllowed(ctx, viewer, title) {
		return nil, 0, core.ErrNotFound
	}
	if _, err = s.Get(ctx, viewer, collection, "", false); err != nil {
		return nil, 0, core.ErrNotFound
	}
	return title, collection, nil
}
