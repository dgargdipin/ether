package collections

import (
	"context"
	"strconv"

	"github.com/braedonsaunders/ether/internal/core"
)

type sortedCardSource interface {
	SortedCollectionCardWindow(context.Context, core.BrowseQuery, int64, string, []core.CollectionCardMember) (core.Page, error)
	SortedCollectionCardPage(context.Context, []core.Filter, core.BrowseQuery, int64, string, string, *core.FilterGroup, string, int, int) (core.Page, error)
}

// SortedCollectionPage handles persisted catalogue collections. Callers keep
// the native membership reader for dynamic and plugin collections.
func (s *Service) SortedCollectionPage(ctx context.Context, user *core.User, key core.RatingKey, query core.BrowseQuery) (core.Collection, core.Page, bool, error) {
	return s.catalogueCollectionPage(ctx, user, key, query, false)
}

// AuthoredCollectionPage pages a fixed, persisted collection in membership order.
func (s *Service) AuthoredCollectionPage(ctx context.Context, user *core.User, key core.RatingKey, offset, limit int) (core.Collection, core.Page, bool, error) {
	return s.catalogueCollectionPage(ctx, user, key, core.BrowseQuery{Offset: offset, Limit: limit}, true)
}

func (s *Service) catalogueCollectionPage(ctx context.Context, user *core.User, key core.RatingKey, query core.BrowseQuery, authored bool) (core.Collection, core.Page, bool, error) {
	source, ok := s.cat.(sortedCardSource)
	if !ok || s.cardFilter == nil || user == nil || key.Kind() != core.KindSmart || key.IsHomeNetwork() || key.IsEphemeral() {
		return core.Collection{}, core.Page{}, false, nil
	}
	base, section := s.collectionSection(ctx, key)
	row, err := s.rowByKey(ctx, base)
	if err != nil {
		return core.Collection{}, core.Page{}, true, err
	}
	if !visible(row, user) || section != "" && row.spec.MediaType != MediaMixed {
		return core.Collection{}, core.Page{}, true, core.ErrNotFound
	}
	if _, dynamic := etherSource(row.spec); dynamic || rowNeedsPluginServing(row.spec) {
		return core.Collection{}, core.Page{}, false, nil
	}
	facet, value, local := cardFacet(row.spec)
	if authored && (local || (section == "" && row.spec.MediaType == MediaMixed) || includesFuture(row.spec) || row.spec.WatchOrder || rotatingCollection(row.spec) || row.spec.Sort == "personal" || !row.hasCardCandidates()) {
		return core.Collection{}, core.Page{}, false, nil
	}
	if !local && !row.hasCardCandidates() {
		return core.Collection{}, core.Page{}, false, nil
	}
	card := s.collectionWithArt(ctx, row, section, nil, nil)
	card.Key, card.UpdatedAt = key, row.stamp()
	if row.spec.WatchOrder {
		// A watch order may contain episodes as well as movies. Keep its
		// authored keys instead of using the movie/show card predicates.
		keys, err := s.serve(ctx, row, user, false)
		if err != nil {
			return card, core.Page{}, true, err
		}
		keys = s.sectionKeysFor(ctx, keys, section)
		keys = keys[:min(len(keys), collectionReadLimit(row.spec))]
		window := make([]core.CollectionCardMember, len(keys))
		for index, key := range keys {
			window[index] = core.CollectionCardMember{Key: key, Position: int64(index)}
		}
		card.MembershipRevision = buildHash(row.spec, keys, nil)
		page, err := source.SortedCollectionCardWindow(ctx, query, row.id, row.spec.ReleaseMode, window)
		return card, page, true, err
	}

	if rotatingCollection(row.spec) || row.spec.Sort == "personal" {
		window, revision, err := s.orderedCardWindow(ctx, user, row, section)
		if err != nil {
			return card, core.Page{}, true, err
		}
		card.MembershipRevision = revision
		page, err := source.SortedCollectionCardWindow(ctx, query, row.id, row.spec.ReleaseMode, window)
		return card, page, true, err
	}

	var filters []core.Filter
	required, anyPersonal := cardPersonalRules(row.spec, user.ID)
	for _, typ := range cardTypes(row.spec) {
		if section != "" && section != typ && row.spec.Limit == 0 && !row.spec.RankedTop10 {
			continue
		}
		filter, fits, err := s.cardFilter(ctx, user, typ)
		if err != nil {
			return core.Collection{}, core.Page{}, true, err
		}
		if !fits {
			if authored {
				return core.Collection{}, core.Page{}, false, nil
			}
			continue
		}
		filter.Group = required
		filters = append(filters, filter)
	}
	if section != "" {
		if query.Filter.Type != "" && query.Filter.Type != section {
			filters = nil
		}
		query.Filter.Type = section
	}
	if query.Filter.Type == "" && len(filters) == 1 {
		query.Filter.Type = filters[0].Type
	}
	card.MembershipRevision = row.buildHash + ":" + strconv.FormatInt(row.stamp().UnixNano(), 10)
	if authored {
		reader, ok := s.cat.(interface {
			AuthoredCollectionCardPage(context.Context, []core.Filter, core.BrowseQuery, int64, string, string, *core.FilterGroup, string, int, int) (core.Page, error)
		})
		if !ok {
			return core.Collection{}, core.Page{}, false, nil
		}
		page, err := reader.AuthoredCollectionCardPage(ctx, filters, query, row.id, facet, value, anyPersonal, row.spec.ReleaseMode, row.spec.LookaheadDays, collectionReadLimit(row.spec))
		card.ChildCount = page.Total
		return card, page, true, err
	}
	page, err := source.SortedCollectionCardPage(ctx, filters, query, row.id, facet, value, anyPersonal, row.spec.ReleaseMode, row.spec.LookaheadDays, collectionReadLimit(row.spec))
	return card, page, true, err
}
