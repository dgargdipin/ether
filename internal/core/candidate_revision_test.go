package core

import (
	"context"
	"testing"
)

func TestDigestCandidateIDs(t *testing.T) {
	first := DigestCandidateIDs([]string{"b", "a"})
	if DigestCandidateIDs([]string{"a", "b"}) != first {
		t.Fatal("the digest depends on arrival order")
	}
	if DigestCandidateIDs([]string{"a", "b", "c"}) == first {
		t.Fatal("a new release did not change the digest")
	}
}

func TestSearchCoverageGapReachesOuterRecord(t *testing.T) {
	outer, oc := WithSearchCoverage(context.Background())
	inner, ic := WithSearchCoverage(outer)
	NoteSearchIncomplete(inner)
	if !ic.Incomplete() || !oc.Incomplete() {
		t.Fatal("a gap noted in a resolve must reach the playback-wide record")
	}
	// A fresh resolve record starts clean even under a gapped outer one.
	if _, fresh := WithSearchCoverage(outer); fresh.Incomplete() {
		t.Fatal("a fresh resolve record inherited an earlier gap")
	}
}
