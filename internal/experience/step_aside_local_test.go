package experience

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestStepAsideLocalResponseNeverWaitsForCompleteness(t *testing.T) {
	f := newStepAsideFixture()
	s := f.buildStepAside()
	s.opts.IndexedShows = func() (map[core.RatingKey]struct{}, uint64) { return nil, 0 }
	ctx := core.WithLocalResponse(context.Background())
	if got := s.FilterAvailable(ctx, []core.Title{f.heldMovie, f.fullShow}); len(got) != 1 || got[0].Key != f.fullShow.Key {
		t.Fatalf("cold snapshot should hide the matched movie and leave the show visible: %v", titleKeys(got))
	}
}
