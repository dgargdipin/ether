package resolver

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/braedonsaunders/ether/internal/animemap"
	"github.com/braedonsaunders/ether/internal/core"
)

// Simulate the ordinary cache lock and stall the first disk read. A private
// lookup must leave the lock free for the viewer's ordinary lookup.
type coldAnimeMap struct {
	mu      chan struct{}
	release chan struct{}
	started chan struct{}
}

func (m *coldAnimeMap) stall() {
	select {
	case <-m.started:
		return
	default:
		close(m.started)
		<-m.release
	}
}
func (m *coldAnimeMap) Lookup(ctx context.Context, _ core.SearchRequest, _ string) (int64, int, bool, error) {
	if core.KeepWork(ctx) {
		m.stall()
	}
	return 1, 1, true, nil
}
func (m *coldAnimeMap) LookupCached(core.SearchRequest, string) (int64, int, bool) {
	m.mu <- struct{}{}
	defer func() { <-m.mu }()
	m.stall()
	return 1, 1, true
}
func (m *coldAnimeMap) EntriesCached(core.SearchRequest) ([]animemap.Entry, uint64) {
	m.mu <- struct{}{}
	defer func() { <-m.mu }()
	m.stall()
	return nil, 1
}
func (*coldAnimeMap) LookupMemory(core.SearchRequest, string) (int64, int, bool)  { return 0, 0, false }
func (*coldAnimeMap) EntriesMemory(core.SearchRequest) ([]animemap.Entry, uint64) { return nil, 0 }

func TestKeepColdMapLeavesPlayIndependent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		m := &coldAnimeMap{mu: make(chan struct{}, 1), started: make(chan struct{}), release: make(chan struct{})}
		s := &Service{animeIDs: m}
		title := testAnimeEpisode()
		req := searchRequestFor(title)
		keep := core.WithKeptBackground(t.Context())
		go func() {
			search := s.searchRequest(keep, title)
			if _, ok := s.cachedSeaDexAniListID(keep, seaDexLookupKey(req), search, time.Now()); ok {
				t.Error("Keep used the disk cache directly")
				return
			}
			if id, _, ok, err := m.Lookup(keep, search, animemap.AniList); err != nil || !ok || id != 1 {
				t.Error("private lookup", id, ok, err)
			}
		}()
		<-m.started
		done := false
		go func() {
			id, ok := s.cachedSeaDexAniListID(core.WithExplicitPlay(t.Context()), seaDexLookupKey(req), req, time.Now())
			done = ok && id == 1
		}()
		synctest.Wait()
		if !done {
			t.Error("Play blocked on cold Keep map")
		}
		close(m.release)
		synctest.Wait()
	})
}
