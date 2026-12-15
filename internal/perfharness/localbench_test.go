package perfharness

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The plan is the gate's fixture: it must be exactly the asked-for
// size and identical on every run, or scale comparisons compare
// different libraries.
func TestLocalTreePlanIsDeterministicAndExact(t *testing.T) {
	hash := func(files int) (string, int) {
		h := sha256.New()
		n := 0
		err := EmitLocalTreePlan(LocalBenchSpec{Files: files}, func(p LocalFilePlan) error {
			fmt.Fprintf(h, "%s %d %d %s\n", p.RelPath, p.Size, p.ArrTMDB, p.ModTime.Format(time.RFC3339))
			n++
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprintf("%x", h.Sum(nil)), n
	}
	for _, files := range []int{137, 1_000, 9_999} {
		a, na := hash(files)
		b, nb := hash(files)
		if a != b || na != files || nb != files {
			t.Fatalf("%d files: hashes %s/%s counts %d/%d", files, a[:8], b[:8], na, nb)
		}
	}
	// The probe titles are title 1 of their sections at every scale.
	var rels []string
	err := EmitLocalTreePlan(LocalBenchSpec{Files: 400}, func(p LocalFilePlan) error {
		rels = append(rels, p.RelPath)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(rels, "\n")
	for _, want := range []string{"Synth Movie 000001 (1951)", "Synth Show 00001 - S01E01", "Ambiguous Movie 00001 (2020)", "Personal/"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("plan at 400 files lacks %q", want)
		}
	}
	// Arr-managed files are planned with their asserted identity.
	arr := 0
	err = EmitLocalTreePlan(LocalBenchSpec{Files: 5_000}, func(p LocalFilePlan) error {
		if p.ArrTMDB > 0 {
			arr++
			if p.ArrKind == "" {
				t.Fatalf("arr plan without kind: %+v", p)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if arr == 0 {
		t.Fatal("plan has no Arr-managed files")
	}
}

func TestLocalBenchSearcher(t *testing.T) {
	s := &LocalBenchSearcher{}
	ctx := context.Background()
	got, err := s.Search(ctx, "Synth Movie 000042", 1992, "movie")
	if err != nil || len(got) != 1 || got[0].IDs.TMDB != LocalBenchMovieTMDBBase+42 || got[0].Year != 1992 {
		t.Fatalf("movie search: %+v, %v", got, err)
	}
	got, err = s.Search(ctx, "Ambiguous Movie 00007", 2020, "movie")
	if err != nil || len(got) != 2 || got[0].IDs.TMDB == got[1].IDs.TMDB {
		t.Fatalf("ambiguous search must tie two ids: %+v, %v", got, err)
	}
	got, err = s.Search(ctx, "Beach Day", 0, "movie")
	if err != nil || len(got) != 0 {
		t.Fatalf("personal title matched: %+v, %v", got, err)
	}
	if s.Searches.Load() != 3 {
		t.Fatalf("search counter = %d", s.Searches.Load())
	}
}

// The gate comparison is pure: feed it rows that grow and rows that
// do not. No wall-clock assertions anywhere here.
func TestLocalGateFailures(t *testing.T) {
	flat := []LocalClientRow{{Name: "x", RowsMin: 10, RowsMax: 12, QueriesMin: 2, QueriesMax: 3, DBTimeP50: time.Millisecond}}
	small := LocalScaleReport{Files: 1_000, PeakHeap: 10 << 20, Clients: flat,
		WriteIdle: LocalWriteLatency{Writes: 5, P95: time.Millisecond}, WriteScan: LocalWriteLatency{Writes: 5, P95: 2 * time.Millisecond}}
	largeFlat := LocalScaleReport{Files: 1_000_000, PeakHeap: 12 << 20, Clients: flat,
		WriteIdle: LocalWriteLatency{Writes: 5, P95: time.Millisecond}, WriteScan: LocalWriteLatency{Writes: 5, P95: 3 * time.Millisecond}}
	if f := LocalGateFailures([]LocalScaleReport{small, largeFlat}); len(f) != 0 {
		t.Fatalf("flat scales failed: %v", f)
	}
	growing := largeFlat
	growing.Clients = []LocalClientRow{{Name: "x", RowsMin: 100_000, RowsMax: 100_000, QueriesMin: 900, QueriesMax: 900, DBTimeP50: time.Second}}
	growing.PeakHeap = 900 << 20
	growing.WriteScan = LocalWriteLatency{Writes: 5, P95: 900 * time.Millisecond}
	f := LocalGateFailures([]LocalScaleReport{small, growing})
	joined := strings.Join(f, "\n")
	for _, want := range []string{"rows read grow", "statements grow", "database time grows", "peak heap", "wait behind it"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("growing scales: missing %q in %v", want, f)
		}
	}
}

func TestWriteLocalTreeReturnsWorkerError(t *testing.T) {
	root := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(root, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	// A regular file in place of the root makes the only worker exit before
	// the generator can send the whole plan.
	_, err := WriteLocalTree(context.Background(), root, LocalBenchSpec{Files: 20}, 1)
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) {
		t.Fatalf("WriteLocalTree error = %v, want a path error", err)
	}
}

// One small end-to-end run through the real scanner, identifier and
// store: the probes must be offered, both match paths exercised, and
// the tree cleaned up when not kept.
func TestRunLocalBenchSmall(t *testing.T) {
	out := t.TempDir()
	rep, err := RunLocalBench(context.Background(), LocalBenchOptions{
		OutDir: out, Scales: []int{400}, Iterations: 3, NewFiles: 5,
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Scales) != 1 {
		t.Fatalf("scales = %d", len(rep.Scales))
	}
	s := rep.Scales[0]
	if s.Matched == 0 || s.MatchedArr == 0 || s.NeedsLook == 0 || s.Personal == 0 {
		t.Fatalf("match mix: %+v", s)
	}
	if s.Searches == 0 {
		t.Fatal("fake searcher never used")
	}
	if s.WriteScan.Writes == 0 {
		t.Fatal("no writes measured during the scan")
	}
}
