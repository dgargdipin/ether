package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type collectionReadSource interface {
	PersonalCollectionKeysAfter(context.Context, *core.Viewer, int64, int) ([]core.RatingKey, error)
	CollectionReadHeaders(context.Context, *core.Viewer, []core.RatingKey, bool) (map[core.RatingKey]*core.Collection, error)
	CollectionReadPage(context.Context, *core.Viewer, core.RatingKey, int64, int, int) ([]core.CollectionCardMember, string, error)
}

func (s *Service) PersonalCollectionList(ctx context.Context, viewer *core.Viewer, limit int) ([]core.Collection, bool, error) {
	cols, next, err := s.PersonalCollectionWindow(ctx, viewer, 0, limit)
	return cols, next != 0, err
}

// PersonalCollectionWindow advances by candidate id, including candidates
// hidden by the viewer policy, so sparse pages still make progress.
func (s *Service) PersonalCollectionWindow(ctx context.Context, viewer *core.Viewer, after int64, limit int) ([]core.Collection, int64, error) {
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, 0, err
	}
	src, ok := s.d.Collections.(collectionReadSource)
	if !ok {
		return nil, 0, core.ErrNotAvailable
	}
	limit = normalizeListLimit(limit)
	keys, err := src.PersonalCollectionKeysAfter(ctx, v, after, limit+1)
	if err != nil {
		return nil, 0, err
	}
	var next int64
	if len(keys) > limit {
		next = keys[limit-1].TMDB()
		keys = keys[:limit]
	}
	cols, err := src.CollectionReadHeaders(ctx, v, keys, true)
	if err != nil {
		return nil, 0, err
	}
	out := make([]core.Collection, 0, len(cols))
	for _, key := range keys {
		if c := cols[key]; c != nil && c.OwnerUserID == v.ID && s.d.Visibility.CollectionAllowed(v, c) {
			out = append(out, *c)
		}
	}
	return out, next, nil
}

func (s *Service) CollectionRead(ctx context.Context, viewer *core.Viewer, key core.RatingKey, personal bool) (core.Collection, error) {
	return s.readCollection(ctx, viewer, key, personal, true)
}

func (s *Service) readCollection(ctx context.Context, viewer *core.Viewer, key core.RatingKey, personal, count bool) (core.Collection, error) {
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return core.Collection{}, err
	}
	if key.Kind() == core.KindCollection && !personal {
		if config, ok := s.d.Collections.(interface{ IncludesFranchises(core.MediaType) bool }); !ok || !config.IncludesFranchises(core.TypeMovie) {
			return core.Collection{}, core.ErrNotFound
		}
		cols, _, err := s.PageArtworkCollections(ctx, v, []core.RatingKey{key})
		if err != nil {
			return core.Collection{}, err
		}
		if c, ok := cols[key]; ok {
			return c, nil
		}
	}
	if key.IsHomeNetwork() && !personal {
		cards, err := s.PageArtworkSmartCollections(frontend.WithCollectionCardArtwork(ctx), v, []core.RatingKey{key})
		if err != nil {
			return core.Collection{}, err
		}
		if card, found := cards[key]; found {
			return card, nil
		}
		return core.Collection{}, core.ErrNotFound
	}
	src, ok := s.d.Collections.(collectionReadSource)
	if !ok || key.Kind() != core.KindSmart || key.IsEphemeral() {
		return core.Collection{}, core.ErrNotFound
	}
	cols, err := src.CollectionReadHeaders(ctx, v, []core.RatingKey{key}, count)
	if err != nil {
		return core.Collection{}, err
	}
	col := cols[key]
	if col == nil || (personal && col.OwnerUserID != v.ID) || (!personal && col.OwnerUserID != 0) || !s.d.Visibility.CollectionAllowed(v, col) {
		return core.Collection{}, core.ErrNotFound
	}
	return *col, nil
}

func (s *Service) CollectionReadItems(ctx context.Context, viewer *core.Viewer, key core.RatingKey, personal bool, after int64, offset, limit int) (frontend.CollectionCardPage, error) {
	active, err := s.viewer(ctx, viewer)
	if err != nil {
		return frontend.CollectionCardPage{}, err
	}
	viewer = active
	if key.IsHomeNetwork() && !personal {
		return s.OpenCollectionCard(ctx, viewer, key, after, offset, limit)
	}
	ctx = core.WithCatalogViewer(s.NoProviderWait(ctx), viewer)
	col, err := s.readCollection(ctx, viewer, key, personal, false)
	if err != nil {
		return frontend.CollectionCardPage{}, err
	}
	page := frontend.CollectionCardPage{Collection: col}
	if key.Kind() == core.KindCollection {
		source, ok := s.d.Franchises.(interface {
			FranchiseItemWindow(context.Context, int64, []core.Filter, int, int) ([]core.Title, error)
		})
		if !ok {
			return page, core.ErrNotAvailable
		}
		filter, extra, allowed, fits, err := s.franchiseScope(ctx, viewer, nil)
		if err != nil {
			return page, err
		}
		if !allowed || !fits {
			return page, core.ErrNotFound
		}
		filters := []core.Filter{filter}
		if len(extra) != 0 {
			filters = filters[:0]
			for _, lib := range extra {
				filters = append(filters, s.libraryBrowseFilter(ctx, viewer, lib, filter))
			}
		}
		items, err := source.FranchiseItemWindow(ctx, key.TMDB(), filters, offset, limit+1)
		if err != nil {
			return page, err
		}
		page.More = len(items) > limit
		page.Titles = items[:min(len(items), limit)]
		page.Consumed = len(page.Titles)
		return page, nil
	}
	src := s.d.Collections.(collectionReadSource)
	members, revision, err := src.CollectionReadPage(ctx, viewer, key, after, offset, limit+1)
	if err != nil {
		return page, err
	}
	page.Revision, page.More = revision, len(members) > limit
	members = members[:min(len(members), limit)]
	if len(members) == 0 {
		return page, nil
	}
	page.Consumed, page.Next = len(members), members[len(members)-1].Position
	keys := make([]core.RatingKey, len(members))
	for n, member := range members {
		keys[n] = member.Key
	}
	if s.d.CachedGetMany == nil {
		return page, core.ErrNotAvailable
	}
	titles, err := s.d.CachedGetMany(ctx, keys)
	if err != nil {
		return page, err
	}
	ordered := make([]core.Title, 0, len(keys))
	for _, key := range keys {
		if title, ok := titles[key]; ok {
			ordered = append(ordered, title)
		}
	}
	if col.Upcoming {
		page.Titles = s.d.Visibility.UpcomingItems(ctx, viewer, ordered, s.d.Now)
	} else {
		page.Titles, err = s.allowTitles(ctx, viewer, ordered)
	}
	return page, err
}

// CollectionPreviewTitles reads the leading titles of a row of shared
// collections. The viewer, headers, titles and permissions are each resolved
// once for the row; only the indexed member seek runs per collection.
func (s *Service) CollectionPreviewTitles(ctx context.Context, viewer *core.Viewer, keys []core.RatingKey, limit int) (map[core.RatingKey][]core.Title, error) {
	src, ok := s.d.Collections.(collectionReadSource)
	if !ok || s.d.CachedGetMany == nil {
		return nil, core.ErrNotAvailable
	}
	v, err := s.viewer(ctx, viewer)
	if err != nil {
		return nil, err
	}
	ctx = core.WithCatalogViewer(s.NoProviderWait(ctx), v)
	wanted := make([]core.RatingKey, 0, len(keys))
	seen := map[core.RatingKey]bool{}
	for _, key := range keys {
		if key.Kind() == core.KindSmart && !key.IsEphemeral() && !seen[key] {
			seen[key] = true
			wanted = append(wanted, key)
		}
	}
	if len(wanted) == 0 || limit <= 0 {
		return nil, nil
	}
	cols, err := src.CollectionReadHeaders(ctx, v, wanted, false)
	if err != nil {
		return nil, err
	}
	members := make(map[core.RatingKey][]core.RatingKey, len(wanted))
	var titleKeys []core.RatingKey
	listed := map[core.RatingKey]bool{}
	for _, key := range wanted {
		col := cols[key]
		if col == nil || col.OwnerUserID != 0 || col.Upcoming || !s.d.Visibility.CollectionAllowed(v, col) {
			continue
		}
		page, _, err := src.CollectionReadPage(ctx, v, key, -1, 0, limit)
		if err != nil {
			if ctx.Err() != nil {
				return nil, err
			}
			// One unreadable collection keeps its own artwork.
			continue
		}
		for _, member := range page {
			members[key] = append(members[key], member.Key)
			if !listed[member.Key] {
				listed[member.Key] = true
				titleKeys = append(titleKeys, member.Key)
			}
		}
	}
	if len(titleKeys) == 0 {
		return nil, nil
	}
	found, err := s.d.CachedGetMany(ctx, titleKeys)
	if err != nil {
		return nil, err
	}
	titles := make([]core.Title, 0, len(titleKeys))
	for _, key := range titleKeys {
		if title, ok := found[key]; ok {
			titles = append(titles, title)
		}
	}
	titles, err = s.allowTitles(ctx, v, titles)
	if err != nil {
		return nil, err
	}
	allowed := make(map[core.RatingKey]core.Title, len(titles))
	for _, title := range titles {
		allowed[title.Key] = title
	}
	out := make(map[core.RatingKey][]core.Title, len(members))
	for key, list := range members {
		for _, member := range list {
			if title, ok := allowed[member]; ok {
				out[key] = append(out[key], title)
			}
		}
	}
	return out, nil
}
