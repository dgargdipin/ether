package perfharness

import (
	"fmt"
	"net/http"
	"strings"
	"time"
)

const (
	sweepCountVerdict = "statement count grows beyond the scale budget"
	sweepRowsVerdict  = "SQL rows grow beyond the scale budget"
	sweepScanVerdict  = "estimated scan rows grow beyond the scale budget"
	sweepSortVerdict  = "estimated temporary sort input grows beyond the scale budget"
	sweepStepsVerdict = "measured read steps grow beyond the scale budget"
	sweepDBVerdict    = "warm database time grows beyond the scale budget"
	sweepTimeVerdict  = "warm response takes more than 2 seconds"
	sweepStuckVerdict = "warm response takes more than 10 seconds"
)

func sweepHasResponse(sample SweepSample) bool {
	if sample.ExpectedStatus != nil {
		res := Result{Status: sample.Status, ExpectedStatus: *sample.ExpectedStatus}
		return sample.Status < http.StatusInternalServerError && res.outcome().success()
	}
	return sample.Status > 0 && sample.Status < http.StatusInternalServerError
}

func sweepComparable(small, large SweepSample) bool {
	return small.Skip == "" && large.Skip == "" && small.Issue == "" && large.Issue == "" &&
		small.Shape == large.Shape && sweepHasResponse(small) && sweepHasResponse(large)
}

func sweepClientBudget(key SweepKey, sample SweepSample) string {
	// The restricted bootstrap HEAD release check applies independently at
	// both sizes, including when both execute the same number of statements.
	const limit = 25
	path, _, _ := strings.Cut(key.Pattern, "?")
	if key.Surface == "vela" && key.Client == "vela restricted" && key.Phase == "warm" &&
		key.Method == http.MethodHead && path == "/vela/v0/bootstrap" && sample.Trace.Queries > limit {
		return fmt.Sprintf("client statement budget exceeded (%d > %d)", sample.Trace.Queries, limit)
	}
	return ""
}

type sweepScaleBudget struct {
	rowSlack    float64
	outputRatio float64
}

func routeSweepBudget(phase string, small, large SweepSample) sweepScaleBudget {
	budget := sweepScaleBudget{rowSlack: 200, outputRatio: 1}
	if phase == "cold" || phase == "first" {
		budget.rowSlack = 2000
	}
	if small.OutputRows > 0 && large.OutputRows > small.OutputRows {
		budget.outputRatio = float64(large.OutputRows) / float64(small.OutputRows)
	}
	return budget
}

func sweepStatementsGrow(small, large int64) bool {
	return float64(large) > 1.5*float64(small)+20
}

func (budget sweepScaleBudget) readsGrow(small, large int64) bool {
	// Permit work proportional to output growth, with the same fixed slack.
	// Use the larger allowance so a growing listing never gets both factors.
	return float64(large) > max(2, budget.outputRatio)*float64(small)+budget.rowSlack
}

func (budget sweepScaleBudget) statementGrowth(small, large SweepStatementWork) (count, scan, sort, steps bool) {
	return sweepStatementsGrow(small.Count, large.Count),
		budget.readsGrow(small.ScanRows, large.ScanRows),
		budget.readsGrow(small.SortRows, large.SortRows),
		budget.readsGrow(small.ReadSteps, large.ReadSteps)
}

func appendSweepScaleIssues(issues []string, phase string, small, large SweepSample) []string {
	budget := routeSweepBudget(phase, small, large)
	count := sweepStatementsGrow(small.Trace.Queries, large.Trace.Queries)
	scan := budget.readsGrow(small.Work.ScanRows, large.Work.ScanRows)
	sort := budget.readsGrow(small.Work.SortRows, large.Work.SortRows)
	steps := budget.readsGrow(small.Work.ReadSteps, large.Work.ReadSteps)
	// A cheaper query elsewhere in the request must not hide a growing scan
	// or sort. Check the work of each fingerprint that ran at the large size.
	for sql, statement := range large.Work.Statements {
		callsGrew, scanGrew, sortGrew, stepsGrew := budget.statementGrowth(small.Work.Statements[sql], statement)
		count, scan, sort, steps = count || callsGrew, scan || scanGrew, sort || sortGrew, steps || stepsGrew
	}
	for _, check := range []struct {
		fails   bool
		verdict string
	}{
		{count, sweepCountVerdict},
		{budget.readsGrow(small.Trace.Rows, large.Trace.Rows), sweepRowsVerdict},
		{scan, sweepScanVerdict},
		{sort, sweepSortVerdict},
		{steps, sweepStepsVerdict},
		{phase == "warm" && float64(large.Trace.DBTime) > 5*float64(small.Trace.DBTime)+float64(100*time.Millisecond), sweepDBVerdict},
	} {
		if check.fails {
			issues = append(issues, check.verdict)
		}
	}
	return issues
}
