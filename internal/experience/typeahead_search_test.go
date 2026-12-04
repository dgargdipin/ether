package experience

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/frontend"
)

type typeAheadDescriptionStub struct {
	fakeVibe
	cancelled string
}

func (*typeAheadDescriptionStub) DescriptiveSearchAvailable() bool { return true }

func (*typeAheadDescriptionStub) DescribeSearch(ctx context.Context, _ *core.User, _ string, _ bool) (core.DescriptiveResult, error) {
	if err := ctx.Err(); err != nil {
		return core.DescriptiveResult{}, err
	}
	return core.DescriptiveResult{State: "failed"}, errors.New("fixture model failed")
}

func (*typeAheadDescriptionStub) DescribeCached(*core.User, string) bool { return false }

func (s *typeAheadDescriptionStub) CancelDescribeSearch(_ *core.User, query string) {
	s.cancelled = query
}

func TestTypeAheadDescriptionSourceReportsFailureAndReleasesCancelledWork(t *testing.T) {
	viewer := &core.User{ID: 1, IsOwner: true}
	stub := &typeAheadDescriptionStub{}
	s := &Service{d: ServiceDeps{
		Protocol: "vela", Active: func(context.Context, int64) (*core.User, error) { return viewer, nil },
		Libraries: []Library{{ID: 1, Type: core.TypeMovie}},
		Search: Search{
			Catalog: func(context.Context, string, []core.MediaType, int) ([]core.Title, error) { return nil, nil },
			Vibe:    VibeSearch{Source: stub},
		},
	}}
	const query = "cozy rainy day comedies"
	page, err := s.SearchTypeAhead(t.Context(), viewer, core.Device{}, query, frontend.ItemQuery{SearchSupplements: true})
	if err != nil || len(page.Sources) != 1 || !page.Sources[0].Lead {
		t.Fatalf("description source = %+v, %v", page.Sources, err)
	}
	if _, err := page.Sources[0].Read(t.Context()); !errors.Is(err, core.ErrNotAvailable) {
		t.Fatalf("failed source err = %v", err)
	}
	ctx, stop := context.WithCancel(t.Context())
	stop()
	if _, err := page.Sources[0].Read(ctx); !errors.Is(err, context.Canceled) || stub.cancelled != query {
		t.Fatalf("cancelled source query %q, err = %v", stub.cancelled, err)
	}
}

func TestTypeAheadReadsBoundedLocalCardPages(t *testing.T) {
	viewer := &core.User{ID: 1, IsOwner: true}
	vis := Visibility{SectionFor: func(core.MediaType) (int, bool) { return 1, true }}
	items := make([]core.Title, 25)
	for i := range items {
		items[i] = core.Title{Key: core.MovieKey(int64(i + 1)), Type: core.TypeMovie, Title: fmt.Sprintf("Spider-Man %02d", i)}
	}
	s := &Service{d: ServiceDeps{
		Protocol: "vela", Active: func(context.Context, int64) (*core.User, error) { return viewer, nil },
		Libraries: []Library{{ID: 1, Type: core.TypeMovie}}, Visibility: vis,
		Search: Search{
			Visibility: vis,
			Catalog: func(ctx context.Context, query string, _ []core.MediaType, limit int) ([]core.Title, error) {
				if !core.SearchLocalOnly(ctx) || !core.SearchSummaryFacts(ctx) {
					t.Fatal("type-ahead requested provider work or full titles")
				}
				if query == "S" && limit != 5*frontend.TypeAheadMaxCards {
					t.Fatalf("short type-ahead candidate window = %d", limit)
				}
				return slices.Clone(items), nil
			},
		},
	}}
	page, err := s.SearchTypeAhead(t.Context(), viewer, core.Device{}, "S", frontend.ItemQuery{Limit: 50})
	if err != nil || len(page.Page.Items) != 12 || page.Continuation != frontend.ContinuationMore {
		t.Fatalf("first type-ahead page = %+v, %v", page, err)
	}
	next, err := s.SearchTypeAhead(t.Context(), viewer, core.Device{}, "Spider", frontend.ItemQuery{Offset: 12})
	if err != nil || len(next.Page.Items) != 12 || next.Page.Items[0].Key != items[12].Key {
		t.Fatalf("second type-ahead page = %+v, %v", next, err)
	}
}
