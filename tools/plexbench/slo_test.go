package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSLOsAndBaselineDiff(t *testing.T) {
	base := summaryReport{
		DecisionP50MS: 100,
		DecisionP95MS: 200,
		TTFBP50MS:     3,
		TTFBP95MS:     5,
		SeekTTFBP95MS: new(float64(400)),
		SeekP95MS:     new(float64(1000)),
		AggregateMbps: 40,
		TotalStalls:   0,
	}
	cur := summaryReport{
		DecisionP50MS: 120,
		DecisionP95MS: 250,
		TTFBP50MS:     4,
		TTFBP95MS:     8,
		TotalSeeks:    2,
		SeekTTFBP95MS: new(float64(650)),
		SeekP95MS:     new(float64(1500)),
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
	if diff.DecisionP95DeltaMS != 50 || diff.SeekTTFBP95DeltaMS == nil || *diff.SeekTTFBP95DeltaMS != 250 || diff.SeekP95DeltaMS == nil || *diff.SeekP95DeltaMS != 500 || diff.AggregateMbpsDelta != -10 || diff.StallsDelta != 2 {
		t.Fatalf("unexpected baseline diff: %+v", diff)
	}
	if err := os.WriteFile(path, []byte(`{"seekP95Ms":1000}`), 0o600); err != nil {
		t.Fatal(err)
	}
	diff, err = computeBaselineDiff(path, cur)
	if err != nil || diff.SeekTTFBP95DeltaMS != nil || diff.SeekP95DeltaMS == nil || *diff.SeekP95DeltaMS != 500 {
		t.Fatalf("unexpected legacy baseline diff: %+v (%v)", diff, err)
	}

	viols := evaluateSLOs(cur, sloConfig{
		MaxDecisionP95MS: 220,
		MaxTTFBP95MS:     10,
		MaxSeekTTFBP95MS: 500,
		MaxSeekP95MS:     1200,
		MaxStalls:        1,
		MinAggregateMbps: 35,
	})
	if len(viols) != 5 {
		t.Fatalf("expected 5 SLO violations, got %d: %+v", len(viols), viols)
	}
}

func TestZeroSeekSamplesSurviveBaselineAndSLOs(t *testing.T) {
	now := time.Now()
	rep := aggregateSummary(benchConfig{}, now, now, []streamReport{{
		SeeksOK: 1, SeekTTFBsMS: []float64{0}, SeekLatenciesMS: []float64{0},
	}})
	if got := evaluateSLOs(rep, sloConfig{MaxSeekTTFBP95MS: 1, MaxSeekP95MS: 1}); len(got) != 0 {
		t.Fatalf("measured zeros exceed SLOs: %v", got)
	}
	raw, err := json.Marshal(rep)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(raw, []byte(`"seekTtfbP95Ms":0`)) || !bytes.Contains(raw, []byte(`"seekP95Ms":0`)) {
		t.Fatalf("zero percentiles missing from JSON: %s", raw)
	}
	for _, tc := range []struct {
		name     string
		baseline []byte
	}{
		{"current", raw},
		{"legacy with samples", []byte(`{"totalSeeks":1,"streams":[{"seekTtfbsMs":[0],"seekLatenciesMs":[0]}]}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "baseline.json")
			if err := os.WriteFile(path, tc.baseline, 0o600); err != nil {
				t.Fatal(err)
			}
			diff, err := computeBaselineDiff(path, rep)
			if err != nil || diff.SeekTTFBP95DeltaMS == nil || *diff.SeekTTFBP95DeltaMS != 0 || diff.SeekP95DeltaMS == nil || *diff.SeekP95DeltaMS != 0 {
				t.Fatalf("expected reported zero deltas, got %+v (%v)", diff, err)
			}
		})
	}
}
