package catalog

import (
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestProgressSeriesMembershipKeepsExactLibraryScope(t *testing.T) {
	ctx := t.Context()
	c := newChunkTestCatalog(t)
	defer c.Close()
	const libraryID = 10
	normal, owned, foreign, missing := core.ShowKey(11), core.ShowKey(12), core.ShowKey(13), core.ShowKey(14)
	for _, key := range []core.RatingKey{normal, owned, foreign} {
		if err := c.UpsertTitle(ctx, core.Title{Key: key, Type: core.TypeShow, Title: "Series"}, true); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.db.ExecContext(ctx, `UPDATE catalog_titles SET manual_type='show', manual_library=CASE WHEN key=? THEN CAST(? AS BIGINT) ELSE CAST(? AS BIGINT) END WHERE key IN (?,?)`,
		owned, libraryID, libraryID+1, owned, foreign); err != nil {
		t.Fatal(err)
	}
	ctx, stats := store.WithQueryStats(ctx)
	ctx = c.WithProgressSeriesMembership(ctx, []core.RatingKey{normal, owned, foreign, missing})
	filter := core.Filter{Type: core.TypeShow, ManualLibraryID: libraryID}
	assertMember := func(key core.RatingKey, want bool) {
		t.Helper()
		members, err := c.TitlesInFilter(ctx, filter, []core.RatingKey{key})
		if err != nil || members[key] != want || len(members) > 1 {
			t.Fatalf("library %d, key %s: membership = %v, want %t, error %v", filter.ManualLibraryID, key, members, want, err)
		}
	}
	assertMember(normal, true)
	assertMember(owned, true)
	assertMember(foreign, false)
	assertMember(missing, false)
	filter.ManualLibraryID++
	assertMember(owned, false)
	assertMember(foreign, true)
	if got := stats.Queries(); got != 2 {
		t.Fatalf("membership used %d queries, want one per library", got)
	}
	if err := c.UpsertTitle(ctx, core.Title{Key: missing, Type: core.TypeShow, Title: "New series"}, true); err != nil {
		t.Fatal(err)
	}
	assertMember(missing, true)
}
