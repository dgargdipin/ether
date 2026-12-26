package stream

import (
	"context"
	"errors"
	"testing"

	"github.com/braedonsaunders/ether/internal/core"
)

func TestEnsurePlanWithCandidateRejectsCachedPlanWithoutLayout(t *testing.T) {
	r := &release{
		planGate: make(chan struct{}, 1),
		plan:     &plan{name: "episode.mkv"},
	}
	p, err := r.ensurePlanWithCandidate(context.Background(), core.PriorityPrefetch, "", func([]*postedFile) {
		t.Fatal("announced a cached plan without a layout")
	})
	if p != nil || !errors.Is(err, ErrCorrupt) || !IsRejection(err) {
		t.Fatalf("ensurePlanWithCandidate returned plan %v, error %v; want nil plan and ErrCorrupt rejection", p, err)
	}
}
