package releaseparse

import (
	"hash/maphash"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

// Ranking asks about the same release names several times per pass and
// again on every playback start and detail page. The answers depend only
// on the name and on the current year (a year after next year belongs to
// the title), so they are kept here, keyed by both.

const (
	memoShards = 64
	// memoEntries bounds each memo. A parsed entry holds a ReleaseInfo
	// (360 bytes on amd64) plus a copy of the name and strings cut from it.
	memoEntries = 16384
	// memoMaxKey keeps unusually long names out of the memos.
	memoMaxKey = 512
	// memoMaxParsedItems keeps parses with long slices (a name can list
	// hundreds of episodes) out of the parse memo.
	memoMaxParsedItems = 64
)

type memoEntry[V any] struct {
	v    V
	year int
}

type memoShard[V any] struct {
	mu sync.Mutex
	m  map[string]memoEntry[V]
}

// memo is a bounded, sharded map from a name to a computed value. A full
// shard drops an arbitrary entry to admit a new one.
type memo[V any] struct {
	seed   maphash.Seed
	keep   func(V) bool // nil keeps every value
	shards [memoShards]memoShard[V]
}

func newMemo[V any]() *memo[V] {
	return &memo[V]{seed: maphash.MakeSeed()}
}

func (c *memo[V]) shard(key string) *memoShard[V] {
	return &c.shards[maphash.String(c.seed, key)%memoShards]
}

func (c *memo[V]) get(key string, year int) (V, bool) {
	sh := c.shard(key)
	sh.mu.Lock()
	e, ok := sh.m[key]
	sh.mu.Unlock()
	if !ok || e.year != year {
		var zero V
		return zero, false
	}
	return e.v, true
}

func (c *memo[V]) put(key string, year int, v V) {
	sh := c.shard(key)
	sh.mu.Lock()
	if sh.m == nil {
		sh.m = make(map[string]memoEntry[V])
	}
	if _, ok := sh.m[key]; !ok && len(sh.m) >= memoEntries/memoShards {
		for k := range sh.m {
			delete(sh.m, k)
			break
		}
	}
	sh.m[key] = memoEntry[V]{v: v, year: year}
	sh.mu.Unlock()
}

// memoized returns f(key) through c. The year is read before f runs, so a
// value computed across New Year is filed under the old year and recomputed.
func memoized[V any](c *memo[V], key string, f func(string) V) V {
	if len(key) > memoMaxKey {
		return f(key)
	}
	year := time.Now().Year()
	if v, ok := c.get(key, year); ok {
		return v
	}
	// Own the key: a name cut from a larger buffer must not pin it.
	key = strings.Clone(key)
	v := f(key)
	if c.keep == nil || c.keep(v) {
		c.put(key, year, v)
	}
	return v
}

var parsedNames = &memo[core.ReleaseInfo]{seed: maphash.MakeSeed(), keep: func(info core.ReleaseInfo) bool {
	return len(info.Seasons)+len(info.Episodes)+len(info.Languages)+len(info.SubtitleLanguages)+len(info.AbsoluteEpisodes) <= memoMaxParsedItems
}}

// Parse extracts structured info from a release name.
func Parse(name string) core.ReleaseInfo {
	const maxNameBytes = 1024
	if len(name) > maxNameBytes {
		name = name[:maxNameBytes]
	}
	return cloneReleaseInfo(memoized(parsedNames, name, parseName))
}

// cloneReleaseInfo copies the slices so a caller that appends to or edits
// its result cannot change the memo.
func cloneReleaseInfo(info core.ReleaseInfo) core.ReleaseInfo {
	info.Seasons = slices.Clone(info.Seasons)
	info.Episodes = slices.Clone(info.Episodes)
	info.Languages = slices.Clone(info.Languages)
	info.SubtitleLanguages = slices.Clone(info.SubtitleLanguages)
	info.AbsoluteEpisodes = slices.Clone(info.AbsoluteEpisodes)
	return info
}
