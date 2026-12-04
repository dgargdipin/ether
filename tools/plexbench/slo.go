package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
)

type sloConfig struct {
	MaxDecisionP95MS float64
	MaxTTFBP95MS     float64
	MaxSeekP95MS     float64
	MaxStalls        int // <0 disables check
	MinAggregateMbps float64
}

type sloViolation struct {
	Metric   string  `json:"metric"`
	Actual   float64 `json:"actual"`
	Limit    float64 `json:"limit"`
	Operator string  `json:"operator"`
}

type baselineDiff struct {
	BaselinePath       string  `json:"baselinePath"`
	DecisionP50DeltaMS float64 `json:"decisionP50DeltaMs"`
	DecisionP95DeltaMS float64 `json:"decisionP95DeltaMs"`
	TTFBP50DeltaMS     float64 `json:"ttfbP50DeltaMs"`
	TTFBP95DeltaMS     float64 `json:"ttfbP95DeltaMs"`
	SeekP95DeltaMS     float64 `json:"seekP95DeltaMs,omitempty"`
	AggregateMbpsDelta float64 `json:"aggregateMbpsDelta"`
	StallsDelta        int     `json:"stallsDelta"`
}

func evaluateSLOs(rep summaryReport, slo sloConfig) []sloViolation {
	var out []sloViolation
	if slo.MaxDecisionP95MS > 0 && rep.DecisionP95MS > slo.MaxDecisionP95MS {
		out = append(out, sloViolation{
			Metric: "decision_p95_ms", Actual: rep.DecisionP95MS, Limit: slo.MaxDecisionP95MS, Operator: "<=",
		})
	}
	if slo.MaxTTFBP95MS > 0 && rep.TTFBP95MS > slo.MaxTTFBP95MS {
		out = append(out, sloViolation{
			Metric: "ttfb_p95_ms", Actual: rep.TTFBP95MS, Limit: slo.MaxTTFBP95MS, Operator: "<=",
		})
	}
	if slo.MaxSeekP95MS > 0 && rep.TotalSeeks > 0 && rep.SeekP95MS > slo.MaxSeekP95MS {
		out = append(out, sloViolation{
			Metric: "seek_p95_ms", Actual: rep.SeekP95MS, Limit: slo.MaxSeekP95MS, Operator: "<=",
		})
	}
	if slo.MaxStalls >= 0 && rep.TotalStalls > slo.MaxStalls {
		out = append(out, sloViolation{
			Metric: "total_stalls", Actual: float64(rep.TotalStalls), Limit: float64(slo.MaxStalls), Operator: "<=",
		})
	}
	if slo.MinAggregateMbps > 0 && rep.AggregateMbps < slo.MinAggregateMbps {
		out = append(out, sloViolation{
			Metric: "aggregate_mbps", Actual: rep.AggregateMbps, Limit: slo.MinAggregateMbps, Operator: ">=",
		})
	}
	return out
}

func computeBaselineDiff(path string, cur summaryReport) (*baselineDiff, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read baseline %q: %w", path, err)
	}
	var base summaryReport
	if err := json.Unmarshal(b, &base); err != nil {
		return nil, fmt.Errorf("decode baseline %q: %w", path, err)
	}
	return &baselineDiff{
		BaselinePath:       path,
		DecisionP50DeltaMS: round2(cur.DecisionP50MS - base.DecisionP50MS),
		DecisionP95DeltaMS: round2(cur.DecisionP95MS - base.DecisionP95MS),
		TTFBP50DeltaMS:     round2(cur.TTFBP50MS - base.TTFBP50MS),
		TTFBP95DeltaMS:     round2(cur.TTFBP95MS - base.TTFBP95MS),
		SeekP95DeltaMS:     round2(cur.SeekP95MS - base.SeekP95MS),
		AggregateMbpsDelta: round2(cur.AggregateMbps - base.AggregateMbps),
		StallsDelta:        cur.TotalStalls - base.TotalStalls,
	}, nil
}

func printSLOsAndDiff(w io.Writer, rep summaryReport) {
	if rep.BaselineDiff != nil {
		d := rep.BaselineDiff
		fmt.Fprintf(w, "Baseline diff (%s): decision p50=%+.1fms p95=%+.1fms | ttfb p50=%+.1fms p95=%+.1fms | agg=%+.2f Mbps | stalls=%+d\n",
			d.BaselinePath, d.DecisionP50DeltaMS, d.DecisionP95DeltaMS, d.TTFBP50DeltaMS, d.TTFBP95DeltaMS, d.AggregateMbpsDelta, d.StallsDelta)
	}
	if len(rep.SLOViolations) > 0 {
		fmt.Fprintf(w, "SLO VIOLATIONS (%d):\n", len(rep.SLOViolations))
		for _, v := range rep.SLOViolations {
			fmt.Fprintf(w, "  - %s: %.2f (want %s %.2f)\n", v.Metric, v.Actual, v.Operator, v.Limit)
		}
	}
}
