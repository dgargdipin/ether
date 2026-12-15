package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/braedonsaunders/ether/internal/perfharness"
)

// runLocalBench is the 1-million-file local-files gate: it generates a
// deterministic synthetic tree per scale under -out, scans and matches
// it with the real engine and a fake searcher, measures rescan shapes
// and the client paths, and fails when any of them grow with the
// library. Trees and databases are deleted unless -keep. See
// docs/performance.md.
func runLocalBench(ctx context.Context, args []string) (int, error) {
	f := flag.NewFlagSet("localbench", flag.ExitOnError)
	out := f.String("out", "", "working directory for the trees and databases (report.md and report.json land here)")
	scales := f.String("scales", "1000,100000,1000000", "comma-separated file counts, ascending")
	keep := f.Bool("keep", false, "keep each scale's tree and database")
	heapProfile := f.Bool("heapprofile", false, "write a heap profile after each first scan (heap-<files>.pprof in -out)")
	strict := f.Bool("strict", true, "exit 1 when the gate fails")
	personal := f.Bool("personal-reads", false, "measure flat personal folders and print their read plans")
	pgURL := f.String("personal-postgres-url", "", "PostgreSQL URL for a disposable, empty benchmark database")
	_ = f.Parse(args)
	if *out == "" {
		return 2, fmt.Errorf("-out is required, for example -out ~/.scratch/tmp/localbench")
	}
	var counts []int
	for _, part := range strings.Split(*scales, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(part))
		if err != nil || n <= 0 {
			return 2, fmt.Errorf("bad -scales value %q", part)
		}
		counts = append(counts, n)
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		return 2, err
	}
	if *personal {
		return 0, perfharness.RunLocalPersonalReadBench(ctx, *out, *pgURL, counts, os.Stdout)
	}
	heapDir := ""
	if *heapProfile {
		heapDir = *out
	}
	rep, err := perfharness.RunLocalBench(ctx, perfharness.LocalBenchOptions{
		OutDir:         *out,
		Scales:         counts,
		Keep:           *keep,
		HeapProfileDir: heapDir,
		Progress: func(line string) {
			fmt.Fprintln(os.Stderr, "etherperf:", line)
		},
	})
	if rep != nil {
		reportPath := filepath.Join(*out, "report.md")
		if rf, ferr := os.Create(reportPath); ferr == nil {
			perfharness.WriteLocalBenchReport(rf, rep)
			rf.Close()
			fmt.Fprintln(os.Stderr, "etherperf: report:", reportPath)
		}
		if b, jerr := json.MarshalIndent(rep, "", " "); jerr == nil {
			_ = os.WriteFile(filepath.Join(*out, "report.json"), b, 0o600)
		}
	}
	if err != nil {
		return 2, err
	}
	if *strict && len(rep.Failures) > 0 {
		return 1, nil
	}
	return 0, nil
}
