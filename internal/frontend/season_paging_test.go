package frontend

import (
	"context"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestPageFilteredChildrenCountsAcrossHiddenBatches(t *testing.T) {
	rows := make([]core.Title, 1050)
	for i := range rows {
		rows[i] = core.Title{Episode: i}
	}
	browse := func(_ context.Context, q core.BrowseQuery) (core.Page, error) {
		if !q.NoTotal {
			t.Fatal("the underlying count includes hidden records")
		}
		start := min(q.Offset, len(rows))
		return core.Page{Items: rows[start:min(start+q.Limit, len(rows))]}, nil
	}
	filter := func(_ context.Context, titles []core.Title) ([]core.Title, error) {
		var kept []core.Title
		for _, title := range titles {
			if title.Episode < 3 || title.Episode >= 1045 {
				kept = append(kept, title)
			}
		}
		return kept, nil
	}
	for _, tc := range []struct {
		offset int
		want   []int
	}{{0, []int{0, 1, 2, 1045}}, {4, []int{1046, 1047, 1048, 1049}}, {8, nil}} {
		for _, noTotal := range []bool{false, true} {
			page, err := PageFilteredChildren(context.Background(), core.BrowseQuery{Offset: tc.offset, Limit: 4, NoTotal: noTotal}, browse, filter)
			if err != nil || !page.TotalExact || page.Total != 8 {
				t.Fatalf("offset %d, noTotal %v: page = %+v, err = %v", tc.offset, noTotal, page, err)
			}
			var got []int
			for _, title := range page.Items {
				got = append(got, title.Episode)
			}
			if !slices.Equal(got, tc.want) {
				t.Fatalf("offset %d: got %v, want %v", tc.offset, got, tc.want)
			}
		}
	}
}
