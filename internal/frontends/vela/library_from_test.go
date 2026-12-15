package vela

import (
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend/kit/ids"
)

func TestVelaLibraryItemsFromJumpBucket(t *testing.T) {
	f := ownerJumpFixture(t)
	all, _ := f.walk(t, "/vela/v0/libraries/1/items?sort=title&direction=asc&limit=50")
	if len(all) != len(jumpFixtureTitles) {
		t.Fatalf("listing = %q, want every fixture title", all)
	}
	order := func(name string) int { return strings.Index(jumpBuckets, jumpFixtureBuckets[name]) }
	for idx := 1; idx < len(all); idx++ {
		if order(all[idx-1]) > order(all[idx]) {
			t.Fatalf("title-ascending listing %q is not in bucket order at %q", all, all[idx])
		}
	}
	for _, key := range jumpBuckets {
		k := string(key)
		start := slices.IndexFunc(all, func(name string) bool { return order(name) >= strings.Index(jumpBuckets, k) })
		if start < 0 {
			start = len(all)
		}
		got, total := f.walk(t, "/vela/v0/libraries/1/items?sort=title&limit=2&from="+url.QueryEscape(k))
		if !slices.Equal(got, all[start:]) {
			t.Fatalf("from=%s listed %q, want %q", k, got, all[start:])
		}
		if len(got) > 0 && jumpFixtureBuckets[all[start]] == k && jumpFixtureBuckets[got[0]] != k {
			t.Fatalf("from=%s begins with %q", k, got[0])
		}
		if total != len(all)-start {
			t.Fatalf("from=%s total = %d, want the %d titles from the bucket on", k, total, len(all)-start)
		}
	}

	// A cursor from a read that started at a letter is not valid without it.
	status, first := f.get(t, "/vela/v0/libraries/1/items?sort=title&limit=2&from=B")
	if status != http.StatusOK || first["nextCursor"] == nil {
		t.Fatalf("from=B = %d %v", status, first)
	}
	cursor := url.QueryEscape(first["nextCursor"].(string))
	if status, _ := f.get(t, "/vela/v0/libraries/1/items?sort=title&limit=2&cursor="+cursor); status != http.StatusConflict {
		t.Fatalf("cursor replayed without from = %d, want 409", status)
	}

	// '#' sets no bound, but the key still binds the cursor.
	status, hash := f.get(t, "/vela/v0/libraries/1/items?sort=title&limit=2&from=%23")
	if status != http.StatusOK || hash["nextCursor"] == nil {
		t.Fatalf("from=# = %d %v", status, hash)
	}
	if status, _ := f.get(t, "/vela/v0/libraries/1/items?sort=title&limit=2&cursor="+url.QueryEscape(hash["nextCursor"].(string))); status != http.StatusConflict {
		t.Fatalf("from=# cursor replayed without from = %d, want 409", status)
	}

	for _, query := range []string{
		"sort=added&from=B",
		"sort=title&from=B&genre=Drama",
		"sort=title&from=B&year=1995",
		"sort=title&from=B&played=false",
		"sort=title&from=B&favorite=true",
		"sort=title&from=B&kind=movie",
		"sort=title&from=B&facet.genre=Drama",
		"sort=title&from=B&level=video",
		"sort=title&from=B&collectionId=" + ids.RatingKeyGUID(core.CollectionKey(4)),
		"sort=title&direction=desc&from=B",
		"sort=title&from=b",
		"sort=title&from=AB",
		"sort=title&from=",
		"sort=title&from=%E2%80%A6",
		"sort=title&from=B&from=C",
		"sort=title&from=B&query=brazil",
	} {
		if status, out := f.get(t, "/vela/v0/libraries/1/items?"+query); status != http.StatusBadRequest || problemCode(out) != "unsupported_library_query" {
			t.Fatalf("%s = %d %v, want 400 unsupported_library_query", query, status, out)
		}
	}
}
