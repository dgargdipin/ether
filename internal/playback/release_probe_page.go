package playback

import (
	"context"
	"maps"
	"sync"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/reqmemo"
)

// releaseProbePageMemoKey names the request's durable probe page. A page of
// cards reads release_probes once; every later ranking pass in the same
// request, including passes whose context does not descend from the page's,
// reads its keys from here instead of the database.
const releaseProbePageMemoKey = "playback:release-probe-page"

// releaseProbePage holds every durable probe read this request made, misses
// included, for one publication generation. A newer publication empties it,
// so a probe published mid-request is read again rather than shadowed.
type releaseProbePage struct {
	mu         sync.Mutex
	generation uint64
	facts      map[string]core.MediaInfo
}

func requestReleaseProbePage(ctx context.Context) *releaseProbePage {
	if !reqmemo.Active(ctx) {
		return nil
	}
	page, _ := reqmemo.Do(ctx, releaseProbePageMemoKey, func() (*releaseProbePage, error) {
		return &releaseProbePage{}, nil
	})
	return page
}

// lookup reports a key the request already read at this generation.
func (p *releaseProbePage) lookup(key string, generation uint64) (core.MediaInfo, bool) {
	if p == nil {
		return core.MediaInfo{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.generation != generation {
		return core.MediaInfo{}, false
	}
	info, ok := p.facts[key]
	return info, ok
}

func (p *releaseProbePage) add(facts map[string]core.MediaInfo, generation uint64) {
	if p == nil || len(facts) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.generation != generation {
		if generation < p.generation {
			return
		}
		p.generation, p.facts = generation, nil
	}
	if p.facts == nil {
		p.facts = make(map[string]core.MediaInfo, len(facts))
	}
	maps.Copy(p.facts, facts)
}

// preloadedProbe returns a fact this request already read, from the probe
// page carried by ctx or from the request memo.
func preloadedProbe(ctx context.Context, page *releaseProbePage, key string, generation uint64) (core.MediaInfo, bool) {
	if batch, _ := ctx.Value(preloadedReleaseProbesKey{}).(preloadedReleaseProbes); batch.generation == generation {
		if info, ok := batch.facts[key]; ok {
			return info, true
		}
	}
	return page.lookup(key, generation)
}
