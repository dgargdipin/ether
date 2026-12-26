package perfharness

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSweepFailureTimingPreservesLatestAndHintsPhases(t *testing.T) {
	for _, stage := range []string{"latest_candidates", "search_hints_wait_titles"} {
		trace := TraceRecord{Status: http.StatusServiceUnavailable}
		trace.SetSweepFailureTiming("catalogue_deadline", stage, map[string]time.Duration{
			stage: time.Second, "search_hints_titles_exact_total": 500 * time.Millisecond,
			"search_hints_titles_page_rank": 200 * time.Millisecond, "search_hints_titles_private_value": time.Second,
		})
		failure := trace.FailureTiming
		if failure == nil || failure.Phase != stage || failure.Reason != "catalogue_deadline" || len(failure.Phases) != 3 ||
			failure.Phases["search_hints_titles_exact_total"] != 500*time.Millisecond ||
			failure.Phases["search_hints_titles_page_rank"] != 200*time.Millisecond {
			t.Fatalf("unexpected sanitized failure timing: %+v", failure)
		}
	}
}

func TestRouteSweepOrderedPageEvidence(t *testing.T) {
	hints := []byte(`{"SearchHints":[{"ItemId":"first"},{"ItemId":"second"}],"TotalRecordCount":40}`)
	for _, route := range []string{
		"GET /jellyfin/Search/Hints", "GET /emby/Search/Hints",
		"GET /jellyfin/Search/Hints?searchTerm=star&limit=24&userId={userId}",
		"GET /emby/Search/Hints?SearchTerm=star&Limit=24&UserId={userId}",
	} {
		evidence := sweepOrderedPageEvidence(route, hints)
		if evidence == nil || evidence.Items != 2 || evidence.Total == nil || *evidence.Total != 40 || len(evidence.OrderSHA256) != 64 {
			t.Fatalf("%s: want two IDs and total 40, got %+v", route, evidence)
		}
		reversed := sweepOrderedPageEvidence(route, []byte(`{"SearchHints":[{"ItemId":"second"},{"ItemId":"first"}],"TotalRecordCount":40}`))
		if reversed == nil || reversed.OrderSHA256 == evidence.OrderSHA256 {
			t.Fatalf("%s: evidence did not distinguish reversed order", route)
		}
		if sweepOrderedPageEvidence(route, []byte(`{"SearchHints":[{"Name":"no-id"}],"TotalRecordCount":1}`)) != nil ||
			sweepOrderedPageEvidence(route, []byte(`{"SearchHints":[]}`)) != nil {
			t.Fatalf("%s: incomplete payload supplied ordered evidence", route)
		}
	}
	const premiere = "GET /jellyfin/Items?SortBy=PremiereDate&Limit=16&Recursive=true&IncludeItemTypes=Movie%2CSeries&userId={userId}"
	items := []byte(`{"Items":[{"Id":"first","MediaSources":[{}, {}, {}]}],"TotalRecordCount":30}`)
	evidence := sweepOrderedPageEvidence(premiere, items)
	if evidence == nil || evidence.Items != 1 || evidence.Total == nil || *evidence.Total != 30 {
		t.Fatalf("premiere: want a single page item and total 30, got %+v", evidence)
	}
	if sweepOrderedPageEvidence("GET /jellyfin/Items", items) != nil {
		t.Fatal("an unrelated request collected ordered evidence")
	}
	const latest = "GET /emby/Users/{userId}/Items/Latest?ParentId={moviesView}&Limit=16&Fields=PrimaryImageAspectRatio"
	evidence = sweepOrderedPageEvidence(latest, []byte(`[{"Id":"first"},{"Id":"second"}]`))
	if evidence == nil || evidence.Items != 2 || evidence.Total != nil || len(evidence.OrderSHA256) != 64 {
		t.Fatalf("scoped Latest: want two IDs and no wire total, got %+v", evidence)
	}
}

func TestRestrictedPlexMovieSectionSweepRequiresThreeHubs(t *testing.T) {
	const full = `{"MediaContainer":{"size":3,"Hub":[{},{},{}]}}`
	const privateTitle = "private fixture title"
	const nested = `{"MediaContainer":{"size":1,"Hub":[{"Metadata":[{"title":"` + privateTitle + `"},{},{}]}]}}`
	var covered int
	var checked Step
	for _, client := range MatrixClients(false, false) {
		if client.Name != "plex-web" && client.Name != "plex-android" {
			continue
		}
		for _, step := range client.Steps {
			if step.Name != "/hubs/sections/movies" {
				continue
			}
			covered++
			request := sweepRequest{key: MatrixRouteKey{Surface: "plex", Method: http.MethodGet}, client: client, step: step, restricted: true}
			checked = sweepFixtureContract(request)
			if checked.Path != plexMovieSectionHubs || checked.ExpectedStatus != http.StatusOK ||
				checked.ColdHome || checked.requiredSectionHubs != 3 {
				t.Fatalf("%s lost the exact regular-cache fixture contract", client.Name)
			}
			request.restricted = false
			if sweepFixtureContract(request).requiredSectionHubs != 0 {
				t.Errorf("%s changed the owner request", client.Name)
			}
		}
	}
	if covered != 2 {
		t.Fatalf("expected Web and Android requests, got %d", covered)
	}
	for _, tc := range []struct {
		name, body, issue string
		want              sweepSectionEvidence
	}{
		{"complete", full, "", sweepSectionEvidence{JSON: true, Hubs: 3}},
		{"partial", full, sweepSectionIncomplete, sweepSectionEvidence{JSON: true, Hubs: 3, Partial: true}},
		{"nested", nested, sweepProtocolRejected, sweepSectionEvidence{JSON: true, Hubs: 1}},
		{"invalid JSON", privateTitle, sweepProtocolRejected, sweepSectionEvidence{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.want.Partial {
					w.Header().Set("X-Ether-Home-Partial", "1")
				}
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			port := server.Listener.Addr().(*net.TCPAddr).Port
			runner := NewRunner(port, false, []Viewer{{ID: 1, Owner: true}})
			state := &session{vars: map[string]string{"movieSection": "1"}}
			key := SweepKey{MatrixRouteKey: MatrixRouteKey{Surface: "plex", Method: http.MethodGet, Pattern: checked.Path}, Phase: "warm"}
			client := plexClient("plex-web", "Plex Web", "Chrome", "Windows")
			res := runner.doAt(t.Context(), "sweep-warm", client, state, checked, port)
			if res.Status != http.StatusOK || res.Err != tc.issue || res.sectionHubs == nil || *res.sectionHubs != tc.want {
				t.Fatalf("unexpected section outcome: status=%d issue=%q evidence=%+v", res.Status, res.Err, res.sectionHubs)
			}
			sample := SweepSample{Status: res.Status, SectionHubs: res.sectionHubs, Issue: res.Err}
			encoded, err := json.Marshal(sample)
			if err != nil {
				t.Fatal(err)
			}
			var decoded SweepSample
			if err := json.Unmarshal(encoded, &decoded); err != nil || decoded.SectionHubs == nil || *decoded.SectionHubs != tc.want {
				t.Fatalf("section counts lost in shard JSON: %v", err)
			}
			var report strings.Builder
			failures := CompareRouteSweep(&report, SweepResults{key: sample}, SweepResults{key: decoded})
			want := fmt.Sprintf("JSON decoded %t | top-level hubs %d | partial %t", tc.want.JSON, tc.want.Hubs, tc.want.Partial)
			if strings.Count(report.String(), want) != 2 || strings.Contains(report.String(), privateTitle) || strings.Contains(string(encoded), privateTitle) {
				t.Fatal("aggregate evidence was lost or response content was retained")
			}
			if tc.issue != "" {
				if len(failures) != 1 || !strings.Contains(report.String(), tc.issue) {
					t.Fatal("section failure disappeared from the merged report")
				}
				failure := failures[0]
				if failure.SmallSectionHubs == nil || *failure.SmallSectionHubs != tc.want ||
					failure.LargeSectionHubs == nil || *failure.LargeSectionHubs != tc.want {
					t.Fatal("section evidence disappeared from the merged failures")
				}
			}
		})
	}
}

func TestRouteSweepFingerprintEvidence(t *testing.T) {
	small := SweepSample{Work: SweepWork{Statements: map[string]SweepStatementWork{
		"select bounded": {Count: 1},
		"select grew":    {Count: 1, ScanRows: 100, SortRows: 100},
		"select removed": {Count: 1},
	}}}
	large := SweepSample{Work: SweepWork{Statements: map[string]SweepStatementWork{
		"select bounded":             {Count: 1},
		"select grew":                {Count: 1, ScanRows: 1000, SortRows: 1000},
		"update items set title = ?": {Count: 1, Write: true},
	}}}
	large.Trace.WriteTransactions = 1
	for i := range 30 {
		large.Work.Statements[fmt.Sprintf("select item_%02d", i)] = SweepStatementWork{Count: 2}
	}
	issues := []string{sweepCountVerdict, sweepScanVerdict, sweepSortVerdict, sweepWriteVerdict}
	failure := newSweepFailure(SweepKey{}, "sample", issues, small, large)
	if len(failure.FingerprintDiffs) != 25 || failure.Omitted != 8 {
		t.Fatalf("got %d displayed and %d omitted fingerprints", len(failure.FingerprintDiffs), failure.Omitted)
	}
	var report strings.Builder
	failure.writeStatements(&report)
	for _, want := range []string{
		"calls 0/1 | write calls 0/1 | update items set title = ?",
		"est. scan rows 100/1000 | est. sort rows 100/1000 | select grew",
		"+8 more fingerprints",
		"Write transactions 0/1",
	} {
		if !strings.Contains(report.String(), want) {
			t.Errorf("report did not contain %q:\n%s", want, report.String())
		}
	}
	if strings.Contains(report.String(), "select bounded") {
		t.Error("report included unchanged bounded SQL")
	}

	// An absent fingerprint is reported with zero calls at that scale.
	delete(large.Work.Statements, "update items set title = ?")
	large.Work.Statements["select grew"] = small.Work.Statements["select grew"]
	for i := range 30 {
		delete(large.Work.Statements, fmt.Sprintf("select item_%02d", i))
	}
	failure = newSweepFailure(SweepKey{}, "sample", []string{sweepCountVerdict}, small, large)
	if len(failure.FingerprintDiffs) != 1 {
		t.Fatalf("got %d count differences, want 1", len(failure.FingerprintDiffs))
	}
	if diff := failure.FingerprintDiffs[0]; diff.SQL != "select removed" || diff.Count == nil || *diff.Count != (sweepScalePair{Small: 1}) {
		t.Errorf("wrong count difference: %+v", diff)
	}
}

func TestRouteSweepItemLoops(t *testing.T) {
	key := SweepKey{MatrixRouteKey: MatrixRouteKey{Surface: "plex", Method: "GET", Pattern: "/hubs"}, Phase: "warm"}
	sample := func(arguments int) SweepResults {
		return SweepResults{key: {Status: 200, Work: SweepWork{Statements: map[string]SweepStatementWork{
			"select * from releases where title = ?": {Count: int64(arguments), Arguments: arguments, Site: "internal/a.go:1 < internal/b.go:2"},
		}}}}
	}
	// The same per-item loop at both scales grows nothing; the loop itself fails.
	failures := CompareRouteSweep(io.Discard, sample(SweepLoopLimit+1), sample(SweepLoopLimit+1))
	if len(failures) != 1 || len(failures[0].Verdicts) != 2 || !strings.Contains(failures[0].Verdicts[0], "small: "+sweepLoopVerdict) ||
		!strings.Contains(failures[0].Verdicts[0], "with 9 different arguments at internal/a.go:1 < internal/b.go:2") {
		t.Fatalf("per-item loop was not reported: %+v", failures)
	}
	if failures := CompareRouteSweep(io.Discard, sample(SweepLoopLimit), sample(SweepLoopLimit)); len(failures) != 0 {
		t.Fatalf("a statement within the limit failed: %+v", failures)
	}
}

func TestRouteSweepReadsPerOutputRow(t *testing.T) {
	key := SweepKey{MatrixRouteKey: MatrixRouteKey{Surface: "stremio", Method: "GET", Pattern: "/stremio/{stremio}/manifest.json"}, Phase: "warm"}
	sample := func(steps, output int64) SweepResults {
		return SweepResults{key: {Status: 200, OutputRows: output, Work: SweepWork{ReadSteps: steps, ScanRows: steps}}}
	}
	for _, tc := range []struct {
		name         string
		small, large SweepResults
		fail         bool
	}{
		{"a full listing reads the same per entry", sample(1_000, 10), sample(10_000, 100), false},
		{"each entry of a full listing reads more", sample(1_000, 10), sample(20_000, 100), true},
		{"a page reads one extra step", sample(1_000, 24), sample(1_001, 24), false},
		{"a page at the budget", sample(1_000, 24), sample(2_200, 24), false},
		{"a page over the budget", sample(1_000, 24), sample(2_201, 24), true},
		{"a shorter response gets no output allowance", sample(1_000, 24), sample(2_201, 12), true},
		{"a previously empty response gets no output allowance", sample(1_000, 0), sample(2_201, 120), true},
		{"a growing listing at the budget", sample(1_000, 10), sample(10_200, 100), false},
		{"a growing listing over the budget", sample(1_000, 10), sample(10_201, 100), true},
		{"reads stay flat", sample(1_000, 24), sample(1_000, 24), false},
	} {
		failures := CompareRouteSweep(io.Discard, tc.small, tc.large)
		if got := len(failures) != 0; got != tc.fail {
			t.Errorf("%s: failed=%v, want %v: %+v", tc.name, got, tc.fail, failures)
		}
		if tc.fail && (!slices.Contains(failures[0].Verdicts, sweepStepsVerdict) || !slices.Contains(failures[0].Verdicts, sweepScanVerdict)) {
			t.Errorf("%s: verdicts %q", tc.name, failures[0].Verdicts)
		}
	}
}

func TestResponseOutputRows(t *testing.T) {
	for body, want := range map[string]int64{
		`{"id":"x","catalogs":[{"id":"a","extra":[1,2]},{"id":"b"},{"id":"c"}]}`:                            3,
		`{"MediaContainer":{"Hub":[{"Metadata":[{},{},{},{}]},{"Metadata":[{}]}]}}`:                         4,
		`<MediaContainer size="3"><Directory/><Directory><Genre/></Directory><Directory/></MediaContainer>`: 3,
		`[]`:       0,
		`not json`: 0,
	} {
		if got := responseOutputRows([]byte(body)); got != want {
			t.Errorf("responseOutputRows(%s) = %d, want %d", body, got, want)
		}
	}
}

func TestRouteSweepDecisionChecksOnlyOneProvenClaim(t *testing.T) {
	key := SweepKey{MatrixRouteKey: MatrixRouteKey{Surface: "plex", Method: "GET", Pattern: "/video/:/transcode/universal/decision?path=movie"}}
	claim := SweepSample{Status: 200, Trace: TraceRecord{Writes: 1, WriteTransactions: 1}, Work: SweepWork{PendingStreamClaim: true}}
	check := func(name string, k SweepKey, a, b SweepSample, fail bool) {
		t.Helper()
		got := CompareRouteSweep(io.Discard, SweepResults{k: a}, SweepResults{k: b})
		if (len(got) > 0) != fail {
			t.Errorf("%s: failures %v, expected failure %t", name, got, fail)
		}
	}
	check("one claim each", key, claim, claim, false)
	var report strings.Builder
	CompareRouteSweep(&report, SweepResults{key: claim}, SweepResults{key: claim})
	if !strings.Contains(report.String(), "one pending stream reservation at each size") {
		t.Fatalf("missing reservation evidence: %s", report.String())
	}
	grew := claim
	grew.Trace.Queries++
	check("one additional query", key, claim, grew, false)
	grew.Trace.Queries = 21
	check("material query growth", key, claim, grew, true)
	check("one scale only", key, SweepSample{Status: 200}, claim, true)
	for _, change := range []func(*SweepSample){
		func(s *SweepSample) { s.Trace.Writes++ },
		func(s *SweepSample) { s.Trace.WriteTransactions++ },
		func(s *SweepSample) { s.Trace.WriteTransactions = 0 },
		func(s *SweepSample) { s.Work.PendingStreamClaim = false },
		func(s *SweepSample) { s.Status = 503 },
	} {
		bad := claim
		change(&bad)
		check("invalid evidence", key, bad, bad, true)
	}
	head, browse, other := key, key, key
	head.Method = "HEAD"
	browse.Pattern = "/hubs"
	other.Surface = "jellyfin"
	for _, k := range []SweepKey{head, browse, other} {
		check("other route", k, claim, claim, true)
	}
}
