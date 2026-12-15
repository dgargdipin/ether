package newznab

import (
	"context"
	"testing"

	"github.com/braedonsaunders/ether/internal/lane"
)

// tablePaceClass is the pacer class the lane table gives for ctx.
func tablePaceClass(ctx context.Context) paceClass {
	if lane.Decide(paceLane(ctx), lane.Pace, lane.Indexer) == lane.Waits {
		return paceForeground
	}
	if grab, _ := ctx.Value(paceGrabKey{}).(bool); grab {
		return paceGrab
	}
	return paceSearch
}

// TestPaceLaneOracle checks, for every marker combination, each also
// inside a caps fetch, as a search and as a grab, that the table's Pace
// cell for paceLane gives the class of the frozen predicate and of
// paceClassFor. There is no list of known differences.
func TestPaceLaneOracle(t *testing.T) {
	var seen [paceClasses]int
	lanes := map[lane.Lane]int{}
	for _, tc := range indexerLaneMatrix() {
		for _, grab := range []bool{false, true} {
			ctx, name := tc.ctx, tc.name
			if grab {
				ctx, name = withPaceGrab(ctx), name+" (grab)"
			}
			frozen, table, got := frozenPaceClass(ctx), tablePaceClass(ctx), paceClassFor(ctx)
			seen[frozen]++
			lanes[paceLane(ctx).Lane]++
			if table != frozen || got != frozen {
				t.Errorf("%s: frozen %s, table %s, paceClassFor %s", name,
					paceClassNames[frozen], paceClassNames[table], paceClassNames[got])
			}
		}
	}
	for cls, n := range seen {
		if n == 0 {
			t.Errorf("no case has class %s", paceClassNames[cls])
		}
	}
	for _, l := range []lane.Lane{lane.Play, lane.Prepare, lane.Ask, lane.Background} {
		if lanes[l] == 0 {
			t.Errorf("no case reads lane %s", l)
		}
	}
}
