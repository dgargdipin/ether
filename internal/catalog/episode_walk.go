package catalog

import (
	"crypto/sha256"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type episodeWalkKey struct {
	scope, filter [32]byte
	viewer        int64
	offset        int
}

type episodeWalkCursor struct {
	after   core.RatingKey
	gen     uint64
	expires time.Time
}

// A sequential walk keeps its position as availability advances. Keep the
// policy and window lengths in the identity, while SQL still evaluates the
// current gate, clock and viewer filters on every page.
func storedEpisodeWalkKey(scope string, f core.Filter, offset int) episodeWalkKey {
	if f.GateNow != 0 {
		for _, bound := range []*int64{&f.MovieGateCutoff, &f.ShowGateCutoff, &f.GateSeedCutoff} {
			if *bound != 0 {
				*bound = f.GateNow - *bound
			}
		}
		f.GateNow = 0
	}
	f.GateRev = 0
	f.SharedGateRevision = ""
	return episodeWalkKey{
		scope: sha256.Sum256([]byte(scope)), filter: sha256.Sum256([]byte(browseFilterKey(f))),
		viewer: f.CatalogViewerID, offset: offset,
	}
}

func (c *Catalog) episodeWalkAfter(key episodeWalkKey, gen uint64) core.RatingKey {
	c.cacheMu.Lock()
	defer c.cacheMu.Unlock()
	if cur, ok := c.episodeWalks.Get(key); ok && cur.gen == gen && time.Now().Before(cur.expires) {
		return cur.after
	}
	return 0
}

func (c *Catalog) rememberEpisodeWalk(key episodeWalkKey, gen uint64, items []core.Title) {
	if len(items) == 0 {
		return
	}
	key.offset += len(items)
	c.cacheMu.Lock()
	if c.writeGen.Load() == gen {
		c.episodeWalks.Add(key, episodeWalkCursor{after: items[len(items)-1].Key, gen: gen, expires: time.Now().Add(pageCursorTTL)})
	}
	c.cacheMu.Unlock()
}
