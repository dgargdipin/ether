package stream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/braedonsaunders/ether/internal/core"
	"github.com/braedonsaunders/ether/internal/nzb"
)

func makeStagedTestFile(index int, name string, slots int) *postedFile {
	f := &nzb.File{Name: name, ExpectedSegments: slots}
	f.Segments = make([]nzb.Segment, slots)
	for i := range slots {
		f.Segments[i] = nzb.Segment{
			Number:    i + 1,
			Bytes:     750 * 1024,
			MessageID: fmt.Sprintf("%s-%d", name, i+1),
		}
	}
	return newPostedFile(index, f, 0, nil)
}

// assertProbePartition verifies that first and rest form an exact,
// order-preserving, disjoint partition of plan.
func assertProbePartition(t *testing.T, plan, first, rest []healthProbe) {
	t.Helper()
	if len(first)+len(rest) != len(plan) {
		t.Fatalf("len(first)=%d + len(rest)=%d != len(plan)=%d", len(first), len(rest), len(plan))
	}
	pos := make(map[slotRef]int, len(plan))
	for i, p := range plan {
		if _, dup := pos[p.ref]; dup {
			t.Fatalf("plan contains duplicate probe ref %+v", p.ref)
		}
		pos[p.ref] = i
	}
	seen := make([]bool, len(plan))
	checkOrder := func(name string, sub []healthProbe) {
		prev := -1
		for _, p := range sub {
			idx, ok := pos[p.ref]
			if !ok {
				t.Fatalf("%s contains probe %+v not in plan", name, p.ref)
			}
			if plan[idx] != p {
				t.Fatalf("%s probe %+v differs from plan[%d]=%+v", name, p, idx, plan[idx])
			}
			if idx <= prev {
				t.Fatalf("%s broke plan order: idx %d after %d", name, idx, prev)
			}
			if seen[idx] {
				t.Fatalf("plan[%d] (%+v) appeared in both stages or twice", idx, p.ref)
			}
			seen[idx] = true
			prev = idx
		}
	}
	checkOrder("first", first)
	checkOrder("rest", rest)
	for i, ok := range seen {
		if !ok {
			t.Fatalf("plan[%d] (%+v) omitted from both stages", i, plan[i].ref)
		}
	}
}

func TestSplitHealthProbesLargeReleaseStage1BudgetAndInvariants(t *testing.T) {
	e := newTestEngine(t, newFakeFetcher(), nil, Options{})
	const totalSlots = 67_000 // ~49 GB 4K remux at ~750 KiB/article
	pf := makeStagedTestFile(0, "remux.mkv", totalSlots)
	files := []*postedFile{pf}

	plan, spreadLen, statUntrusted := e.healthProbes(files, 0)
	if statUntrusted {
		t.Fatal("expected STAT-trusted mode")
	}

	for _, quick := range []bool{false, true} {
		mode := "normal"
		wantStride := stagedSpreadStride
		if quick {
			mode = "quick"
			wantStride = quickSpreadStride
		}
		t.Run(mode, func(t *testing.T) {
			first, rest := splitHealthProbes(plan, files, spreadLen, quick)
			assertProbePartition(t, plan, first, rest)

			firstSlots := make(map[int]healthProbe, len(first))
			for _, p := range first {
				firstSlots[p.ref.slot] = p
			}
			restSlots := make(map[int]healthProbe, len(rest))
			for _, p := range rest {
				restSlots[p.ref.slot] = p
			}

			// Baseline opening head (0..11) must be in Stage 1.
			for slot := range healthHeadMinSlots {
				if _, ok := firstSlots[slot]; !ok {
					t.Fatalf("Stage 1 missed baseline head slot %d", slot)
				}
			}

			// Scaled head slots beyond healthHeadMinSlots (12..127) must defer to Stage 2
			// (on a 67k-slot file with 256 spread samples, the first non-zero spread slot
			// is ~262, so slots 12..127 are purely from scaledHeadSlots).
			for slot := healthHeadMinSlots; slot < healthHeadMaxSlots; slot++ {
				if _, ok := restSlots[slot]; !ok {
					t.Fatalf("expected scaled head slot %d in Stage 2, not Stage 1", slot)
				}
			}

			// Last article must be in Stage 1.
			if _, ok := firstSlots[totalSlots-1]; !ok {
				t.Fatalf("Stage 1 missed last slot %d", totalSlots-1)
			}

			// BODY probes: all in Stage 1 for normal, exactly 1 for quick.
			firstBodies, restBodies := 0, 0
			for _, p := range first {
				if p.body {
					firstBodies++
				}
			}
			for _, p := range rest {
				if p.body {
					restBodies++
				}
			}
			if !quick {
				if firstBodies != 2 || restBodies != 0 {
					t.Fatalf("normal BODY split = (%d first, %d rest), want (2, 0)", firstBodies, restBodies)
				}
			} else {
				if firstBodies != 1 || restBodies != 1 {
					t.Fatalf("quick BODY split = (%d first, %d rest), want (1, 1)", firstBodies, restBodies)
				}
			}

			// Strided spread samples must land in Stage 1.
			for i := 0; i < spreadLen; i += wantStride {
				if _, ok := firstSlots[plan[i].ref.slot]; !ok {
					t.Fatalf("Stage 1 missed strided spread index %d (slot %d)", i, plan[i].ref.slot)
				}
			}

			// Stage 1 should stay compact (~57 normal, ~35 quick) vs full plan (~371).
			maxStage1 := 70
			if quick {
				maxStage1 = 45
			}
			if len(first) > maxStage1 {
				t.Fatalf("Stage 1 too large: %d probes (want <= %d; full plan = %d)", len(first), maxStage1, len(plan))
			}
			if len(rest) == 0 {
				t.Fatal("expected non-empty Stage 2 for large release")
			}
		})
	}
}

func TestSplitHealthProbesMultiVolumeArchive(t *testing.T) {
	e := newTestEngine(t, newFakeFetcher(), nil, Options{})
	const volumeCount, slotsPerVol = 60, 700
	files := make([]*postedFile, volumeCount)
	for i := range volumeCount {
		files[i] = makeStagedTestFile(i, fmt.Sprintf("movie.part%03d.rar", i+1), slotsPerVol)
	}

	plan, spreadLen, _ := e.healthProbes(files, 0)
	first, rest := splitHealthProbes(plan, files, spreadLen, false)
	assertProbePartition(t, plan, first, rest)

	firstSet := make(map[slotRef]bool, len(first))
	for _, p := range first {
		firstSet[p.ref] = true
	}
	restSet := make(map[slotRef]bool, len(rest))
	for _, p := range rest {
		restSet[p.ref] = true
	}

	// Baseline head of volume 0 and last slot of final volume are in Stage 1.
	for slot := range healthHeadMinSlots {
		if !firstSet[slotRef{files[0], slot}] {
			t.Fatalf("Stage 1 missed volume 0 head slot %d", slot)
		}
	}
	if !firstSet[slotRef{files[volumeCount-1], slotsPerVol - 1}] {
		t.Fatal("Stage 1 missed final volume last slot")
	}

	// Scaled head slots (12..127) and intermediate volume endpoints not hit by
	// strided spread must defer to Stage 2.
	for slot := healthHeadMinSlots; slot < healthHeadMaxSlots; slot++ {
		if !restSet[slotRef{files[0], slot}] {
			t.Fatalf("expected volume 0 scaled head slot %d in Stage 2", slot)
		}
	}
	volEndpointsInRest := 0
	for i := 1; i < volumeCount-1; i++ {
		if restSet[slotRef{files[i], 0}] {
			volEndpointsInRest++
		}
		if restSet[slotRef{files[i], slotsPerVol - 1}] {
			volEndpointsInRest++
		}
	}
	if volEndpointsInRest == 0 {
		t.Fatal("expected intermediate volume endpoints to defer to Stage 2")
	}
}

func TestSplitHealthProbesSmallRelease(t *testing.T) {
	e := newTestEngine(t, newFakeFetcher(), nil, Options{})
	pf := makeStagedTestFile(0, "short.mkv", 8)
	files := []*postedFile{pf}

	plan, spreadLen, _ := e.healthProbes(files, 0)
	first, rest := splitHealthProbes(plan, files, spreadLen, false)
	assertProbePartition(t, plan, first, rest)

	if len(first) != 8 || len(rest) != 0 {
		t.Fatalf("small release split = (%d first, %d rest), want (8, 0)", len(first), len(rest))
	}
}

func TestPlanReadyPreservesEarlyWarmOnTimeoutAndLogsBreakdown(t *testing.T) {
	const part = 16 << 10
	f := newFakeFetcher()
	data := mkvBytes(41, 40*part)
	doc := post(t, f, part, postFile{name: "movie.mkv", data: data})

	gate := make(chan struct{})
	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelInfo}))
	e := New(&gatedStatFetcher{fakeFetcher: f, gate: gate}, nil, Options{}, logger)
	t.Cleanup(func() { _ = e.Close() })

	var planCalled, verdictCalled atomic.Int32
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	ctx = core.WithPlanReady(ctx, func(id string, _ []byte, _ time.Duration) func(bool, time.Duration) {
		planCalled.Add(1)
		return func(bool, time.Duration) {
			verdictCalled.Add(1)
		}
	})

	const rawReleaseID = "Secret.Release.Name.2160p"
	ok, err := e.CheckRelease(ctx, rawReleaseID, doc)
	if ok || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("CheckRelease = (%v, %v), want (false, DeadlineExceeded)", ok, err)
	}
	if planCalled.Load() != 1 {
		t.Fatalf("PlanReady called %d times, want 1", planCalled.Load())
	}
	if verdictCalled.Load() != 0 {
		t.Fatalf("planVerdict called %d times on DeadlineExceeded, want 0 (early_warm must stay alive)", verdictCalled.Load())
	}

	logged := logBuf.String()
	for _, field := range []string{
		"release health slow",
		"release_ref=",
		"healthy=false",
		"outcome=",
		"total_ms=",
		"parse_ms=",
		"plan_ms=",
		"stat_ms=",
		"body_ms=",
		"samples=",
		"body_probes=",
		"stat_conns=",
		"stage1_ms=",
		"stage2_samples=",
	} {
		if !strings.Contains(logged, field) {
			t.Fatalf("slow/timeout INFO log missing %q:\n%s", field, logged)
		}
	}
	if strings.Contains(logged, rawReleaseID) {
		t.Fatalf("slow/timeout INFO log leaked raw release ID:\n%s", logged)
	}
}

func TestPlanReadyStillReportsVerdictFalseOnCancel(t *testing.T) {
	const part = 16 << 10
	f := newFakeFetcher()
	data := mkvBytes(42, 40*part)
	doc := post(t, f, part, postFile{name: "movie.mkv", data: data})

	gate := make(chan struct{})
	e := newTestEngine(t, &gatedStatFetcher{fakeFetcher: f, gate: gate}, nil, Options{})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var verdictCalls atomic.Int32
	var verdictHealthy atomic.Bool
	ctx = core.WithPlanReady(ctx, func(string, []byte, time.Duration) func(bool, time.Duration) {
		cancel()
		return func(healthy bool, _ time.Duration) {
			verdictHealthy.Store(healthy)
			verdictCalls.Add(1)
		}
	})

	ok, err := e.CheckRelease(ctx, "rel-cancel", doc)
	if ok || !errors.Is(err, context.Canceled) {
		t.Fatalf("CheckRelease = (%v, %v), want (false, Canceled)", ok, err)
	}
	if verdictCalls.Load() != 1 || verdictHealthy.Load() {
		t.Fatalf("planVerdict calls=%d healthy=%v, want (1, false)", verdictCalls.Load(), verdictHealthy.Load())
	}
}

func TestWithVolumeSamplesBoundedForLargeArchives(t *testing.T) {
	t.Run("500-volume archive caps volume endpoints and keeps first and last", func(t *testing.T) {
		e := newTestEngine(t, newFakeFetcher(), nil, Options{})
		const volumeCount, slotsPerVol = 500, 150
		files := make([]*postedFile, volumeCount)
		for i := range volumeCount {
			files[i] = makeStagedTestFile(i, fmt.Sprintf("movie.part%03d.rar", i+1), slotsPerVol)
		}

		volRefs := withVolumeSamples(nil, files)
		if want := 2 * healthMaxVolumeFiles; len(volRefs) != want {
			t.Fatalf("withVolumeSamples(500 vols) = %d refs, want %d", len(volRefs), want)
		}
		seen := make(map[slotRef]bool, len(volRefs))
		for _, ref := range volRefs {
			if seen[ref] {
				t.Fatalf("duplicate ref %+v", ref)
			}
			seen[ref] = true
		}
		for _, idx := range []int{0, volumeCount - 1} {
			for _, slot := range []int{0, slotsPerVol - 1} {
				if !seen[slotRef{files[idx], slot}] {
					t.Fatalf("missing boundary endpoint vol=%d slot=%d", idx, slot)
				}
			}
		}

		allRefs, _ := e.selectHealthSamples(files, 0)
		maxTotal := healthMaxSpreadSamples + healthHeadMaxSlots + 2*healthMaxVolumeFiles
		if len(allRefs) > maxTotal {
			t.Fatalf("selectHealthSamples(500 vols) = %d, want <= %d", len(allRefs), maxTotal)
		}
	})

	t.Run("archive at cap still covers every volume endpoint", func(t *testing.T) {
		files := make([]*postedFile, healthMaxVolumeFiles)
		for i := range healthMaxVolumeFiles {
			files[i] = makeStagedTestFile(i, fmt.Sprintf("vol%02d.rar", i+1), 20)
		}
		volRefs := withVolumeSamples(nil, files)
		if want := 2 * healthMaxVolumeFiles; len(volRefs) != want {
			t.Fatalf("withVolumeSamples(%d vols) = %d refs, want %d", healthMaxVolumeFiles, len(volRefs), want)
		}
		seen := make(map[slotRef]bool, len(volRefs))
		for _, ref := range volRefs {
			seen[ref] = true
		}
		for i, pf := range files {
			if !seen[slotRef{pf, 0}] || !seen[slotRef{pf, 19}] {
				t.Fatalf("volume %d endpoint missing", i)
			}
		}
	})
}
