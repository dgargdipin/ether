package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/braedonsaunders/ether/internal/hoststat"
)

// SoakSample is one telemetry point from the Ether process and its encoder children.
type SoakSample = hoststat.Telemetry

// SoakOp is one offered client operation.
type SoakOp struct {
	Started         time.Time `json:"started,omitzero"`
	At              time.Time `json:"at"`
	Protocol        string    `json:"protocol"`
	Kind            string    `json:"kind"`
	Delivery        string    `json:"delivery,omitempty"`
	Work            string    `json:"work,omitempty"` // Confirmed remux or video transcode.
	Client          string    `json:"client"`
	Success         bool      `json:"success"`
	ExpectedFailure bool      `json:"expected_failure"`
	Verified        bool      `json:"verified"` // Browse response or media payload checked.
	Error           string    `json:"error,omitempty"`
}

// SoakFault records one injected fault.
type SoakFault struct {
	End      time.Time `json:"end,omitzero"`
	Action   string    `json:"action"`
	At       time.Time `json:"at"`
	OK       bool      `json:"ok"`
	Signaled int       `json:"signaled,omitempty"`
}

// SoakManifest is the evidence a soak run hands to the gates.
type SoakManifest struct {
	FinalSampleError string          `json:"final_sample_error,omitempty"`
	Profile          string          `json:"profile"`
	Build            string          `json:"build"`
	Started          time.Time       `json:"started"`
	FaultEnd         time.Time       `json:"fault_end"`
	FollowupEnd      time.Time       `json:"followup_end"`
	LoadStopped      time.Time       `json:"load_stopped"`
	Baseline         SoakSample      `json:"baseline"`
	EmptyIdle        *resourceSample `json:"empty_idle,omitempty"`
	Samples          []SoakSample    `json:"samples"`
	Ops              []SoakOp        `json:"ops"`
	Faults           []SoakFault     `json:"faults"`
	GPU              string          `json:"gpu"`
}

// SoakGate is one executable pass, fail, inconclusive or not-run result.
type SoakGate struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// SoakReport is the machine-readable pass/fail result.
type SoakReport struct {
	Status           string     `json:"status"`
	Profile          string     `json:"profile"`
	Build            string     `json:"build"`
	Gates            []SoakGate `json:"gates"`
	Offered          int        `json:"offered"`
	Succeeded        int        `json:"succeeded"`
	Failed           int        `json:"failed"`
	ExpectedFailures int        `json:"expected_failures"`
	SustainedClaimed bool       `json:"sustained_claimed"`
	Memory           soakMemory `json:"memory"`
}

// Memory readings use existing checkpoints and do not participate in the
// soak gates. Empty idle is collected on a separate, fresh server.
type soakMemory struct {
	EmptyIdle     *resourceSample `json:"empty_idle"`
	CatalogueIdle *SoakSample     `json:"catalogue_idle"`
	AfterStreams  *SoakSample     `json:"after_streams"`
}

func parseEmptyIdleResources(data []byte) (*resourceSample, error) {
	var report resourceReport
	if err := json.Unmarshal(data, &report); err != nil {
		return nil, err
	}
	if report.CgroupVersion != 2 || !report.Complete || report.RequestedSamples != 1 || len(report.Samples) != 1 {
		return nil, fmt.Errorf("empty idle memory requires one complete scorecard resources sample")
	}
	sample := &report.Samples[0]
	if sample.Time.IsZero() || sample.ProcessCount == 0 || sample.ChildCount != 0 || sample.ProcessReadErrors != 0 ||
		sample.RSSSum == 0 || sample.MemoryCurrent == 0 {
		return nil, fmt.Errorf("empty idle memory requires RSS and cgroup memory with no child processes")
	}
	return sample, nil
}

func soakMemoryReadings(m SoakManifest) soakMemory {
	readings := soakMemory{EmptyIdle: m.EmptyIdle}
	if usableRSS(m.Baseline) && !m.Baseline.At.IsZero() && m.Baseline.Sessions == 0 && m.Baseline.FFmpeg == 0 {
		readings.CatalogueIdle = &m.Baseline
	}
	if m.LoadStopped.IsZero() {
		return readings
	}
	for _, sample := range m.Samples {
		if !usableRSS(sample) || sample.At.Before(m.LoadStopped) || sample.Sessions != 0 || sample.FFmpeg != 0 {
			continue
		}
		if readings.AfterStreams == nil || sample.At.After(readings.AfterStreams.At) {
			readings.AfterStreams = &sample
		}
	}
	return readings
}

func soakEval(args []string) error {
	fs := flag.NewFlagSet("soak-eval", flag.ContinueOnError)
	path := fs.String("input", "", "soak manifest JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *path == "" {
		return fmt.Errorf("input is required")
	}
	data, err := os.ReadFile(*path)
	if err != nil {
		return err
	}
	var manifest SoakManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return err
	}
	report := EvaluateSoak(manifest)
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	if err := enc.Encode(report); err != nil {
		return err
	}
	if report.Status != "pass" {
		return fmt.Errorf("soak %s", report.Status)
	}
	return nil
}

// EvaluateSoak applies the sustained-pressure gates. A shakedown run leaves
// the two-hour RSS gate not_run; it does not count as a sustained pass.
func EvaluateSoak(m SoakManifest) SoakReport {
	report := SoakReport{Profile: m.Profile, Build: m.Build, Status: "pass", Memory: soakMemoryReadings(m)}
	for _, op := range m.Ops {
		report.Offered++
		if op.Success {
			report.Succeeded++
		} else if op.ExpectedFailure {
			report.ExpectedFailures++
		} else {
			report.Failed++
		}
	}
	windows := splitSoakSamples(m)
	cleanup := soakCleanup(m.Baseline, m.LoadStopped, windows.cleanup)
	gates := []SoakGate{
		gateTimeline(m),
		gateFaults(m),
		gateMix(m),
		gateFaultFree(m),
		gateRecovery(m),
		{Name: "cleanup", Status: cleanup.Status, Reason: cleanup.Reason},
		gateTelemetry(m),
		gateGoroutines(m.Baseline, cleanup),
		gateLeak(windows),
		gateChildRSS(m.Samples),
		gatePressure(m, windows.pressure),
		gateSustained(m.Profile, windows.pressure),
	}
	requiredFail := false
	requiredInconclusive := false
	for _, gate := range gates {
		report.Gates = append(report.Gates, gate)
		if gate.Status == "not_run" || gate.Status == "not_applicable" {
			continue
		}
		if gate.Status == "fail" {
			requiredFail = true
		}
		if gate.Status == "inconclusive" {
			requiredInconclusive = true
		}
	}
	switch {
	case requiredFail:
		report.Status = "fail"
	case requiredInconclusive:
		report.Status = "inconclusive"
	}
	for _, gate := range report.Gates {
		if report.Status == "pass" && gate.Name == "rss_sustained" && gate.Status == "pass" {
			report.SustainedClaimed = true
		}
	}
	return report
}

func (op SoakOp) start() time.Time {
	if op.Started.IsZero() {
		return op.At
	}
	return op.Started
}

func overlapsFault(op SoakOp, faults []SoakFault) bool {
	for _, fault := range faults {
		if fault.OK && fault.End.After(fault.At) && op.At.After(fault.At) && op.start().Before(fault.End) {
			return true
		}
	}
	return false
}

func gateTimeline(m SoakManifest) SoakGate {
	gate := SoakGate{Name: "run_window", Status: "fail"}
	if m.Started.IsZero() || !m.FaultEnd.After(m.Started) || !m.FollowupEnd.After(m.FaultEnd) || m.LoadStopped.Before(m.FollowupEnd) {
		gate.Reason = "run boundaries are missing or out of order"
		return gate
	}
	previous := m.Started
	for _, fault := range m.Faults {
		if fault.At.Before(previous) || !fault.At.Before(m.FaultEnd) ||
			(!fault.End.IsZero() && (!fault.End.After(fault.At) || fault.End.After(m.FaultEnd))) {
			gate.Reason = "fault was outside the fault window or had an invalid interval"
			return gate
		}
		previous = fault.At
		if !fault.End.IsZero() {
			previous = fault.End
		}
	}
	for _, op := range m.Ops {
		if op.start().Before(m.Started) || op.At.Before(op.start()) || op.At.After(m.LoadStopped) {
			gate.Reason = "operation was outside the load window"
			return gate
		}
		if op.ExpectedFailure && (op.Success || !overlapsFault(op, m.Faults)) {
			gate.Reason = "expected failure did not overlap a recorded fault"
			return gate
		}
	}
	return SoakGate{Name: gate.Name, Status: "pass"}
}

func gateFaults(m SoakManifest) SoakGate {
	need := []string{"source_outage", "slow_upstream", "encoder_crash", "encoder_kill", "db_stall"}
	got := map[string]SoakFault{}
	for _, fault := range m.Faults {
		got[fault.Action] = fault
	}
	for _, action := range need {
		fault, ok := got[action]
		if !ok || !fault.OK {
			return SoakGate{Name: "faults_injected", Status: "fail", Reason: action + " was not injected"}
		}
		if (action == "encoder_crash" || action == "encoder_kill") && fault.Signaled < 1 {
			return SoakGate{Name: "faults_injected", Status: "fail", Reason: action + " signaled no process"}
		}
	}
	return SoakGate{Name: "faults_injected", Status: "pass"}
}

// coversRequest applies the same evidence requirements to live and saved runs.
func (op SoakOp) coversRequest() bool {
	if !op.Success || !op.Verified {
		return false
	}
	switch op.Kind {
	case "browse", "direct":
		return op.Delivery == op.Kind
	case "remux", "transcode":
		return (op.Delivery == "hls" || op.Delivery == "http") && op.Work == op.Kind
	}
	return false
}

func gateMix(m SoakManifest) SoakGate {
	conforming := map[string]int{}
	mismatched := map[string]int{}
	protocols := map[string]int{}
	for _, op := range m.Ops {
		if !op.Success {
			continue
		}
		protocols[op.Protocol]++
		if op.coversRequest() {
			conforming[op.Kind]++
		} else {
			mismatched[op.Kind]++
		}
	}
	kinds := []string{"browse", "direct", "remux", "transcode"}
	var mismatches []string
	for _, kind := range kinds {
		if conforming[kind] == 0 {
			return SoakGate{Name: "mix", Status: "fail", Reason: fmt.Sprintf("no verified %s delivery (%d unmatched)", kind, mismatched[kind])}
		}
		if mismatched[kind] > 0 {
			mismatches = append(mismatches, fmt.Sprintf("%s: %d", kind, mismatched[kind]))
		}
	}
	if protocols["plex"] <= protocols["jellyfin"]+protocols["emby"] {
		return SoakGate{Name: "mix", Status: "fail", Reason: "plex was not the majority of successful operations"}
	}
	gate := SoakGate{Name: "mix", Status: "pass"}
	if len(mismatches) > 0 {
		gate.Reason = "requests without matching evidence (" + strings.Join(mismatches, ", ") + ")"
	}
	return gate
}

func gateFaultFree(m SoakManifest) SoakGate {
	for _, op := range m.Ops {
		if !op.Success && !op.ExpectedFailure {
			return SoakGate{Name: "fault_free_errors", Status: "fail", Reason: "unexpected " + op.Protocol + " " + op.Kind + " failure"}
		}
	}
	if len(m.Ops) == 0 {
		return SoakGate{Name: "fault_free_errors", Status: "fail", Reason: "no operations were offered"}
	}
	return SoakGate{Name: "fault_free_errors", Status: "pass"}
}

func gateRecovery(m SoakManifest) SoakGate {
	if m.FaultEnd.IsZero() || m.FollowupEnd.IsZero() {
		return SoakGate{Name: "recovery", Status: "inconclusive", Reason: "fault window was not closed"}
	}
	var observations []recoveryObservation
	for _, op := range m.Ops {
		if op.At.Before(m.FaultEnd) || op.At.After(m.FollowupEnd) {
			continue
		}
		observations = append(observations, recoveryObservation{
			At: op.At, Client: op.Client, Success: op.Success, Verified: op.Verified, ExpectedFailure: op.ExpectedFailure,
		})
	}
	result := evaluateRecovery(recoveryTrial{
		ID: "soak", Complete: true, Offered: len(observations), FaultEnd: m.FaultEnd, ObservedUntil: m.FollowupEnd, Observations: observations,
	})
	return SoakGate{Name: "recovery", Status: result.Status, Reason: result.Reason}
}

type soakWindows struct {
	preFault  SoakSample
	pressure  []SoakSample
	followup  []SoakSample
	postFault []SoakSample
	cleanup   []SoakSample
}

func splitSoakSamples(m SoakManifest) soakWindows {
	start := m.Started.Add(15 * time.Minute)
	firstFault := m.FaultEnd
	for _, fault := range m.Faults {
		if fault.At.Before(firstFault) {
			firstFault = fault.At
		}
	}
	w := soakWindows{preFault: m.Baseline}
	for _, sample := range m.Samples {
		switch {
		case sample.At.Before(m.FaultEnd):
			if sample.At.Before(firstFault) && sample.At.After(w.preFault.At) {
				w.preFault = sample
			}
			if !sample.At.Before(start) {
				w.pressure = append(w.pressure, sample)
			}
		default:
			w.postFault = append(w.postFault, sample)
			if !sample.At.After(m.FollowupEnd) {
				w.followup = append(w.followup, sample)
			}
			if !sample.At.Before(m.LoadStopped) {
				w.cleanup = append(w.cleanup, sample)
			}
		}
	}
	return w
}

func cleanupSample(sample SoakSample) cleanupObservation {
	// Older soak reports used retry_queue for active transcodes. Only an
	// explicitly measured retry count can be compared to a baseline.
	var retry *int
	if sample.RetryQueueMeasured {
		retry = &sample.RetryQueue
	}
	return cleanupObservation{
		At: sample.At, ActiveSessions: sample.Sessions, Children: sample.Children,
		FDs: sample.FDs, SQLiteFDs: sample.SQLiteFDs, Encoders: sample.FFmpeg,
		Transcodes: sample.Transcodes, RetryQueue: retry, Goroutines: sample.Goroutines, Valid: sample.Valid,
	}
}

func soakCleanup(baseline SoakSample, stop time.Time, samples []SoakSample) cleanupResult {
	rows := make([]cleanupObservation, 0, len(samples))
	for _, sample := range samples {
		rows = append(rows, cleanupSample(sample))
	}
	return evaluateCleanup(stop, cleanupSample(baseline), rows)
}

func gateTelemetry(m SoakManifest) SoakGate {
	if m.FinalSampleError != "" {
		return SoakGate{Name: "telemetry", Status: "inconclusive", Reason: "final telemetry unavailable"}
	}
	switch m.GPU {
	case "no_device", "dri_present", "nvidia_present", "sampled":
	default:
		return SoakGate{Name: "telemetry", Status: "fail", Reason: "gpu presence was not scoped"}
	}
	if len(m.Samples) < 2 {
		return SoakGate{Name: "telemetry", Status: "fail", Reason: "telemetry series is missing"}
	}
	var prev *SoakSample
	for i := range m.Samples {
		sample := &m.Samples[i]
		if !sample.Valid || sample.At.IsZero() || sample.Goroutines < 1 || sample.GPU == "" || sample.FDs < 0 {
			if sample.Error != "" {
				return SoakGate{Name: "telemetry", Status: "inconclusive", Reason: sample.Error}
			}
			return SoakGate{Name: "telemetry", Status: "inconclusive", Reason: "telemetry sample incomplete"}
		}
		if sample.GPU != m.GPU {
			return SoakGate{Name: "telemetry", Status: "fail", Reason: "gpu scope changed during the run"}
		}
		if prev != nil {
			if sample.At.Sub(prev.At) > 30*time.Second || !sample.At.After(prev.At) {
				return SoakGate{Name: "telemetry", Status: "inconclusive", Reason: "telemetry sample gap"}
			}
			if sample.NetRx < prev.NetRx || sample.NetTx < prev.NetTx {
				return SoakGate{Name: "telemetry", Status: "fail", Reason: "network counters moved backwards"}
			}
		}
		prev = sample
	}
	return SoakGate{Name: "telemetry", Status: "pass"}
}

func gateGoroutines(baseline SoakSample, cleanup cleanupResult) SoakGate {
	const name = "goroutine_cleanup"
	if cleanup.Status != "pass" {
		return SoakGate{Name: name, Status: "inconclusive", Reason: "cleanup did not pass"}
	}
	if baseline.Goroutines < 1 || cleanup.last.Goroutines < 1 {
		return SoakGate{Name: name, Status: "inconclusive", Reason: "goroutine counts missing"}
	}
	if cleanup.last.Goroutines > baseline.Goroutines+50 {
		return SoakGate{Name: name, Status: "fail", Reason: "goroutines did not return to the baseline"}
	}
	return SoakGate{Name: name, Status: "pass"}
}

func usableRSS(sample SoakSample) bool {
	return sample.Valid && sample.SelfRSS > 0 && sample.RSSBytes >= sample.SelfRSS
}

func gateLeak(w soakWindows) SoakGate {
	const name = "rss_leak"
	window := w.followup
	if len(window) < 3 || window[len(window)-1].At.Sub(window[0].At) < 4*time.Minute {
		return SoakGate{Name: name, Status: "inconclusive", Reason: "follow-up RSS window is shorter than 4 minutes"}
	}
	if !usableRSS(w.preFault) {
		return SoakGate{Name: name, Status: "inconclusive", Reason: "pre-fault RSS unavailable"}
	}
	base := float64(w.preFault.SelfRSS)
	limit := math.Max(32*1024*1024, 0.05*base)
	for _, sample := range w.postFault {
		if !usableRSS(sample) {
			return SoakGate{Name: name, Status: "inconclusive", Reason: "post-fault RSS unavailable"}
		}
		if float64(sample.SelfRSS)-base > limit {
			return SoakGate{Name: name, Status: "fail", Reason: "post-fault RSS exceeded the pre-fault baseline bound"}
		}
	}
	rows, ok := selfRSSRows(window)
	if !ok {
		return SoakGate{Name: name, Status: "inconclusive", Reason: "follow-up RSS unavailable"}
	}
	drift, slope, ok := rssTrend(rows)
	if !ok {
		return SoakGate{Name: name, Status: "inconclusive", Reason: "follow-up RSS trend unavailable"}
	}
	if float64(drift) > math.Max(32*1024*1024, 0.05*float64(window[0].SelfRSS)) || slope > 1024*1024 {
		return SoakGate{Name: name, Status: "fail", Reason: "follow-up RSS growth exceeds the declared bound"}
	}
	return SoakGate{Name: name, Status: "pass"}
}

// 128 MiB per slot includes the encoder, its guardian and headroom.
const encoderRSSCap = 2 * 128 * 1024 * 1024

func gateChildRSS(samples []SoakSample) SoakGate {
	const name = "rss_children"
	complete := len(samples) > 0
	for _, sample := range samples {
		if !usableRSS(sample) {
			complete = false
			continue
		}
		if sample.RSSBytes-sample.SelfRSS > encoderRSSCap {
			return SoakGate{Name: name, Status: "fail", Reason: "encoder RSS exceeded the 256 MiB cap for 2 transcode slots"}
		}
	}
	if !complete {
		return SoakGate{Name: name, Status: "inconclusive", Reason: "child RSS unavailable"}
	}
	return SoakGate{Name: name, Status: "pass"}
}

func gatePressure(m SoakManifest, window []SoakSample) SoakGate {
	const name = "sustained_pressure"
	if m.Profile != "sustained" {
		return SoakGate{Name: name, Status: "not_run"}
	}
	if len(window) < 2 {
		return SoakGate{Name: name, Status: "inconclusive", Reason: "pressure measurement window missing"}
	}
	start, end := window[0].At, window[len(window)-1].At
	ops := append([]SoakOp(nil), m.Ops...)
	sort.Slice(ops, func(i, j int) bool { return ops[i].start().Before(ops[j].start()) })
	covered := start
	for _, op := range ops {
		if op.At.Before(start) {
			continue
		}
		if op.start().After(end) || op.start().Sub(covered) > 30*time.Second {
			break
		}
		if op.At.After(covered) {
			covered = op.At
		}
	}
	if end.Sub(covered) > 30*time.Second {
		return SoakGate{Name: name, Status: "fail", Reason: "offered work was missing during sustained measurement"}
	}
	return SoakGate{Name: name, Status: "pass"}
}

func selfRSSRows(window []SoakSample) ([]resourceSample, bool) {
	rows := make([]resourceSample, 0, len(window))
	for i, sample := range window {
		if !usableRSS(sample) || sample.At.IsZero() ||
			(i > 0 && (!sample.At.After(window[i-1].At) || sample.At.Sub(window[i-1].At) > 30*time.Second)) {
			return nil, false
		}
		rows = append(rows, resourceSample{Time: sample.At, RSSSum: sample.SelfRSS, ProcessCount: 1})
	}
	return rows, true
}

func gateSustained(profile string, window []SoakSample) SoakGate {
	const name = "rss_sustained"
	if profile != "sustained" {
		return SoakGate{Name: name, Status: "not_run", Reason: "shakedown does not claim the two-hour gate"}
	}
	rows, ok := selfRSSRows(window)
	if !ok {
		return SoakGate{Name: name, Status: "inconclusive", Reason: "sustained RSS samples unavailable"}
	}
	result := evaluateGrowth(rows)
	return SoakGate{Name: name, Status: result.Status, Reason: result.Reason}
}
