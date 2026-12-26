package experience

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestDeepLibraryPageUsesCheckpoint(t *testing.T) {
	const offset = 10050
	previous, next := core.MovieKey(offset), core.MovieKey(offset+1)
	var queries []core.BrowseQuery
	generation := uint64(1)
	var seekErr error
	s := &Service{
		cursors: &episodeCursors{},
		d: ServiceDeps{BrowseGeneration: func() uint64 { return generation }, Browse: func(_ context.Context, q core.BrowseQuery) (core.Page, error) {
			queries = append(queries, q)
			if q.AfterKey == previous {
				if seekErr != nil {
					return core.Page{}, seekErr
				}
				return core.Page{Items: []core.Title{{Key: next}}, Total: offset + 1, TotalExact: true}, nil
			}
			return core.Page{Items: []core.Title{{Key: previous}}, Total: offset + 1, TotalExact: true}, nil
		}},
	}
	v := &core.User{ID: 2}
	q := core.BrowseQuery{Filter: core.Filter{Type: core.TypeMovie}, Sort: core.SortTitle, Offset: offset, Limit: 1}
	if _, err := s.browsePageEnd(t.Context(), q, s.libraryPageCheckpoint(v, q), true); !errors.Is(err, core.ErrLibraryPageUnavailable) || len(queries) != 0 {
		t.Fatalf("cold deep page issued %d catalogue reads, error %v", len(queries), err)
	}
	previousPage := q
	previousPage.Offset--
	key := s.libraryPageCheckpoint(v, previousPage)
	prior, err := s.browsePageEnd(t.Context(), previousPage, key, false)
	if err != nil {
		t.Fatal(err)
	}
	s.rememberPageEnd(key, previousPage.Offset, prior)
	page, err := s.browsePageEnd(t.Context(), q, s.libraryPageCheckpoint(v, q), true)
	if err != nil || len(queries) != 2 {
		t.Fatalf("deep page issued %d catalogue reads in total, error %v", len(queries), err)
	}
	if read := queries[1]; read.Offset != 0 || read.AfterKey != previous || !read.NoTotal || !read.CheapTotal || !read.TalliedTotalOnly {
		t.Fatalf("deep catalogue read used %+v", read)
	}
	if len(page.Items) != 1 || page.Items[0].Key != next || page.Total != offset+1 || !page.TotalExact {
		t.Fatalf("unexpected deep page %+v", page)
	}
	seekErr = core.ErrSeekUnavailable
	if _, err := s.browsePageEnd(t.Context(), q, key, true); !errors.Is(err, core.ErrLibraryPageUnavailable) || len(queries) != 3 {
		t.Fatalf("stale boundary issued %d catalogue reads in total, error %v", len(queries), err)
	}
	generation++
	if _, err := s.browsePageEnd(t.Context(), q, s.libraryPageCheckpoint(v, q), true); !errors.Is(err, core.ErrLibraryPageUnavailable) || len(queries) != 3 {
		t.Fatalf("new generation issued %d catalogue reads in total, error %v", len(queries), err)
	}
}
