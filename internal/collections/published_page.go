package collections

import (
	"context"
	"database/sql"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

type publishedCollectionPager interface {
	PublishedCollectionIDs(context.Context, core.Filter, *core.Filter, []int64, core.RatingKey, int, int) ([]int64, error)
	PublishedCollectionEvidence(context.Context, core.Filter, *core.Filter, []int64, int) (map[int64]core.Title, map[int64]int, error)
}

// PublishedCollectionPage evaluates special serving rules first, then seeks
// across ordinary cards and hydrates only the selected page.
func (s *Service) PublishedCollectionPage(ctx context.Context, viewer *core.User, typ core.MediaType, scope *core.Filter, after core.RatingKey, offset, limit int,
	scopeCounts func([]core.Collection) (map[int64]int, error),
) ([]core.Collection, bool, error) {
	source, ok := s.cat.(publishedCollectionPager)
	if !ok || s.cardFilter == nil || viewer == nil || typ != core.TypeMovie && typ != core.TypeShow ||
		core.RequestedCollectionOrder(ctx).Mode != core.CollectionOrderExisting {
		return nil, false, core.ErrNotAvailable
	}
	if after != 0 {
		base, _ := after.CollectionSection()
		if base.Kind() != core.KindSmart || after.IsEphemeral() {
			return nil, false, core.ErrNotAvailable
		}
	}
	filter, fits, err := s.cardFilter(ctx, viewer, typ)
	if err != nil {
		return nil, false, err
	}
	if !fits {
		return nil, false, core.ErrNotAvailable
	}
	filter.Group = nil // The ordinary specs have no personal rules.
	ctx = core.WithCatalogViewer(ctx, viewer)

	rows, err := s.db.QueryContext(ctx, "SELECT "+specCols+" FROM collections_specs"+
		" WHERE owner_user_id=0 AND (browse_mode<0 OR (browse_mode=2 AND browse_type IN (?, 'mixed')))", typ)
	if err != nil {
		return nil, false, err
	}
	var exceptionalKeys []core.RatingKey
	for rows.Next() {
		row, err := scanSpecRow(rows)
		if err != nil {
			if row != nil {
				continue // The visitor skips unreadable specs too.
			}
			rows.Close()
			return nil, false, err
		}
		if !row.spec.BrowseInApps || !typeMatches(row.spec, typ) {
			continue
		}
		if rowNeedsPluginServing(row.spec) {
			// Plugin specs use the published visitor's section handling.
			rows.Close()
			return nil, false, core.ErrNotAvailable
		}
		key := row.key()
		if row.spec.MediaType == MediaMixed {
			key = s.sectionCollectionKey(ctx, key, typ)
		}
		exceptionalKeys = append(exceptionalKeys, key)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, false, err
	}

	exceptionalCards, err := s.CollectionReadHeaders(ctx, viewer, exceptionalKeys, true)
	if err != nil {
		return nil, false, err
	}
	exceptions := make([]core.Collection, 0, len(exceptionalCards))
	for _, c := range exceptionalCards {
		if c.Type == typ && c.OwnerUserID == 0 && c.ChildCount > 0 {
			exceptions = append(exceptions, *c)
		}
	}
	exceptions, err = scopePublishedCards(exceptions, scopeCounts)
	if err != nil {
		return nil, false, err
	}
	byID := make(map[int64]core.Collection, len(exceptions))
	exceptionIDs := make([]int64, 0, len(exceptions))
	for _, col := range exceptions {
		base, _ := col.Key.CollectionSection()
		id := base.TMDB()
		byID[id] = col
		exceptionIDs = append(exceptionIDs, id)
	}
	ids, err := source.PublishedCollectionIDs(ctx, filter, scope, exceptionIDs, after, offset, limit)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, core.ErrNotAvailable
	}
	if err != nil {
		return nil, false, err
	}
	var ordinary []int64
	for _, id := range ids {
		if _, exceptional := byID[id]; !exceptional {
			ordinary = append(ordinary, id)
		}
	}
	specs, err := s.rowsByIDs(ctx, ordinary)
	if err != nil {
		return nil, false, err
	}
	samples, counts, err := source.PublishedCollectionEvidence(ctx, filter, scope, ordinary, maxMembers)
	if err != nil {
		return nil, false, err
	}
	for _, id := range ordinary {
		row, sample := specs[id], samples[id]
		if row == nil || sample.Key == 0 || counts[id] == 0 {
			continue
		}
		col := s.collectionWithArt(ctx, row, "", nil, nil)
		col.Type = sample.Type
		col.ChildCount = min(counts[id], collectionReadLimit(row.spec))
		if col.PosterPath == "" {
			col.PosterPath = sample.PosterPath
		}
		if col.BackdropPath == "" {
			col.BackdropPath = sample.BackdropPath
		}
		byID[id] = col
	}
	page := make([]core.Collection, 0, len(ids))
	for _, id := range ids {
		if card, ok := byID[id]; ok {
			page = append(page, card)
		}
	}
	return page, s.IncludesFranchises(typ), nil
}

func scopePublishedCards(cards []core.Collection, count func([]core.Collection) (map[int64]int, error)) ([]core.Collection, error) {
	if count == nil {
		return cards, nil
	}
	counts, err := count(cards)
	if err != nil {
		return nil, err
	}
	out := cards[:0]
	for _, col := range cards {
		base, _ := col.Key.CollectionSection()
		if col.Upcoming {
			continue
		}
		col.ChildCount = min(col.ChildCount, counts[base.TMDB()])
		if col.ChildCount > 0 {
			out = append(out, col)
		}
	}
	return out, nil
}
