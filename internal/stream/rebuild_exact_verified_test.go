package stream

import (
	"context"
	"errors"
	"testing"
)

// A two- or three-volume RAR set has every header read by the planner. When
// those facts do not add up to the member size, the plan must be rejected:
// rebuildExact used to answer nil and leave the plan without a layout, and the
// first read then dereferenced it.
func TestRebuildExactRejectsVerifiedPlanWithoutLayout(t *testing.T) {
	vols := []*postedFile{{}, {}, {}}
	info := []volInfo{
		{size: 100, dataOff: 10, dataSize: 90},
		{size: 100, dataOff: 10, dataSize: 90},
		{size: 50, dataOff: 10, dataSize: 40},
	}
	// The member claims more bytes than the three volumes hold.
	p := newPlan(nil, kindRAR, "episode.mkv", 300, vols, info, []bool{true, true, true})
	if err := p.init(); err == nil {
		t.Fatal("init accepted volumes that do not hold the member")
	}
	err := p.rebuildExact(context.Background(), verifier{})
	if err == nil {
		t.Fatal("rebuildExact accepted a fully verified plan that has no layout")
	}
	if !errors.Is(err, ErrCorrupt) {
		t.Fatalf("rebuildExact error = %v, want ErrCorrupt", err)
	}
	if p.layout() != nil {
		t.Fatal("rejected plan kept a layout")
	}
}

// The same state with facts that do add up gets its layout.
func TestRebuildExactBuildsMissingLayoutForVerifiedPlan(t *testing.T) {
	vols := []*postedFile{{}, {}, {}}
	info := []volInfo{
		{size: 100, dataOff: 10, dataSize: 90},
		{size: 100, dataOff: 10, dataSize: 90},
		{size: 50, dataOff: 10, dataSize: 40},
	}
	p := newPlan(nil, kindRAR, "episode.mkv", 220, vols, info, []bool{true, true, true})
	if err := p.rebuildExact(context.Background(), verifier{}); err != nil {
		t.Fatalf("rebuildExact: %v", err)
	}
	if got := p.layout().pieces(0, 220); len(got) != 3 {
		t.Fatalf("pieces = %d, want 3", len(got))
	}
}
