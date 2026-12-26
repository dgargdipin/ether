package perfharness

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestRouteSweepExactNotesKeepRawSQLDifferences(t *testing.T) {
	key := SweepKey{Phase: "warm"}
	small := SweepSample{Status: 200, Trace: TraceRecord{Queries: 10}, Work: SweepWork{
		ReadSteps: 100, Statements: map[string]SweepStatementWork{
			"select improved":   {Count: 3, ScanRows: 8, SortRows: 3},
			"select replaced":   {Count: 1},
			"select extra step": {Count: 1, ReadSteps: 100},
		},
	}}
	large := small
	large.Trace.Queries, large.Work.ReadSteps = 9, 101
	large.Work.Statements = map[string]SweepStatementWork{
		"select improved":   {Count: 2, ScanRows: 7, SortRows: 1},
		"select added":      {Count: 1},
		"select extra step": {Count: 1, ReadSteps: 101},
	}
	var report strings.Builder
	failures := CompareRouteSweep(&report, SweepResults{key: small}, SweepResults{key: large})
	if len(failures) != 0 {
		t.Fatalf("harmless changes failed: %+v", failures)
	}
	for _, want := range []string{
		"Exact differences (small/large) · statements 10/9 · read steps 100/101",
		"calls 3/2 | est. scan rows 8/7 | est. sort rows 3/1 | select improved",
		"calls 1/0 | select replaced",
		"calls 0/1 | select added",
		"read steps 100/101 | select extra step",
	} {
		if !strings.Contains(report.String(), want) {
			t.Errorf("missing %q in report:\n%s", want, report.String())
		}
	}
	large = small
	large.Work.Statements = maps.Clone(small.Work.Statements)
	large.Work.Statements["select added"] = large.Work.Statements["select replaced"]
	delete(large.Work.Statements, "select replaced")
	report.Reset()
	failures = CompareRouteSweep(&report, SweepResults{key: small}, SweepResults{key: large})
	if len(failures) != 0 || !strings.Contains(report.String(), "Exact differences by statement (small/large)") ||
		!strings.Contains(report.String(), "calls 1/0 | select replaced") || !strings.Contains(report.String(), "calls 0/1 | select added") {
		t.Errorf("SQL replacement at flat totals was lost or failed: %+v\n%s", failures, report.String())
	}
}

func TestRouteSweepCIReportsWorkAndBlocksRequests(t *testing.T) {
	key := SweepKey{MatrixRouteKey: MatrixRouteKey{Surface: "vela", Method: http.MethodHead, Pattern: "/vela/v0/bootstrap"}, Client: "vela restricted", Phase: "warm"}
	ok := SweepSample{Status: http.StatusOK, ExpectedStatus: new(int), ResponseTime: time.Second}
	expensive := ok
	expensive.Trace = TraceRecord{Queries: 50, Writes: 1, WriteTransactions: 1, Rows: 1000, DBTime: 500 * time.Millisecond}
	expensive.Work = SweepWork{ScanRows: 1000, SortRows: 1000, ReadSteps: 1000, Statements: map[string]SweepStatementWork{
		"update items": {Count: 9, Arguments: 9, Write: true},
	}}
	var report strings.Builder
	first := SweepResults{key: ok}
	failures, diagnostics := CompareRouteSweepForCI(&report, first, SweepResults{key: expensive})
	if len(failures) != 0 || len(diagnostics) != 1 || diagnostics[0].WriteTransactions == nil || !strings.Contains(report.String(), "DIAGNOSTIC: ") {
		t.Fatalf("work must produce evidence without blocking: failures=%+v diagnostics=%+v", failures, diagnostics)
	}
	for _, want := range []string{sweepWriteVerdict, "client statement budget exceeded", sweepLoopVerdict, sweepCountVerdict,
		sweepRowsVerdict, sweepScanVerdict, sweepSortVerdict, sweepStepsVerdict, sweepDBVerdict} {
		if !strings.Contains(strings.Join(diagnostics[0].Verdicts, "; "), want) {
			t.Errorf("work report lost %q: %+v", want, diagnostics)
		}
	}
	slow := ok
	slow.ResponseTime = 2*time.Second + time.Nanosecond
	failures, diagnostics = CompareRouteSweepForCI(io.Discard, first, SweepResults{key: slow})
	if len(failures) != 0 || len(diagnostics) != 1 || !slices.Equal(diagnostics[0].Verdicts, []string{"large " + sweepTimeVerdict}) {
		t.Fatalf("a slow response must be reported without blocking: failures=%+v diagnostics=%+v", failures, diagnostics)
	}
	if failures := CompareRouteSweep(io.Discard, first, SweepResults{key: slow}); len(failures) != 1 {
		t.Fatalf("a slow response must fail outside CI: %+v", failures)
	}
	stuck := ok
	stuck.ResponseTime = sweepStuckLimit + time.Nanosecond
	if failures, _ := CompareRouteSweepForCI(io.Discard, first, SweepResults{key: stuck}); len(failures) != 1 || !slices.Equal(failures[0].Verdicts, []string{"large " + sweepStuckVerdict}) {
		t.Fatalf("a stuck response must block: %+v", failures)
	}
	for _, status := range []int{http.StatusForbidden, http.StatusServiceUnavailable} {
		failed := expensive
		failed.Status, failed.ResponseTime = status, 0
		for _, pair := range [][2]SweepSample{{ok, failed}, {failed, ok}} {
			failures, diagnostics := CompareRouteSweepForCI(io.Discard, SweepResults{key: pair[0]}, SweepResults{key: pair[1]})
			if len(failures) != 1 || len(diagnostics) != 1 || !strings.Contains(strings.Join(failures[0].Verdicts, "; "), "request failed (HTTP ") {
				t.Fatalf("HTTP %d must block at either scale: failures=%+v diagnostics=%+v", status, failures, diagnostics)
			}
		}
	}
	if failures, _ := CompareRouteSweepForCI(io.Discard, first, nil); len(failures) != 1 {
		t.Fatalf("missing coverage must block CI: %+v", failures)
	}
}

func TestRouteSweepMaterialScaleBudgets(t *testing.T) {
	small := SweepSample{Status: 200, Trace: TraceRecord{Queries: 10, Rows: 100, DBTime: 20 * time.Millisecond},
		Work: SweepWork{ScanRows: 100, SortRows: 100, ReadSteps: 100}}
	for _, tc := range []struct {
		name, phase, want string
		change            func(*SweepSample)
	}{
		{"statements at limit", "warm", "", func(l *SweepSample) { l.Trace.Queries = 35 }},
		{"statements over", "warm", sweepCountVerdict, func(l *SweepSample) { l.Trace.Queries = 36 }},
		{"SQL rows at limit", "warm", "", func(l *SweepSample) { l.Trace.Rows = 400 }},
		{"SQL rows over", "warm", sweepRowsVerdict, func(l *SweepSample) { l.Trace.Rows = 401 }},
		{"sort rows at limit", "warm", "", func(l *SweepSample) { l.Work.SortRows = 400 }},
		{"sort rows over", "warm", sweepSortVerdict, func(l *SweepSample) { l.Work.SortRows = 401 }},
		{"cold scan at limit", "cold", "", func(l *SweepSample) { l.Work.ScanRows = 2200 }},
		{"cold scan over", "cold", sweepScanVerdict, func(l *SweepSample) { l.Work.ScanRows = 2201 }},
		{"warm DB time at limit", "warm", "", func(l *SweepSample) { l.Trace.DBTime = 200 * time.Millisecond }},
		{"warm DB time over", "warm", sweepDBVerdict, func(l *SweepSample) { l.Trace.DBTime = 200*time.Millisecond + 1 }},
		{"warm response at limit", "warm", "", func(l *SweepSample) { l.ResponseTime = 2 * time.Second }},
		{"warm response over", "warm", "large " + sweepTimeVerdict, func(l *SweepSample) { l.ResponseTime = 2*time.Second + 1 }},
		{"cold timing is evidence", "cold", "", func(l *SweepSample) {
			l.Trace.DBTime, l.ResponseTime = 3*time.Second, 4*time.Second
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key := SweepKey{Phase: tc.phase}
			large := small
			tc.change(&large)
			// The same sample fields survive a saved shard part and merge.
			data, err := json.Marshal(large)
			if err != nil {
				t.Fatal(err)
			}
			var saved SweepSample
			if err := json.Unmarshal(data, &saved); err != nil {
				t.Fatal(err)
			}
			var report strings.Builder
			failures := CompareRouteSweep(&report, SweepResults{key: small}, SweepResults{key: saved})
			if saved.ResponseTime != 0 && !strings.Contains(report.String(), "Response time (small/large) — / "+saved.ResponseTime.String()) {
				t.Errorf("missing response timing in report:\n%s", report.String())
			}
			if tc.want == "" && len(failures) == 0 {
				return
			}
			if len(failures) != 1 || !slices.Equal(failures[0].Verdicts, []string{tc.want}) {
				t.Errorf("wanted verdict %q, got %+v", tc.want, failures)
			}
		})
	}
}

func TestRouteSweepGrowingScansCannotHideInFlatTotals(t *testing.T) {
	key := SweepKey{Phase: "cold"}
	small := SweepSample{Status: 200, OutputRows: 24, Work: SweepWork{
		ScanRows: 52_500, SortRows: 52_500, ReadSteps: 52_500,
		Statements: map[string]SweepStatementWork{
			"select catalogue": {Count: 1, ScanRows: 5_000, SortRows: 5_000, ReadSteps: 5_000},
			"select other":     {Count: 1, ScanRows: 47_500, SortRows: 47_500, ReadSteps: 47_500},
		},
	}}
	large := small
	large.Work.Statements = map[string]SweepStatementWork{
		"select catalogue": {Count: 1, ScanRows: 50_000, SortRows: 50_000, ReadSteps: 50_000},
		"select other":     {Count: 1, ScanRows: 2_500, SortRows: 2_500, ReadSteps: 2_500},
	}
	failures := CompareRouteSweep(io.Discard, SweepResults{key: small}, SweepResults{key: large})
	if len(failures) != 1 || !slices.Equal(failures[0].Verdicts, []string{sweepScanVerdict, sweepSortVerdict, sweepStepsVerdict}) {
		t.Fatalf("growing catalogue work was lost: %+v", failures)
	}
	diffs := failures[0].FingerprintDiffs
	if len(diffs) != 2 || diffs[0].SQL != "select catalogue" || diffs[1].SQL != "select other" {
		t.Errorf("missing material growth or SQL improvement: %+v", diffs)
	}
}

func TestRouteSweepRestrictedVelaBootstrapHeadBudget(t *testing.T) {
	key := SweepKey{MatrixRouteKey: MatrixRouteKey{Surface: "vela", Method: http.MethodHead, Pattern: "/vela/v0/bootstrap"},
		Phase: "warm", Client: "vela restricted"}
	sample := func(count int64) SweepSample {
		return SweepSample{Status: 200, Trace: TraceRecord{Queries: count}}
	}
	for _, counts := range [][2]int64{{25, 25}, {25, 26}, {26, 25}, {26, 26}} {
		failures := CompareRouteSweep(io.Discard, SweepResults{key: sample(counts[0])}, SweepResults{key: sample(counts[1])})
		if counts == [2]int64{25, 25} {
			if len(failures) != 0 {
				t.Fatalf("25 statements at both sizes failed: %+v", failures)
			}
			continue
		}
		var want []string
		for i, scale := range []string{"small", "large"} {
			if counts[i] > 25 {
				want = append(want, scale+": client statement budget exceeded (26 > 25)")
			}
		}
		if len(failures) != 1 || !slices.Equal(failures[0].Verdicts, want) {
			t.Errorf("%v: wanted %q, got %+v", counts, want, failures)
		}
	}
	for _, change := range []func(*SweepKey){
		func(k *SweepKey) { k.Method = http.MethodGet },
		func(k *SweepKey) { k.Phase = "cold" },
		func(k *SweepKey) { k.Client = "vela" },
		func(k *SweepKey) { k.Pattern = "/vela/v0/rows" },
	} {
		other := key
		change(&other)
		if failures := CompareRouteSweep(io.Discard, SweepResults{other: sample(26)}, SweepResults{other: sample(26)}); len(failures) != 0 {
			t.Errorf("incorrectly applied bootstrap budget to %v: %+v", other, failures)
		}
	}
}

func TestRouteSweepHardFailuresSurviveScaleComparison(t *testing.T) {
	key := SweepKey{MatrixRouteKey: MatrixRouteKey{Surface: "plex", Method: http.MethodGet, Pattern: "/hubs"}, Phase: "warm"}
	valid := SweepResults{key: {Status: 200, Shape: "fixture"}}
	for _, tc := range []struct {
		name, want string
		change     func(SweepResults)
	}{
		{"missing pair", "different route coverage", func(r SweepResults) { delete(r, key) }},
		{"skip mismatch", "different route coverage", func(r SweepResults) { r[key] = SweepSample{Skip: "fixture skip"} }},
		{"request shape changed", "different fixture request shapes", func(r SweepResults) {
			r[key] = SweepSample{Status: 200, Shape: "other fixture"}
		}},
		{"missing response", "request failed (HTTP 0)", func(r SweepResults) { r[key] = SweepSample{Shape: "fixture"} }},
		{"HTTP failure", "request failed (HTTP 503)", func(r SweepResults) {
			r[key] = SweepSample{Status: 503, Shape: "fixture"}
		}},
		{"contract failure", sweepSectionIncomplete, func(r SweepResults) {
			r[key] = SweepSample{Status: 200, Shape: "fixture", Issue: sweepSectionIncomplete}
		}},
		{"missing scan work", "scan work unavailable", func(r SweepResults) {
			r[key] = SweepSample{Status: 200, Shape: "fixture", Issue: "scan work unavailable: a database statement is still open"}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			large := maps.Clone(valid)
			tc.change(large)
			failures := CompareRouteSweep(io.Discard, valid, large)
			if len(failures) != 1 || !strings.Contains(strings.Join(failures[0].Verdicts, " "), tc.want) {
				t.Errorf("hard failure %q disappeared: %+v", tc.want, failures)
			}
		})
	}
	skipped := SweepResults{key: {Skip: "fixture skip"}}
	if failures := CompareRouteSweep(io.Discard, skipped, skipped); len(failures) != 0 {
		t.Errorf("same explicit skip at both sizes failed: %+v", failures)
	}
}

func TestRouteSweepChecksStatusAndSlowSmallResponse(t *testing.T) {
	key := SweepKey{Phase: "warm"}
	ok := SweepSample{Status: 200, ExpectedStatus: new(int)}
	expectedConflict := http.StatusConflict
	conflict := SweepSample{Status: expectedConflict, ExpectedStatus: &expectedConflict}
	for _, tc := range []struct {
		name         string
		small, large SweepSample
		want         []string
	}{
		{"response mismatch", ok, SweepSample{Status: 204, ExpectedStatus: new(int)}, []string{"HTTP status differs across scales (200 → 204)"}},
		{"unexpected 4xx on both sides", SweepSample{Status: 403, ExpectedStatus: new(int)}, SweepSample{Status: 403, ExpectedStatus: new(int)}, []string{"small: request failed (HTTP 403)", "large: request failed (HTTP 403)"}},
		{"expected 4xx on both sides", conflict, conflict, nil},
		{"slow small with successful large", SweepSample{Status: 200, ResponseTime: 2*time.Second + 1}, ok, []string{"small " + sweepTimeVerdict}},
		{"slow small with failed large", SweepSample{Status: 200, ResponseTime: 2*time.Second + 1}, SweepSample{Status: 503}, []string{"small " + sweepTimeVerdict, "large: request failed (HTTP 503)"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			failures := CompareRouteSweep(io.Discard, SweepResults{key: tc.small}, SweepResults{key: tc.large})
			if len(tc.want) == 0 && len(failures) == 0 {
				return
			}
			if len(failures) != 1 || !slices.Equal(failures[0].Verdicts, tc.want) {
				t.Fatalf("wanted verdicts %v, got %+v", tc.want, failures)
			}
		})
	}
}
