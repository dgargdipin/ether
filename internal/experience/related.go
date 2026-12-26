package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// RelatedCandidate contains protocol-neutral item candidates for one row.
// Index identifies the source row for its rendering adapter.
type RelatedCandidate struct {
	Index   int
	ID      string
	Current core.RatingKey
	Items   []core.Title
}

// LoadRelated filters before deduplication and limits, expanding candidate
// requests while a full source page leaves a row short.
func LoadRelated(ctx context.Context, viewer *core.User, visibility Visibility, count int, seen map[core.RatingKey]bool, load func(context.Context, int) ([]RelatedCandidate, error)) ([]RelatedCandidate, error) {
	ctx = core.WithCatalogViewer(ctx, viewer)
	if !reqmemo.Active(ctx) {
		ctx = reqmemo.With(ctx)
	}
	fetch := count
	for {
		rows, err := load(ctx, fetch)
		if err != nil {
			return nil, err
		}
		trial := make(map[core.RatingKey]bool, len(seen))
		for k, v := range seen {
			trial[k] = v
		}
		out := make([]RelatedCandidate, 0, len(rows))
		more := false
		var ordinary, matches, collections []core.Title
		for _, row := range rows {
			switch {
			case core.IsDetailCollectionRow(row.ID):
				collections = append(collections, row.Items...)
			case core.IsTMDBMatchRow(row.ID):
				matches = append(matches, row.Items...)
			default:
				ordinary = append(ordinary, row.Items...)
			}
		}
		visible := visibility.VisibleTitleMask(ctx, viewer, ordinary)
		matchCtx, admitted := visibility.AdmitTitles(ctx, viewer, matches)
		available := make(map[core.RatingKey]bool, len(admitted))
		if len(admitted) > 0 {
			for _, item := range visibility.Available(matchCtx, viewer, admitted) {
				available[item.Key] = true
			}
		}
		collectionCtx := visibility.PrepareTitles(core.WithDetailCollectionPolicy(ctx), viewer, collections)
		for _, row := range rows {
			var items []core.Title
			switch {
			case core.IsDetailCollectionRow(row.ID):
				for _, item := range row.Items {
					if visibility.Playable(collectionCtx, viewer, &item) {
						items = append(items, item)
					}
				}
				items = core.LimitDetailCollection(items, row.Current, count)
			case core.IsTMDBMatchRow(row.ID):
				rowSeen := map[core.RatingKey]bool{row.Current: true}
				for _, item := range row.Items {
					if !rowSeen[item.Key] && available[item.Key] && visibility.Playable(matchCtx, viewer, &item) {
						rowSeen[item.Key] = true
						items = append(items, item)
						if count > 0 && len(items) >= count {
							break
						}
					}
				}
			default:
				for i, item := range row.Items {
					if visible[i] && !trial[item.Key] {
						trial[item.Key] = true
						items = append(items, item)
						if count > 0 && len(items) >= count {
							break
						}
					}
				}
				visible = visible[len(row.Items):]
			}
			if !core.IsDetailCollectionRow(row.ID) && !core.IsTMDBMatchRow(row.ID) && len(items) < count && len(row.Items) >= fetch {
				more = true
			}
			if len(items) > 0 {
				row.Items = items
				out = append(out, row)
			}
		}
		if more && fetch < 1000 && ctx.Err() == nil {
			fetch = min(fetch*2, 1000)
			continue
		}
		for k, v := range trial {
			seen[k] = v
		}
		return out, nil
	}
}
