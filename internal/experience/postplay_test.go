package experience

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPostPlayOrder(t *testing.T) {
	picks := []core.PostPlayPick{{Title: core.Title{Key: 1}}, {Title: core.Title{Key: 2, Adult: true}}, {Title: core.Title{Key: 3}}}
	row := PostPlay(context.Background(), picks, &core.User{}, Visibility{}, map[core.RatingKey]bool{}, 0)
	if row.Purpose != core.RowPurpose("recommendation") || len(row.Items) != 2 || row.Items[0].Key != 1 || row.Items[1].Key != 3 {
		t.Fatalf("unexpected row: %+v", row)
	}
}

func TestPostPlayFiltersBeforeDedupeAndLimit(t *testing.T) {
	ctx := context.Background()
	viewer := &core.User{ID: 7}
	show := core.ShowKey(42)
	v := Visibility{
		GetTitle: func(context.Context, core.RatingKey) (*core.Title, error) { return &core.Title{Adult: true}, nil },
		FilterAvailable: func(_ context.Context, ts []core.Title) []core.Title {
			out := ts[:0:0]
			for _, t := range ts {
				if t.Key != 2 {
					out = append(out, t)
				}
			}
			return out
		},
	}
	seen := map[core.RatingKey]bool{}
	picks := []core.PostPlayPick{{Title: core.Title{Key: 1, ShowKey: show}}, {Title: core.Title{Key: 2}}, {Title: core.Title{Key: 1}}, {Title: core.Title{Key: 3}}}
	row := PostPlay(ctx, picks, viewer, v, seen, 1)
	if len(row.Items) != 1 || row.Items[0].Key != 1 || seen[2] || !seen[1] {
		t.Fatalf("filtered row: %+v, seen=%v", row, seen)
	}
}
