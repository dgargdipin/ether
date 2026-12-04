package catalog

import (
	"fmt"
	"testing"
)

func TestSearchPostingsProbesRareTermsAcrossWholeIndex(t *testing.T) {
	common := make([]uint32, 100_000)
	for i := range common {
		common[i] = uint32(i)
	}
	rare := []uint32{99_998, 99_999}
	got := make(map[uint32]struct{})
	collectSearchPostings([]searchPostingGroup{{common}, {rare}}, got)
	for _, id := range rare {
		if _, ok := got[id]; !ok {
			t.Fatalf("rare title %d missing from %v", id, got)
		}
	}
	if len(got) != len(rare) {
		t.Fatalf("unexpected candidates %v", got)
	}
}

func BenchmarkSearchPostingsByCatalogueSize(b *testing.B) {
	for _, size := range []int{65_000, 1_520_000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			common := make([]uint32, size)
			for i := range common {
				common[i] = uint32(i)
			}
			rare := []uint32{7, 900, uint32(size - 1)}
			groups := []searchPostingGroup{{common}, {rare}}
			b.ReportAllocs()
			for b.Loop() {
				got := make(map[uint32]struct{})
				collectSearchPostings(groups, got)
				if len(got) != len(rare) {
					b.Fatal(got)
				}
			}
		})
	}
}
