package perfharness

import (
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestRouteSweepWarmTimingMedian(t *testing.T) {
	request := sweepSearchHintsRequest()
	key := request.sampleKey("warm")
	for _, test := range []struct {
		name   string
		times  []time.Duration
		median time.Duration
		slow   bool
	}{
		{"isolated slow response", []time.Duration{3 * time.Second, time.Second, 2 * time.Second}, 2 * time.Second, false},
		{"persistent overrun", []time.Duration{3 * time.Second, time.Second, 2*time.Second + 1}, 2*time.Second + 1, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			small := validSweepTiming(time.Second).sample
			original := validSweepTiming(4 * time.Second)
			original.sample.Trace.Queries = 91
			original.sample.Work.ReadSteps = 1000
			large := original.sample
			calls := 0
			confirmWarmTiming(&large, original, func() (sweepMeasurement, string) {
				defer func() { calls++ }()
				return validSweepTiming(test.times[calls]), ""
			})
			if calls != 3 || large.ResponseTime != original.sample.ResponseTime || large.Trace.Queries != 91 || large.Work.ReadSteps != 1000 {
				t.Fatalf("lost the original measurement or used the wrong number of repeats: %+v, calls %d", large, calls)
			}
			data, err := json.Marshal(large)
			if err != nil {
				t.Fatal(err)
			}
			var saved SweepSample
			if err := json.Unmarshal(data, &saved); err != nil {
				t.Fatal(err)
			}
			var report strings.Builder
			failures, diagnostics := CompareRouteSweepForCI(&report, SweepResults{key: small}, SweepResults{key: saved})
			if len(failures) != 0 || len(diagnostics) != 1 || slices.Contains(diagnostics[0].Verdicts, "large "+sweepTimeVerdict) != test.slow || saved.warmResponseTime() != test.median ||
				!slices.Contains(diagnostics[0].Verdicts, sweepCountVerdict) || !slices.Contains(diagnostics[0].Verdicts, sweepStepsVerdict) {
				t.Fatalf("incorrect gate result: failures=%+v diagnostics=%+v\n%s", failures, diagnostics, &report)
			}
			if !strings.Contains(report.String(), "original 4s | repeats [3s, 1s, "+test.times[2].String()+"] | median "+test.median.String()) {
				t.Fatalf("timing evidence was lost after serializing the row:\n%s", &report)
			}
		})
	}
}

func TestRouteSweepWarmTimingRejectsFailedAnswers(t *testing.T) {
	for _, test := range []struct {
		name   string
		change func(*sweepMeasurement)
	}{
		{"error status", func(m *sweepMeasurement) { m.sample.Status = http.StatusServiceUnavailable }},
		{"partial response", func(m *sweepMeasurement) { m.response.partialHome = true }},
		{"partial HTTP status", func(m *sweepMeasurement) { m.sample.Status = http.StatusPartialContent }},
		{"pending MediaBrowser page", func(m *sweepMeasurement) { m.response.sweepNoStore = true }},
		{"unattributed reads", func(m *sweepMeasurement) { m.sample.Issue = "unattributed database work during the request" }},
		{"unfinished response", func(m *sweepMeasurement) { m.response.BodySHA = "" }},
		{"changed page", func(m *sweepMeasurement) { m.sample.OutputRows++ }},
		{"changed item order", func(m *sweepMeasurement) {
			m.sample.OrderedPage = &sweepPageEvidence{Items: 1, OrderSHA256: "different"}
		}},
		{"changed target", func(m *sweepMeasurement) { m.response.sweepTarget = "/other" }},
		{"unexpected write", func(m *sweepMeasurement) { m.sample.Trace.Writes++ }},
	} {
		t.Run(test.name, func(t *testing.T) {
			request := sweepSearchHintsRequest()
			key := request.sampleKey("warm")
			before := validSweepTiming(time.Second)
			original := validSweepTiming(3 * time.Second)
			original.sample.Trace.Queries = 91
			failed := before
			test.change(&failed)
			worker := SweepWorker{ConfirmWarm: true}
			if !strings.HasPrefix(test.name, "changed ") {
				failed.sample.ResponseTime = 3 * time.Second
				if warmRepeatEligible(worker, request, before, failed) {
					t.Fatal("an invalid original response started timing confirmation")
				}
			}
			calls := 0
			large := original.sample
			confirmWarmTiming(&large, original, func() (sweepMeasurement, string) {
				calls++
				if calls == 1 {
					return before, ""
				}
				return failed, ""
			})
			if calls != 2 || !strings.Contains(large.WarmRepeatIssue, "warm timing repeat 2") || large.warmResponseTime() != original.sample.ResponseTime || large.Issue != "" {
				t.Fatalf("bad repeat continued or replaced the original: %+v, calls %d", large, calls)
			}
			failures, diagnostics := CompareRouteSweepForCI(io.Discard, SweepResults{key: before.sample}, SweepResults{key: large})
			if len(failures) != 1 || len(failures[0].Verdicts) != 1 || len(diagnostics) != 1 ||
				!slices.Contains(diagnostics[0].Verdicts, sweepCountVerdict) || !slices.Contains(diagnostics[0].Verdicts, "large "+sweepTimeVerdict) {
				t.Fatalf("lost failure or original work evidence: failures=%+v diagnostics=%+v", failures, diagnostics)
			}
		})
	}
}

func TestRouteSweepWarmTimingRestoresAndPrimes(t *testing.T) {
	synctest.Test(t, checkRouteSweepWarmTimingRestoresAndPrimes)
}

func checkRouteSweepWarmTimingRestoresAndPrimes(t *testing.T) {
	viewer := Viewer{ID: 1, Username: "owner", Owner: true}
	r := NewRunner(0, true, []Viewer{viewer})
	r.SetMatrixRoutes(MatrixRoutes{"emby": {{Method: http.MethodGet, Pattern: "/emby/Search/Hints"}}})
	request := sweepSearchHintsRequest()
	request.variant = true
	var force []bool
	var calls []string
	primed, cold := false, false
	pending := false
	worker := SweepWorker{
		ConfirmWarm: true,
		Cold: func(forceRestore bool) error {
			force = append(force, forceRestore)
			primed, cold = false, false
			return nil
		},
		BeforeCold: func() { cold = true },
		Trace: func(tag string) (TraceRecord, SweepWork, error) {
			return TraceRecord{Tag: tag, Method: http.MethodGet, Status: 200, Registration: "GET /Search/Hints"}, SweepWork{}, nil
		},
	}
	r.http.Transport = infuseReplayTransport(func(req *http.Request) (*http.Response, error) {
		phase, _, _ := strings.Cut(req.Header.Get("X-Ether-Perf-Tag"), "|")
		if req.URL.RequestURI() != "/emby/Search/Hints?SearchTerm=star&Limit=24" ||
			(phase == "sweep-cold" && (!cold || primed)) || phase == "sweep-warm" && !primed {
			t.Fatalf("wrong request or cache state: %v phase=%s cold=%t primed=%t", req.URL, phase, cold, primed)
		}
		calls = append(calls, phase)
		primed = true
		// Give every synthetic response a duration on the test's clock.
		time.Sleep(time.Millisecond)
		header := make(http.Header)
		if pending {
			header.Set("Cache-Control", "private, no-store")
		}
		return &http.Response{StatusCode: 200, Header: header, Body: io.NopCloser(strings.NewReader(`{"SearchHints":[{"ItemId":"one"}],"TotalRecordCount":1}`))}, nil
	})
	ctx := t.Context()
	s, _, ok, err := r.prepareSweepRequest(ctx, worker, viewer, request, false)
	if err != nil || !ok {
		t.Fatalf("could not prepare the original request: %v", err)
	}
	firstCold := r.measureSweepRequest(ctx, worker, request, s, "cold")
	firstWarm := r.measureSweepRequest(ctx, worker, request, s, "warm")
	firstWarm.sample.ResponseTime = sweepWarmLimit
	if warmRepeatEligible(worker, request, firstCold, firstWarm) {
		t.Fatal("a response exactly at the limit qualified")
	}
	firstWarm.sample.ResponseTime = 3 * time.Second
	if !warmRepeatEligible(worker, request, firstCold, firstWarm) {
		t.Fatalf("valid warm overrun did not qualify: cold issue %q, warm issue %q", warmTimingIssue(firstCold), warmTimingIssue(firstWarm))
	}
	if warmRepeatEligible(SweepWorker{}, request, firstCold, firstWarm) {
		t.Fatal("a run without release CI policy enabled confirmation")
	}
	for _, key := range []MatrixRouteKey{
		{Surface: "plex", Method: http.MethodGet, Pattern: "/video/:/transcode/universal/decision"},
		{Surface: "plex", Method: http.MethodGet, Pattern: "/:/scrobble"},
		{Surface: "emby", Method: http.MethodPost, Pattern: "/emby/Search/Hints"},
		{Surface: "vela", Method: http.MethodGet, Pattern: "/vela/v0/bootstrap"},
		{Surface: "vela", Method: http.MethodHead, Pattern: "/vela/v0/bootstrap"},
		{Surface: "vela", Method: http.MethodGet, Pattern: "/vela/v0/libraries/{id}/rows"},
	} {
		unsafe := request
		unsafe.key = key
		unsafe.variant = false
		if warmRepeatEligible(worker, unsafe, firstCold, firstWarm) {
			t.Errorf("request without a safe, distinguishable complete response qualified: %+v", key)
		}
	}
	recommendations := request
	recommendations.variant = false
	recommendations.key.Pattern = "/emby/Shows/Recommendations"
	recommendationAnswer := firstWarm.response
	recommendationAnswer.sweepTarget = "/emby/Shows/Recommendations?ParentId=plugin"
	if sweepRepeatableRead(recommendations, recommendationAnswer) {
		t.Fatal("scoped recommendations qualified without a publication marker")
	}
	recommendationAnswer.sweepTarget = "/emby/Shows/Recommendations?Limit=24"
	if !sweepRepeatableRead(recommendations, recommendationAnswer) {
		t.Fatal("default native recommendations did not qualify")
	}
	partialCold := firstCold
	partialCold.response.partialHome = true
	if warmRepeatEligible(worker, request, partialCold, firstWarm) {
		t.Fatal("a partial cold prime qualified")
	}
	result := firstWarm.sample
	confirmWarmTiming(&result, firstWarm, func() (sweepMeasurement, string) {
		return r.repeatSweepWarm(ctx, worker, viewer, request, firstCold)
	})
	if !slices.Equal(force, []bool{false, true, true, true}) ||
		!slices.Equal(calls, []string{"sweep-cold", "sweep-warm", "sweep-cold", "sweep-warm", "sweep-cold", "sweep-warm", "sweep-cold", "sweep-warm"}) ||
		result.WarmRepeatIssue != "" || !slices.Equal(result.WarmRepeats, []time.Duration{time.Millisecond, time.Millisecond, time.Millisecond}) {
		t.Fatalf("repeats did not start with identical fresh primes: forced=%v calls=%v result=%+v", force, calls, result)
	}
	pending, calls = true, nil
	if _, issue := r.repeatSweepWarm(ctx, worker, viewer, request, firstCold); !strings.HasPrefix(issue, "cold prime:") || !slices.Equal(calls, []string{"sweep-cold"}) {
		t.Fatalf("an unfinished prime did not stop the warm repeat: issue=%q calls=%v", issue, calls)
	}
}

func sweepSearchHintsRequest() sweepRequest {
	return sweepRequest{
		key: MatrixRouteKey{Surface: "emby", Method: http.MethodGet, Pattern: "/emby/Search/Hints"},
		client: Client{Name: "emby-sdk", Surface: "emby", SharedPrefix: "/emby", Headers: func(*session) http.Header {
			return make(http.Header)
		}},
		step: Step{Name: "/Search/Hints star", Path: "/Search/Hints?SearchTerm=star&Limit=24"},
	}
}

func validSweepTiming(elapsed time.Duration) sweepMeasurement {
	return sweepMeasurement{
		sample: SweepSample{Shape: "/Search/Hints star", Status: 200, ExpectedStatus: new(int), ResponseTime: elapsed, OutputRows: 1,
			Trace: TraceRecord{Tag: "measured", Queries: 10}, Work: SweepWork{ReadSteps: 10},
			OrderedPage: &sweepPageEvidence{Items: 1, OrderSHA256: "original"}},
		response: Result{BodySHA: "complete", Route: "GET /emby/Search/Hints", sweepTarget: "/emby/Search/Hints?SearchTerm=star&Limit=24"},
	}
}
