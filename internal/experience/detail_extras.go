package experience

import (
	"context"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
	"github.com/braedonsaunders/ether/internal/frontend/kit/plexextra"
)

// DetailExtras selects enabled clips in source order. Numeric dialect filters
// are parsed by the adapter; an empty selection retains the complete list.
func DetailExtras(ctx context.Context, source ExtrasSource, parent *core.Title, language string, wanted map[int]bool) ([]frontend.ExtraClip, error) {
	if source == nil || parent == nil || !source.Enabled() {
		return nil, nil
	}
	ctx, cancel := core.WithDetailEnrichment(ctx)
	defer cancel()
	list, err := source.List(ctx, parent, language)
	if err != nil {
		return nil, err
	}
	if len(wanted) == 0 {
		return list, nil
	}
	out := list[:0:0]
	for _, clip := range list {
		if plexextra.Matches(clip.Subtype, clip.ExtraType, wanted) {
			out = append(out, clip)
		}
	}
	return out, nil
}

type ExtrasSource = frontend.ExtrasSource
