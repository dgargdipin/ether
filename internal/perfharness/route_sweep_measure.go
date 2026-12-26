package perfharness

import (
	"context"
	"fmt"
	"net/http"
	"strings"
)

type sweepMeasurement struct {
	sample    SweepSample
	response  Result
	unsettled bool
}

func (r *Runner) measureSweepRequest(ctx context.Context, worker SweepWorker, request sweepRequest, s *session, phase string) sweepMeasurement {
	key := request.sampleKey(phase)
	sample := SweepSample{Skip: request.skip, Shape: request.step.Name}
	unsettled := false
	step := sweepFixtureContract(request)
	step.Name = request.key.Method + " " + request.key.Pattern
	if phase == "cold" && worker.BeforeCold != nil {
		worker.BeforeCold()
	}
	res := r.doAt(ctx, "sweep-"+phase, request.client, s, step, worker.Port)
	sample.Status, sample.OutputRows = res.Status, res.OutputRows
	expectedStatus := res.ExpectedStatus
	sample.ExpectedStatus = &expectedStatus
	if step.Stream == 0 {
		sample.ResponseTime = res.Dur
	}
	sample.OrderedPage = res.OrderedPage
	sample.SectionHubs = res.sectionHubs
	record, work, workErr := worker.Trace(res.Tag)
	sample.Work = work
	if res.Skipped != "" {
		sample.Issue = "missing fixture parameter " + strings.TrimPrefix(res.Skipped, "missing ")
	} else if !res.outcome().success() || res.Status >= 500 ||
		(res.Status == http.StatusNotFound && restrictedPluginHubSection(request) == "") {
		// The outcome may contain arbitrary response data. Keep
		// the shared report limited to status and error category.
		sample.Issue = fmt.Sprintf("request failed (HTTP %d)", res.Status)
		switch res.Err {
		case sweepColdHomeIncomplete, sweepSectionIncomplete, sweepProtocolRejected:
			// The harness's own fixed verdicts carry no response data.
			sample.Issue += ": " + res.Err
		}
	}
	switch {
	case record.Unsettled:
		unsettled = true
		sample.Issue = "background work did not settle"
	case sample.Issue != "":
	case record.Tag == "":
		sample.Issue = "missing per-request database trace"
	case record.Method != key.Method || record.Status != sample.Status:
		sample.Issue = "trace method or status differs from the measured response"
	case !sweepRegistrationMatches(request.registration(res), record.Registration):
		sample.Issue = "served by a different registration (" + record.Registration + ")"
	case workErr != nil:
		sample.Issue = workErr.Error()
	}
	if !record.Unsettled {
		sample.Trace = record
	}
	return sweepMeasurement{sample: sample, response: res, unsettled: unsettled}
}
