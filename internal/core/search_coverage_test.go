package core

import (
	"context"
	"testing"
	"time"
)

// A gap (an indexer refused without a request) leaves the search
// incomplete but whole until the first refused indexer is back. Another
// missing answer makes it incomplete like any other.
func TestSearchCoverageGapOnly(t *testing.T) {
	now := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	outer, oc := WithSearchCoverage(context.Background())
	inner, ic := WithSearchCoverage(outer)
	if _, gapOnly := ic.GapOnly(); gapOnly || ic.Incomplete() {
		t.Fatal("a fresh record reports a gap")
	}
	NoteSearchGap(inner, now.Add(2*time.Hour))
	NoteSearchGap(inner, now.Add(time.Hour))
	NoteSearchGap(inner, now.Add(3*time.Hour))
	for name, c := range map[string]*SearchCoverage{"inner": ic, "outer": oc} {
		if until, gapOnly := c.GapOnly(); !gapOnly || !until.Equal(now.Add(time.Hour)) || !c.Incomplete() {
			t.Fatalf("%s: GapOnly = %v, %v, incomplete %v; want the earliest gap, incomplete", name, until, gapOnly, c.Incomplete())
		}
	}
	NoteSearchIncomplete(inner)
	if _, gapOnly := oc.GapOnly(); gapOnly || !oc.Incomplete() {
		t.Fatal("a missing answer besides the gap still reports only a gap")
	}
	zeroCtx, zero := WithSearchCoverage(context.Background())
	NoteSearchGap(zeroCtx, time.Time{})
	if _, gapOnly := zero.GapOnly(); gapOnly || !zero.Incomplete() {
		t.Fatal("a gap without an end must count as an ordinary missing answer")
	}
}
