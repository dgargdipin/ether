package experience

import (
	"context"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

const (
	// favoritePersonPageSize is the catalogue page requested for a person.
	favoritePersonPageSize = 100
	// favoritePersonScanBound is the most credited titles a person decision
	// may examine. The next page, at offset 1000, is never requested.
	favoritePersonScanBound = 1000
)

// FavoriteKind is the neutral subject class for a favorite decision.
type FavoriteKind string

const (
	FavoriteKindTitle      FavoriteKind = "title"
	FavoriteKindPerson     FavoriteKind = "person"
	FavoriteKindCollection FavoriteKind = "collection"
	FavoriteKindChannel    FavoriteKind = "channel"
	FavoriteKindEntity     FavoriteKind = "entity"
)

// FavoriteSubject is a favorite identity with no protocol or storage attached.
type FavoriteSubject struct {
	Kind FavoriteKind
	ID   string
}

// FavoriteSources are the current-policy lookups. A nil function is a missing
// dependency and fails closed. These functions are not used by the cached path.
type FavoriteSources struct {
	Title      func(context.Context, core.RatingKey) (*core.Title, error)
	Collection func(context.Context, *core.User, core.RatingKey) (*core.Collection, error)
	// ChannelAllowed checks one channel. It is the live-TV path; title,
	// person, and collection decisions must not call it.
	ChannelAllowed func(context.Context, *core.User, string) (bool, error)
	// ChannelIDs lists every allowed channel. ChannelAllowed replaces it.
	ChannelIDs func(context.Context, *core.User) ([]string, error)
	// EntityAllowed checks one plugin entity key (pluginID:feed:entityKind:id).
	EntityAllowed func(context.Context, *core.User, string) (bool, error)
	PersonPage    func(context.Context, int64, int, int) ([]core.Title, error)
}

// CanonicalTMDBPerson accepts only a "tmdb:" prefix plus the canonical base-10
// form of a positive int64. Leading zeros, signs, and surrounding space fail.
func CanonicalTMDBPerson(id string) (int64, bool) {
	raw, ok := strings.CutPrefix(id, "tmdb:")
	if !ok {
		return 0, false
	}
	parsed, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || parsed <= 0 || strconv.FormatInt(parsed, 10) != raw {
		return 0, false
	}
	return parsed, true
}

// FavoriteAllowed decides whether the viewer may favorite this subject from
// current dependencies. Callers still validate the active viewer. Person
// credits use the supplied Visibility, including whatever title lookup it has.
func FavoriteAllowed(ctx context.Context, viewer *core.User, subject FavoriteSubject, visibility Visibility, sources FavoriteSources) bool {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if viewer == nil {
		return false
	}
	switch subject.Kind {
	case FavoriteKindTitle:
		if sources.Title == nil {
			return false
		}
		key, err := core.ParseRatingKey(subject.ID)
		if err != nil {
			return false
		}
		title, err := sources.Title(ctx, key)
		return err == nil && title != nil && title.Key == key && visibility.Visible(ctx, viewer, title)
	case FavoriteKindCollection:
		if sources.Collection == nil {
			return false
		}
		key, err := core.ParseRatingKey(subject.ID)
		if err != nil {
			return false
		}
		collection, err := sources.Collection(ctx, viewer, key)
		return err == nil && collection != nil && visibility.CollectionAllowed(viewer, collection)
	case FavoriteKindChannel:
		if sources.ChannelAllowed != nil {
			ok, err := sources.ChannelAllowed(ctx, viewer, subject.ID)
			return err == nil && ok
		}
		if sources.ChannelIDs == nil {
			return false
		}
		ids, err := sources.ChannelIDs(ctx, viewer)
		if err != nil {
			return false
		}
		for _, id := range ids {
			if id == subject.ID {
				return true
			}
		}
		return false
	case FavoriteKindEntity:
		if sources.EntityAllowed == nil {
			return false
		}
		ok, err := sources.EntityAllowed(ctx, viewer, subject.ID)
		return err == nil && ok
	case FavoriteKindPerson:
		if sources.PersonPage == nil {
			return false
		}
		id, ok := CanonicalTMDBPerson(subject.ID)
		if !ok {
			return false
		}
		// A person is visible only when credited by at least one visible title.
		for offset := 0; offset < favoritePersonScanBound; offset += favoritePersonPageSize {
			items, err := sources.PersonPage(ctx, id, offset, favoritePersonPageSize)
			if err != nil {
				return false
			}
			for i := range items {
				if visibility.Visible(ctx, viewer, &items[i]) {
					return true
				}
			}
			if len(items) < favoritePersonPageSize {
				return false
			}
		}
		return false
	}
	return false
}

// FavoriteTitlesCached rechecks title policy using only the injected local
// catalogue read. It does not call FavoriteSources and replaces Visibility's
// title lookup for this call so a parent read cannot leave the cache. A cache
// error is returned and the decision is false, so the caller fails closed. A missing title
// or a hidden or missing parent is a deny without an error.
func FavoriteTitlesCached(ctx context.Context, viewer *core.User, keys []core.RatingKey, visibility Visibility, cached func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)) (bool, error) {
	allowed, err := favoriteAllowedTitleKeys(ctx, viewer, keys, visibility, cached, true)
	if err != nil || viewer == nil || cached == nil {
		return false, err
	}
	for _, key := range keys {
		if !allowed[key] {
			return false, nil
		}
	}
	return true, nil
}

// FavoriteAllowedTitleKeys checks access to each title using batched local
// title and parent reads.
func FavoriteAllowedTitleKeys(ctx context.Context, viewer *core.User, keys []core.RatingKey, visibility Visibility, cached func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error)) (map[core.RatingKey]bool, error) {
	return favoriteAllowedTitleKeys(ctx, viewer, keys, visibility, cached, false)
}

func favoriteAllowedTitleKeys(ctx context.Context, viewer *core.User, keys []core.RatingKey, visibility Visibility, cached func(context.Context, []core.RatingKey) (map[core.RatingKey]core.Title, error), requireAll bool) (map[core.RatingKey]bool, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if viewer == nil || cached == nil {
		return nil, nil
	}
	titles, err := cached(ctx, keys)
	if err != nil {
		return nil, err
	}
	var parents []core.RatingKey
	for _, key := range keys {
		title, ok := titles[key]
		if !ok && requireAll {
			return nil, nil
		}
		if ok && title.ShowKey != 0 {
			parents = append(parents, title.ShowKey)
		}
	}
	shows, err := cached(ctx, parents)
	if err != nil {
		return nil, err
	}
	visibility.GetTitle = func(_ context.Context, key core.RatingKey) (*core.Title, error) {
		show, ok := shows[key]
		if !ok {
			return nil, core.ErrNotFound
		}
		return &show, nil
	}
	candidates := make([]core.Title, 0, len(titles))
	for _, key := range keys {
		if title, ok := titles[key]; ok {
			candidates = append(candidates, title)
		}
	}
	return FavoriteVisibleTitleKeys(ctx, viewer, candidates, visibility), nil
}

// FavoriteVisibleTitleKeys checks playback policy and batches discovery
// evidence for titles sharing the same scope.
func FavoriteVisibleTitleKeys(ctx context.Context, viewer *core.User, titles []core.Title, visibility Visibility) map[core.RatingKey]bool {
	allowed := make(map[core.RatingKey]bool, len(titles))
	if visibility.TitleScope != nil {
		for _, title := range visibility.VisibleTitles(ctx, viewer, titles) {
			allowed[title.Key] = true
		}
		return allowed
	}
	if preparer, ok := visibility.Policy.(frontend.VisibilityEvidencePreparer); ok && len(titles) > 0 {
		ctx = preparer.PrepareVisibilityEvidence(ctx, viewer, titles)
	}
	candidates := make([]core.Title, 0, len(titles))
	for i := range titles {
		if visibility.Playable(ctx, viewer, &titles[i]) {
			candidates = append(candidates, titles[i])
		}
	}
	if len(candidates) > 0 {
		for _, title := range visibility.Available(ctx, viewer, candidates) {
			allowed[title.Key] = true
		}
	}
	return allowed
}
