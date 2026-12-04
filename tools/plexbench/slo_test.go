package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestSLOsAndBaselineDiff(t *testing.T) {
	base := summaryReport{
		DecisionP50MS: 100,
		DecisionP95MS: 200,
		TTFBP50MS:     3,
		TTFBP95MS:     5,
		SeekP95MS:     1000,
		AggregateMbps: 40,
		TotalStalls:   0,
	}
	cur := summaryReport{
		DecisionP50MS: 120,
		DecisionP95MS: 250,
		TTFBP50MS:     4,
		TTFBP95MS:     8,
		TotalSeeks:    2,
		SeekP95MS:     1500,
		AggregateMbps: 30,
		TotalStalls:   2,
	}
	path := filepath.Join(t.TempDir(), "base.json")
	b, _ := json.Marshal(base)
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	diff, err := computeBaselineDiff(path, cur)
	if err != nil {
		t.Fatalf("computeBaselineDiff: %v", err)
	}
	if diff.DecisionP95DeltaMS != 50 || diff.AggregateMbpsDelta != -10 || diff.StallsDelta != 2 {
		t.Fatalf("unexpected baseline diff: %+v", diff)
	}
	viols := evaluateSLOs(cur, sloConfig{
		MaxDecisionP95MS: 220,
		MaxTTFBP95MS:     10,
		MaxSeekP95MS:     1200,
		MaxStalls:        1,
		MinAggregateMbps: 35,
	})
	if len(viols) != 4 {
		t.Fatalf("expected 4 SLO violations, got %d: %+v", len(viols), viols)
	}
}
