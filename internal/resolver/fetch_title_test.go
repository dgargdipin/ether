package resolver

import (
	"context"
	"sync"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

// titleSeeingIndexer notes the title each NZB download is made for.
type titleSeeingIndexer struct {
	*fakeIndexer
	mu   sync.Mutex
	seen map[string][2]core.RatingKey
}

func (i *titleSeeingIndexer) FetchNZB(ctx context.Context, r core.Release) ([]byte, error) {
	title, show := core.FetchTitle(ctx)
	i.mu.Lock()
	if i.seen == nil {
		i.seen = map[string][2]core.RatingKey{}
	}
	i.seen[r.ID] = [2]core.RatingKey{title, show}
	i.mu.Unlock()
	return i.fakeIndexer.FetchNZB(ctx, r)
}

func (i *titleSeeingIndexer) saw(id string) ([2]core.RatingKey, bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	v, ok := i.seen[id]
	return v, ok
}

// Downloads made while resolving a title name it (and its show), so the
// indexer's download record can say what each download was for.
func TestResolveNamesTheTitleOnEveryDownload(t *testing.T) {
	ep := episodeTitle()
	for _, tc := range []struct {
		name  string
		final bool // a final validation pass resolves outside the shared flight
		title *core.Title
		rels  []core.Release
		want  [2]core.RatingKey
	}{
		{"movie", false, matrixTitle(), movieReleases(), [2]core.RatingKey{matrixTitle().Key, 0}},
		{"movie final pass", true, matrixTitle(), movieReleases(), [2]core.RatingKey{matrixTitle().Key, 0}},
		{"episode", false, ep, []core.Release{rel("ep", "Boundary.Bay.S01E03.1080p.WEB-DL.DDP5.1.H.264-GRP", 2000)}, [2]core.RatingKey{ep.Key, core.ShowKey(1396)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx := &titleSeeingIndexer{fakeIndexer: &fakeIndexer{releases: tc.rels}}
			svc := New(idx, fakeHealth{}, nil, testCfg(), Options{})
			t.Cleanup(func() { svc.Close() })
			ctx := context.Background()
			if tc.final {
				ctx = core.WithValidationPass(ctx, nil, true)
			}
			res, err := svc.Resolve(ctx, core.ResolveRequest{Title: tc.title, Client: webCaps()})
			if err != nil || res == nil {
				t.Fatalf("resolve: %+v %v", res, err)
			}
			got, ok := idx.saw(res.Release.ID)
			if !ok || got != tc.want {
				t.Fatalf("download of %s carried %v (seen %v), want %v", res.Release.ID, got, ok, tc.want)
			}
		})
	}
}

func TestVersionPrecheckNamesTheTitleOnItsDownload(t *testing.T) {
	idx := &titleSeeingIndexer{fakeIndexer: &fakeIndexer{releases: variantReleases()}}
	f := newPrecheckFixtureWith(t, nil, idx)
	id := f.slot.Release.ID
	idx.mu.Lock()
	delete(idx.seen, id)
	idx.mu.Unlock()
	if n := f.svc.PrecheckVersions(context.Background(), f.req, f.slot.ID, core.Release{}, 1); n != 1 {
		t.Fatalf("pre-checks started = %d", n)
	}
	f.waitChecked(t, id)
	if got, ok := idx.saw(id); !ok || got != [2]core.RatingKey{f.req.Title.Key, 0} {
		t.Fatalf("pre-check download carried %v (seen %v), want title %d", got, ok, f.req.Title.Key)
	}
}
