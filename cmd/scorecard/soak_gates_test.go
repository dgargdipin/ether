package main

import (
	"encoding/json"
	"testing"
	"time"
)

func passManifest(t *testing.T) SoakManifest {
	t.Helper()
	start := time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC)
	faultEnd := start.Add(time.Minute)
	recovered := faultEnd.Add(3 * time.Second)
	followEnd := recovered.Add(5*time.Minute + 10*time.Second)
	m := SoakManifest{
		Profile: "shakedown", Build: "abc", Started: start, FaultEnd: faultEnd, FollowupEnd: followEnd, LoadStopped: followEnd,
		GPU:      "no_device",
		Baseline: SoakSample{At: start, RSSBytes: 100 << 20, SelfRSS: 100 << 20, FDs: 10, Goroutines: 8, GPU: "no_device", Valid: true},
		Faults: []SoakFault{
			{Action: "source_outage", At: start, OK: true},
			{Action: "slow_upstream", At: start, OK: true},
			{Action: "encoder_crash", At: start, OK: true, Signaled: 1},
			{Action: "encoder_kill", At: start, OK: true, Signaled: 1},
			{Action: "db_stall", At: start, OK: true},
		},
	}
	for _, op := range []SoakOp{
		{Protocol: "plex", Kind: "browse", Delivery: "browse", Client: "w0", Success: true, Verified: true},
		{Protocol: "plex", Kind: "direct", Delivery: "direct", Client: "w0", Success: true, Verified: true},
		{Protocol: "plex", Kind: "remux", Delivery: "hls", Work: "remux", Client: "w0", Success: true, Verified: true},
		{Protocol: "plex", Kind: "transcode", Delivery: "hls", Work: "transcode", Client: "w0", Success: true, Verified: true},
		{Protocol: "plex", Kind: "browse", Delivery: "browse", Client: "w1", Success: true, Verified: true},
		{Protocol: "jellyfin", Kind: "browse", Delivery: "browse", Client: "w1", Success: true, Verified: true},
		{Protocol: "emby", Kind: "browse", Delivery: "browse", Client: "w2", Success: true, Verified: true},
	} {
		op.At = start.Add(10 * time.Second)
		m.Ops = append(m.Ops, op)
	}
	m.Ops = append(m.Ops,
		SoakOp{At: faultEnd.Add(time.Second), Protocol: "plex", Kind: "direct", Delivery: "direct", Client: "recover-a", Success: true, Verified: true},
		SoakOp{At: faultEnd.Add(2 * time.Second), Protocol: "plex", Kind: "direct", Delivery: "direct", Client: "recover-b", Success: true, Verified: true},
		SoakOp{At: recovered, Protocol: "plex", Kind: "direct", Delivery: "direct", Client: "recover-c", Success: true, Verified: true},
	)
	for at := recovered.Add(20 * time.Second); !at.After(followEnd); at = at.Add(20 * time.Second) {
		m.Ops = append(m.Ops, SoakOp{At: at, Protocol: "plex", Kind: "browse", Delivery: "browse", Client: "follow", Success: true, Verified: true})
	}
	for at := start; !at.After(followEnd.Add(5*time.Minute + 10*time.Second)); at = at.Add(20 * time.Second) {
		m.Samples = append(m.Samples, SoakSample{At: at, RSSBytes: 100 << 20, SelfRSS: 100 << 20, FDs: 10, Goroutines: 8, GPU: "no_device", Valid: true, NetRx: uint64(at.Sub(start) / time.Second)})
	}
	return m
}

func TestEvaluateSoakShakedownPass(t *testing.T) {
	report := EvaluateSoak(passManifest(t))
	if report.Status != "pass" || report.SustainedClaimed {
		t.Fatalf("status %s claimed %v gates %+v", report.Status, report.SustainedClaimed, report.Gates)
	}
	for _, gate := range report.Gates {
		if gate.Name == "rss_sustained" && gate.Status != "not_run" {
			t.Fatalf("sustained gate: %+v", gate)
		}
		if gate.Status == "fail" || gate.Status == "inconclusive" {
			t.Fatalf("gate: %+v", gate)
		}
	}
}

func TestSoakReportsMemoryAtObservedIdleCheckpoints(t *testing.T) {
	m := passManifest(t)
	empty := resourceSample{Time: m.Started.Add(-time.Minute), ProcessCount: 1, RSSSum: 42 << 20, MemoryCurrent: 57 << 20}
	raw, err := json.Marshal(resourceReport{CgroupVersion: 2, Complete: true, RequestedSamples: 1, Samples: []resourceSample{empty}})
	if err != nil {
		t.Fatal(err)
	}
	m.EmptyIdle, err = parseEmptyIdleResources(raw)
	if err != nil {
		t.Fatal(err)
	}

	lastIdle := m.Samples[len(m.Samples)-1]
	stillPlaying := lastIdle
	stillPlaying.At = stillPlaying.At.Add(time.Second)
	stillPlaying.Sessions = 1
	m.Samples = append(m.Samples, stillPlaying)
	readings := EvaluateSoak(m).Memory
	if readings.EmptyIdle == nil || readings.EmptyIdle.RSSSum != empty.RSSSum ||
		readings.CatalogueIdle == nil || readings.CatalogueIdle.At != m.Baseline.At ||
		readings.AfterStreams == nil || readings.AfterStreams.At != lastIdle.At {
		t.Fatalf("memory readings %+v", readings)
	}
	if memory := soakMemoryReadings(SoakManifest{}); memory != (soakMemory{}) {
		t.Fatalf("missing measurements were reported: %+v", memory)
	}
}

func TestEmptyIdleMemoryRequiresCompletedResourceCapture(t *testing.T) {
	raw, err := json.Marshal(resourceReport{
		CgroupVersion: 2, Complete: true, RequestedSamples: 1,
		Samples: []resourceSample{{Time: time.Now(), ProcessCount: 1, ProcessReadErrors: 1, RSSSum: 42 << 20, MemoryCurrent: 57 << 20}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := parseEmptyIdleResources(raw); err == nil {
		t.Fatal("a sample with a process read error was accepted")
	}
}

func TestEvaluateSoakUnexpectedError(t *testing.T) {
	m := passManifest(t)
	m.Ops = append(m.Ops, SoakOp{At: m.Started.Add(time.Second), Protocol: "plex", Kind: "browse", Client: "w0"})
	report := EvaluateSoak(m)
	if report.Status != "fail" {
		t.Fatalf("status %s", report.Status)
	}
}

func TestEvaluateSoakLeak(t *testing.T) {
	m := passManifest(t)
	for i := range m.Samples {
		if !m.Samples[i].At.Before(m.FaultEnd) {
			m.Samples[i].SelfRSS += uint64(m.Samples[i].At.Sub(m.FaultEnd)/time.Minute) * 2 << 20
			m.Samples[i].RSSBytes = m.Samples[i].SelfRSS
		}
	}
	report := EvaluateSoak(m)
	found := false
	for _, gate := range report.Gates {
		if gate.Name == "rss_leak" {
			found = gate.Status == "fail"
		}
	}
	if report.Status != "fail" || !found {
		t.Fatalf("leak not failed: %+v", report.Gates)
	}
}

func TestEvaluateSoakEncoderWorkingSetIsNotALeak(t *testing.T) {
	m := passManifest(t)
	for i := range m.Samples {
		if m.Samples[i].At.Before(m.FaultEnd) || !m.Samples[i].At.Before(m.FollowupEnd) {
			continue
		}
		if i%2 == 0 {
			m.Samples[i].FFmpeg = 2
			m.Samples[i].RSSBytes = m.Samples[i].SelfRSS + 200<<20
		}
	}
	report := EvaluateSoak(m)
	for _, gate := range report.Gates {
		if gate.Name == "rss_leak" && gate.Status != "pass" {
			t.Fatalf("encoder swing: %+v", gate)
		}
	}
	if report.Status != "pass" {
		t.Fatalf("status %s %+v", report.Status, report.Gates)
	}
}

func TestEvaluateSoakEncoderRSSCap(t *testing.T) {
	m := passManifest(t)
	for i := range m.Samples {
		if !m.Samples[i].At.Before(m.FaultEnd) {
			m.Samples[i].FFmpeg = 3
			m.Samples[i].RSSBytes = m.Samples[i].SelfRSS + encoderRSSCap + 1
		}
	}
	report := EvaluateSoak(m)
	found := false
	for _, gate := range report.Gates {
		if gate.Name == "rss_children" && gate.Status == "fail" {
			found = true
		}
	}
	if !found {
		t.Fatalf("cap not failed: %+v", report.Gates)
	}
}
