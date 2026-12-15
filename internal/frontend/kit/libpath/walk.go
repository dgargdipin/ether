package libpath

import (
	"context"
	"errors"

	"github.com/braedonsaunders/ether/internal/core"
)

const ScanLimit = 100000

var ErrStale = errors.New("library listing changed")

type Page[T any] struct {
	Items      []T
	Total      int
	Revision   string
	Incomplete bool
}

// Walk reads a complete, bounded listing. A caller may retry a stale listing
// without retaining any records from the failed attempt.
func Walk[T any](ctx context.Context, size int, fetch func(offset, limit int, revision string) (Page[T], error)) ([]T, error) {
	var items []T
	var revision string
	total := 0
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		offset := len(items)
		page, err := fetch(offset, size, revision)
		if err != nil {
			return nil, err
		}
		if offset == 0 {
			revision, total = page.Revision, page.Total
		} else if page.Revision != revision || page.Total != total {
			return nil, ErrStale
		}
		end := offset + len(page.Items)
		if page.Incomplete || total > ScanLimit || end > total {
			return nil, core.ErrNotAvailable
		}
		items = append(items, page.Items...)
		if end == total {
			return items, nil
		}
		if end == offset {
			return nil, core.ErrNotAvailable
		}
	}
}

// WalkTitles preserves the catalogue's completeness flags for both indexes.
func WalkTitles(ctx context.Context, size int, fetch func(offset, limit int) (core.Page, error)) ([]core.Title, error) {
	return Walk(ctx, size, func(offset, limit int, _ string) (Page[core.Title], error) {
		page, err := fetch(offset, limit)
		return Page[core.Title]{Items: page.Items, Total: page.Total, Incomplete: page.ScanTruncated || page.Expanding}, err
	})
}
