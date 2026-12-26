package catalog

import (
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/store"
)

func TestRestrictedEpisodeCountMatchesChildProbe(t *testing.T) {
	c := newChunkTestCatalog(t)
	if store.DialectOf(c.db) != store.SQLite {
		t.Skip("SQLite index hints")
	}
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	c.SetNow(func() time.Time { return now })
	ctx := t.Context()
	past := now.Add(-time.Hour)
	for id := int64(1); id <= 4; id++ {
		show := core.Title{Key: core.ShowKey(id), Type: core.TypeShow, Title: "Show", Released: past, ContentRating: "TV-PG"}
		if id == 2 {
			show.ContentRating = "TV-MA"
		}
		if err := c.UpsertTitle(ctx, show, true); err != nil {
			t.Fatal(err)
		}
		if id == 4 {
			continue
		}
		for num := 1; num <= 6; num++ {
			ep := core.Title{Key: core.EpisodeKey(id, 1, num), Type: core.TypeEpisode, ShowKey: show.Key, Season: 1, Episode: num, Title: "Episode", Released: past}
			switch num {
			case 2:
				ep.ContentRating = "TV-MA"
			case 3:
				ep.Keywords = []string{"hidden"}
			case 4:
				ep.Adult = true
			case 5:
				ep.Released = now.Add(time.Hour)
			case 6:
				ep.Released = time.Time{}
			}
			if err := c.upsert(ctx, ep, upsertOpts{detail: true}); err != nil {
				t.Fatal(err)
			}
		}
	}
	// Pinned episodes with unknown dates must survive the series lookup.
	c.SetPlaybackPins(func(k core.RatingKey) bool { return k == core.EpisodeKey(1, 1, 6) })
	c.pinVisibility.Store(&pinVisibility{gen: c.pinGen.Load(), at: time.Now(), keys: []int64{int64(core.EpisodeKey(1, 1, 6))}})
	policy := core.Filter{MaxContentRating: "TV-14", ExcludeKeywords: []string{"hidden"}}
	for _, f := range []core.Filter{
		{Type: core.TypeShow, MaxContentRating: "TV-14", ChildVisibility: &policy},
		{Type: core.TypeShow, ChildVisibility: &policy, ExcludeKeys: []core.RatingKey{core.EpisodeKey(1, 1, 1)}},
		{Type: core.TypeShow, ChildVisibility: &policy, IncludeKeys: []core.RatingKey{core.EpisodeKey(1, 1, 1), core.EpisodeKey(1, 1, 3)}},
	} {
		where, args, err := c.storedEpisodesProbeWhere(ctx, c.viewerPaging(ctx, f))
		if err != nil {
			t.Fatal(err)
		}
		var want int
		if err := c.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM catalog_titles e WHERE e.key>? AND e.key<? AND `+where, append([]any{episodeKeyStart, c.storedEpisodeKeyEnd()}, args...)...).Scan(&want); err != nil || want == 0 {
			t.Fatalf("reference: %d %v", want, err)
		}
		for _, off := range []bool{false, true} {
			c.titleIndexesMissing.Store(&map[string]bool{titleChildrenIndex: off})
			c.writeGen.Add(1)
			measured, stats := store.WithQueryStats(ctx)
			got, err := c.CountStoredEpisodes(measured, f)
			if err != nil || got != want {
				t.Fatalf("hints off %t: got %d, want %d: %v", off, got, want, err)
			}
			var pinned bool
			for _, stmt := range stats.Statements() {
				pinned = pinned || strings.Contains(stmt.SQL, "INDEXED BY "+titleChildrenIndex)
			}
			if pinned != (!off && f.IncludeKeys == nil) {
				t.Fatalf("hints off %t, include %v, pinned %t", off, f.IncludeKeys, pinned)
			}
		}
	}
}
