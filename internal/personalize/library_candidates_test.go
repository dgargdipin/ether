package personalize

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type versionedLibraryTestCatalog struct {
	*fakeCatalog
	revision atomic.Uint64
}

func (c *versionedLibraryTestCatalog) WriteGeneration() uint64 { return c.revision.Load() }

func TestLibraryCandidatePoolSharedAndRevisionBound(t *testing.T) {
	const id = 10
	var cat *versionedLibraryTestCatalog
	var libraryRevision atomic.Int64
	var pages atomic.Int64
	h := newHarness(t, func(o *Options) {
		cat = &versionedLibraryTestCatalog{fakeCatalog: o.Catalog.(*fakeCatalog)}
		o.Catalog = cat
		o.LibraryMembers = func(context.Context, core.LibraryID, []core.RatingKey) (map[core.RatingKey]bool, int64, bool, error) {
			return nil, libraryRevision.Load(), true, nil
		}
		o.BrowsePageLibrary = func(ctx context.Context, got core.LibraryID, q core.BrowseQuery) (core.Page, error) {
			pages.Add(1)
			if got != id || q.Filter.Type != core.TypeMovie || q.Limit != libraryPoolPageSize || !q.NoTotal ||
				core.CatalogViewerID(ctx) != 0 || q.Filter.MaxContentRating != "" {
				t.Errorf("non-neutral or unbounded browse: library=%d viewer=%d query=%+v", got, core.CatalogViewerID(ctx), q)
			}
			return core.Page{Items: []core.Title{{Key: core.MovieKey(42), Type: core.TypeMovie}}}, nil
		}
	})
	read := func(viewer int64, wantPages int64) *libraryPool {
		t.Helper()
		ctx := core.WithCatalogViewer(t.Context(), &core.User{ID: viewer, MaxContentRating: "PG"})
		_, _ = h.e.scopedLibraryPool(ctx, id, core.TypeMovie, false)
		if ready := h.e.BackgroundIdle(); ready != nil {
			select {
			case <-ready:
			case <-time.After(5 * time.Second):
				t.Fatal("library pool did not publish")
			}
		}
		pool, scoped := h.e.scopedLibraryPool(ctx, id, core.TypeMovie, false)
		if !scoped || pool == nil || len(pool.recent) != 1 || pages.Load() != wantPages {
			t.Fatalf("viewer %d: scoped=%v pages=%d, want %d", viewer, scoped, pages.Load(), wantPages)
		}
		return pool
	}
	cold := read(1, 4)
	if warm := read(2, 4); warm != cold {
		t.Fatal("viewer obtained a separate pool")
	}
	cat.revision.Add(1)
	catalogueChanged := read(2, 8)
	libraryRevision.Add(1)
	libraryChanged := read(1, 12)
	old := h.e
	old.Close()
	var err error
	h.e, err = New(old.opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.e.Close)
	if restarted := read(2, 12); restarted.version != libraryChanged.version {
		t.Fatalf("restarted node loaded pool version %d, want %d", restarted.version, libraryChanged.version)
	}
	if !(cold.version < catalogueChanged.version && catalogueChanged.version < libraryChanged.version) {
		t.Fatal("rebuilding either revision must invalidate the assembled rows")
	}
}
