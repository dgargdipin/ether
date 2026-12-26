package catalog

import (
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Every viewer and every change of a viewer's rules has lists of its own. The
// titles they hold together stay bounded, the lists used last stay, and one
// that nothing asked for in a day goes.
func TestKeptListsStayBounded(t *testing.T) {
	c := newChunkTestCatalog(t)
	now := c.now()
	c.SetNow(func() time.Time { return now })
	keep := func(key string, titles int) {
		c.listMu.Lock()
		defer c.listMu.Unlock()
		c.keepListLocked(key, listEntry{items: make([]core.Title, titles), expires: now.Add(c.listTTL)})
	}
	held := func() (titles int) {
		for _, e := range c.listCache {
			titles += len(e.items)
		}
		return titles
	}
	for viewer := range 5000 {
		now = now.Add(time.Second)
		keep(fmt.Sprint("viewer ", viewer), 20)
	}
	if n := held(); n > maxListTitles || n < maxListTitles/2 {
		t.Fatalf("5,000 viewers' lists hold %d titles, want at most %d and not an empty cache", n, maxListTitles)
	}
	if _, ok := c.listCache["viewer 4999"]; !ok {
		t.Fatal("the newest list is gone")
	}
	if _, ok := c.listCache["viewer 0"]; ok {
		t.Fatal("the oldest list is still there")
	}
	// Expired lists are shown while fresh ones load.
	now = now.Add(c.listTTL + listStale - time.Minute)
	keep("fresh", 20)
	c.DropStaleLists()
	if _, ok := c.listCache["viewer 4999"]; !ok {
		t.Fatal("an expired list went before its day was over")
	}
	now = now.Add(2 * time.Minute)
	c.DropStaleLists()
	if _, ok := c.listCache["fresh"]; !ok || len(c.listCache) != 1 {
		t.Fatalf("%d lists are left, want only the fresh one", len(c.listCache))
	}
}

// The watchlist check reads every followed show's episodes. A list no request
// can use again must not stay in memory until 256 shows are held, nor similar
// titles until 4,096 titles are.
func TestUnusableEpisodeAndSimilarListsGo(t *testing.T) {
	c := newChunkTestCatalog(t)
	now := c.now()
	c.SetNow(func() time.Time { return now })
	episodes := func(show int64) {
		c.grandCache[core.ShowKey(show)] = cachedBrowse{gen: c.writeGen.Load(), minute: c.minuteBucket()}
	}
	similar := func(movie int64) {
		if c.similarCache == nil {
			c.similarCache = map[core.RatingKey]listEntry{}
		}
		c.similarCache[core.MovieKey(movie)] = listEntry{expires: now.Add(c.listTTL)}
	}
	episodes(1)
	c.DropStaleLists()
	if len(c.grandCache) != 1 {
		t.Fatal("an episode list still in use went")
	}
	c.writeGen.Add(1)
	episodes(2)
	c.DropStaleLists()
	if _, ok := c.grandCache[core.ShowKey(2)]; !ok || len(c.grandCache) != 1 {
		t.Fatalf("%d episode lists are left after a catalogue write, want only the newer one", len(c.grandCache))
	}
	similar(1)
	now = now.Add(c.listTTL + similarStale - time.Minute)
	similar(2)
	c.DropStaleLists()
	if len(c.grandCache) != 0 {
		t.Fatal("an episode list of an earlier minute is still held")
	}
	if len(c.similarCache) != 2 {
		t.Fatal("expired similar titles went before their hour was over")
	}
	now = now.Add(2 * time.Minute)
	c.DropStaleLists()
	if _, ok := c.similarCache[core.MovieKey(2)]; !ok || len(c.similarCache) != 1 {
		t.Fatalf("%d similar lists are left, want only the newer one", len(c.similarCache))
	}
}
