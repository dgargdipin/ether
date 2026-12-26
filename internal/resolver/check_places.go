package resolver

import (
	"context"
	"sync"
	"sync/atomic"

	"github.com/braedonsaunders/ether/internal/core"
)

// checkPlaces counts the copies that one Play checks at the same time. A
// release holds one place. While it goes through its other copies it may
// borrow the places that no other release needs any more. A nil value keeps
// those copies in line, one after another.
//
// Copies share the places for the first core.SharedPlayDownloads downloads of
// a press. After that they wait for each other again.
type checkPlaces struct {
	limit     int
	downloads *atomic.Int64

	mu       sync.Mutex
	taken    int
	open     bool // every release that needs a place has one
	running  int
	finished chan struct{} // closed when a check ends while others wait
}

func newCheckPlaces(ctx context.Context, limit int) *checkPlaces {
	downloads := core.PlayDownloads(ctx)
	if downloads == nil {
		downloads = &atomic.Int64{}
	}
	return &checkPlaces{limit: limit, downloads: downloads}
}

func (p *checkPlaces) sharing() bool {
	return p != nil && p.downloads.Load() < core.SharedPlayDownloads
}

// start counts the download of the next copy. Once the places are no longer
// shared, it first waits for the running checks. The caller calls finish.
func (p *checkPlaces) start(ctx context.Context) error {
	if p == nil {
		return nil
	}
	for {
		p.mu.Lock()
		if p.running == 0 || p.sharing() {
			p.running++
			p.downloads.Add(1)
			p.mu.Unlock()
			return nil
		}
		if p.finished == nil {
			p.finished = make(chan struct{})
		}
		finished := p.finished
		p.mu.Unlock()
		select {
		case <-finished:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (p *checkPlaces) finish() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.running--
	if p.finished != nil {
		close(p.finished)
		p.finished = nil
	}
	p.mu.Unlock()
}

type checkPlacesKey struct{}

func withCheckPlaces(ctx context.Context, p *checkPlaces) context.Context {
	return context.WithValue(ctx, checkPlacesKey{}, p)
}

func checkPlacesFrom(ctx context.Context) *checkPlaces {
	p, _ := ctx.Value(checkPlacesKey{}).(*checkPlaces)
	return p
}

// enter takes a place for the next release. last says that no other follows.
func (p *checkPlaces) enter(last bool) {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.taken++
	p.open = last
	p.mu.Unlock()
}

// lend lets the running releases borrow until the next one enters. That one
// has a lower quality and waits for all of them.
func (p *checkPlaces) lend() {
	p.mu.Lock()
	p.open = true
	p.mu.Unlock()
}

func (p *checkPlaces) leave() {
	if p == nil {
		return
	}
	p.mu.Lock()
	p.taken--
	p.mu.Unlock()
}

func (p *checkPlaces) borrow() bool {
	if !p.sharing() {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.open || p.taken >= p.limit {
		return false
	}
	p.taken++
	return true
}

// plainUsenet reports a copy that is read from the news servers only when it
// is checked: no local file and no link that an add-on opens.
func plainUsenet(rel core.Release) bool {
	return protocolOf(rel) == core.ProtocolUsenet && !rel.GrantedLocalFile() && !rel.OpensOnDemand()
}

// sameUpload reports two search results for the same posted files.
func sameUpload(a, b core.Release) bool {
	id := a.EffectiveContentID()
	return sameIndexedNZB(a, b) || id != "" && id == b.EffectiveContentID()
}

// ownQuality is sameQuality for copies that also match the title and the
// viewer's connection equally well.
func ownQuality(a, b candidate) bool {
	return plainUsenet(a.rel) && plainUsenet(b.rel) && sameQuality(a, b) &&
		a.identityWeak == b.identityWeak && a.identityConflict == b.identityConflict &&
		a.bandwidth == b.bandwidth && a.yearGuessed == b.yearGuessed && a.audioKnownWrong == b.audioKnownWrong
}
