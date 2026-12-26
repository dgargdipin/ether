package app

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/perfharness"
)

func TestComparePerfScalesStatementCeiling(t *testing.T) {
	for _, phase := range []string{"warm", "cold", "first", "cold Home"} {
		t.Run(phase, func(t *testing.T) {
			for _, tc := range []struct {
				name         string
				small, large int64
				fail         bool
			}{
				{"exact ceiling", 100, 170, false},
				{"one over", 100, 171, true},
				{"below fractional ceiling", 11, 36, false},
				{"above fractional ceiling", 11, 37, true},
				{"zero baseline at ceiling", 0, 20, false},
				{"zero baseline over ceiling", 0, 21, true},
				{"improvement", 100, 10, false},
			} {
				t.Run(tc.name, func(t *testing.T) {
					s, l := perfComparisonRow(phase, tc.small), perfComparisonRow(phase, tc.large)
					var report bytes.Buffer
					failures := comparePerfScales(&report, []*perfharness.Row{s}, []*perfharness.Row{l})
					wantCounts := fmt.Sprintf("%d → %d", tc.small, tc.large)
					if tc.fail {
						want := "statements grow with the library (" + wantCounts + ")"
						if len(failures) != 1 || !strings.Contains(failures[0].why, want) || failures[0].strict != (phase == "cold Home") {
							t.Fatalf("want failure %q for %s, got %+v", want, phase, failures)
						}
					} else if len(failures) != 0 {
						t.Fatalf("statement difference should be reported without failing: %+v", failures)
					}
					if !strings.Contains(report.String(), wantCounts) || !strings.Contains(report.String(), "large "+l.StatementSamples[0].Phase+" (sample)") {
						t.Fatalf("original counts or statement diagnostics missing from report:\n%s", &report)
					}
				})
			}
		})
	}
}

func TestComparePerfScalesReportsOriginalExportWork(t *testing.T) {
	s, l := perfComparisonRow("cold", 10), perfComparisonRow("cold", 100)
	s.Bytes, l.Bytes, l.Export = 100, 1000, true
	const sql = "SELECT id FROM titles WHERE id IN (?, ?)"
	for _, row := range []*perfharness.Row{s, l} {
		trace := &row.StatementSamples[0].Trace
		data := fmt.Sprintf(`{"statements":[{"sql":%q,"site":"browse","count":%d}]}`, sql, trace.Queries)
		if err := json.Unmarshal([]byte(data), trace); err != nil {
			t.Fatal(err)
		}
	}
	var report bytes.Buffer
	if failures := comparePerfScales(&report, []*perfharness.Row{s}, []*perfharness.Row{l}); len(failures) != 0 {
		t.Fatalf("export work grew in proportion to response bytes: %+v", failures)
	}
	for _, want := range []string{
		"the owner's cold-pass statements 10 → 100",
		"small cold (sample), 10 counted statements",
		"large cold (sample), 100 counted statements",
		"SELECT id FROM titles WHERE id IN (?...) [browse]",
	} {
		if !strings.Contains(report.String(), want) {
			t.Errorf("report is missing %q:\n%s", want, &report)
		}
	}
}

func TestComparePerfScalesMissingRequiredPlexHubPages(t *testing.T) {
	for _, step := range []string{"hub more", "hub more p2"} {
		t.Run(step, func(t *testing.T) {
			for _, status := range []string{"SKIP", "ok"} {
				s, l := perfComparisonRow("warm", 10), perfComparisonRow("warm", 10)
				s.Step, l.Step, s.Status, l.Status = step, step, status, status
				s.SkipCount, l.SkipCount = 1, 1
				s.Skipped, l.Skipped = "missing {hubMore}", "missing {hubMore}"
				failures := comparePerfScalesWithPolicy(&bytes.Buffer{}, []*perfharness.Row{s}, []*perfharness.Row{l}, true)
				if len(failures) != 1 || !failures[0].strict || !failures[0].coverage ||
					!strings.Contains(failures[0].why, "required Movies hub page missing") {
					t.Errorf("status %s: expected a blocking missing-page failure, got %+v", status, failures)
				}
			}
		})
	}
}

func TestComparePerfScalesMissingRequiredColdHome(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(s, l *perfharness.Row) ([]*perfharness.Row, []*perfharness.Row)
		want   string
	}{
		{"missing small row", func(s, l *perfharness.Row) ([]*perfharness.Row, []*perfharness.Row) {
			return nil, []*perfharness.Row{l}
		}, "missing small-catalogue Home sample"},
		{"missing large row", func(s, l *perfharness.Row) ([]*perfharness.Row, []*perfharness.Row) {
			return []*perfharness.Row{s}, nil
		}, "missing large-catalogue Home sample"},
		{"no accepted cold sample", func(s, l *perfharness.Row) ([]*perfharness.Row, []*perfharness.Row) {
			l.ColdWork = perfharness.Work{}
			return []*perfharness.Row{s}, []*perfharness.Row{l}
		}, "missing successful cold Home sample"},
		{"no cold trace", func(s, l *perfharness.Row) ([]*perfharness.Row, []*perfharness.Row) {
			s.StatementSamples = nil
			return []*perfharness.Row{s}, []*perfharness.Row{l}
		}, "missing successful cold Home sample"},
		{"rejected HTTP 200", func(s, l *perfharness.Row) ([]*perfharness.Row, []*perfharness.Row) {
			l.Errors = []string{"cold 200 cold Home did not complete"}
			return []*perfharness.Row{s}, []*perfharness.Row{l}
		}, "large cold 200 cold Home did not complete"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, l := tc.change(perfComparisonRow("cold Home", 10), perfComparisonRow("cold Home", 10))
			failures := comparePerfScales(&bytes.Buffer{}, s, l)
			if len(failures) != 1 || !failures[0].strict || !failures[0].coverage || !strings.Contains(failures[0].why, tc.want) {
				t.Fatalf("want strict failure %q, got %+v", tc.want, failures)
			}
		})
	}
}

func TestComparePerfScalesKeepsOtherRegressions(t *testing.T) {
	for _, tc := range []struct {
		name, phase string
		change      func(s, l *perfharness.Row)
		want        string
	}{
		{"step rows", "warm", func(_, l *perfharness.Row) {
			l.RowsBound, l.RowsMax = 100, 101
		}, "rows read 101 over the step's bound 100"},
		{"page rows", "warm", func(s, l *perfharness.Row) {
			s.PageCounted, l.PageCounted = true, true
			l.PageRows, l.PageBound, l.PageItems = 101, 100, 1
		}, "rows read 101 over what its 1 titles render (100)"},
		{"cold rows", "cold Home", func(_, l *perfharness.Row) {
			l.ColdWork.Rows = 2001
		}, "cold-pass rows grow with the library (0 → 2001)"},
		{"warm response time", "warm", func(_, l *perfharness.Row) {
			l.WarmP50 = 2*time.Second + time.Nanosecond
		}, "warm p50 2.000000001s over 2s"},
		{"database time", "warm", func(s, l *perfharness.Row) {
			s.DBTime, l.DBTime = 10*time.Millisecond, 150*time.Millisecond+time.Nanosecond
		}, "database time grows with the library"},
		{"cold Home writes", "cold Home", func(_, l *perfharness.Row) {
			l.StatementSamples[0].Trace.Writes = 1
		}, "cold Home wrote 1 statements"},
		{"failed response", "warm", func(_, l *perfharness.Row) {
			l.Status, l.Errors = "ERROR", []string{"warm 503 HTTP 503"}
		}, "large library request failed: warm 503 HTTP 503"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, l := perfComparisonRow(tc.phase, 10), perfComparisonRow(tc.phase, 11)
			tc.change(s, l)
			failures := comparePerfScales(&bytes.Buffer{}, []*perfharness.Row{s}, []*perfharness.Row{l})
			if len(failures) != 1 || !strings.Contains(failures[0].why, tc.want) {
				t.Fatalf("want failure %q, got %+v", tc.want, failures)
			}
		})
	}
}

func TestComparePerfScalesCIReportsWorkAndBlocksLatencyAndCoverage(t *testing.T) {
	s, l := perfComparisonRow("cold Home", 10), perfComparisonRow("cold Home", 100)
	l.StatementSamples[0].Trace.Writes = 1
	l.ColdWork.Rows = 3000
	l.DBTime = 200 * time.Millisecond
	var report bytes.Buffer
	compare := func() []gateFailure {
		report.Reset()
		return comparePerfScalesWithPolicy(&report, []*perfharness.Row{s}, []*perfharness.Row{l}, true)
	}
	if failures := compare(); len(failures) != 0 {
		t.Fatalf("work grew without a response regression: %+v", failures)
	}
	for _, want := range []string{"DIAGNOSTIC: ", "Home wrote 1 statements", "statements grow", "cold-pass rows grow", "database time grows"} {
		if !strings.Contains(report.String(), want) {
			t.Errorf("report is missing %q:\n%s", want, report.String())
		}
	}
	l.WarmP50 = 2*time.Second + time.Nanosecond
	if failures := compare(); len(failures) != 1 || failures[0].why != "warm p50 2.000000001s over 2s" || !strings.Contains(report.String(), "DIAGNOSTIC: ") {
		t.Fatalf("latency must fail alongside work evidence: %+v\n%s", failures, report.String())
	}
	l.Status, l.Errors = "ERROR", []string{"cold 503 HTTP 503"}
	if failures := compare(); len(failures) != 1 || !failures[0].coverage || !strings.Contains(failures[0].why, "503") {
		t.Fatalf("an HTTP failure must block CI: %+v", failures)
	}
}

func TestComparePerfScalesRequiresCoverageOnBothScales(t *testing.T) {
	for _, tc := range []struct {
		name, step               string
		smallStatus, largeStatus string
		smallSkip, largeSkip     string
		want                     []string
	}{
		{name: "matching errors", smallStatus: "ERROR", largeStatus: "ERROR", want: []string{"small library request failed: warm 503", "large library request failed: warm 503"}},
		{name: "small-only error", smallStatus: "ERROR", largeStatus: "ok", want: []string{"small library request failed: warm 503"}},
		{name: "large error behind small skip", smallStatus: "SKIP", smallSkip: "missing {id}", largeStatus: "ERROR", want: []string{"large library request failed: warm 503"}},
		{name: "small error behind large skip", smallStatus: "ERROR", largeStatus: "SKIP", largeSkip: "missing {id}", want: []string{"small library request failed: warm 503"}},
		{name: "both incomplete", smallStatus: "INCOMPLETE", largeStatus: "INCOMPLETE", want: []string{"small library request incomplete", "large library request incomplete"}},
		{name: "small incomplete", smallStatus: "INCOMPLETE", largeStatus: "ok", want: []string{"small library request incomplete"}},
		{name: "large incomplete behind skip", smallStatus: "SKIP", smallSkip: "missing {id}", largeStatus: "INCOMPLETE", want: []string{"large library request incomplete"}},
		{name: "absent small", largeStatus: "ok", want: []string{"missing small-catalogue request sample"}},
		{name: "absent large after error", smallStatus: "ERROR", want: []string{"missing large-catalogue request sample", "available request failed: warm 503"}},
		{name: "absent large after skip", smallStatus: "SKIP", smallSkip: "missing {id}", want: []string{"missing large-catalogue request sample"}},
		{name: "one-sided skip", smallStatus: "ok", largeStatus: "SKIP", largeSkip: "missing {id}", want: []string{"unmatched request skip"}},
		{name: "optional skip", smallStatus: "SKIP", largeStatus: "SKIP", smallSkip: "missing {personId}", largeSkip: "missing {personId}"},
		{name: "skip reasons differ", smallStatus: "SKIP", largeStatus: "SKIP", smallSkip: "missing {personId}", largeSkip: "missing {id}", want: []string{"unmatched request skip"}},
		{name: "required hub", step: "/hubs/sections/movies", smallStatus: "SKIP", largeStatus: "SKIP", smallSkip: "missing {movieSection}", largeSkip: "missing {movieSection}", want: []string{"required hub fixture did not supply a request"}},
		{name: "optional small genre hub", step: "/hubs/items/movie.toprated.genre", smallStatus: "SKIP", smallSkip: "missing {movieGenreHub}", largeStatus: "ok"},
		{name: "genre hub still required on large", step: "/hubs/items/movie.toprated.genre", smallStatus: "SKIP", smallSkip: "missing {movieGenreHub}", largeStatus: "SKIP", largeSkip: "missing {movieGenreHub}", want: []string{"required hub fixture did not supply a request"}},
		{name: "genre hub exception requires its own discovery skip", step: "/hubs/items/movie.toprated.genre", smallStatus: "SKIP", smallSkip: "missing {movieSection}", largeStatus: "ok", want: []string{"required hub fixture did not supply a request"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := func(status, skipped string) []*perfharness.Row {
				if status == "" {
					return nil
				}
				row := perfComparisonRow("warm", 10)
				if tc.step != "" {
					row.Step = tc.step
				}
				row.Status, row.Skipped = status, skipped
				if status == "ERROR" {
					row.Errors = []string{"warm 503 HTTP 503"}
				}
				return []*perfharness.Row{row}
			}
			var report bytes.Buffer
			failures := comparePerfScales(&report, rows(tc.smallStatus, tc.smallSkip), rows(tc.largeStatus, tc.largeSkip))
			if len(tc.want) == 0 {
				if len(failures) != 0 || strings.Contains(report.String(), "FAIL:") {
					t.Fatalf("expected a valid skip, got %+v\n%s", failures, &report)
				}
				return
			}
			if len(failures) != 1 || !failures[0].coverage || !failures[0].strict {
				t.Fatalf("want one strict coverage failure, got %+v", failures)
			}
			for _, want := range tc.want {
				if !strings.Contains(failures[0].why, want) || !strings.Contains(report.String(), want) {
					t.Errorf("want %q in the failure and report, got %+v\n%s", want, failures, &report)
				}
			}
		})
	}
}

func TestComparePerfScalesLeavesPlaybackSetupToPlaybackChecks(t *testing.T) {
	row := perfComparisonRow("warm", 10)
	row.Class, row.Status = "playback", "info"
	row.Errors = []string{"warm 404 HTTP 404"}
	playback := []*perfharness.Row{row}
	for _, sides := range [][2][]*perfharness.Row{{playback, playback}, {playback, nil}, {nil, playback}} {
		if failures := comparePerfScales(&bytes.Buffer{}, sides[0], sides[1]); len(failures) != 0 {
			t.Fatalf("provider-dependent playback setup should stay outside scale comparison: %+v", failures)
		}
	}
	small, large := perfComparisonRow("warm", 10), perfComparisonRow("warm", 10)
	for _, state := range []*perfharness.Row{small, large} {
		state.Client, state.Step, state.Class = "plex-appletv playback", "timeline progress", "state"
	}
	small.Status, small.Errors = "ERROR", []string{"warm 503 HTTP 503"}
	failures := comparePerfScales(&bytes.Buffer{}, []*perfharness.Row{small}, []*perfharness.Row{large})
	if len(failures) != 1 || !failures[0].coverage {
		t.Fatalf("playback state writes require coverage at both scales: %+v", failures)
	}
}

func TestRepeatedPerfFailuresKeepsCoverageFailures(t *testing.T) {
	small := perfComparisonRow("warm", 10)
	large := perfComparisonRow("warm", 10)
	key := small.Client + " | " + small.Step
	debt := map[string]bool{key: true}
	compare := func(counterpart *perfharness.Row) []gateFailure {
		return comparePerfScales(&bytes.Buffer{}, []*perfharness.Row{small}, []*perfharness.Row{counterpart})
	}
	good := compare(large)
	large.QueriesMin = 100
	growth := compare(large)
	large.Status = "INCOMPLETE"
	coverage := compare(large)
	if len(good) != 0 || len(growth) != 1 || len(coverage) != 1 {
		t.Fatalf("unexpected comparison results: good=%+v growth=%+v coverage=%+v", good, growth, coverage)
	}
	if !growth[0].isKnownDebt(debt) || coverage[0].isKnownDebt(debt) || !hasNewPerfFailure(coverage, debt) {
		t.Fatalf("debt should cover growth only: growth=%+v coverage=%+v", growth, coverage)
	}
	for _, tc := range []struct {
		name               string
		first, rerun, want []gateFailure
	}{
		{"first coverage failure survives recovery", coverage, good, coverage},
		{"rerun coverage failure survives a clean first comparison", good, coverage, coverage},
		{"rerun coverage failure does not confirm growth", growth, coverage, coverage},
		{"matching coverage failures are reported once", coverage, coverage, coverage},
		{"first-only growth remains advisory", growth, good, nil},
		{"rerun-only growth remains advisory", good, growth, nil},
		{"repeated growth still fails", growth, growth, growth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := repeatedPerfFailures(tc.first, tc.rerun); !slices.Equal(got, tc.want) {
				t.Fatalf("want %+v, got %+v", tc.want, got)
			}
		})
	}
}

func perfComparisonRow(phase string, queries int64) *perfharness.Row {
	row := &perfharness.Row{Client: "plex-appletv", Step: "/hubs", Status: "ok"}
	if phase == "cold Home" {
		row.ColdHome, phase = true, "cold"
		row.Step = "/hubs cold Home"
	}
	row.StatementSamples = []perfharness.StatementSample{
		{Phase: phase, Trace: perfharness.TraceRecord{Tag: "sample", Queries: queries}},
	}
	work := perfharness.Work{Queries: queries, Samples: 1}
	switch phase {
	case "warm":
		row.QueriesMin, row.QueriesMax = queries, queries
	case "cold":
		row.ColdWork = work
	case "first":
		row.FirstWork = work
	}
	return row
}
