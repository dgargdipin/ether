package catalog

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/config"
	"github.com/braedonsaunders/ether/internal/tmdb"
)

type pageLimitChangesSource struct {
	maxPage int
	pages   map[int][]tmdb.ChangedID
	total   int
}

func (s *pageLimitChangesSource) Changes(_ context.Context, _ bool, _, _ time.Time, page int) (*tmdb.Paged[tmdb.ChangedID], error) {
	if page > s.maxPage {
		return nil, &tmdb.HTTPError{
			StatusCode: http.StatusBadRequest,
			StatusMsg:  "Invalid page: Pages start at 1 and max at 500.",
		}
	}
	res := s.pages[page]
	if len(res) == 0 {
		res = []tmdb.ChangedID{{ID: int64(page)}}
	}
	return &tmdb.Paged[tmdb.ChangedID]{
		Page:       page,
		TotalPages: s.total,
		Results:    res,
	}, nil
}

func TestChangedIDsAdvancesPastTMDBPageLimitOnSingleDay(t *testing.T) {
	cat := universeCatalog(t, newUniverse(), config.Catalog{}, false)
	day := time.Date(2026, 12, 20, 0, 0, 0, 0, time.UTC)
	today := time.Date(2026, 12, 22, 0, 0, 0, 0, time.UTC)
	src := &pageLimitChangesSource{maxPage: 500, total: 1200}

	// Resuming a cursor stuck past TMDB's 500-page ceiling (e.g. page 1001)
	// must advance cleanly past that single day instead of failing forever.
	resume := &changeCursor{Day: day, Page: 1001, TotalPages: 1200}
	ids, next, err := cat.changedIDs(context.Background(), src, false, day, today, resume)
	if err != nil {
		t.Fatalf("changedIDs returned error on HTTP 400 page ceiling: %v", err)
	}
	if next != nil {
		t.Fatalf("expected nil continuation after advancing past capped day, got %+v", next)
	}
	if len(ids) == 0 {
		t.Fatalf("expected changed IDs collected from subsequent days")
	}
}
