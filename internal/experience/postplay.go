package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

// PostPlay constructs a recommendation row in the supplied rank order. The
// candidates' visibility is read as one batch, not once per pick, so a row
// with more shows does not read more series evidence.
func PostPlay(ctx context.Context, picks []core.PostPlayPick, viewer *core.User, visibility Visibility, seen map[core.RatingKey]bool, limit int) PostPlayRow {
	candidates := make([]core.Title, 0, len(picks))
	for _, pick := range picks {
		if !seen[pick.Title.Key] {
			candidates = append(candidates, pick.Title)
		}
	}
	visible := visibility.VisibleTitleMask(ctx, viewer, candidates)
	items := make([]core.Title, 0, len(candidates))
	for i, title := range candidates {
		if !visible[i] || seen[title.Key] {
			continue
		}
		seen[title.Key] = true
		items = append(items, title)
		if limit > 0 && len(items) >= limit {
			break
		}
	}
	return PostPlayRow{Purpose: core.RowPurpose("recommendation"), Items: items}
}

type PostPlayRow = frontend.PostPlayRow
