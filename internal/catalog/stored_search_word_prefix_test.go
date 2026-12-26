package catalog

import (
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// A word typed in part finds and counts the titles that hold it, also when
// no title begins with it and several words can complete it.
func TestStoredSearchCountsTitlesOfAPartlyTypedWord(t *testing.T) {
	c := newChunkTestCatalog(t)
	ctx := t.Context()
	var titles []core.Title
	for i, name := range []string{
		"The Curious Case of Benjamin Button", "Panic Button", "Too Many Buttons",
		"Little Lantern", "Red Lanterns",
	} {
		titles = append(titles, core.Title{
			Key: core.MovieKey(int64(100 + i)), Type: core.TypeMovie, Title: name,
			Released: c.now().Add(-72 * time.Hour), Popularity: float64(50 - i), VoteCount: 20000 / (i + 1),
		})
	}
	if err := c.upsertMany(ctx, titles, upsertOpts{detail: true, browsable: true}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		query, first string
		total        int
	}{
		{"but", titles[0].Title, 3},
		{"butt", titles[0].Title, 3},
		{"butto", titles[0].Title, 3},
		{"button", titles[0].Title, 3},
		{"buttons", "Too Many Buttons", 1},
		{"lant", "Little Lantern", 2},
		{"lanter", "Little Lantern", 2},
		{"lantern", "Little Lantern", 2},
	} {
		page, _, err := c.StoredRootSearchPage(core.WithSearchLocalOnly(ctx), tc.query, []core.MediaType{core.TypeMovie},
			[]core.Filter{{Type: core.TypeMovie}}, core.SearchPageOrder{}, 0, 25, nil, nil, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		if page.Total != tc.total || len(page.Items) != tc.total || page.Items[0].Title != tc.first {
			t.Errorf("%q: total %d, items %+v; want %d, first %q", tc.query, page.Total, page.Items, tc.total, tc.first)
		}
	}
}
