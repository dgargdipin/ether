package frontend

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
)

type refillEditions struct {
	refilled []RatingKey
}

func (e *refillEditions) Editions(context.Context, *core.Viewer, core.Device, core.RatingKey) ([]Version, error) {
	return nil, nil
}

func (e *refillEditions) Variants(context.Context, core.ResolveRequest, int) ([]core.ReleaseVariant, error) {
	return nil, nil
}

func (e *refillEditions) RefillSearchCache(t *core.Title) <-chan struct{} {
	e.refilled = append(e.refilled, t.Key)
	return nil
}

func (e *refillEditions) Available(context.Context, core.RatingKey) (bool, bool) { return false, false }

func TestRefillDetailSearchMatchesPlexGating(t *testing.T) {
	ed := &refillEditions{}
	bursts := &DetailBurstTracker{}
	client := fmt.Sprintf("refill-%d", time.Now().UnixNano())
	movie := Title{Key: core.MovieKey(11), Type: TypeMovie, Released: time.Now().Add(-time.Hour)}
	RefillDetailSearch(ed, bursts, 1, client, movie)
	RefillDetailSearch(ed, bursts, 1, client, Title{Key: core.ShowKey(12), Type: TypeShow})
	RefillDetailSearch(ed, bursts, 1, client, Title{Key: core.PluginKey(13), Type: TypeMovie})
	RefillDetailSearch(ed, bursts, 1, client, Title{Key: core.MovieKey(14), Type: TypeMovie, Released: time.Now().Add(24 * time.Hour)})
	RefillDetailSearch(ed, bursts, 1, "", Title{Key: core.MovieKey(15), Type: TypeMovie})
	RefillDetailSearch(nil, bursts, 1, client, movie)
	if len(ed.refilled) != 1 || ed.refilled[0] != movie.Key {
		t.Fatalf("refilled %v, want only %d", ed.refilled, movie.Key)
	}

	// A client reading detail pages like a library sync gets no searches.
	crawler := client + "-sync"
	ed.refilled = nil
	for n := int64(1); n <= 20; n++ {
		RefillDetailSearch(ed, bursts, 1, crawler, Title{Key: core.MovieKey(100 + n), Type: TypeMovie})
	}
	if len(ed.refilled) >= 20 || len(ed.refilled) == 0 {
		t.Fatalf("burst gating refilled %d of 20 detail reads", len(ed.refilled))
	}
}
